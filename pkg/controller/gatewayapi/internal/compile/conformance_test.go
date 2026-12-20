package compile

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// routing scenarios of the gateway api v1.7.0 conformance suite, as a
// conforming translation of their manifests gives them, with the answers the
// suite requires; they hold this package and the oracle to the suite itself

const conformanceNamespace = "gateway-conformance-infra"

// conformanceRule is a rule of a route in the conformance namespace that
// forwards to infra-backend-v<backend>
func conformanceRule(route string, index int, hostnames []string, backend int, matches ...ir.Match) ir.Rule {
	return ir.Rule{
		Source:    ir.RuleSource{Namespace: conformanceNamespace, Name: route, Created: testEpoch, Index: index},
		Hostnames: hostnames,
		Matches:   matches,
		Backend:   forwardTo(infraBackend(backend)),
	}
}

// infraBackend is the address of infra-backend-v<backend>
func infraBackend(backend int) string {
	return fmt.Sprintf("10.0.%d.1", backend)
}

// conformanceCase is a request and the backend that must serve it, zero for 404
type conformanceCase struct {
	method, host, path string
	headers            map[string]string
	backend            int
}

// the address the suite sends requests to when a test names no host
const gatewayAddress = "172.18.255.200"

var anyHost = []string{""}

func serveAll(string, ir.RuleSource) bool {
	return false
}

