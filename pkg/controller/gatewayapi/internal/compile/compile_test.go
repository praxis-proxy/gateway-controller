package compile

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func TestCompilePorts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		ports []int32
		// want maps each gateway port to the container port praxis binds
		want map[int32]int32
	}{
		{name: "unprivileged ports are bound as they are", ports: []int32{1024, 8080, 65535}, want: map[int32]int32{1024: 1024, 8080: 8080, 65535: 65535}},
		{name: "privileged ports move up", ports: []int32{1, 80, 443, 1023}, want: map[int32]int32{1: 8001, 80: 8080, 443: 8443, 1023: 9023}},
		{name: "a taken port is stepped over", ports: []int32{80, 443, 8080}, want: map[int32]int32{80: 9104, 443: 8443, 8080: 8080}},
		{name: "as is the next one", ports: []int32{80, 8080, 9104}, want: map[int32]int32{80: 10128, 8080: 8080, 9104: 9104}},
		{name: "stepping over leaves other privileged ports alone", ports: []int32{80, 81, 8080}, want: map[int32]int32{80: 9104, 81: 8081, 8080: 8080}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := &ir.Gateway{}
			for _, number := range tt.ports {
				gw.Ports = append(gw.Ports, httpPort(number))
			}
			out := mustCompile(t, gw, maxMarkers)

			got := map[int32]int32{}
			for _, listener := range out.Spec.Listeners {
				extras := out.Listeners[listener.Name]
				if want := fmt.Sprintf("port-%d", extras.ServicePort); listener.Name != want {
					t.Errorf("listener for port %d is named %q, want %q", extras.ServicePort, listener.Name, want)
				}
				got[extras.ServicePort] = listener.Port
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("container ports %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompileLayout(t *testing.T) {
	t.Parallel()

	t.Run("no port, no spec", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, &ir.Gateway{}, maxMarkers)

		if out.Spec != nil || out.Listeners != nil || out.Unserved != nil {
			t.Errorf("got %+v, want nothing", out)
		}
	})

	t.Run("a port without rules answers 404", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, httpGateway(), maxMarkers)

		filters := pipelineOf(t, out, 80)
		if len(filters) != 1 || filters[0].kind != filterStaticResponse || filters[0].status != 404 || filters[0].tag != "" {
			t.Errorf("pipeline %+v, want one unconditional 404", filters)
		}
		if got, want := out.Spec.Listeners[0].FilterChains, []string{"port-80-routing"}; !slices.Equal(got, want) {
			t.Errorf("chains %v, want %v", got, want)
		}
	})

	t.Run("each port has a pipeline of its own", func(t *testing.T) {
		t.Parallel()

		gw := &ir.Gateway{Ports: []ir.Port{
			httpPort(80, testRule("web", prefix("/")), answering(testRule("gone", exact("/gone")), 500)),
			httpPort(8080, testRule("admin", prefix("/admin"))),
		}}
		out := mustCompile(t, gw, maxMarkers)

		if out.Spec.Image != "praxis:test" {
			t.Errorf("image %q", out.Spec.Image)
		}
		chains := make([]string, 0, len(out.Spec.FilterChains))
		for _, chain := range out.Spec.FilterChains {
			filters := make([]string, 0, len(chain.Filters))
			for _, entry := range chain.Filters {
				filters = append(filters, entry.Name+"="+entry.InlineFilter.Type)
			}
			chains = append(chains, chain.Name+": "+strings.Join(filters, " "))
		}
		want := []string{
			"port-80-routing: router=router load-balancer=load_balancer",
			"port-80-route-filters-0: ns-gone-0-9ac982579534-status=static_response",
			"port-8080-routing: router=router load-balancer=load_balancer",
		}
		if !slices.Equal(chains, want) {
			t.Errorf("chains:\n%s\nwant:\n%s", strings.Join(chains, "\n"), strings.Join(want, "\n"))
		}
		if got, want := out.Spec.Listeners[0].FilterChains, []string{"port-80-routing", "port-80-route-filters-0"}; !slices.Equal(got, want) {
			t.Errorf("port 80 runs %v, want %v", got, want)
		}
		if got, want := describeRoutes(pipelineOf(t, out, 8080)), []string{"any prefix:/admin -> ns-admin-0"}; !slices.Equal(got, want) {
			t.Errorf("port 8080 routes %v, want %v", got, want)
		}
	})

	t.Run("markers are set before the router", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, httpGateway(
			onHosts(testRule("app", prefix("/")), "a.example.com"),
			testRule("debug", prefix("/", "x-a=1", "x-b=2")),
		), maxMarkers)

		filters := make([]string, 0, len(out.Spec.FilterChains[0].Filters))
		for _, entry := range out.Spec.FilterChains[0].Filters {
			filters = append(filters, entry.Name)
		}
		if want := []string{"precedence-markers", "router", "load-balancer"}; !slices.Equal(filters, want) {
			t.Errorf("filters %v, want %v", filters, want)
		}
	})

	t.Run("a rule on two listeners of a port is one cluster", func(t *testing.T) {
		t.Parallel()

		gw := &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{
			{Name: "one", Rules: []ir.Rule{onHosts(testRule("web", prefix("/")), "a.example.com")}},
			{Name: "two", Rules: []ir.Rule{onHosts(testRule("web", prefix("/")), "b.example.com", "a.example.com")}},
		}}}}
		filters := pipelineOf(t, mustCompile(t, gw, maxMarkers), 80)

		want := []string{"a.example.com prefix:/ -> ns-web-0", "b.example.com prefix:/ -> ns-web-0"}
		if got := describeRoutes(filters); !slices.Equal(got, want) {
			t.Errorf("routes %v, want %v", got, want)
		}
		if clusters := clustersOf(filters); len(clusters) != 1 {
			t.Errorf("%d clusters, want 1", len(clusters))
		}
	})

	t.Run("a rule that never comes first has no cluster", func(t *testing.T) {
		t.Parallel()

		filters := pipelineOf(t, mustCompile(t, httpGateway(
			testRule("first", prefix("/")),
			createdAfter(answering(testRule("second", prefix("/")), 503), 1),
		), maxMarkers), 80)

		if clusters := clustersOf(filters); len(clusters) != 1 || unhashed(clusters[0].Name) != "ns-first-0" {
			t.Errorf("clusters %+v, want only ns-first-0", clusters)
		}
		if len(filters) != 2 {
			t.Errorf("%d filters, want the router and the load balancer alone", len(filters))
		}
	})
}

