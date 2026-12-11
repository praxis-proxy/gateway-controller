package compile

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func TestPathRewrites(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		match    ir.Match
		modifier ir.PathModifier
		// want is the pattern and replacement, empty for no rewrite
		want [2]string
	}{
		{name: "a full path", match: prefix("/a"), modifier: ir.PathModifier{ReplaceFullPath: new("/b$1")}, want: [2]string{"^.*$", "/b$$1"}},
		{name: "a prefix", match: prefix("/a/"), modifier: ir.PathModifier{ReplacePrefixMatch: new("/b/")}, want: [2]string{"^/a(/.*)?$", "/b${1}"}},
		{name: "a prefix stripped", match: prefix("/a.b"), modifier: ir.PathModifier{ReplacePrefixMatch: new("/")}, want: [2]string{`^/a\.b(/.*)?$`, "${1}"}},
		{name: "a prefix before the root", match: prefix("/"), modifier: ir.PathModifier{ReplacePrefixMatch: new("/v1")}, want: [2]string{"^(/.*)?$", "/v1${1}"}},
		{name: "a prefix for itself", match: prefix("/a"), modifier: ir.PathModifier{ReplacePrefixMatch: new("/a/")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rule := testRule("web", tt.match)
			rule.Filters = []ir.Filter{{Rewrite: &ir.Rewrite{Path: &tt.modifier}}}
			filters := pipelineOf(t, mustCompile(t, httpGateway(rule), maxMarkers), 80)

			var got [2]string
			for _, filter := range filters {
				if filter.rewrite != nil {
					if !filter.rewrite.AllowRewriteOverride {
						t.Errorf("a rewrite that may not override another")
					}
					got = [2]string{filter.rewrite.Replace.Pattern, filter.rewrite.Replace.Replacement}
				}
			}
			if got != tt.want {
				t.Errorf("rewrite %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRewritesAsGatewayAPI compiles random rewrites, with a header filter
// before or after now and then, and requires each request's upstream to get the
// target and host the gateway api oracle says, or the rule to be left out for
// a path praxis would write otherwise
func TestRewritesAsGatewayAPI(t *testing.T) {
	t.Parallel()

	prefixes := []string{"/", "/a", "/a/", "/a/b"}
	fulls := []string{"/full", "/f$x", "/", "/a/b/", "/a//b", "/a b"}
	replacements := []string{"", "/", "/x", "/x/", "/a", "/x$1", "/x/./y"}
	paths := []string{"/", "/a", "/a/", "/a/b", "/a/b/c", "/ab"}
	queries := []string{"", "q=1"}

	rng := rand.New(rand.NewPCG(31, 37)) //nolint:gosec // a reproducible test needs a seeded generator
	served, refused := 0, 0
	for number := range 20000 {
		rule := testRule("web", prefix(prefixes[rng.IntN(len(prefixes))]))
		rewrite := &ir.Rewrite{Hostname: []string{"", "rewritten.example"}[rng.IntN(2)]}
		switch rng.IntN(3) {
		case 1:
			rewrite.Path = &ir.PathModifier{ReplaceFullPath: new(fulls[rng.IntN(len(fulls))])}
		case 2:
			rewrite.Path = &ir.PathModifier{ReplacePrefixMatch: new(replacements[rng.IntN(len(replacements))])}
		}
		rule.Filters = []ir.Filter{{Rewrite: rewrite}}
		if rng.IntN(2) == 0 {
			headers := ir.Filter{RequestHeaders: &ir.HeaderModifier{Set: []ir.Header{{Name: "Host", Value: "set.example"}, {Name: "x-a", Value: "1"}}}}
			rule.Filters = append(rule.Filters, headers)
			rng.Shuffle(2, func(left, right int) {
				rule.Filters[left], rule.Filters[right] = rule.Filters[right], rule.Filters[left]
			})
		}
		out := mustCompile(t, httpGateway(rule), maxMarkers)
		if got, want := len(out.Unserved) > 0, rewriteRefused(rewrite); got != want {
			t.Fatalf("case %d: left out %v (%+v), want %v; rewrite %+v", number, got, out.Unserved, want, rewrite.Path)
		}
		if len(out.Unserved) > 0 {
			refused++
			continue
		}
		served++
		filters := pipelineOf(t, out, 80)
		for range 6 {
			req := request{host: "app.example", path: paths[rng.IntN(len(paths))], query: queries[rng.IntN(len(queries))], headers: map[string]string{"x-a": "0"}}
			ran, err := run(filters, req)
			if err != nil {
				t.Fatal(err)
			}
			hit := oracleBest(&gw(rule).Ports[0], serveAll, req)
			if hit == nil {
				if ran.status != 404 {
					t.Fatalf("case %d: %+v gets %d, want 404", number, req, ran.status)
				}
				continue
			}
			wantURI, wantValues := oracleForward(&rule, rule.Matches[0].Path, req)
			got := joinedWithout(byName(ran.upstream))
			want := joinedWithout(wantValues)
			if ran.status != 0 || ran.uri(req) != wantURI || !maps.Equal(got, want) {
				t.Fatalf("case %d: %+v forwards %q with %v (status %d), want %q with %v; filters %v",
					number, req, ran.uri(req), got, ran.status, wantURI, want, describeFilters(rule.Filters))
			}
		}
	}
	t.Logf("%d rewrites served, %d left out", served, refused)
}

func gw(rule ir.Rule) *ir.Gateway {
	return httpGateway(rule)
}

func describeFilters(filters []ir.Filter) []string {
	var out []string
	for _, filter := range filters {
		switch {
		case filter.Rewrite != nil:
			out = append(out, "rewrite "+filter.Rewrite.Hostname+" "+describePath(filter.Rewrite.Path))
		case filter.RequestHeaders != nil:
			out = append(out, "headers")
		}
	}
	return out
}

func describePath(modifier *ir.PathModifier) string {
	switch {
	case modifier == nil:
		return "-"
	case modifier.ReplaceFullPath != nil:
		return "full " + *modifier.ReplaceFullPath
	default:
		return "prefix " + *modifier.ReplacePrefixMatch
	}
}

// rewriteRefused is a path that is no uri path, or one praxis would normalise
func rewriteRefused(rewrite *ir.Rewrite) bool {
	if rewrite.Path == nil {
		return false
	}
	path := ""
	if rewrite.Path.ReplaceFullPath != nil {
		path = *rewrite.Path.ReplaceFullPath
	} else {
		path = *rewrite.Path.ReplacePrefixMatch
	}
	return strings.Contains(path, " ") || slices.ContainsFunc([]string{"//", "/./"}, func(part string) bool { return strings.Contains(path, part) })
}