func TestConformanceRouting(t *testing.T) {
	t.Parallel()

	// a match of no path is a prefix of the root
	method := func(name string, headerPairs ...string) ir.Match {
		match := prefix("/", headerPairs...)
		match.Method = name
		return match
	}
	pathMethod := func(path, name string, headerPairs ...string) ir.Match {
		match := prefix(path, headerPairs...)
		match.Method = name
		return match
	}
	tests := []struct {
		name      string
		listeners []ir.Listener
		cases     []conformanceCase
	}{
		{
			name: "HTTPRouteExactPathMatching",
			listeners: []ir.Listener{{Name: "http", Rules: []ir.Rule{
				conformanceRule("exact-matching", 0, anyHost, 1, exact("/one")),
				conformanceRule("exact-matching", 1, anyHost, 2, exact("/two")),
			}}},
			cases: []conformanceCase{
				{path: "/one", backend: 1}, {path: "/two", backend: 2}, {path: "/"}, {path: "/one/example"},
				{path: "/two/"}, {path: "/Two"},
			},
		},
		{
			name: "HTTPRouteMatching",
			listeners: []ir.Listener{{Name: "http", Rules: []ir.Rule{
				conformanceRule("matching", 0, anyHost, 1, prefix("/"), prefix("/", "version=one")),
				conformanceRule("matching", 1, anyHost, 2, prefix("/v2"), prefix("/", "version=two")),
			}}},
			cases: []conformanceCase{
				{path: "/", backend: 1}, {path: "/example", backend: 1},
				{path: "/", headers: map[string]string{"Version": "one"}, backend: 1},
				{path: "/v2", backend: 2}, {path: "/v2/example", backend: 2},
				{path: "/", headers: map[string]string{"Version": "two"}, backend: 2},
				{path: "/v2/", backend: 2}, {path: "/v2example", backend: 1}, {path: "/foo/v2/example", backend: 1},
			},
		},
		{
			name: "HTTPRouteMatchingAcrossRoutes",
			listeners: []ir.Listener{{Name: "http", Rules: []ir.Rule{
				conformanceRule("matching-part1", 0, []string{"example.com", "example.net"}, 1,
					prefix("/"), prefix("/", "version=one")),
				conformanceRule("matching-part2", 0, []string{"example.com"}, 2, prefix("/v2"), prefix("/", "version=two")),
			}}},
			cases: []conformanceCase{
				{host: "example.com", path: "/", backend: 1}, {host: "example.com", path: "/example", backend: 1},
				{host: "example.net", path: "/example", backend: 1},
				{host: "example.com", path: "/example", headers: map[string]string{"Version": "one"}, backend: 1},
				{host: "example.com", path: "/v2", backend: 2}, {host: "example.net", path: "/v2", backend: 1},
				{host: "example.com", path: "/v2/example", backend: 2},
				{host: "example.com", path: "/", headers: map[string]string{"Version": "two"}, backend: 2},
			},
		},
		{
			name: "HTTPRouteHeaderMatching",
			listeners: []ir.Listener{{Name: "http", Rules: []ir.Rule{
				conformanceRule("header-matching", 0, anyHost, 1, prefix("/", "version=one")),
				conformanceRule("header-matching", 1, anyHost, 2, prefix("/", "version=two")),
				conformanceRule("header-matching", 2, anyHost, 1, prefix("/", "version=two", "color=orange")),
				conformanceRule("header-matching", 3, anyHost, 1, prefix("/", "color=blue"), prefix("/", "color=green")),
				conformanceRule("header-matching", 4, anyHost, 2, prefix("/", "color=red"), prefix("/", "color=yellow")),
			}}},
			cases: []conformanceCase{
				{path: "/", headers: map[string]string{"Version": "one"}, backend: 1},
				{path: "/", headers: map[string]string{"Version": "two"}, backend: 2},
				{path: "/", headers: map[string]string{"Version": "two", "Color": "orange"}, backend: 1},
				{path: "/", headers: map[string]string{"Version": "two", "Color": "blue"}, backend: 2},
				{path: "/", headers: map[string]string{"Color": "orange"}},
				{path: "/", headers: map[string]string{"Some-Other-Header": "one"}},
				{path: "/", headers: map[string]string{"Color": "blue"}, backend: 1},
				{path: "/", headers: map[string]string{"Color": "green"}, backend: 1},
				{path: "/", headers: map[string]string{"Color": "red"}, backend: 2},
				{path: "/", headers: map[string]string{"Color": "yellow"}, backend: 2},
				{path: "/", headers: map[string]string{"Color": "purple"}},
			},
		},
		{
			name: "HTTPRouteListenerHostnameMatching",
			listeners: []ir.Listener{
				{Name: "listener-1", Hostname: "bar.com", Rules: []ir.Rule{
					conformanceRule("backend-v1", 0, []string{"bar.com"}, 1, prefix("/")),
				}},
				{Name: "listener-2", Hostname: "foo.bar.com", Rules: []ir.Rule{
					conformanceRule("backend-v2", 0, []string{"foo.bar.com"}, 2, prefix("/")),
				}},
				{Name: "listener-3", Hostname: "*.bar.com", Rules: []ir.Rule{
					conformanceRule("backend-v3", 0, []string{"*.bar.com"}, 3, prefix("/")),
				}},
				{Name: "listener-4", Hostname: "*.foo.com", Rules: []ir.Rule{
					conformanceRule("backend-v3", 0, []string{"*.foo.com"}, 3, prefix("/")),
				}},
			},
			cases: []conformanceCase{
				{host: "bar.com", path: "/", backend: 1}, {host: "foo.bar.com", path: "/", backend: 2},
				{host: "baz.bar.com", path: "/", backend: 3}, {host: "boo.bar.com", path: "/", backend: 3},
				{host: "multiple.prefixes.bar.com", path: "/", backend: 3},
				{host: "multiple.prefixes.foo.com", path: "/", backend: 3},
				{host: "foo.com", path: "/"}, {host: "no.matching.host", path: "/"},
			},
		},
		{
			// the hostnames are the intersections of the routes' with the listeners'
			name: "HTTPRouteHostnameIntersection",
			listeners: []ir.Listener{
				{Name: "listener-1", Hostname: "very.specific.com", Rules: []ir.Rule{
					conformanceRule("specific-host-matches-listener-specific-host", 0, []string{"very.specific.com"}, 1, prefix("/s1")),
					conformanceRule("wildcard-host-matches-listener-specific-host", 0, []string{"very.specific.com"}, 3, prefix("/s3")),
				}},
				{Name: "listener-2", Hostname: "*.wildcard.io", Rules: []ir.Rule{
					conformanceRule("specific-host-matches-listener-wildcard-host", 0,
						[]string{"foo.wildcard.io", "bar.wildcard.io", "foo.bar.wildcard.io"}, 2, prefix("/s2")),
				}},
				{Name: "listener-3", Hostname: "*.anotherwildcard.io", Rules: []ir.Rule{
					conformanceRule("wildcard-host-matches-listener-wildcard-host", 0, []string{"*.anotherwildcard.io"}, 1, prefix("/s4")),
				}},
			},
			cases: []conformanceCase{
				{host: "very.specific.com", path: "/s1", backend: 1}, {host: "very.specific.com:1234", path: "/s1", backend: 1},
				{host: "non.matching.com", path: "/s1"}, {host: "foo.nonmatchingwildcard.io", path: "/s1"},
				{host: "foo.wildcard.io", path: "/s1"}, {host: "very.specific.com", path: "/non-matching-prefix"},
				{host: "foo.wildcard.io", path: "/s2", backend: 2}, {host: "bar.wildcard.io", path: "/s2", backend: 2},
				{host: "foo.bar.wildcard.io", path: "/s2", backend: 2}, {host: "non.matching.com", path: "/s2"},
				{host: "wildcard.io", path: "/s2"}, {host: "very.specific.com", path: "/s2"},
				{host: "foo.wildcard.io", path: "/non-matching-prefix"},
				{host: "very.specific.com", path: "/s3", backend: 3}, {host: "non.matching.com", path: "/s3"},
				{host: "foo.specific.com", path: "/s3"}, {host: "foo.wildcard.io", path: "/s3"},
				{host: "foo.anotherwildcard.io", path: "/s4", backend: 1}, {host: "bar.anotherwildcard.io", path: "/s4", backend: 1},
				{host: "foo.bar.anotherwildcard.io", path: "/s4", backend: 1}, {host: "anotherwildcard.io", path: "/s4"},
				{host: "foo.wildcard.io", path: "/s4"}, {host: "very.specific.com", path: "/s4"},
				{host: "foo.anotherwildcard.io", path: "/non-matching-prefix"},
				{host: "specific.but.wrong.com", path: "/s5"}, {host: "wildcard.io", path: "/s5"},
			},
		},
		{
			name: "HTTPRouteMethodMatching",
			listeners: []ir.Listener{{Name: "http", Rules: []ir.Rule{
				conformanceRule("method-matching", 0, anyHost, 1, method("POST")),
				conformanceRule("method-matching", 1, anyHost, 2, method("GET")),
				conformanceRule("method-matching", 2, anyHost, 1, pathMethod("/path1", "GET")),
				conformanceRule("method-matching", 3, anyHost, 2, method("PUT", "version=one")),
				conformanceRule("method-matching", 4, anyHost, 3, pathMethod("/path2", "POST", "version=two")),
				conformanceRule("method-matching", 5, anyHost, 1, pathMethod("/path3", "PATCH"), pathMethod("/path4", "DELETE", "version=three")),
				conformanceRule("method-matching", 6, anyHost, 1, prefix("/path5")),
				conformanceRule("method-matching", 7, anyHost, 2, method("PATCH")),
				conformanceRule("method-matching", 8, anyHost, 3, prefix("/", "version=four")),
			}}},
			cases: []conformanceCase{
				{method: "POST", path: "/", backend: 1}, {method: "GET", path: "/", backend: 2}, {method: "HEAD", path: "/"},
				{method: "GET", path: "/path1", backend: 1},
				{method: "PUT", path: "/", headers: map[string]string{"version": "one"}, backend: 2},
				{method: "POST", path: "/path2", headers: map[string]string{"version": "two"}, backend: 3},
				{method: "PATCH", path: "/path3", backend: 1},
				{method: "DELETE", path: "/path4", headers: map[string]string{"version": "three"}, backend: 1},
				{method: "PUT", path: "/"}, {method: "DELETE", path: "/path4"},
				{method: "PATCH", path: "/path5", backend: 1},
				{method: "PATCH", path: "/", headers: map[string]string{"version": "four"}, backend: 2},
			},
		},
	}

	for _, tt := range append(tests, listenerIsolationScenarios()...) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: tt.listeners}}}
			out := mustCompile(t, gw, maxMarkers)
			if len(out.Unserved) > 0 {
				t.Fatalf("unserved %+v", out.Unserved)
			}
			filters := pipelineOf(t, out, 80)

			for _, sent := range tt.cases {
				req := request{host: sent.host, path: sent.path, headers: sent.headers, method: sent.method}
				if req.host == "" {
					req.host = gatewayAddress
				}
				want := outcome{status: 404}
				if sent.backend != 0 {
					want = outcome{endpoints: []string{infraBackend(sent.backend) + ":8080"}}
				}
				got, err := serve(filters, req)
				if err != nil || got.String() != want.String() {
					t.Errorf("%+v: got %v, %v, want %v", req, got, err, want)
				}
				oracleWant := outcome{status: 404}
				if rule := oracle(&gw.Ports[0], serveAll, req); rule != nil {
					oracleWant = ruleOutcome(rule)
				}
				if oracleWant.String() != want.String() {
					t.Errorf("%+v: the oracle wants %v, the suite %v", req, oracleWant, want)
				}
			}
		})
	}
}