func clustersOf(filters []modelFilter) []modelCluster {
	for _, filter := range filters {
		if filter.kind == filterLoadBalancer {
			return filter.clusters
		}
	}
	return nil
}

func TestCompileDirectAnswers(t *testing.T) {
	t.Parallel()

	t.Run("a status is answered by a filter scoped to a placeholder cluster", func(t *testing.T) {
		t.Parallel()

		gw := httpGateway(answering(testRule("broken", prefix("/")), 500))
		filters := pipelineOf(t, mustCompile(t, gw, maxMarkers), 80)

		clusters := clustersOf(filters)
		if len(clusters) != 1 || len(clusters[0].members) != 1 || clusters[0].members[0] != (modelEndpoint{Address: "192.0.2.1:9", Weight: 1}) {
			t.Fatalf("clusters %+v, want one with the placeholder endpoint", clusters)
		}
		last := filters[len(filters)-1]
		if last.kind != filterStaticResponse || last.status != 500 || last.tag != clusters[0].HTTP.ApplicationProtocol || last.tag != clusters[0].Name {
			t.Errorf("last filter %+v, want a 500 scoped to %q", last, clusters[0].Name)
		}
		got, err := serve(filters, request{path: "/anything"})
		if err != nil || got.status != 500 {
			t.Errorf("request got %v, %v, want status 500", got, err)
		}
	})

	t.Run("scoped filters fill chains of a hundred", func(t *testing.T) {
		t.Parallel()

		rules := make([]ir.Rule, 0, 250)
		for number := range 250 {
			rules = append(rules, answering(testRule(fmt.Sprintf("route-%d", number), exact(fmt.Sprintf("/%d", number))), 500))
		}
		out := mustCompile(t, httpGateway(rules...), maxMarkers)

		sizes := make([]int, 0, len(out.Spec.FilterChains))
		for _, chain := range out.Spec.FilterChains {
			sizes = append(sizes, len(chain.Filters))
		}
		if want := []int{2, 100, 100, 50}; !slices.Equal(sizes, want) {
			t.Errorf("chain sizes %v, want %v", sizes, want)
		}
		want := []string{"port-80-routing", "port-80-route-filters-0", "port-80-route-filters-1", "port-80-route-filters-2"}
		if got := out.Spec.Listeners[0].FilterChains; !slices.Equal(got, want) {
			t.Errorf("chains %v, want %v", got, want)
		}
	})
}

