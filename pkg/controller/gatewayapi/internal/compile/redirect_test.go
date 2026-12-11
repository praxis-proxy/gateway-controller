package compile

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// onePort serves rules through one listener on a port of a protocol, with a
// certificate where it needs one
func onePort(number int32, protocol ir.Protocol, rules ...ir.Rule) *ir.Gateway {
	listener := ir.Listener{Name: "listener", Rules: rules}
	if protocol == ir.ProtocolHTTPS {
		listener.Certificate = &ir.SecretRef{Namespace: "certs", Name: "tls"}
	}
	return &ir.Gateway{Ports: []ir.Port{{Number: number, Protocol: protocol, Listeners: []ir.Listener{listener}}}}
}

func TestRedirectLocations(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		port     int32
		protocol ir.Protocol
		match    ir.Match
		redirect ir.Redirect
		want     string
	}{
		{name: "the request's own", port: 80, protocol: ir.ProtocolHTTP, match: prefix("/"), want: "http://${host}${path}${query}"},
		{name: "the listener's port", port: 8080, protocol: ir.ProtocolHTTP, match: prefix("/"), want: "http://${host}:8080${path}${query}"},
		{name: "https on 443", port: 443, protocol: ir.ProtocolHTTPS, match: prefix("/"), want: "https://${host}${path}${query}"},
		{
			name: "a scheme brings its port", port: 8080, protocol: ir.ProtocolHTTP, match: prefix("/"),
			redirect: ir.Redirect{Scheme: "https"}, want: "https://${host}${path}${query}",
		},
		{
			name: "a port and a hostname", port: 80, protocol: ir.ProtocolHTTP, match: prefix("/"),
			redirect: ir.Redirect{Hostname: "example.org", Port: 8083}, want: "http://example.org:8083${path}${query}",
		},
		{
			name: "a full path", port: 80, protocol: ir.ProtocolHTTP, match: prefix("/full"),
			redirect: ir.Redirect{Path: &ir.PathModifier{ReplaceFullPath: new("/new$1")}}, want: "http://${host}/new$1${query}",
		},
		{
			name: "a prefix before the root", port: 80, protocol: ir.ProtocolHTTP, match: prefix("/"),
			redirect: ir.Redirect{Path: &ir.PathModifier{ReplacePrefixMatch: new("/v2/")}}, want: "http://${host}/v2${path}${query}",
		},
		{
			name: "a prefix replaced by itself", port: 80, protocol: ir.ProtocolHTTP, match: prefix("/same/"),
			redirect: ir.Redirect{Path: &ir.PathModifier{ReplacePrefixMatch: new("/same")}}, want: "http://${host}${path}${query}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rule := testRule("web", tt.match)
			rule.Filters = []ir.Filter{{Redirect: &tt.redirect}}
			filters := pipelineOf(t, mustCompile(t, onePort(tt.port, tt.protocol, rule), maxMarkers), tt.port)

			last := filters[len(filters)-1]
			if last.kind != filterRedirect || last.status != 302 || last.location != tt.want {
				t.Errorf("filter %s %d %q, want a 302 to %q", last.kind, last.status, last.location, tt.want)
			}
			if clusters := clustersOf(filters); clusters[0].members[0].Address != placeholderEndpoint.String() {
				t.Errorf("cluster %+v, want the placeholder", clusters[0])
			}
		})
	}
}

