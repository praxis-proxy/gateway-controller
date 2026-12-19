package compile

import (
	"slices"
	"strings"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// withPolicies has every request to the port pass the named policies
func withPolicies(port ir.Port, names ...string) ir.Port {
	port.Policies = names
	return port
}

func TestCompilePolicies(t *testing.T) {
	t.Parallel()

	t.Run("a port's policies run first, in order, on every request", func(t *testing.T) {
		t.Parallel()

		gw := &ir.Gateway{Ports: []ir.Port{
			// a policy's name is a dns subdomain
			withPolicies(httpPort(80, testRule("web", prefix("/")), answering(testRule("gone", exact("/gone")), 500)),
				"keys.v2", "limits"),
			httpPort(8080, testRule("admin", prefix("/admin"))),
		}}
		out := mustCompile(t, gw, maxMarkers)

		want := []string{"port-80-policies", "port-80-routing", "port-80-route-filters-0"}
		if got := out.Spec.Listeners[0].FilterChains; !slices.Equal(got, want) {
			t.Errorf("port 80 runs %v, want %v", got, want)
		}
		if got, want := out.Spec.Listeners[1].FilterChains, []string{"port-8080-routing"}; !slices.Equal(got, want) {
			t.Errorf("port 8080 runs %v, want %v", got, want)
		}
		chain := out.Spec.FilterChains[0]
		if chain.Name != "port-80-policies" || len(chain.Conditions) != 0 {
			t.Fatalf("first chain is %q with conditions %v, want the policies, unconditional", chain.Name, chain.Conditions)
		}
		entries := make([]string, 0, len(chain.Filters))
		for _, entry := range chain.Filters {
			if entry.Ref == nil || entry.InlineFilter != nil || len(entry.Conditions)+len(entry.ResponseConditions) > 0 || entry.FailureMode != nil {
				t.Fatalf("entry %+v, want a bare reference", entry)
			}
			if entry.Ref.Group != praxisv1alpha1.Group || entry.Ref.Kind != praxisv1alpha1.PolicyKind || entry.Ref.Namespace != "" {
				t.Errorf("entry %q refers to %+v, want a Policy in the workload's namespace", entry.Name, *entry.Ref)
			}
			entries = append(entries, entry.Name+"="+entry.Ref.Name)
		}
		if want := []string{"policy-1=keys.v2", "policy-2=limits"}; !slices.Equal(entries, want) {
			t.Errorf("policies %v, want %v", entries, want)
		}

		kinds := make([]string, 0, 4)
		for _, filter := range pipelineOf(t, out, 80) {
			kinds = append(kinds, filter.kind)
		}
		if got, want := strings.Join(kinds, " "), "policy policy router load_balancer static_response"; got != want {
			t.Errorf("pipeline %q, want %q", got, want)
		}
	})

	t.Run("a port without rules still runs them before it answers 404", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, &ir.Gateway{Ports: []ir.Port{withPolicies(httpPort(80), "keys")}}, maxMarkers)

		filters := pipelineOf(t, out, 80)
		if len(filters) != 2 || filters[0].policy != "keys" || filters[1].kind != filterStaticResponse || filters[1].status != 404 {
			t.Errorf("pipeline %+v, want the policy and then a 404", filters)
		}
	})

	t.Run("the same policy twice is two entries", func(t *testing.T) {
		t.Parallel()

		out := mustCompile(t, &ir.Gateway{Ports: []ir.Port{withPolicies(httpPort(80), "keys", "keys")}}, maxMarkers)

		if got := len(out.Spec.FilterChains[0].Filters); got != 2 {
			t.Errorf("%d entries, want 2", got)
		}
	})

	for name, policies := range map[string][]string{
		"an unnamed policy":                {"keys", ""},
		"more policies than a chain holds": slices.Repeat([]string{"keys"}, maxChainFilters+1),
	} {
		t.Run(name+" is an error", func(t *testing.T) {
			t.Parallel()

			gw := &ir.Gateway{Ports: []ir.Port{withPolicies(httpPort(80, testRule("web", prefix("/"))), policies...)}}
			if _, err := compile(gw, Options{Image: "praxis:test"}, maxMarkers); err == nil {
				t.Error("compiled, want an error")
			}
		})
	}
}