// headerCase is a conformance request, or backend response, and the headers
// the suite requires of what arrives, by name in any case, with those it
// requires absent
type headerCase struct {
	path   string
	sent   map[string]string
	want   map[string]string
	absent []string
}

func modifierRule(path string, onRequest, onResponse *ir.HeaderModifier) ir.Rule {
	rule := conformanceRule("header-modifier", 0, anyHost, 1, prefix(path))
	if onResponse != nil {
		rule.Filters = append(rule.Filters, ir.Filter{ResponseHeaders: onResponse})
	}
	if onRequest != nil {
		rule.Filters = append(rule.Filters, ir.Filter{RequestHeaders: onRequest})
	}
	return rule
}

func headers(pairs ...string) []ir.Header {
	out := make([]ir.Header, 0, len(pairs))
	for _, pair := range pairs {
		name, value, _ := strings.Cut(pair, "=")
		out = append(out, ir.Header{Name: name, Value: value})
	}
	return out
}

// the manifests of HTTPRouteRequestHeaderModifier and
// HTTPRouteResponseHeaderModifier, one modifier per path, each the same on
// both sides; the combined case comes from the second
func headerModifierRules() []ir.Rule {
	modifiers := map[string]*ir.HeaderModifier{
		"/set":    {Set: headers("X-Header-Set=set-overwrites-values")},
		"/add":    {Add: headers("X-Header-Add=add-appends-values")},
		"/remove": {Remove: []string{"X-Header-Remove"}},
		"/multiple": {
			Set:    headers("X-Header-Set-1=header-set-1", "X-Header-Set-2=header-set-2"),
			Add:    headers("X-Header-Add-1=header-add-1", "X-Header-Add-2=header-add-2", "X-Header-Add-3=header-add-3"),
			Remove: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
		},
		"/case-insensitivity": {
			Set: headers("X-Header-Set=header-set"),
			Add: headers("X-Header-Add=header-add", "x-lowercase-add=lowercase-add", "x-Mixedcase-ADD-1=mixedcase-add-1",
				"X-mixeDcase-add-2=mixedcase-add-2", "X-UPPERCASE-ADD=uppercase-add"),
			Remove: []string{"X-Header-Remove"},
		},
	}
	var rules []ir.Rule
	for index, path := range slices.Sorted(maps.Keys(modifiers)) {
		rule := modifierRule(path, modifiers[path], modifiers[path])
		rule.Source.Index = index
		rules = append(rules, rule)
	}
	combined := modifierRule("/response-and-request-header-modifiers",
		&ir.HeaderModifier{
			Set:    headers("X-Header-Set=set-overwrites-values"),
			Add:    headers("X-Header-Add=header-val-1", "X-Header-Add-Append=header-val-2"),
			Remove: []string{"X-Header-Remove"},
		},
		&ir.HeaderModifier{
			Set:    headers("X-Header-Set-1=header-set-1", "X-Header-Set-2=header-set-2"),
			Add:    headers("X-Header-Add-1=header-add-1", "X-Header-Add-2=header-add-2"),
			Remove: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
		})
	combined.Source.Index = len(rules)
	return append(rules, combined)
}

