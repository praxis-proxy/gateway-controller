package attach

import (
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// serviceTypes transcribes tests/httproute-service-types.yaml: two
// Services whose EndpointSlices the test writes by hand, and a headless
// Service whose slice the EndpointSlice controller writes. Until the test
// writes them, the hand-written slices have no endpoints.
func serviceTypes(written bool) *cluster {
	firstPort := corev1.ServicePort{Name: "first-port", Protocol: corev1.ProtocolTCP, Port: 8080}
	slicePorts := []discoveryv1.EndpointPort{endpointPort("first-port", 3000)}
	var addresses []string
	if written {
		addresses = infraV1
	}

	headless := service(infraNS, "headless", firstPort)
	headless.Spec.ClusterIP = corev1.ClusterIPNone
	headless.Spec.Selector = map[string]string{"app": "infra-backend-v1"}
	manual := service(infraNS, "manual-endpointslices", firstPort)
	manual.Spec.Selector = nil
	headlessManual := service(infraNS, "headless-manual-endpointslices", firstPort)
	headlessManual.Spec.ClusterIP = corev1.ClusterIPNone
	headlessManual.Spec.Selector = nil

	return conformanceBase().add(suiteSecrets(),
		route(infraNS, "service-types", parent("same-namespace"),
			rule(match(exact("/manual-endpointslices")), backend("manual-endpointslices", 8080)),
			rule(match(exact("/headless")), backend("headless", 8080)),
			rule(match(exact("/headless-manual-endpointslices")), backend("headless-manual-endpointslices", 8080))),
		manual, headless, headlessManual,
		endpointSlice(infraNS, "manual-endpointslices", discoveryv1.AddressTypeIPv4, slicePorts, addresses...),
		endpointSlice(infraNS, "manual-endpointslices", discoveryv1.AddressTypeIPv6, slicePorts),
		endpointSlice(infraNS, "headless", discoveryv1.AddressTypeIPv4, slicePorts, infraV1...),
		endpointSlice(infraNS, "headless-manual-endpointslices", discoveryv1.AddressTypeIPv4, slicePorts, addresses...),
		endpointSlice(infraNS, "headless-manual-endpointslices", discoveryv1.AddressTypeIPv6, slicePorts),
	)
}

// wrongGrants are the ReferenceGrants of the invalid-reference-grant tests,
// none of which lets an HTTPRoute in the infra namespace refer to
// web-backend.
func wrongGrants() []any {
	return []any{
		grant(infraNS, "reference-grant-wrong-namespace",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Service", "web-backend")),
		grant(webNS, "reference-grant-wrong-from-group",
			grantFrom("not-the-group-youre-looking-for", "HTTPRoute", infraNS), grantTo("", "Service", "web-backend")),
		grant(webNS, "reference-grant-wrong-from-kind",
			grantFrom(gatewayv1.GroupName, "Gateway", infraNS), grantTo("", "Service", "web-backend")),
		grant(webNS, "reference-grant-wrong-from-namespace",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", "not-the-namespace-youre-looking-for"),
			grantTo("", "Service", "web-backend")),
		grant(webNS, "reference-grant-wrong-to-group",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS),
			grantTo("not-the-group-youre-looking-for", "Service", "web-backend")),
		grant(webNS, "reference-grant-wrong-to-kind",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Secret", "web-backend")),
		grant(webNS, "reference-grant-wrong-to-name",
			grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS),
			grantTo("", "Secret", "not-the-service-youre-looking-for")),
	}
}

// oneRule is the intermediate form of the same-namespace Gateway serving
// one rule of one route.
func oneRule(c *cluster, name string, backend ir.Backend) *ir.Gateway {
	return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
		servedRule(c.source(infraNS, name, 0), anyHost, everything, backend)))}}
}

