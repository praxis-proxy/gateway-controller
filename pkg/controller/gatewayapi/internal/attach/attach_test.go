package attach

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// simpleSameNamespace transcribes tests/httproute-simple-same-namespace.yaml.
func simpleSameNamespace() *gatewayv1.HTTPRoute {
	return route(infraNS, "gateway-conformance-infra-test",
		parent("same-namespace"),
		rule(backend("infra-backend-v1", 8080)))
}

// httpsBase is the four HTTPS listeners of the base Gateway, which overlap:
// the one without a hostname takes every host.
func httpsBase(resolved bool) []listenerWant {
	names := []string{
		"https", "https-with-hostname", "https-with-wildcard-hostname", "https-with-hostname-matching-wildcard",
	}
	listeners := make([]listenerWant, 0, len(names))
	for _, name := range names {
		listener := healthy(name, 0, overlapping)
		if !resolved {
			listener.conditions[1] = unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef)
		}
		listeners = append(listeners, listener)
	}
	return listeners
}

func TestFirstScenario(t *testing.T) {
	run(t, []scenario{
		{
			name:      "base manifests: same-namespace",
			cluster:   conformanceBase().add(suiteSecrets()),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name:      "base manifests: all-namespaces",
			cluster:   conformanceBase().add(suiteSecrets()),
			gateway:   "all-namespaces",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name:      "base manifests: backend-namespaces",
			cluster:   conformanceBase().add(suiteSecrets()),
			gateway:   "backend-namespaces",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			// the suite creates the Secret after the Gateway
			name:      "base manifests: same-namespace-with-https-listener before its Secret exists",
			cluster:   conformanceBase(),
			gateway:   "same-namespace-with-https-listener",
			accepted:  gatewayAcceptedWant,
			listeners: httpsBase(false),
			served:    nothingServed,
		},
		{
			name:      "base manifests: same-namespace-with-https-listener once its Secret exists",
			cluster:   conformanceBase().add(suiteSecrets()),
			gateway:   "same-namespace-with-https-listener",
			accepted:  gatewayAcceptedWant,
			listeners: httpsBase(true),
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(443, ir.ProtocolHTTPS,
					servedListener("https", "", infraCertificateRef),
					servedListener("https-with-hostname", "second-example.org", infraCertificateRef),
					servedListener("https-with-wildcard-hostname", "*.wildcard.org", infraCertificateRef),
					servedListener("https-with-hostname-matching-wildcard", "fourth-example.wildcard.org",
						infraCertificateRef),
				)}}
			},
		},
		{
			name:      "HTTPRouteSimpleSameNamespace",
			cluster:   conformanceBase().add(suiteSecrets(), simpleSameNamespace()),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "gateway-conformance-infra-test")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "gateway-conformance-infra-test", 0), anyHost, everything,
						forwardTo(group(1, infraV1...))),
				))}}
			},
		},
	})
}

func TestMarkUnserved(t *testing.T) {
	c := conformanceBase().add(suiteSecrets(), simpleSameNamespace())
	in := c.input("same-namespace")
	source := c.source(infraNS, "gateway-conformance-infra-test", 0)

	t.Run("a rule the caller cannot serve leaves the route with nothing served", func(t *testing.T) {
		out := mustAttach(t, in)
		out.MarkUnserved("http", source, "cannot be expressed")

		requireListeners(t, in, out, []listenerWant{healthy("http", 0)})
		requireRoutes(t, in, out, []routeWant{{
			namespace: infraNS, name: "gateway-conformance-infra-test",
			parents: [][]want{{rejectedRoute(gatewayv1.RouteReasonUnsupportedValue), routeResolved}},
		}})
		requireServed(t, out, &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}})
		message := out.Routes[0].Parents[0].Conditions[0].Message
		if !strings.Contains(message, "Dropped Rule 0 on listener http: cannot be expressed") {
			t.Errorf("Accepted message %q does not say which rule was dropped where", message)
		}
	})

	t.Run("anything else is left alone", func(t *testing.T) {
		out := mustAttach(t, in)
		want := mustAttach(t, in)
		out.MarkUnserved("https", source, "no such listener")
		out.MarkUnserved("http", ir.RuleSource{Namespace: infraNS, Name: "gateway-conformance-infra-test", Index: 1},
			"no such rule")
		out.MarkUnserved("http", ir.RuleSource{Namespace: infraNS, Name: "other", Index: 0}, "no such route")
		requireSameOutput(t, want, out)

		var injected Output
		injected.MarkUnserved("http", source, "an Output Attach did not make")
	})

	t.Run("route statuses the caller reorders or drops do not mislead it", func(t *testing.T) {
		out := mustAttach(t, in)
		out.Routes = nil
		out.MarkUnserved("http", source, "cannot be expressed")
		requireListeners(t, in, out, []listenerWant{healthy("http", 0)})
	})
}