func TestConformanceHeaderModifiers(t *testing.T) {
	t.Parallel()

	requests := []headerCase{
		{path: "/set", sent: map[string]string{"Some-Other-Header": "val"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "set-overwrites-values"}},
		{path: "/set", sent: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "some-other-value"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "set-overwrites-values"}},
		{path: "/add", sent: map[string]string{"Some-Other-Header": "val"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "add-appends-values"}},
		{path: "/add", sent: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "some-other-value"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "some-other-value,add-appends-values"}},
		{path: "/remove", sent: map[string]string{"X-Header-Remove": "val"}, absent: []string{"X-Header-Remove"}},
		{
			path: "/multiple",
			sent: map[string]string{"X-Header-Set-2": "set-val-2", "X-Header-Add-2": "add-val-2", "X-Header-Remove-2": "remove-val-2", "Another-Header": "another-header-val"},
			want: map[string]string{
				"X-Header-Set-1": "header-set-1", "X-Header-Set-2": "header-set-2", "X-Header-Add-1": "header-add-1",
				"X-Header-Add-2": "add-val-2,header-add-2", "X-Header-Add-3": "header-add-3", "Another-Header": "another-header-val",
			},
			absent: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
		},
		{
			path:   "/case-insensitivity",
			sent:   map[string]string{"x-header-set": "original-val-set", "x-header-add": "original-val-add", "x-header-remove": "original-val-remove", "Another-Header": "another-header-val"},
			want:   map[string]string{"X-Header-Set": "header-set", "X-Header-Add": "original-val-add,header-add", "Another-Header": "another-header-val"},
			absent: []string{"x-header-remove", "X-Header-Remove"},
		},
		{
			path: "/response-and-request-header-modifiers",
			sent: map[string]string{"X-Header-Remove": "remove-val", "X-Header-Add-Append": "append-val-1", "X-Header-Echo": "echo"},
			want: map[string]string{
				"X-Header-Add": "header-val-1", "X-Header-Set": "set-overwrites-values",
				"X-Header-Add-Append": "append-val-1,header-val-2", "X-Header-Echo": "echo",
			},
			absent: []string{"X-Header-Remove"},
		},
	}
	responses := []headerCase{
		{path: "/set", sent: map[string]string{"Some-Other-Header": "val"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "set-overwrites-values"}},
		{path: "/set", sent: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "some-other-value"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Set": "set-overwrites-values"}},
		{path: "/add", sent: map[string]string{"Some-Other-Header": "val"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "add-appends-values"}},
		{path: "/add", sent: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "some-other-value"}, want: map[string]string{"Some-Other-Header": "val", "X-Header-Add": "some-other-value,add-appends-values"}},
		{path: "/remove", sent: map[string]string{"X-Header-Remove": "val"}, absent: []string{"X-Header-Remove"}},
		{
			path: "/multiple",
			sent: map[string]string{"X-Header-Set-2": "set-val-2", "X-Header-Add-2": "add-val-2", "X-Header-Remove-2": "remove-val-2", "Another-Header": "another-header-val", "X-Header-Remove-1": "val"},
			want: map[string]string{
				"X-Header-Set-1": "header-set-1", "X-Header-Set-2": "header-set-2", "X-Header-Add-1": "header-add-1",
				"X-Header-Add-2": "add-val-2,header-add-2", "X-Header-Add-3": "header-add-3", "Another-Header": "another-header-val",
			},
			absent: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
		},
		{
			path: "/case-insensitivity",
			sent: map[string]string{"x-header-set": "original-val-set", "x-header-add": "original-val-add", "x-header-remove": "original-val-remove", "Another-Header": "another-header-val"},
			want: map[string]string{
				"X-Header-Set": "header-set", "X-Header-Add": "original-val-add,header-add", "X-Lowercase-Add": "lowercase-add",
				"X-Mixedcase-Add-1": "mixedcase-add-1", "X-Mixedcase-Add-2": "mixedcase-add-2", "X-Uppercase-Add": "uppercase-add",
				"Another-Header": "another-header-val",
			},
			absent: []string{"x-header-remove", "X-Header-Remove"},
		},
		{
			path: "/response-and-request-header-modifiers",
			sent: map[string]string{
				"X-Header-Set-2": "set-val-2", "X-Header-Add-2": "add-val-2", "X-Header-Remove-2": "remove-val-2",
				"Another-Header": "another-header-val", "X-Header-Remove-1": "remove-val-1", "X-Header-Echo": "echo",
			},
			want: map[string]string{
				"X-Header-Set-1": "header-set-1", "X-Header-Set-2": "header-set-2", "X-Header-Add-1": "header-add-1",
				"X-Header-Add-2": "add-val-2,header-add-2", "Another-Header": "another-header-val", "X-Header-Echo": "echo",
			},
			absent: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
		},
	}

	out := mustCompile(t, httpGateway(headerModifierRules()...), maxMarkers)
	if len(out.Unserved) > 0 {
		t.Fatalf("unserved %+v", out.Unserved)
	}
	filters := pipelineOf(t, out, 80)
	check := func(side string, sent headerCase, got headerBlock) {
		t.Helper()
		values := joinedWithout(byName(got))
		for name, want := range sent.want {
			if values[strings.ToLower(name)] != want {
				t.Errorf("%s %s: %s is %q, want %q", side, sent.path, name, values[strings.ToLower(name)], want)
			}
		}
		for _, name := range sent.absent {
			if _, found := values[strings.ToLower(name)]; found {
				t.Errorf("%s %s: %s is present", side, sent.path, name)
			}
		}
	}
	for _, sent := range requests {
		ran, err := run(filters, request{host: gatewayAddress, path: sent.path, headers: sent.sent})
		if err != nil || ran.status != 0 {
			t.Fatalf("%s: %v, %+v", sent.path, err, ran)
		}
		check("request", sent, ran.upstream)
	}
	for _, sent := range responses {
		ran, err := run(filters, request{host: gatewayAddress, path: sent.path})
		if err != nil || ran.status != 0 {
			t.Fatalf("%s: %v, %+v", sent.path, err, ran)
		}
		var backend headerBlock
		for _, name := range slices.Sorted(maps.Keys(sent.sent)) {
			backend = append(backend, headerLine{name: strings.ToLower(name), value: sent.sent[name]})
		}
		check("response", sent, ran.respond(backend))
	}
}