func TestBackendConformance(t *testing.T) {
	referenceGrant := grant(webNS, "reference-grant",
		grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Service", "web-backend"))
	referenceGrantRoute := route(infraNS, "reference-grant", parent("same-namespace"),
		rule(backend("web-backend", 8080, gatewayv1.Namespace(webNS))))

	run(t, []scenario{
		{
			name: "HTTPRouteInvalidBackendRefUnknownKind",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "invalid-backend-ref-unknown-kind",
				parent("same-namespace"), rule(backend("infra-backend-v1", 8080,
					gatewayv1.Group("unknownkind.example.com"), gatewayv1.Kind("NonExistent"))))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "invalid-backend-ref-unknown-kind", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonInvalidKind),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "invalid-backend-ref-unknown-kind", answering(http.StatusInternalServerError))
			},
		},
		{
			name: "HTTPRouteInvalidCrossNamespaceBackendRef",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "invalid-cross-namespace-backend-ref",
				parent("same-namespace"), rule(backend("web-backend", 8080, gatewayv1.Namespace(webNS))))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "invalid-cross-namespace-backend-ref", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonRefNotPermitted),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "invalid-cross-namespace-backend-ref", answering(http.StatusInternalServerError))
			},
		},
		{
			name: "HTTPRouteInvalidNonExistentBackendRef",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "invalid-nonexistent-backend-ref",
				parent("same-namespace"), rule(backend("nonexistent", 8080, gatewayv1.Namespace(infraNS))))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "invalid-nonexistent-backend-ref", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonBackendNotFound),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "invalid-nonexistent-backend-ref", answering(http.StatusInternalServerError))
			},
		},
		{
			name:      "HTTPRouteInvalidReferenceGrant",
			cluster:   conformanceBase().add(suiteSecrets(), wrongGrants(), referenceGrantRoute.DeepCopy()),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "reference-grant", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonRefNotPermitted),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "reference-grant", answering(http.StatusInternalServerError))
			},
		},
		{
			name: "HTTPRouteNoBackendRefs",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "omitted-backendrefs", parent("same-namespace"),
				rule(match(exact("/omitted-no-forward"))),
				rule(match(exact("/empty-no-forward"))),
				rule(match(prefix("/")), backend("infra-backend-v1", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "omitted-backendrefs")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "omitted-backendrefs", 0), anyHost,
						[]ir.Match{matchExact("/omitted-no-forward")}, answering(http.StatusInternalServerError)),
					servedRule(c.source(infraNS, "omitted-backendrefs", 1), anyHost,
						[]ir.Match{matchExact("/empty-no-forward")}, answering(http.StatusInternalServerError)),
					servedRule(c.source(infraNS, "omitted-backendrefs", 2), anyHost, everything,
						forwardTo(group(1, infraV1...))),
				))}}
			},
		},
		{
			name: "HTTPRoutePartiallyInvalidViaInvalidReferenceGrant",
			cluster: conformanceBase().add(suiteSecrets(),
				grant(appNS, "invalid-reference-grant",
					grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Service", "app-backend-v1")),
				route(infraNS, "invalid-reference-grant", parent("same-namespace"),
					rule(match(prefix("/v2")), backend("app-backend-v2", 8080, gatewayv1.Namespace(appNS))),
					rule(backend("app-backend-v1", 8080, gatewayv1.Namespace(appNS))))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "invalid-reference-grant", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonRefNotPermitted),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "invalid-reference-grant", 0), anyHost,
						[]ir.Match{matchPrefix("/v2")}, answering(http.StatusInternalServerError)),
					servedRule(c.source(infraNS, "invalid-reference-grant", 1), anyHost, everything,
						forwardTo(group(1, appV1...))),
				))}}
			},
		},
		{
			name:      "HTTPRouteReferenceGrant/with the grant",
			cluster:   conformanceBase().add(suiteSecrets(), referenceGrant, referenceGrantRoute.DeepCopy()),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "reference-grant")},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "reference-grant", forwardTo(group(1, web...)))
			},
		},
		{
			name:      "HTTPRouteReferenceGrant/once the grant is deleted",
			cluster:   conformanceBase().add(suiteSecrets(), referenceGrantRoute.DeepCopy()),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes: []routeWant{{namespace: infraNS, name: "reference-grant", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonRefNotPermitted),
			}}}},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "reference-grant", answering(http.StatusInternalServerError))
			},
		},
		{
			name: "HTTPRouteRuleOrder",
			cluster: conformanceBase().add(suiteSecrets(),
				route(infraNS, "rule-order", parent("same-namespace"),
					rule(match(exact("/rule-order"), header("x-version", "one"), header("x-color", "blue")),
						backend("infra-backend-v1", 8080)),
					rule(match(exact("/rule-order"), header("x-color", "blue"), header("x-version", "one")),
						backend("infra-backend-v2", 8080))),
				route(infraNS, "rule-order-invalid-backend", parent("same-namespace"),
					rule(match(exact("/rule-order-invalid-backend")), backend("nonexistent", 8080)),
					rule(match(exact("/rule-order-invalid-backend")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 2)},
			routes: []routeWant{
				accepted(infraNS, "rule-order"),
				{namespace: infraNS, name: "rule-order-invalid-backend", parents: [][]want{{
					routeAccepted, unresolvedRoute(gatewayv1.RouteReasonBackendNotFound),
				}}},
			},
			served: func(c *cluster) *ir.Gateway {
				version, color := ir.HeaderMatch{Name: "x-version", Value: "one"}, ir.HeaderMatch{Name: "x-color", Value: "blue"}
				invalid := []ir.Match{matchExact("/rule-order-invalid-backend")}
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "rule-order", 0), anyHost,
						[]ir.Match{matchExact("/rule-order", version, color)}, forwardTo(group(1, infraV1...))),
					servedRule(c.source(infraNS, "rule-order", 1), anyHost,
						[]ir.Match{matchExact("/rule-order", color, version)}, forwardTo(group(1, infraV2...))),
					servedRule(c.source(infraNS, "rule-order-invalid-backend", 0), anyHost, invalid,
						answering(http.StatusInternalServerError)),
					servedRule(c.source(infraNS, "rule-order-invalid-backend", 1), anyHost, invalid,
						forwardTo(group(1, infraV2...))),
				))}}
			},
		},
		{
			// what the suite asserts before it writes the hand-written
			// slices: references that resolve, to Services without ready
			// endpoints
			name:      "HTTPRouteServiceTypes/before the slices are written",
			cluster:   serviceTypes(false),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "service-types")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "service-types", 0), anyHost,
						[]ir.Match{matchExact("/manual-endpointslices")}, answering(http.StatusServiceUnavailable)),
					servedRule(c.source(infraNS, "service-types", 1), anyHost,
						[]ir.Match{matchExact("/headless")}, forwardTo(group(1, infraV1...))),
					servedRule(c.source(infraNS, "service-types", 2), anyHost,
						[]ir.Match{matchExact("/headless-manual-endpointslices")}, answering(http.StatusServiceUnavailable)),
				))}}
			},
		},
		{
			name:      "HTTPRouteServiceTypes/once the slices are written",
			cluster:   serviceTypes(true),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "service-types")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil,
					servedRule(c.source(infraNS, "service-types", 0), anyHost,
						[]ir.Match{matchExact("/manual-endpointslices")}, forwardTo(group(1, infraV1...))),
					servedRule(c.source(infraNS, "service-types", 1), anyHost,
						[]ir.Match{matchExact("/headless")}, forwardTo(group(1, infraV1...))),
					servedRule(c.source(infraNS, "service-types", 2), anyHost,
						[]ir.Match{matchExact("/headless-manual-endpointslices")}, forwardTo(group(1, infraV1...))),
				))}}
			},
		},
		{
			name: "HTTPRouteWeight",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "weighted-backends", parent("same-namespace"),
				rule(backend("infra-backend-v1", 8080, weight(70)), backend("infra-backend-v2", 8080, weight(30)),
					backend("infra-backend-v3", 8080, weight(0))))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "weighted-backends")},
			served: func(c *cluster) *ir.Gateway {
				return oneRule(c, "weighted-backends", forwardTo(group(70, infraV1...), group(30, infraV2...)))
			},
		},
	})
}