func TestRouteWithoutRules(t *testing.T) {
	// the schema wants a rule, but nothing here may depend on that
	c := conformanceBase().add(suiteSecrets(), route(infraNS, "no-rules", parent("same-namespace")))
	in := c.input("same-namespace")
	out := mustAttach(t, in)
	requireListeners(t, in, out, []listenerWant{healthy("http", 1)})
	requireRoutes(t, in, out, []routeWant{accepted(infraNS, "no-rules")})
}

func TestAttachRefusesInput(t *testing.T) {
	c := conformanceBase().add(suiteSecrets(), simpleSameNamespace())
	valid := func() *Input { return c.input("same-namespace") }

	cases := []struct {
		name  string
		input func() *Input
	}{
		{name: "nothing", input: func() *Input { return nil }},
		{name: "no Gateway", input: func() *Input { in := valid(); in.Gateway = nil; return in }},
		{name: "no controller name", input: func() *Input { in := valid(); in.ControllerName = ""; return in }},
		{name: "a route twice", input: func() *Input {
			in := valid()
			in.Routes = append(in.Routes, simpleSameNamespace())
			return in
		}},
		{name: "a Service twice", input: func() *Input {
			in := valid()
			in.Services = append(in.Services, in.Services[0].DeepCopy())
			return in
		}},
		{name: "a nil Secret", input: func() *Input { in := valid(); in.Secrets = append(in.Secrets, nil); return in }},
		{name: "a nil ReferenceGrant", input: func() *Input {
			in := valid()
			in.ReferenceGrants = append(in.ReferenceGrants, nil)
			return in
		}},
		{name: "a nil EndpointSlice", input: func() *Input {
			in := valid()
			in.EndpointSlices = append(in.EndpointSlices, nil)
			return in
		}},
	}
	for _, current := range cases {
		t.Run(current.name, func(t *testing.T) {
			if out, err := Attach(current.input()); err == nil {
				t.Errorf("Attach() = %v, want an error", out)
			}
		})
	}
}

// the conditions this package writes leave lastTransitionTime to the
// reconciler, which meta.SetStatusCondition stamps
func TestConditionsCarryNoTransitionTime(t *testing.T) {
	out := mustAttach(t, conformanceBase().add(suiteSecrets(), simpleSameNamespace()).input("same-namespace"))
	conditions := append([]metav1.Condition{}, out.Conditions...)
	for _, listenerStatus := range out.Listeners {
		conditions = append(conditions, listenerStatus.Conditions...)
	}
	for _, parentStatus := range out.Routes[0].Parents {
		conditions = append(conditions, parentStatus.Conditions...)
	}
	for _, condition := range conditions {
		if !condition.LastTransitionTime.IsZero() {
			t.Errorf("%s has lastTransitionTime %s", condition.Type, condition.LastTransitionTime)
		}
	}
}

// TestOrderIndependence attaches every route of the conformance scenarios
// that name the same-namespace Gateway at once, from many orderings, and
// reports rules unserved in either order.
func TestOrderIndependence(t *testing.T) {
	const reorderings = 200

	c := conformanceBase().add(suiteSecrets(), wrongGrants(), simpleSameNamespace())
	for _, other := range []*cluster{multipleGateways(), serviceTypes(true)} {
		for _, object := range other.routes {
			c.add(object)
		}
		for _, object := range other.services {
			c.add(object)
		}
		for _, object := range other.endpointSlices {
			c.add(object)
		}
	}
	c.add(
		route(infraNS, "matching", parent("same-namespace"),
			rule(match(prefix("/")), match(header("version", "one")), backend("infra-backend-v1", 8080)),
			rule(match(prefix("/v2")), match(header("version", "two")), backend("infra-backend-v2", 8080))),
		route(infraNS, "invalid-reference-grant", parent("same-namespace"),
			rule(match(prefix("/v2")), backend("app-backend-v2", 8080, gatewayv1.Namespace(appNS))),
			rule(backend("app-backend-v1", 8080, gatewayv1.Namespace(appNS)))),
		grant(appNS, "invalid-reference-grant",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Service", "app-backend-v1")),
	)
	// routes created in the same second fall back to namespace and name
	for _, object := range c.routes {
		object.CreationTimestamp = metav1.NewTime(epoch)
	}

	in := c.input("same-namespace")
	out := mustAttach(t, in)
	requireOrderFree(t, in, out, reorderings)
	if got := len(out.Routes); got != 6 {
		t.Fatalf("%d routes attached, want 6", got)
	}

	first, second := c.source(infraNS, "matching", 1), c.source(infraNS, "service-types", 0)
	forwards, backwards := mustAttach(t, in), mustAttach(t, in)
	forwards.MarkUnserved("http", first, "one")
	forwards.MarkUnserved("http", second, "two")
	backwards.MarkUnserved("http", second, "two")
	backwards.MarkUnserved("http", first, "one")
	requireSameOutput(t, forwards, backwards)
}