func TestCompileUnserved(t *testing.T) {
	t.Parallel()

	filtered := func(filters ...ir.Filter) ir.Rule {
		rule := testRule("bad", prefix("/"))
		rule.Filters = filters
		return rule
	}
	set := func(name, value string) []ir.Header { return []ir.Header{{Name: name, Value: value}} }
	manyEndpoints := ir.EndpointGroup{Weight: 1}
	for number := range maxClusterEndpoints + 1 {
		manyEndpoints.Endpoints = append(manyEndpoints.Endpoints, ir.Endpoint{
			Address: fmt.Sprintf("10.1.%d.%d", number/256, number%256), Port: 8080,
		})
	}

	tests := []struct {
		name string
		rule ir.Rule
		want string
	}{
		{
			name: "a header both set and removed",
			rule: filtered(ir.Filter{RequestHeaders: &ir.HeaderModifier{Set: set("X-A", "1"), Remove: []string{"x-a"}}}),
			want: `the request header filter names "x-a" in more than one of set, add and remove, which Gateway API leaves unordered`,
		},
		{
			name: "a header praxis strips",
			rule: filtered(ir.Filter{ResponseHeaders: &ir.HeaderModifier{Add: set("x-praxis-route", "1")}}),
			want: `the response header filter sets "x-praxis-route", which Praxis strips before it is sent`,
		},
		{
			name: "a hop-by-hop header",
			rule: filtered(ir.Filter{RequestHeaders: &ir.HeaderModifier{Set: set("Upgrade", "h2c")}}),
			want: `the request header filter sets the hop-by-hop header "upgrade", which Praxis does not forward`,
		},
		{
			name: "a framing header",
			rule: filtered(ir.Filter{ResponseHeaders: &ir.HeaderModifier{Remove: []string{"Content-Length"}}}),
			want: `the response header filter removes "content-length", which Praxis needs to frame the response`,
		},
		{
			name: "a second host",
			rule: filtered(ir.Filter{RequestHeaders: &ir.HeaderModifier{Add: set("host", "other.example")}}),
			want: "the request header filter adds a second Host, which no request may carry",
		},
		{
			name: "a value with a control character",
			rule: filtered(ir.Filter{RequestHeaders: &ir.HeaderModifier{Set: set("x-a", "one\ntwo")}}),
			want: `the request header filter gives "x-a" a value with a control character, which Praxis refuses`,
		},
		{
			name: "a redirect with a status praxis does not give",
			rule: filtered(ir.Filter{Redirect: &ir.Redirect{StatusCode: 303}}),
			want: "Praxis redirects with 301, 302, 307 or 308, not 303",
		},
		{
			name: "a redirect replacing a prefix other than the root",
			rule: func() ir.Rule {
				rule := testRule("bad", prefix("/old"))
				rule.Filters = []ir.Filter{{Redirect: &ir.Redirect{Path: &ir.PathModifier{ReplacePrefixMatch: new("/new")}}}}
				return rule
			}(),
			want: `Praxis cannot redirect to the path with the matched prefix "/old" replaced: its redirect has no placeholder for the rest of the path`,
		},
		{
			name: "a redirect with response headers",
			rule: filtered(ir.Filter{Redirect: &ir.Redirect{}}, ir.Filter{ResponseHeaders: &ir.HeaderModifier{Set: set("x-a", "1")}}),
			want: "Praxis cannot change the headers of a redirect it answers",
		},
		{
			name: "a rewrite to a path praxis would normalise",
			rule: filtered(ir.Filter{Rewrite: &ir.Rewrite{Path: &ir.PathModifier{ReplaceFullPath: new("/a//b")}}}),
			want: `Praxis would normalise the path "/a//b", which Gateway API writes as it is`,
		},
		{
			name: "a rewrite to text that is no path",
			rule: filtered(ir.Filter{Rewrite: &ir.Rewrite{Path: &ir.PathModifier{ReplaceFullPath: new("/a b")}}}),
			want: `"/a b" holds characters a URI path cannot`,
		},
		{
			name: "a rewrite of the prefix of an exact match",
			rule: func() ir.Rule {
				rule := testRule("bad", exact("/a"))
				rule.Filters = []ir.Filter{{Rewrite: &ir.Rewrite{Path: &ir.PathModifier{ReplacePrefixMatch: new("/b")}}}}
				return rule
			}(),
			want: "a rewrite replaces the prefix of other than one PathPrefix match",
		},
		{
			name: "a header praxis keeps for itself",
			rule: testRule("bad", prefix("/", "x-praxis-gw-pad-1=1")),
			want: `header match on "x-praxis-gw-pad-1": Praxis rejects requests that carry a header under x-praxis-`,
		},
		{
			name: "a header of the ai extension",
			rule: testRule("bad", prefix("/", "x-ext-agent-id=7")),
			want: `header match on "x-ext-agent-id": Praxis rejects requests that carry a header under x-ext-agent-`,
		},
		{
			name: "a header value the router cannot read",
			rule: testRule("bad", prefix("/", "x-a=caf\u00e9")),
			want: `header match on "x-a": Praxis cannot match a value outside visible ASCII`,
		},
		{
			name: "an endpoint praxis refuses",
			rule: withBackend(testRule("bad", prefix("/")), forwardTo("10.0.0.7", "100.100.100.200")),
			want: "Praxis refuses to forward to 100.100.100.200",
		},
		{
			name: "more endpoints than a cluster holds",
			rule: withBackend(testRule("bad", prefix("/")), ir.Backend{Groups: []ir.EndpointGroup{manyEndpoints}}),
			want: "10001 endpoints, more than the 10000 Praxis allows in a cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// a second rule, which stays served
			out := mustCompile(t, httpGateway(tt.rule, testRule("good", prefix("/"))), maxMarkers)

			want := []Unserved{{Listener: "http", Source: tt.rule.Source, Message: tt.want}}
			if !reflect.DeepEqual(out.Unserved, want) {
				t.Errorf("unserved %+v, want %+v", out.Unserved, want)
			}
			routes := describeRoutes(pipelineOf(t, out, 80))
			if want := []string{"any prefix:/ -> ns-good-0"}; !slices.Equal(routes, want) {
				t.Errorf("routes %v, want %v", routes, want)
			}
		})
	}

	t.Run("a rule is reported for each listener it is attached to", func(t *testing.T) {
		t.Parallel()

		bad := testRule("bad", prefix("/", "x-praxis-internal=1"))
		gw := &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{
			{Name: "one", Rules: []ir.Rule{testRule("good", prefix("/")), bad}},
			{Name: "two", Rules: []ir.Rule{onHosts(bad, "b.example.com")}},
		}}}}
		out := mustCompile(t, gw, maxMarkers)

		listeners := make([]string, 0, len(out.Unserved))
		for _, left := range out.Unserved {
			listeners = append(listeners, left.Listener+" "+left.Source.Name)
		}
		if want := []string{"one bad", "two bad"}; !slices.Equal(listeners, want) {
			t.Errorf("unserved %v, want %v", listeners, want)
		}
	})

	t.Run("a rule that needs more markers than the limit is shadowed, not left out", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, httpGateway(
			onHosts(testRule("app", prefix("/")), "a.example.com"),
			testRule("debug", prefix("/", "x-a=1", "x-b=1", "x-c=1", "x-d=1")),
		), 2)

		// app would need three markers to tie debug
		if len(out.Unserved) > 0 {
			t.Errorf("unserved %+v", out.Unserved)
		}
		want := []string{
			"a.example.com prefix:/ x-a=1,x-b=1,x-c=1,x-d=1 -> ns-app-0",
			"a.example.com prefix:/ -> ns-app-0",
			"any prefix:/ x-a=1,x-b=1,x-c=1,x-d=1 -> ns-debug-0",
		}
		if got := describeRoutes(pipelineOf(t, out, 80)); !slices.Equal(got, want) {
			t.Errorf("routes %v, want %v", got, want)
		}
	})

	t.Run("a rule that outranks a shadowed rule is not padded for it", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, httpGateway(
			onHosts(testRule("top", prefix("/", "x-a=2")), "a.example.com"),
			onHosts(testRule("mid", prefix("/")), "*.example.com"),
			testRule("low", prefix("/", "x-a=1", "x-b=1", "x-c=1", "x-d=1")),
		), 1)

		// mid would need three markers to tie low, and top then two to tie
		// mid; mid's shadow takes only requests that top does not fit
		if len(out.Unserved) > 0 {
			t.Errorf("unserved %+v", out.Unserved)
		}
		want := []string{
			"a.example.com prefix:/ x-a=2 -> ns-top-0",
			"*.example.com prefix:/ x-a=1,x-b=1,x-c=1,x-d=1 -> ns-mid-0",
			"*.example.com prefix:/ -> ns-mid-0",
			"any prefix:/ x-a=1,x-b=1,x-c=1,x-d=1 -> ns-low-0",
		}
		if got := describeRoutes(pipelineOf(t, out, 80)); !slices.Equal(got, want) {
			t.Errorf("routes %v, want %v", got, want)
		}
	})
}