// the redirect tests, each request on a listener of the suite's gateways
func TestConformanceRedirects(t *testing.T) {
	t.Parallel()

	redirectRule := func(index int, path string, redirect ir.Redirect, hostnames ...string) ir.Rule {
		if len(hostnames) == 0 {
			hostnames = anyHost
		}
		rule := conformanceRule("redirect", index, hostnames, 1, prefix(path))
		rule.Filters = []ir.Filter{{Redirect: &redirect}}
		return rule
	}
	full := func(path string) *ir.PathModifier { return &ir.PathModifier{ReplaceFullPath: new(path)} }
	replace := func(path string) *ir.PathModifier { return &ir.PathModifier{ReplacePrefixMatch: new(path)} }
	tests := []struct {
		name     string
		port     int32
		protocol ir.Protocol
		rules    []ir.Rule
		// cases are request path, then status and location, or "unserved"
		cases [][3]string
	}{
		{
			name: "HTTPRouteRedirectHostAndStatus", port: 80, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/hostname-redirect", ir.Redirect{Hostname: "example.org"}),
				redirectRule(1, "/host-and-status", ir.Redirect{Hostname: "example.org", StatusCode: 301}),
			},
			cases: [][3]string{
				{"/hostname-redirect", "302", "http://example.org/hostname-redirect"},
				{"/host-and-status", "301", "http://example.org/host-and-status"},
			},
		},
		{
			name: "HTTPRouteRedirectPort", port: 80, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/port", ir.Redirect{Port: 8083}),
				redirectRule(1, "/port-and-host", ir.Redirect{Hostname: "example.org", Port: 8083}),
				redirectRule(2, "/port-and-status", ir.Redirect{Port: 8083, StatusCode: 301}),
				redirectRule(3, "/port-and-host-and-status", ir.Redirect{Port: 8083, Hostname: "example.org", StatusCode: 302}),
			},
			cases: [][3]string{
				{"/port", "302", "http://" + gatewayAddress + ":8083/port"},
				{"/port-and-host", "302", "http://example.org:8083/port-and-host"},
				{"/port-and-status", "301", "http://" + gatewayAddress + ":8083/port-and-status"},
				{"/port-and-host-and-status", "302", "http://example.org:8083/port-and-host-and-status"},
			},
		},
		{
			name: "HTTPRouteRedirectScheme", port: 80, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/scheme", ir.Redirect{Scheme: "https"}),
				redirectRule(1, "/scheme-and-host", ir.Redirect{Hostname: "example.org", Scheme: "https"}),
				redirectRule(2, "/scheme-and-status", ir.Redirect{Scheme: "https", StatusCode: 301}),
				redirectRule(3, "/scheme-and-host-and-status", ir.Redirect{Scheme: "https", StatusCode: 302, Hostname: "example.org"}),
			},
			cases: [][3]string{
				{"/scheme", "302", "https://" + gatewayAddress + "/scheme"},
				{"/scheme-and-host", "302", "https://example.org/scheme-and-host"},
				{"/scheme-and-status", "301", "https://" + gatewayAddress + "/scheme-and-status"},
				{"/scheme-and-host-and-status", "302", "https://example.org/scheme-and-host-and-status"},
			},
		},
		{
			name: "HTTPRouteRedirectPortAndScheme on 80", port: 80, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/scheme-nil-and-port-nil", ir.Redirect{Hostname: "example.org"}),
				redirectRule(1, "/scheme-nil-and-port-80", ir.Redirect{Port: 80, Hostname: "example.org"}),
				redirectRule(2, "/scheme-nil-and-port-8080", ir.Redirect{Port: 8080, Hostname: "example.org"}),
				redirectRule(3, "/scheme-https-and-port-nil", ir.Redirect{Scheme: "https", Hostname: "example.org"}),
				redirectRule(4, "/scheme-https-and-port-443", ir.Redirect{Scheme: "https", Port: 443, Hostname: "example.org"}),
				redirectRule(5, "/scheme-https-and-port-8443", ir.Redirect{Scheme: "https", Port: 8443, Hostname: "example.org"}),
			},
			cases: [][3]string{
				{"/scheme-nil-and-port-nil", "302", "http://example.org/scheme-nil-and-port-nil"},
				{"/scheme-nil-and-port-80", "302", "http://example.org/scheme-nil-and-port-80"},
				{"/scheme-nil-and-port-8080", "302", "http://example.org:8080/scheme-nil-and-port-8080"},
				{"/scheme-https-and-port-nil", "302", "https://example.org/scheme-https-and-port-nil"},
				{"/scheme-https-and-port-443", "302", "https://example.org/scheme-https-and-port-443"},
				{"/scheme-https-and-port-8443", "302", "https://example.org:8443/scheme-https-and-port-8443"},
			},
		},
		{
			name: "HTTPRouteRedirectPortAndScheme on 8080", port: 8080, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/scheme-nil-and-port-nil", ir.Redirect{Hostname: "example.org"}),
				redirectRule(1, "/scheme-nil-and-port-80", ir.Redirect{Port: 80, Hostname: "example.org"}),
				redirectRule(2, "/scheme-https-and-port-nil", ir.Redirect{Scheme: "https", Hostname: "example.org"}),
			},
			cases: [][3]string{
				{"/scheme-nil-and-port-nil", "302", "http://example.org:8080/scheme-nil-and-port-nil"},
				{"/scheme-nil-and-port-80", "302", "http://example.org/scheme-nil-and-port-80"},
				{"/scheme-https-and-port-nil", "302", "https://example.org/scheme-https-and-port-nil"},
			},
		},
		{
			name: "HTTPRouteRedirectPortAndScheme on 443", port: 443, protocol: ir.ProtocolHTTPS,
			rules: []ir.Rule{
				redirectRule(0, "/scheme-nil-and-port-nil", ir.Redirect{Hostname: "example.org"}, "example.org"),
				redirectRule(1, "/scheme-nil-and-port-443", ir.Redirect{Port: 443, Hostname: "example.org"}, "example.org"),
				redirectRule(2, "/scheme-nil-and-port-8443", ir.Redirect{Port: 8443, Hostname: "example.org"}, "example.org"),
				redirectRule(3, "/scheme-http-and-port-nil", ir.Redirect{Scheme: "http", Hostname: "example.org"}, "example.org"),
				redirectRule(4, "/scheme-http-and-port-80", ir.Redirect{Scheme: "http", Port: 80, Hostname: "example.org"}, "example.org"),
				redirectRule(5, "/scheme-http-and-port-8080", ir.Redirect{Scheme: "http", Port: 8080, Hostname: "example.org"}, "example.org"),
			},
			cases: [][3]string{
				{"/scheme-nil-and-port-nil", "302", "https://example.org/scheme-nil-and-port-nil"},
				{"/scheme-nil-and-port-443", "302", "https://example.org/scheme-nil-and-port-443"},
				{"/scheme-nil-and-port-8443", "302", "https://example.org:8443/scheme-nil-and-port-8443"},
				{"/scheme-http-and-port-nil", "302", "http://example.org/scheme-http-and-port-nil"},
				{"/scheme-http-and-port-80", "302", "http://example.org/scheme-http-and-port-80"},
				{"/scheme-http-and-port-8080", "302", "http://example.org:8080/scheme-http-and-port-8080"},
			},
		},
		{
			name: "HTTPRouteRedirectPath", port: 80, protocol: ir.ProtocolHTTP,
			rules: []ir.Rule{
				redirectRule(0, "/original-prefix", ir.Redirect{Path: replace("/replacement-prefix")}),
				redirectRule(1, "/full", ir.Redirect{Path: full("/full-path-replacement")}),
				redirectRule(2, "/path-and-host", ir.Redirect{Hostname: "example.org", Path: replace("/replacement-prefix")}),
				redirectRule(3, "/path-and-status", ir.Redirect{Path: replace("/replacement-prefix"), StatusCode: 301}),
				redirectRule(4, "/full-path-and-host", ir.Redirect{Hostname: "example.org", Path: full("/replacement-full")}),
				redirectRule(5, "/full-path-and-status", ir.Redirect{Path: full("/replacement-full"), StatusCode: 301}),
			},
			cases: [][3]string{
				{"/original-prefix/lemon", "unserved", ""},
				{"/full/path/original", "302", "http://" + gatewayAddress + "/full-path-replacement"},
				{"/path-and-host", "unserved", ""},
				{"/path-and-status", "unserved", ""},
				{"/full-path-and-host", "302", "http://example.org/replacement-full"},
				{"/full-path-and-status", "301", "http://" + gatewayAddress + "/replacement-full"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := onePort(tt.port, tt.protocol, tt.rules...)
			out := mustCompile(t, gw, maxMarkers)
			filters := pipelineOf(t, out, tt.port)
			for _, sent := range tt.cases {
				host := gatewayAddress
				if tt.protocol == ir.ProtocolHTTPS {
					host = "example.org"
				}
				req := request{host: host, path: sent[0]}
				hit := oracleBest(&gw.Ports[0], serveAll, req)
				left := slices.ContainsFunc(out.Unserved, func(left Unserved) bool { return left.Source == hit.rule.Source })
				if sent[1] == "unserved" {
					if !left {
						t.Errorf("%s: served, want it left out", sent[0])
					}
					continue
				}
				ran, err := run(filters, req)
				location := strings.Join(ran.answer.values("location"), ",")
				if err != nil || fmt.Sprint(ran.status) != sent[1] || location != sent[2] || left {
					t.Errorf("%s: %d %q (%v, left out %v), want %s %q", sent[0], ran.status, location, err, left, sent[1], sent[2])
				}
				if status, location := oracleRedirect(hit.rule.Filters[0].Redirect, hit.rule.Matches[hit.matchIndex].Path, &gw.Ports[0], req); fmt.Sprint(status) != sent[1] || location != sent[2] {
					t.Errorf("%s: the oracle wants %d %q, the suite %s %q", sent[0], status, location, sent[1], sent[2])
				}
			}
		})
	}
}