// TestRedirectsAsGatewayAPI compiles random redirects and requires each
// request to be redirected, through the model of praxis, where the gateway api
// oracle says, or the rule to be left out for one of the reasons praxis cannot
// redirect as asked
func TestRedirectsAsGatewayAPI(t *testing.T) {
	t.Parallel()

	ports := []struct {
		number   int32
		protocol ir.Protocol
	}{{80, ir.ProtocolHTTP}, {8080, ir.ProtocolHTTP}, {443, ir.ProtocolHTTPS}, {8443, ir.ProtocolHTTPS}}
	matches := []ir.Match{prefix("/"), prefix("/a"), prefix("/a/"), exact("/a")}
	replacements := []string{"", "/", "/x", "/x/", "/a"}
	hosts := []string{"example.com", "Example.com:8080", "[fd00::1]:80", "a_b.example.", "10.0.0.1"}
	paths := []string{"/", "/a", "/a/", "/a/b", "/ab", "/a/b/"}
	queries := []string{"", "q=1", "q=a&b=c"}

	rng := rand.New(rand.NewPCG(23, 29)) //nolint:gosec // a reproducible test needs a seeded generator
	served, refused := 0, 0
	for number := range 20000 {
		port := ports[rng.IntN(len(ports))]
		rule := testRule("web", randomSubset(rng, matches, 1+rng.IntN(2))...)
		redirect := &ir.Redirect{
			Scheme:     []string{"", "", "http", "https"}[rng.IntN(4)],
			Hostname:   []string{"", "example.org"}[rng.IntN(2)],
			Port:       []int32{0, 0, 80, 443, 8080, 8443}[rng.IntN(6)],
			StatusCode: []int{0, 301, 302, 303, 307, 308}[rng.IntN(6)],
		}
		switch rng.IntN(4) {
		case 1:
			redirect.Path = &ir.PathModifier{ReplaceFullPath: new([]string{"/full", "/f$x/"}[rng.IntN(2)])}
		case 2, 3:
			redirect.Path = &ir.PathModifier{ReplacePrefixMatch: new(replacements[rng.IntN(len(replacements))])}
		}
		rule.Filters = []ir.Filter{{Redirect: redirect}}
		if rng.IntN(5) == 0 {
			rule.Filters = append(rule.Filters, ir.Filter{ResponseHeaders: &ir.HeaderModifier{Remove: []string{"x-a"}}})
		}
		gw := onePort(port.number, port.protocol, rule)
		out := mustCompile(t, gw, maxMarkers)
		if got, want := len(out.Unserved) > 0, redirectRefused(&rule, redirect); got != want {
			t.Fatalf("case %d: left out %v (%+v), want %v; rule %+v, redirect %+v", number, got, out.Unserved, want, rule.Matches, redirect)
		}
		if len(out.Unserved) > 0 {
			refused++
			continue
		}
		served++
		filters := pipelineOf(t, out, port.number)
		for range 10 {
			req := request{host: hosts[rng.IntN(len(hosts))], path: paths[rng.IntN(len(paths))], query: queries[rng.IntN(len(queries))]}
			ran, err := run(filters, req)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantLocation := 404, ""
			if hit := oracleBest(&gw.Ports[0], serveAll, req); hit != nil {
				wantStatus, wantLocation = oracleRedirect(redirect, rule.Matches[hit.matchIndex].Path, &gw.Ports[0], req)
			}
			location := strings.Join(ran.answer.values("location"), ",")
			if ran.status != wantStatus || location != wantLocation {
				t.Fatalf("case %d: %+v gets %d %q, want %d %q; matches %+v, redirect %+v",
					number, req, ran.status, location, wantStatus, wantLocation, rule.Matches, redirect)
			}
		}
	}
	t.Logf("%d redirects served, %d left out", served, refused)
}

// redirectRefused is when praxis cannot redirect as asked: a 303, or a prefix
// to replace that is neither the root nor the replacement itself, or matches
// that would need two different paths
func redirectRefused(rule *ir.Rule, redirect *ir.Redirect) bool {
	if redirect.StatusCode == 303 {
		return true
	}
	if redirect.Path == nil || redirect.Path.ReplacePrefixMatch == nil {
		return false
	}
	replacement := strings.TrimSuffix(*redirect.Path.ReplacePrefixMatch, "/")
	kinds := map[bool]bool{}
	for _, match := range rule.Matches {
		matched := strings.TrimSuffix(match.Path.Value, "/")
		if match.Path.Type != ir.PathPrefix || matched != "" && matched != replacement {
			return true
		}
		kinds[matched == ""] = true
	}
	// the root and the replacement itself ask for different templates unless the replacement is empty
	return len(kinds) > 1 && replacement != ""
}