// the renderer escapes what the praxis alias scan would refuse, so such text is served as written
func TestCompileServesAliasLikeText(t *testing.T) {
	t.Parallel()

	out := mustCompile(t, httpGateway(
		testRule("files", prefix("/files-*v2")),
		testRule("values", prefix("/", "x-a=foo *bar", "*name=1")),
	), maxMarkers)

	if len(out.Unserved) > 0 {
		t.Errorf("unserved %+v", out.Unserved)
	}
	want := []string{"any prefix:/files-*v2 -> ns-files-0", "any prefix:/ *name=1,x-a=foo *bar -> ns-values-0"}
	if got := describeRoutes(pipelineOf(t, out, 80)); !slices.Equal(got, want) {
		t.Errorf("routes %v, want %v", got, want)
	}
}

func TestCompileErrors(t *testing.T) {
	t.Parallel()

	broken := func(change func(rule *ir.Rule)) *ir.Gateway {
		rule := testRule("web", prefix("/"))
		change(&rule)
		return httpGateway(rule)
	}

	tests := []struct {
		name string
		gw   *ir.Gateway
		want string
	}{
		{name: "no gateway", gw: nil, want: "gateway is nil"},
		{name: "port zero", gw: &ir.Gateway{Ports: []ir.Port{httpPort(0)}}, want: "port 0 is out of range"},
		{name: "port too high", gw: &ir.Gateway{Ports: []ir.Port{httpPort(65536)}}, want: "port 65536 is out of range"},
		{name: "ports out of order", gw: &ir.Gateway{Ports: []ir.Port{httpPort(8080), httpPort(80)}}, want: "port 80 is out of order or repeated"},
		{name: "a port twice", gw: &ir.Gateway{Ports: []ir.Port{httpPort(80), httpPort(80)}}, want: "port 80 is out of order or repeated"},
		{
			name: "unknown protocol",
			gw:   &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: "TCP"}}},
			want: `port 80: unknown protocol "TCP"`,
		},
		{
			name: "rule without hostnames",
			gw:   broken(func(rule *ir.Rule) { rule.Hostnames = nil }),
			want: `port 80: listener "http": rule 0 of ns/web: a rule needs a hostname and a match`,
		},
		{
			name: "rule without matches",
			gw:   broken(func(rule *ir.Rule) { rule.Matches = nil }),
			want: `port 80: listener "http": rule 0 of ns/web: a rule needs a hostname and a match`,
		},
		{
			name: "unknown path match type",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0].Path.Type = "RegularExpression" }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: unknown path match type "RegularExpression"`,
		},
		{
			name: "a header matched twice",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0] = prefix("/", "x-a=1", "x-a=2") }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: header "x-a" is matched twice`,
		},
		{
			name: "a header without a name",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0] = prefix("/", "=1") }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: header name "" is not a lower case field name`,
		},
		{
			name: "a header name that is no field name",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0] = prefix("/", "x a=1") }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: header name "x a" is not a lower case field name`,
		},
		{
			name: "a header name in upper case",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0] = prefix("/", "X-Praxis-Gw-Pad-1=1") }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: header name "X-Praxis-Gw-Pad-1" is not a lower case field name`,
		},
		{
			name: "a path without its slash",
			gw:   broken(func(rule *ir.Rule) { rule.Matches[0] = exact("") }),
			want: `port 80: listener "http": rule 0 of ns/web: match 0: path "" does not start with a slash`,
		},
		{
			name: "a hostname with a port",
			gw:   broken(func(rule *ir.Rule) { rule.Hostnames = []string{"example.com:8080"} }),
			want: `port 80: listener "http": rule 0 of ns/web: hostname "example.com:8080" is neither a name nor a wildcard`,
		},
		{
			name: "a hostname with a wildcard inside",
			gw:   broken(func(rule *ir.Rule) { rule.Hostnames = []string{"a.*.example.com"} }),
			want: `port 80: listener "http": rule 0 of ns/web: hostname "a.*.example.com" is neither a name nor a wildcard`,
		},
		{
			name: "a hostname that is only a wildcard",
			gw:   broken(func(rule *ir.Rule) { rule.Hostnames = []string{"*."} }),
			want: `port 80: listener "http": rule 0 of ns/web: hostname "*." is neither a name nor a wildcard`,
		},
		{
			name: "nothing to forward to",
			gw:   broken(func(rule *ir.Rule) { rule.Backend = ir.Backend{} }),
			want: "port 80: rule 0 of ns/web: backend has neither a status nor endpoints",
		},
		{
			name: "a status praxis cannot answer",
			gw:   broken(func(rule *ir.Rule) { rule.Backend = ir.Backend{Status: 101} }),
			want: "port 80: rule 0 of ns/web: backend status 101 is outside 200 to 599",
		},
		{
			name: "a group without weight",
			gw:   broken(func(rule *ir.Rule) { rule.Backend.Groups[0].Weight = 0 }),
			want: "port 80: rule 0 of ns/web: backend group 0: a backend group needs a positive weight and an endpoint",
		},
		{
			name: "a group without endpoints",
			gw:   broken(func(rule *ir.Rule) { rule.Backend.Groups[0].Endpoints = nil }),
			want: "port 80: rule 0 of ns/web: backend group 0: a backend group needs a positive weight and an endpoint",
		},
		{
			name: "an endpoint that is a name",
			gw:   broken(func(rule *ir.Rule) { rule.Backend = forwardTo("backend.svc") }),
			want: `port 80: rule 0 of ns/web: backend group 0: endpoint address "backend.svc" is not an IP literal`,
		},
		{
			name: "an endpoint with a zone",
			gw:   broken(func(rule *ir.Rule) { rule.Backend = forwardTo("fd00::1%eth0") }),
			want: `port 80: rule 0 of ns/web: backend group 0: endpoint address "fd00::1%eth0" is not an IP literal`,
		},
		{
			name: "an endpoint port out of range",
			gw:   broken(func(rule *ir.Rule) { rule.Backend.Groups[0].Endpoints[0].Port = 70000 }),
			want: "port 80: rule 0 of ns/web: backend group 0: endpoint port 70000 is out of range",
		},
		{
			name: "a rule that differs between listeners of a port",
			gw: &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{
				{Name: "one", Rules: []ir.Rule{testRule("web", prefix("/"))}},
				{Name: "two", Rules: []ir.Rule{answering(testRule("web", prefix("/")), 500)}},
			}}}},
			want: `port 80: listener "two": rule 0 of ns/web: differs between listeners of one port in more than its hostnames`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out, err := Compile(tt.gw, Options{})

			if err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if out != nil {
				t.Errorf("output %+v with an error", out)
			}
		})
	}
}

func TestCompileSameRuleOnTwoListeners(t *testing.T) {
	t.Parallel()

	// nil and empty lists are the same rule
	plain := testRule("web", prefix("/"))
	empty := testRule("web", prefix("/"))
	empty.Filters = []ir.Filter{}
	empty.Matches[0].Headers = []ir.HeaderMatch{}
	gw := &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{
		{Name: "one", Rules: []ir.Rule{plain}},
		{Name: "two", Rules: []ir.Rule{empty}},
	}}}}

	out := mustCompile(t, gw, maxMarkers)

	if got, want := describeRoutes(pipelineOf(t, out, 80)), []string{"any prefix:/ -> ns-web-0"}; !slices.Equal(got, want) {
		t.Errorf("routes %v, want %v", got, want)
	}
}

func TestCompileIsDeterministic(t *testing.T) {
	t.Parallel()

	rules := []ir.Rule{
		onHosts(testRule("app", prefix("/"), exact("/login", "x-a=1")), "a.example.com", "*.example.com"),
		testRule("shared", prefix("/api", "x-b=2", "x-a=1")),
		answering(testRule("gone", exact("/gone")), 410),
		withBackend(testRule("split", prefix("/split")), ir.Backend{Groups: []ir.EndpointGroup{
			group(9, "10.0.0.3", "10.0.0.2"), group(1, "10.0.0.9"),
		}}),
	}
	want := compiledJSON(t, httpGateway(rules...), maxMarkers)

	slices.Reverse(rules)
	slices.Reverse(rules[1].Backend.Groups)
	if got := compiledJSON(t, httpGateway(rules...), maxMarkers); got != want {
		t.Errorf("the order of rules and of backend groups changed the output:\n%s\nwant:\n%s", got, want)
	}
}