// the rewrite tests: each request and the host, path and headers the
// upstream must get
func TestConformanceRewrites(t *testing.T) {
	t.Parallel()

	modify := ir.Filter{RequestHeaders: &ir.HeaderModifier{
		Set:    headers("X-Header-Set=set-overwrites-values"),
		Add:    headers("X-Header-Add=header-val-1", "X-Header-Add-Append=header-val-2"),
		Remove: []string{"X-Header-Remove"},
	}}
	rewriteRule := func(name string, index int, hostnames []string, match ir.Match, filters ...ir.Filter) ir.Rule {
		rule := conformanceRule(name, index, hostnames, 1, match)
		rule.Filters = filters
		return rule
	}
	rewrite := func(hostname string, path *ir.PathModifier) ir.Filter {
		return ir.Filter{Rewrite: &ir.Rewrite{Hostname: hostname, Path: path}}
	}
	full := func(path string) *ir.PathModifier { return &ir.PathModifier{ReplaceFullPath: new(path)} }
	replace := func(path string) *ir.PathModifier { return &ir.PathModifier{ReplacePrefixMatch: new(path)} }
	hosts := []string{"rewrite.example"}
	rules := []ir.Rule{
		rewriteRule("rewrite-host", 0, hosts, prefix("/one"), rewrite("one.example.org", nil)),
		rewriteRule("rewrite-host", 1, hosts, prefix("/"), rewrite("example.org", nil)),
		rewriteRule("rewrite-host", 2, hosts, prefix("/rewrite-host-and-modify-headers"), rewrite("test.example.org", nil), modify),
		rewriteRule("rewrite-path", 0, anyHost, prefix("/prefix/one"), rewrite("", replace("/one"))),
		rewriteRule("rewrite-path", 1, anyHost, prefix("/strip-prefix"), rewrite("", replace("/"))),
		rewriteRule("rewrite-path", 2, anyHost, prefix("/full/one"), rewrite("", full("/one"))),
		rewriteRule("rewrite-path", 3, anyHost, prefix("/full/rewrite-path-and-modify-headers"), rewrite("", full("/test")), modify),
		rewriteRule("rewrite-path", 4, anyHost, prefix("/prefix/rewrite-path-and-modify-headers"), rewrite("", replace("/prefix")), modify),
	}
	cases := []struct {
		host, path string
		sent       map[string]string
		// want are the upstream's host and path, then its headers
		want       [2]string
		wantSent   map[string]string
		wantAbsent []string
	}{
		{host: "rewrite.example", path: "/one", want: [2]string{"one.example.org", "/one"}},
		{host: "rewrite.example", path: "/two", want: [2]string{"example.org", "/two"}},
		{
			host: "rewrite.example", path: "/rewrite-host-and-modify-headers",
			sent: map[string]string{"X-Header-Remove": "remove-val", "X-Header-Add-Append": "append-val-1"},
			want: [2]string{"test.example.org", "/rewrite-host-and-modify-headers"},
			wantSent: map[string]string{
				"X-Header-Add": "header-val-1", "X-Header-Add-Append": "append-val-1,header-val-2", "X-Header-Set": "set-overwrites-values",
			},
			wantAbsent: []string{"X-Header-Remove"},
		},
		{host: gatewayAddress, path: "/prefix/one/two", want: [2]string{gatewayAddress, "/one/two"}},
		{host: gatewayAddress, path: "/strip-prefix/three", want: [2]string{gatewayAddress, "/three"}},
		{host: gatewayAddress, path: "/strip-prefix", want: [2]string{gatewayAddress, "/"}},
		{host: gatewayAddress, path: "/full/one/two", want: [2]string{gatewayAddress, "/one"}},
		{
			host: gatewayAddress, path: "/full/rewrite-path-and-modify-headers/test",
			sent: map[string]string{"X-Header-Remove": "remove-val", "X-Header-Add-Append": "append-val-1", "X-Header-Set": "set-val"},
			want: [2]string{gatewayAddress, "/test"},
			wantSent: map[string]string{
				"X-Header-Add": "header-val-1", "X-Header-Add-Append": "append-val-1,header-val-2", "X-Header-Set": "set-overwrites-values",
			},
			wantAbsent: []string{"X-Header-Remove"},
		},
		{
			host: gatewayAddress, path: "/prefix/rewrite-path-and-modify-headers/one",
			sent: map[string]string{"X-Header-Remove": "remove-val", "X-Header-Add-Append": "append-val-1", "X-Header-Set": "set-val"},
			want: [2]string{gatewayAddress, "/prefix/one"},
			wantSent: map[string]string{
				"X-Header-Add": "header-val-1", "X-Header-Add-Append": "append-val-1,header-val-2", "X-Header-Set": "set-overwrites-values",
			},
			wantAbsent: []string{"X-Header-Remove"},
		},
	}

	gw := httpGateway(rules...)
	out := mustCompile(t, gw, maxMarkers)
	if len(out.Unserved) > 0 {
		t.Fatalf("unserved %+v", out.Unserved)
	}
	filters := pipelineOf(t, out, 80)
	for _, sent := range cases {
		req := request{host: sent.host, path: sent.path, headers: sent.sent}
		ran, err := run(filters, req)
		if err != nil || ran.status != 0 {
			t.Fatalf("%s: %v, %+v", sent.path, err, ran)
		}
		values := joinedWithout(byName(ran.upstream))
		if got := [2]string{values["host"], ran.uri(req)}; got != sent.want {
			t.Errorf("%s %s: upstream gets %q, want %q", sent.host, sent.path, got, sent.want)
		}
		for name, want := range sent.wantSent {
			if values[strings.ToLower(name)] != want {
				t.Errorf("%s: %s is %q, want %q", sent.path, name, values[strings.ToLower(name)], want)
			}
		}
		for _, name := range sent.wantAbsent {
			if _, found := values[strings.ToLower(name)]; found {
				t.Errorf("%s: %s is present", sent.path, name)
			}
		}
		hit := oracleBest(&gw.Ports[0], serveAll, req)
		uri, oracleValues := oracleForward(hit.rule, hit.rule.Matches[hit.matchIndex].Path, req)
		if got := [2]string{strings.Join(oracleValues["host"], ","), uri}; got != sent.want {
			t.Errorf("%s %s: the oracle wants %q, the suite %q", sent.host, sent.path, got, sent.want)
		}
	}
}