func TestStructureRefusesMisplacedPolicies(t *testing.T) {
	t.Parallel()

	compiled := func(t *testing.T) *Output {
		t.Helper()
		gw := &ir.Gateway{Ports: []ir.Port{withPolicies(httpPort(80, testRule("web", prefix("/"))), "keys")}}
		return mustCompile(t, gw, maxMarkers)
	}
	for name, breakIt := range map[string]func(spec *praxisv1alpha1.ProxySpec){
		"a policy after the router": func(spec *praxisv1alpha1.ProxySpec) {
			spec.Listeners[0].FilterChains = []string{"port-80-routing", "port-80-policies"}
		},
		"a policy with a condition": func(spec *praxisv1alpha1.ProxySpec) {
			spec.FilterChains[0].Filters[0].Conditions = []praxisv1alpha1.RequestCondition{{
				When: &praxisv1alpha1.RequestMatch{Methods: []string{"GET"}},
			}}
		},
		"a policy from another namespace": func(spec *praxisv1alpha1.ProxySpec) {
			spec.FilterChains[0].Filters[0].Ref.Namespace = "elsewhere"
		},
		"a reference to another kind": func(spec *praxisv1alpha1.ProxySpec) {
			spec.FilterChains[0].Filters[0].Ref.Kind = "Other"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := compiled(t)
			breakIt(out.Spec)
			if problems := structureProblems(out); len(problems) == 0 {
				t.Error("no structural problem found")
			}
		})
	}
}

// a listener that asks for request filters and is not served keeps what is
// its: a less specific listener on the port does not answer for its hostname
func TestCompileWithheldListeners(t *testing.T) {
	t.Parallel()

	withheld := func(gw *ir.Gateway, listeners ...ir.Withheld) *ir.Gateway {
		gw.Ports[0].Withheld = listeners
		return gw
	}
	for _, test := range []struct {
		name string
		gw   *ir.Gateway
		want []string
	}{
		{
			name: "its hostname is answered 404 on every path a wider listener serves",
			gw: withheld(listeners([]string{""}, testRule("any", prefix("/"), prefix("/api"))),
				ir.Withheld{Name: "guarded", Hostname: "Shop.Example.com"}),
			want: []string{
				"shop.example.com prefix:/ -> listener-guarded-404",
				"shop.example.com prefix:/api -> listener-guarded-404",
				"any prefix:/api -> ns-any-0",
				"any prefix:/ -> ns-any-0",
			},
		},
		{
			name: "a route of the wider listener that names its hostname never answers there",
			gw: withheld(listeners([]string{""}, onHosts(testRule("any", prefix("/")), "shop.example.com", "other.org")),
				ir.Withheld{Name: "guarded", Hostname: "shop.example.com"}),
			want: []string{
				"shop.example.com prefix:/ -> listener-guarded-404",
				"other.org prefix:/ -> ns-any-0",
			},
		},
		{
			name: "a served listener more specific than it still serves its own",
			gw: withheld(listeners([]string{"shop.example.com", ""},
				onHosts(testRule("shop", prefix("/")), "shop.example.com"), testRule("any", prefix("/"))),
				ir.Withheld{Name: "guarded", Hostname: "*.example.com"}),
			want: []string{
				"shop.example.com prefix:/ -> ns-shop-0",
				"*.example.com prefix:/ -> listener-guarded-404",
				"any prefix:/ -> ns-any-0",
			},
		},
		{
			name: "one that takes any host has nothing less specific to keep it from",
			gw: withheld(listeners([]string{"shop.example.com"}, onHosts(testRule("shop", prefix("/")), "shop.example.com")),
				ir.Withheld{Name: "guarded"}),
			want: []string{"shop.example.com prefix:/ -> ns-shop-0"},
		},
		{
			name: "one no served listener overlaps needs no answer",
			gw: withheld(listeners([]string{"other.org"}, onHosts(testRule("other", prefix("/")), "other.org")),
				ir.Withheld{Name: "guarded", Hostname: "shop.example.com"}),
			want: []string{"other.org prefix:/ -> ns-other-0"},
		},
		{
			name: "a hostname a served listener has is that listener's",
			gw: withheld(listeners([]string{"shop.example.com", ""},
				onHosts(testRule("shop", prefix("/a")), "shop.example.com"), testRule("any", prefix("/"))),
				ir.Withheld{Name: "guarded", Hostname: "shop.example.com"}),
			want: []string{
				"shop.example.com prefix:/a -> ns-shop-0",
				"shop.example.com prefix:/ -> listener-shop-404",
				"any prefix:/ -> ns-any-0",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			out := mustCompile(t, test.gw, maxMarkers)
			if got := describeRoutes(pipelineOf(t, out, 80)); !slices.Equal(got, test.want) {
				t.Errorf("routes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(test.want, "\n"))
			}
		})
	}
}
