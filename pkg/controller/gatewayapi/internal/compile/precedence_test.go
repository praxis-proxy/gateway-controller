package compile

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func TestRouteTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		rules []ir.Rule
		// want is the table in config order, see describeRoutes
		want        []string
		wantMarkers []string
	}{
		{
			name:  "a rule on any host",
			rules: []ir.Rule{testRule("web", prefix("/"))},
			want:  []string{"any prefix:/ -> ns-web-0"},
		},
		{
			name:  "a prefix loses its trailing slash",
			rules: []ir.Rule{testRule("api", prefix("/api/"))},
			want:  []string{"any prefix:/api -> ns-api-0"},
		},
		{
			name:  "hostnames are compared in lower case",
			rules: []ir.Rule{onHosts(testRule("web", prefix("/")), "WWW.Example.COM")},
			want:  []string{"www.example.com prefix:/ -> ns-web-0"},
		},
		{
			name:  "exact before prefix on one path",
			rules: []ir.Rule{testRule("pre", prefix("/a")), testRule("ex", exact("/a"))},
			want:  []string{"any exact:/a -> ns-ex-0", "any prefix:/a -> ns-pre-0"},
		},
		{
			name: "hostnames from most to least specific",
			rules: []ir.Rule{
				testRule("none", prefix("/")),
				onHosts(testRule("wide", prefix("/")), "*.com"),
				onHosts(testRule("narrow", prefix("/")), "*.example.com"),
				onHosts(testRule("exact", prefix("/")), "www.example.com"),
			},
			want: []string{
				"www.example.com prefix:/ -> ns-exact-0",
				"*.example.com prefix:/ -> ns-narrow-0",
				"*.com prefix:/ -> ns-wide-0",
				"any prefix:/ -> ns-none-0",
			},
		},
		{
			name: "a longer path on a wider hostname is shadowed for the narrower one",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				testRule("shared", prefix("/api")),
			},
			want: []string{
				"a.example.com prefix:/ -> ns-app-0",
				"a.example.com prefix:/api -> ns-app-0",
				"any prefix:/api -> ns-shared-0",
			},
		},
		{
			name: "an exact path on a wider hostname is shadowed too",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/login")), "a.example.com"),
				testRule("shared", exact("/login")),
			},
			want: []string{
				"a.example.com prefix:/login -> ns-app-0",
				"a.example.com exact:/login -> ns-app-0",
				"any exact:/login -> ns-shared-0",
			},
		},
		{
			name: "no shadow where the narrower hostname has the path itself",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				onHosts(testRule("api", prefix("/api")), "a.example.com"),
				testRule("shared", prefix("/api")),
			},
			want: []string{
				"a.example.com prefix:/api -> ns-api-0",
				"a.example.com prefix:/ -> ns-app-0",
				"any prefix:/api -> ns-shared-0",
			},
		},
		{
			name: "a shadow requires the headers of both",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/", "x-a=1")), "a.example.com"),
				testRule("shared", prefix("/api", "x-b=2")),
			},
			want: []string{
				"a.example.com prefix:/ x-a=1 -> ns-app-0",
				"a.example.com prefix:/api x-a=1,x-b=2 -> ns-app-0",
				"any prefix:/api x-b=2 -> ns-shared-0",
			},
		},
		{
			name: "no shadow for headers that cannot both hold",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/", "x-a=1")), "a.example.com"),
				testRule("shared", prefix("/api", "x-a=2")),
			},
			want: []string{
				"a.example.com prefix:/ x-a=1 -> ns-app-0",
				"any prefix:/api x-a=2 -> ns-shared-0",
			},
		},
		{
			name: "shadows through nested wildcards",
			rules: []ir.Rule{
				onHosts(testRule("one", prefix("/")), "a.example.com"),
				onHosts(testRule("two", prefix("/api")), "*.example.com"),
				testRule("three", prefix("/api/v1")),
			},
			want: []string{
				"a.example.com prefix:/ -> ns-one-0",
				"a.example.com prefix:/api -> ns-one-0",
				"a.example.com prefix:/api/v1 -> ns-one-0",
				"*.example.com prefix:/api -> ns-two-0",
				"*.example.com prefix:/api/v1 -> ns-two-0",
				"any prefix:/api/v1 -> ns-three-0",
			},
		},
		{
			name: "a route is padded up to the header count of a wider hostname",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				testRule("debug", prefix("/", "x-a=1", "x-b=2")),
			},
			want: []string{
				"a.example.com prefix:/ +1 -> ns-app-0",
				"any prefix:/ x-a=1,x-b=2 -> ns-debug-0",
			},
			wantMarkers: []string{"x-praxis-gw-pad-1=1"},
		},
		{
			name: "no padding where the counts tie",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				testRule("debug", prefix("/", "x-a=1")),
			},
			want: []string{
				"a.example.com prefix:/ -> ns-app-0",
				"any prefix:/ x-a=1 -> ns-debug-0",
			},
		},
		{
			name: "no padding where an earlier route on the hostname covers the overlap",
			rules: []ir.Rule{
				onHosts(testRule("canary", prefix("/", "x-a=1")), "a.example.com"),
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				testRule("debug", prefix("/", "x-a=1", "x-b=2")),
			},
			want: []string{
				"a.example.com prefix:/ x-a=1 -> ns-canary-0",
				"a.example.com prefix:/ -> ns-app-0",
				"any prefix:/ x-a=1,x-b=2 -> ns-debug-0",
			},
		},
		{
			name: "padding carries up through hostnames",
			rules: []ir.Rule{
				onHosts(testRule("top", prefix("/")), "a.example.com"),
				onHosts(testRule("mid", prefix("/", "x-a=1")), "*.example.com"),
				testRule("low", prefix("/", "x-a=1", "x-b=1", "x-c=1")),
			},
			want: []string{
				"a.example.com prefix:/ +2 -> ns-top-0",
				"*.example.com prefix:/ x-a=1 +1 -> ns-mid-0",
				"any prefix:/ x-a=1,x-b=1,x-c=1 -> ns-low-0",
			},
			wantMarkers: []string{"x-praxis-gw-pad-1=1", "x-praxis-gw-pad-2=1"},
		},
		{
			name: "a shadow is padded like any route",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				onHosts(testRule("wild", prefix("/api")), "*.example.com"),
				testRule("debug", prefix("/api", "x-a=1", "x-b=2", "x-c=3")),
			},
			want: []string{
				"a.example.com prefix:/ -> ns-app-0",
				"a.example.com prefix:/api +2 -> ns-app-0",
				"*.example.com prefix:/api +2 -> ns-wild-0",
				"any prefix:/api x-a=1,x-b=2,x-c=3 -> ns-debug-0",
			},
			wantMarkers: []string{"x-praxis-gw-pad-1=1", "x-praxis-gw-pad-2=1"},
		},
		{
			name: "a shadow that requires both header sets needs no padding",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/")), "a.example.com"),
				testRule("shared", prefix("/api")),
				testRule("debug", prefix("/api", "x-a=1", "x-b=2")),
			},
			want: []string{
				"a.example.com prefix:/ -> ns-app-0",
				"a.example.com prefix:/api x-a=1,x-b=2 -> ns-app-0",
				"a.example.com prefix:/api -> ns-app-0",
				"any prefix:/api x-a=1,x-b=2 -> ns-debug-0",
				"any prefix:/api -> ns-shared-0",
			},
		},
		{
			name: "routes of one rule are not padded against each other",
			rules: []ir.Rule{
				onHosts(testRule("app", prefix("/"), prefix("/", "x-a=1", "x-b=2")), "a.example.com", ""),
			},
			want: []string{
				"a.example.com prefix:/ x-a=1,x-b=2 -> ns-app-0",
				"a.example.com prefix:/ -> ns-app-0",
				"any prefix:/ x-a=1,x-b=2 -> ns-app-0",
				"any prefix:/ -> ns-app-0",
			},
		},
		{
			name: "more headers come before an older route",
			rules: []ir.Rule{
				testRule("old", prefix("/", "x-a=1")),
				createdAfter(testRule("specific", prefix("/", "x-a=1", "x-b=1")), 5),
			},
			want: []string{
				"any prefix:/ x-a=1,x-b=1 -> ns-specific-0",
				"any prefix:/ x-a=1 -> ns-old-0",
			},
		},
		{
			name: "of two routes with one match the older is served",
			rules: []ir.Rule{
				createdAfter(testRule("aaa", prefix("/")), 1),
				testRule("zzz", prefix("/")),
			},
			want: []string{"any prefix:/ -> ns-zzz-0"},
		},
		{
			name:  "names break a tie in age",
			rules: []ir.Rule{testRule("beta", prefix("/")), testRule("alpha", prefix("/"))},
			want:  []string{"any prefix:/ -> ns-alpha-0"},
		},
		{
			// "team-a/web" comes before "team/web", though "team" comes before "team-a"
			name: "namespace and name are compared as one string",
			rules: []ir.Rule{
				inNamespace(testRule("web", prefix("/")), "team"),
				inNamespace(testRule("web", prefix("/")), "team-a"),
			},
			want: []string{"any prefix:/ -> team-a-web-0"},
		},
		{
			name: "a method ranks above headers and is carried as one",
			rules: []ir.Rule{
				testRule("headers", prefix("/", "x-a=1", "x-b=1")),
				testRule("method", ir.Match{Path: ir.PathMatch{Type: ir.PathPrefix, Value: "/"}, Method: "POST"}),
			},
			want: []string{
				"any prefix:/ x-praxis-gw-method=post +1 -> ns-method-0",
				"any prefix:/ x-a=1,x-b=1 -> ns-headers-0",
			},
			wantMarkers: []string{"x-praxis-gw-pad-1=1", "x-praxis-gw-method=post"},
		},
		{
			name:  "rule order breaks a tie within a route",
			rules: []ir.Rule{ruleIndex(testRule("web", prefix("/")), 1), testRule("web", prefix("/"))},
			want:  []string{"any prefix:/ -> ns-web-0"},
		},
		{
			name: "a prefix written with its trailing slash is the longer",
			rules: []ir.Rule{
				testRule("short", prefix("/a")),
				createdAfter(testRule("long", prefix("/a/")), 1),
			},
			want: []string{"any prefix:/a -> ns-long-0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			filters := pipelineOf(t, mustCompile(t, httpGateway(tt.rules...), maxMarkers), 80)

			if got := describeRoutes(filters); !slices.Equal(got, tt.want) {
				t.Errorf("routes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			if got := markersSet(filters); !slices.Equal(got, tt.wantMarkers) {
				t.Errorf("markers %v, want %v", got, tt.wantMarkers)
			}
		})
	}
}

