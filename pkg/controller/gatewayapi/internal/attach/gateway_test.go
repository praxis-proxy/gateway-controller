package attach

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// bumped is a Gateway after its listeners were patched.
func bumped(original *gatewayv1.Gateway, listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	changed := original.DeepCopy()
	changed.Generation++
	changed.Spec.Listeners = listeners
	return changed
}

// withoutRouteKinds is a listener that takes no route kind it names.
func withoutRouteKinds(name string, conditions ...want) listenerWant {
	return listenerWant{name: name, kinds: []gatewayv1.RouteGroupKind{}, conditions: conditions}
}

// secretGateway is a Gateway of the gateway-secret-* tests: one HTTPS
// listener taking routes from all namespaces, with the certificate in the
// web backend namespace.
func secretGateway(name string, listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return gateway(name, append([]gatewayv1.Listener{
		listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromAll,
			certificateRef(webCertificate, webNS)),
	}, listeners...)...)
}

func TestGatewayConformance(t *testing.T) {
	webCertificateRef := &ir.SecretRef{Namespace: webNS, Name: webCertificate}
	addListener := gateway("gateway-add-listener",
		listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.Hostname("secure.test.com"),
			gatewayv1.NamespacesFromAll, certificateRef(infraCertificate, infraNS)))
	removeListener := gateway("gateway-remove-listener",
		listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.Hostname("secure.test.com"),
			gatewayv1.NamespacesFromAll, certificateRef(infraCertificate, infraNS)),
		listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromAll))
	generationBump := gateway("gateway-observed-generation-bump",
		listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("bar.com"), gatewayv1.NamespacesFromAll))
	longName := "gateway-name-maximum-length-" + strings.Repeat("a", 253-len("gateway-name-maximum-length-"))
	selectInfra := &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: infraNS}}

	run(t, []scenario{
		{
			name: "GatewayListenerUnsupportedProtocol/no listener accepted",
			cluster: conformanceBase().add(suiteSecrets(), gateway("gateway-only-unsupported-protocols",
				listener("invalid", "INVALID", 1111))),
			gateway:  "gateway-only-unsupported-protocols",
			accepted: fails(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{withoutRouteKinds("invalid",
				refusedListener(gatewayv1.ListenerReasonUnsupportedProtocol), listenerResolved, notConflicted)},
			served: nothingServed,
		},
		{
			name: "GatewayListenerUnsupportedProtocol/one listener accepted",
			cluster: conformanceBase().add(suiteSecrets(), gateway("gateway-supported-and-unsupported-protocols",
				listener("http", gatewayv1.HTTPProtocolType, 80),
				listener("invalid", "INVALID", 1111))),
			gateway:  "gateway-supported-and-unsupported-protocols",
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				healthy("http", 0),
				withoutRouteKinds("invalid",
					refusedListener(gatewayv1.ListenerReasonUnsupportedProtocol), listenerResolved, notConflicted),
			},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name: "GatewayInvalidRouteKind/only an invalid kind",
			cluster: conformanceBase().add(suiteSecrets(), gateway("gateway-only-invalid-route-kind",
				listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromAll, routeKind("InvalidRoute")))),
			gateway:  "gateway-only-invalid-route-kind",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{withoutRouteKinds("http",
				listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidRouteKinds), notConflicted)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name: "GatewayInvalidRouteKind/an invalid kind beside HTTPRoute",
			cluster: conformanceBase().add(suiteSecrets(), gateway("gateway-supported-and-invalid-route-kind",
				listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromAll,
					routeKind("InvalidRoute"), routeKind("HTTPRoute")))),
			gateway:  "gateway-supported-and-invalid-route-kind",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{{
				name: "http", kinds: httpRouteKinds,
				conditions: []want{
					listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidRouteKinds), notConflicted,
				},
			}},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		invalidCertificate("GatewayInvalidTLSConfiguration/a Secret that does not exist",
			certificateRef("nonexistent-certificate", "")),
		invalidCertificate("GatewayInvalidTLSConfiguration/an unsupported group", gatewayv1.SecretObjectReference{
			Group: new(gatewayv1.Group("wrong.group.company.io")), Kind: new(gatewayv1.Kind("Secret")),
			Name: infraCertificate,
		}),
		invalidCertificate("GatewayInvalidTLSConfiguration/an unsupported kind", gatewayv1.SecretObjectReference{
			Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("WrongKind")), Name: infraCertificate,
		}),
		invalidCertificate("GatewayInvalidTLSConfiguration/a malformed Secret", certificateRef("malformed-certificate", "")),
		{
			name:      "GatewayModifyListeners/before a listener is added",
			cluster:   conformanceBase().add(suiteSecrets(), addListener, modifiedListenersRoute("http-route-1", addListener)),
			gateway:   "gateway-add-listener",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("https", 1)},
			routes:    []routeWant{accepted(infraNS, "http-route-1")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(443, ir.ProtocolHTTPS,
					servedListener("https", "secure.test.com", infraCertificateRef, servedRule(
						c.source(infraNS, "http-route-1", 0), []string{"secure.test.com"}, everything,
						forwardTo(group(1, infraV1...)))),
				)}}
			},
		},
		{
			name: "GatewayModifyListeners/after a listener is added",
			cluster: conformanceBase().add(suiteSecrets(), modifiedListenersRoute("http-route-1", addListener),
				bumped(addListener, addListener.Spec.Listeners[0], listener("http", gatewayv1.HTTPProtocolType, 80,
					gatewayv1.Hostname("data.test.com"), gatewayv1.NamespacesFromAll))),
			gateway:   "gateway-add-listener",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("https", 1), healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "http-route-1")},
			served: func(c *cluster) *ir.Gateway {
				source := c.source(infraNS, "http-route-1", 0)
				return &ir.Gateway{Ports: []ir.Port{
					port(80, ir.ProtocolHTTP, servedListener("http", "data.test.com", nil, servedRule(
						source, []string{"data.test.com"}, everything, forwardTo(group(1, infraV1...))))),
					port(443, ir.ProtocolHTTPS, servedListener("https", "secure.test.com", infraCertificateRef, servedRule(
						source, []string{"secure.test.com"}, everything, forwardTo(group(1, infraV1...))))),
				}}
			},
		},
		{
			name: "GatewayModifyListeners/after a listener is removed",
			cluster: conformanceBase().add(suiteSecrets(), modifiedListenersRoute("http-route-2", removeListener),
				bumped(removeListener, removeListener.Spec.Listeners[1])),
			gateway:   "gateway-remove-listener",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "http-route-2")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil, servedRule(
					c.source(infraNS, "http-route-2", 0), anyHost, everything, forwardTo(group(1, infraV1...)))))}}
			},
		},
		{
			name: "GatewayNameMaximumLength",
			cluster: conformanceBase().add(suiteSecrets(), gateway(longName,
				listener("http", gatewayv1.HTTPProtocolType, 80))),
			gateway:   longName,
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name: "GatewayObservedGenerationBump/after a listener is added",
			cluster: conformanceBase().add(suiteSecrets(), bumped(generationBump, generationBump.Spec.Listeners[0],
				listener("alternate", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("foo.com"),
					gatewayv1.NamespacesFromAll))),
			gateway:   "gateway-observed-generation-bump",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0), healthy("alternate", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP,
					servedListener("http", "bar.com", nil), servedListener("alternate", "foo.com", nil))}}
			},
		},
		{
			// what this package reports is only ever its own condition
			// types; merging them beside others' is the reconciler's
			name: "GatewayPreserveForeignConditions/after the generation bump",
			cluster: conformanceBase().add(suiteSecrets(), bumped(gateway("gateway-preserve-foreign-conditions"),
				listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromSame,
					gatewayv1.Hostname("second.example.com")))),
			gateway:   "gateway-preserve-foreign-conditions",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP,
					servedListener("http", "second.example.com", nil))}}
			},
		},
		{
			name: "GatewaySecretInvalidReferenceGrant",
			cluster: conformanceBase().add(suiteSecrets(), secretGateway("gateway-secret-invalid-reference-grant"),
				grant(appNS, "reference-grant-wrong-namespace",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS), grantTo("", "Secret", webCertificate)),
				grant(webNS, "reference-grant-wrong-from-group",
					grantFrom("not-the-group-youre-looking-for", "Gateway", infraNS), grantTo("", "Secret", webCertificate)),
				grant(webNS, "reference-grant-wrong-from-kind",
					grantFrom(gatewayv1.GroupName, "HTTPRoute", infraNS), grantTo("", "Secret", webCertificate)),
				grant(webNS, "reference-grant-wrong-from-namespace",
					grantFrom(gatewayv1.GroupName, "Gateway", "not-the-namespace-youre-looking-for"),
					grantTo("", "Secret", webCertificate)),
				grant(webNS, "reference-grant-wrong-to-group",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS),
					grantTo("not-the-group-youre-looking-for", "Secret", "not-the-certificate-youre-looking-for")),
				grant(webNS, "reference-grant-wrong-to-kind",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS), grantTo("", "Service", webCertificate)),
				grant(webNS, "reference-grant-wrong-to-name",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS),
					grantTo("", "Secret", "not-the-certificate-youre-looking-for"))),
			gateway:  "gateway-secret-invalid-reference-grant",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{{
				name: "https", kinds: httpRouteKinds,
				conditions: []want{
					listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonRefNotPermitted), notConflicted,
				},
			}},
			served: nothingServed,
		},
		{
			name: "GatewaySecretMissingReferenceGrant",
			cluster: conformanceBase().add(suiteSecrets(), secretGateway("gateway-secret-missing-reference-grant",
				listener("https-nonexistent-secret", gatewayv1.HTTPSProtocolType, 443,
					gatewayv1.Hostname("nonexistent.example.com"), gatewayv1.NamespacesFromAll,
					certificateRef("nonexistent-certificate", webNS)))),
			gateway:  "gateway-secret-missing-reference-grant",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{
				{name: "https", kinds: httpRouteKinds, conditions: []want{
					listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonRefNotPermitted), notConflicted, overlapping,
				}},
				{name: "https-nonexistent-secret", kinds: httpRouteKinds, conditions: []want{
					listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonRefNotPermitted), notConflicted, overlapping,
				}},
			},
			served: nothingServed,
		},
		{
			name: "GatewaySecretReferenceGrantAllInNamespace",
			cluster: conformanceBase().add(suiteSecrets(), secretGateway("gateway-secret-reference-grant-all-in-namespace"),
				grant(webNS, "reference-grant-all-in-namespace",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS), grantTo("", "Secret", ""))),
			gateway:   "gateway-secret-reference-grant-all-in-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("https", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(443, ir.ProtocolHTTPS,
					servedListener("https", "", webCertificateRef))}}
			},
		},
		{
			name: "GatewaySecretReferenceGrantSpecific",
			cluster: conformanceBase().add(suiteSecrets(), secretGateway("gateway-secret-reference-grant-specific"),
				grant(webNS, "reference-grant-specific",
					grantFrom(gatewayv1.GroupName, "Gateway", infraNS), grantTo("", "Secret", webCertificate))),
			gateway:   "gateway-secret-reference-grant-specific",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("https", 0)},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(443, ir.ProtocolHTTPS,
					servedListener("https", "", webCertificateRef))}}
			},
		},
		{
			name: "GatewayWithAttachedRoutes/one route",
			cluster: conformanceBase().add(suiteSecrets(),
				gateway("gateway-with-one-attached-route",
					listener("http", gatewayv1.HTTPProtocolType, 80, routeKind("HTTPRoute"), selectInfra)),
				route(infraNS, "http-route-1", parent("gateway-with-one-attached-route", gatewayv1.Namespace(infraNS)),
					rule(backend("infra-backend-v1", 8080)))),
			gateway:   "gateway-with-one-attached-route",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "http-route-1")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil, servedRule(
					c.source(infraNS, "http-route-1", 0), anyHost, everything, forwardTo(group(1, infraV1...)))))}}
			},
		},
		{
			name: "GatewayWithAttachedRoutes/two routes and one not accepted",
			cluster: conformanceBase().add(suiteSecrets(),
				gateway("gateway-with-two-attached-routes", listener("http", gatewayv1.HTTPProtocolType, 80,
					gatewayv1.Hostname("foo.example.com"), routeKind("HTTPRoute"), selectInfra)),
				route(infraNS, "http-route-2", parent("gateway-with-two-attached-routes", gatewayv1.Namespace(infraNS)),
					rule(backend("infra-backend-v1", 8080))),
				route(infraNS, "http-route-3", parent("gateway-with-two-attached-routes", gatewayv1.Namespace(infraNS)),
					rule(backend("infra-backend-v1", 8080))),
				route(infraNS, "http-route-not-accepted", gatewayv1.Hostname("not-accepted.test.com"),
					parent("gateway-with-two-attached-routes", gatewayv1.Namespace(infraNS)),
					rule(backend("infra-backend-v1", 8080)))),
			gateway:   "gateway-with-two-attached-routes",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 2)},
			routes: []routeWant{
				accepted(infraNS, "http-route-2"),
				accepted(infraNS, "http-route-3"),
				{namespace: infraNS, name: "http-route-not-accepted", parents: [][]want{{
					rejectedRoute(gatewayv1.RouteReasonNoMatchingListenerHostname), routeResolved,
				}}},
			},
			served: func(c *cluster) *ir.Gateway {
				fooExample := []string{"foo.example.com"}
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "foo.example.com", nil,
					servedRule(c.source(infraNS, "http-route-2", 0), fooExample, everything, forwardTo(group(1, infraV1...))),
					servedRule(c.source(infraNS, "http-route-3", 0), fooExample, everything, forwardTo(group(1, infraV1...))),
				))}}
			},
		},
		{
			// attachment does not wait on the listener: the route is
			// accepted and counted although nothing is served
			name: "GatewayWithAttachedRoutes/an unresolved route on an unresolved listener",
			cluster: conformanceBase().add(suiteSecrets(),
				gateway("unresolved-gateway-with-one-attached-unresolved-route",
					listener("tls", gatewayv1.HTTPSProtocolType, 443, routeKind("HTTPRoute"), selectInfra,
						certificateRef("does-not-exist", ""))),
				route(infraNS, "http-route-4", parent("unresolved-gateway-with-one-attached-unresolved-route",
					gatewayv1.Namespace(infraNS), gatewayv1.SectionName("tls")),
					rule(backend("does-not-exist", 8080)))),
			gateway:  "unresolved-gateway-with-one-attached-unresolved-route",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{{
				name: "tls", kinds: httpRouteKinds, attached: 1,
				conditions: []want{
					listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef), notConflicted,
				},
			}},
			routes: []routeWant{{namespace: infraNS, name: "http-route-4", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonBackendNotFound),
			}}}},
			served: nothingServed,
		},
	})
}

// invalidCertificate is a gateway-invalid-tls-configuration Gateway, with
// the malformed Secret that test creates.
func invalidCertificate(name string, ref gatewayv1.SecretObjectReference) scenario {
	return scenario{
		name: name,
		cluster: conformanceBase().add(suiteSecrets(), malformedSecret(), gateway("gateway-certificate",
			listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromAll, ref))),
		gateway:  "gateway-certificate",
		accepted: gatewayAcceptedWant,
		listeners: []listenerWant{{
			name: "https", kinds: httpRouteKinds,
			conditions: []want{
				listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef), notConflicted,
			},
		}},
		served: nothingServed,
	}
}

// malformedSecret holds "Hello world" for both certificate and key.
func malformedSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: infraNS, Name: "malformed-certificate"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("Hello world\n"),
			corev1.TLSPrivateKeyKey: []byte("Hello world\n"),
		},
	}
}

// modifiedListenersRoute is a route of gateway-modify-listeners.yaml.
func modifiedListenersRoute(name string, parentGateway *gatewayv1.Gateway) *gatewayv1.HTTPRoute {
	return route(infraNS, name, parent(parentGateway.Name, gatewayv1.Namespace(infraNS)),
		rule(backend("infra-backend-v1", 8080)))
}