// GatewayHTTPListenerIsolation, both of its gateways: a request goes to the
// most specific listener its host fits and is served by that listener's routes
// alone, whatever hostnames a less specific listener's routes carry
func listenerIsolationScenarios() []struct {
	name      string
	listeners []ir.Listener
	cases     []conformanceCase
} {
	listeners := []struct{ name, hostname, path string }{
		{"empty-hostname", "", "/empty-hostname"},
		{"wildcard-example-com", "*.example.com", "/wildcard-example-com"},
		{"wildcard-foo-example-com", "*.foo.example.com", "/wildcard-foo-example-com"},
		{"abc-foo-example-com", "abc.foo.example.com", "/abc-foo-example-com"},
	}
	routeHostnames := []string{"bar.com", "*.example.com", "*.foo.example.com", "abc.foo.example.com"}
	// each host goes to the listener of the same position
	hosts := []string{"bar.com", "bar.example.com", "bar.foo.example.com", "abc.foo.example.com"}
	cases := make([]conformanceCase, 0, len(hosts)*len(listeners))
	for _, host := range hosts {
		for at, listener := range listeners {
			cases = append(cases, conformanceCase{host: host, path: listener.path, backend: boolRank(hosts[at] == host)})
		}
	}
	plain, intersecting := make([]ir.Listener, 0, len(listeners)), make([]ir.Listener, 0, len(listeners))
	for _, listener := range listeners {
		plain = append(plain, ir.Listener{Name: listener.name, Hostname: listener.hostname, Rules: []ir.Rule{
			conformanceRule("attaches-to-"+listener.name, 0, []string{listener.hostname}, 1, prefix(listener.path)),
		}})
		intersecting = append(intersecting, ir.Listener{Name: listener.name, Hostname: listener.hostname, Rules: []ir.Rule{
			conformanceRule("attaches-to-"+listener.name+"-with-hostname-intersection", 0,
				oracleIntersect(listener.hostname, routeHostnames), 1, prefix(listener.path)),
		}})
	}
	return []struct {
		name      string
		listeners []ir.Listener
		cases     []conformanceCase
	}{
		{name: "GatewayHTTPListenerIsolation", listeners: plain, cases: cases},
		{name: "GatewayHTTPListenerIsolation with hostname intersection", listeners: intersecting, cases: cases},
	}
}