// a route is not padded for a later route of its own rule, as either serves the request from that rule
func TestPadIgnoresLaterRoutesOfTheSameRule(t *testing.T) {
	t.Parallel()

	rule := &unit{}
	routes := func(later *unit) []route {
		return []route{
			{host: "example.com", unit: rule},
			{host: "example.com", headers: headerSet{{Name: "x-a", Value: "1"}, {Name: "x-b", Value: "2"}}, unit: later},
		}
	}
	same, other := pad(routes(rule), maxMarkers), pad(routes(&unit{}), maxMarkers)
	if same[0].pad != 0 || other[0].pad != 2 {
		t.Errorf("pad = %d for a later route of its own rule and %d for another's, want 0 and 2", same[0].pad, other[0].pad)
	}
}

// numbered is count header matches "x-hNN=1", numbered from first
func numbered(first, count int) []string {
	headers := make([]string, 0, count)
	for number := first; number < first+count; number++ {
		headers = append(headers, fmt.Sprintf("x-h%02d=1", number))
	}
	return headers
}

// no rule and no listener is left out because a rule it outranks has a route
// of many more constraints, at the real marker limit
func TestMarkerLimit(t *testing.T) {
	t.Parallel()

	rule := func(namespace, name, address string, match ir.Match, hostname string) ir.Rule {
		return inNamespace(onHosts(withBackend(testRule(name, match), forwardTo(address)), hostname), namespace)
	}
	// a method and sixteen headers, the most a match has, make eighteen
	// constraints with the hostname, seventeen more than a hostname alone
	sixteen := numbered(0, 16)
	method := prefix("/", sixteen...)
	method.Method = "GET"
	victim := rule("team-a", "victim", "10.0.0.1", prefix("/"), "api.example.com")
	heavy := rule("team-b", "heavy", "10.0.0.2", method, "*.example.com")
	plain := rule("team-b", "plain", "10.0.0.3", prefix("/"), "*.example.com")
	app := rule("team-a", "app", "10.0.0.4", prefix("/app"), "api.example.com")
	// nine and eight header names: neither rule alone needs more than eight
	// markers of the narrow one, but a shadow of the wide one carries both sets
	narrow := rule("team-a", "narrow", "10.0.0.5", prefix("/x"), "a.example.com")
	wide := rule("team-b", "wide", "10.0.0.6", prefix("/", numbered(0, 9)...), "*.example.com")
	deep := rule("team-b", "deep", "10.0.0.7", prefix("/x", numbered(9, 8)...), "*.com")

	type sending struct {
		host, path string
		headers    []string
		// want names the rule that serves the request, or what praxis answers
		want string
	}
	reproducer := []sending{
		{host: "api.example.com", path: "/", headers: sixteen, want: "victim"},
		{host: "api.example.com", path: "/", want: "victim"},
		{host: "www.example.com", path: "/", headers: sixteen, want: "heavy"},
		{host: "www.example.com", path: "/", want: "plain"},
	}
	tests := []struct {
		name string
		gw   *ir.Gateway
		sent []sending
	}{
		{
			name: "a rule with a method and sixteen headers takes none of an older rule's requests",
			gw:   httpGateway(victim, heavy, plain),
			sent: reproducer,
		},
		{
			name: "a rule with a method and sixteen headers takes none of a newer rule's requests",
			gw:   httpGateway(createdAfter(victim, 1), heavy, plain),
			sent: reproducer,
		},
		{
			name: "a rule with a method and sixteen headers takes none of a more specific listener's requests",
			gw: &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{
				{Name: "api", Hostname: "api.example.com", Rules: []ir.Rule{app}},
				{Name: "wild", Hostname: "*.example.com", Rules: []ir.Rule{heavy, plain}},
			}}}},
			sent: []sending{
				{host: "api.example.com", path: "/app", headers: sixteen, want: "app"},
				{host: "api.example.com", path: "/", headers: sixteen, want: "status 404"},
				{host: "api.example.com", path: "/", want: "status 404"},
				{host: "www.example.com", path: "/", headers: sixteen, want: "heavy"},
				{host: "www.example.com", path: "/", want: "plain"},
			},
		},
		{
			name: "two rules on nested paths take none of a rule's requests between them",
			gw:   httpGateway(narrow, wide, deep),
			sent: []sending{
				{host: "a.example.com", path: "/x", headers: numbered(0, 17), want: "narrow"},
				{host: "a.example.com", path: "/x", want: "narrow"},
				{host: "a.example.com", path: "/", headers: numbered(0, 17), want: "wide"},
				{host: "b.example.com", path: "/x", headers: numbered(0, 17), want: "wide"},
				{host: "other.com", path: "/x", headers: numbered(9, 8), want: "deep"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out := mustCompile(t, tt.gw, maxMarkers)
			if len(out.Unserved) > 0 || len(out.UnservedListeners) > 0 {
				t.Errorf("left out %+v and listeners %+v", out.Unserved, out.UnservedListeners)
			}
			filters := pipelineOf(t, out, 80)
			for _, sent := range tt.sent {
				req := request{host: sent.host, path: sent.path, headers: map[string]string{}}
				for _, header := range sent.headers {
					name, value, _ := strings.Cut(header, "=")
					req.headers[name] = value
				}
				if oracle := landing(tt.gw, oracleOutcome(&tt.gw.Ports[0], req)); oracle != sent.want {
					t.Fatalf("%s%s: gateway api serves it from %s, not %s", sent.host, sent.path, oracle, sent.want)
				}
				got, err := serve(filters, req)
				if err != nil {
					t.Fatal(err)
				}
				if landed := landing(tt.gw, got); landed != sent.want {
					t.Errorf("%s%s with %d headers: %s, want %s\nroutes:\n%s",
						sent.host, sent.path, len(sent.headers), landed, sent.want, strings.Join(describeRoutes(filters), "\n"))
				}
			}
		})
	}
}

// oracleOutcome is what gateway api gives a request to a port
func oracleOutcome(port *ir.Port, req request) outcome {
	if rule := oracle(port, serveAll, req); rule != nil {
		return ruleOutcome(rule)
	}
	return outcome{status: notFoundStatus}
}

// landing names the rule of the gateway whose backend got is, or says what got is
func landing(gw *ir.Gateway, got outcome) string {
	slices.Sort(got.endpoints)
	for _, port := range gw.Ports {
		for _, listener := range port.Listeners {
			for at := range listener.Rules {
				if ruleOutcome(&listener.Rules[at]).String() == got.String() {
					return listener.Rules[at].Source.Name
				}
			}
		}
	}
	return got.String()
}
