package attach

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func policy(name string) *praxisv1alpha1.Policy {
	return &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: infraNS, Name: name}}
}

// runs is a request filter that names a Policy
func runs(name string) ListenerFilter {
	return extension(praxisv1alpha1.Group, praxisv1alpha1.PolicyKind, name)
}

func extension(group, kind, name string) ListenerFilter {
	return ListenerFilter{Type: "ExtensionRef", ExtensionRef: &gatewayv1.LocalObjectReference{
		Group: gatewayv1.Group(group), Kind: gatewayv1.Kind(kind), Name: gatewayv1.ObjectName(name),
	}}
}

func externalAuth() ListenerFilter {
	return ListenerFilter{Type: "ExternalAuth", ExternalAuth: map[string]any{
		"protocol": "HTTP", "backendRef": map[string]any{"name": "auth", "port": int64(8080)},
	}}
}

// asked is the request filters one listener asks for
type asked struct {
	listener gatewayv1.SectionName
	filters  []ListenerFilter
}

func on(listener string, filters ...ListenerFilter) asked {
	return asked{listener: gatewayv1.SectionName(listener), filters: filters}
}

func filtersOn(listeners ...asked) map[gatewayv1.SectionName][]ListenerFilter {
	filters := map[gatewayv1.SectionName][]ListenerFilter{}
	for _, each := range listeners {
		filters[each.listener] = each.filters
	}
	return filters
}

// guarded is a port and the policies every request to it passes
func guarded(served ir.Port, policies ...string) ir.Port {
	served.Policies = policies
	return served
}

// withholding is a port and the listeners on it that are not served and keep
// their hostname, each as name then hostname
func withholding(served ir.Port, pairs ...string) ir.Port {
	for at := 0; at+1 < len(pairs); at += 2 {
		served.Withheld = append(served.Withheld, ir.Withheld{Name: pairs[at], Hostname: pairs[at+1]})
	}
	return served
}

var (
	unresolvedFilter = unresolvedListener(ReasonInvalidListenerFilterRef)
	unsupportedValue = refusedListener(gatewayv1.ListenerReasonUnsupportedValue)
)

// unserved is a listener that takes routes and is refused or unresolved
func unserved(name string, attached int32, conditions ...want) listenerWant {
	return listenerWant{name: name, kinds: httpRouteKinds, attached: attached, conditions: conditions}
}

func TestListenerRequestFilters(t *testing.T) {
	t.Parallel()

	web := func(name string, parts ...any) gatewayv1.Listener {
		return listener(name, gatewayv1.HTTPProtocolType, 80, append([]any{gatewayv1.NamespacesFromSame}, parts...)...)
	}
	routed := func(gatewayName string, sections ...string) *gatewayv1.HTTPRoute {
		parents := make([]any, 0, len(sections)+1)
		for _, section := range sections {
			parents = append(parents, parent(gatewayName, gatewayv1.SectionName(section)))
		}
		return route(infraNS, "site", append(parents, rule(backend("infra-backend-v1", 8080)))...)
	}
	siteOn := func(c *cluster, name, hostname string) ir.Listener {
		hosts := anyHost
		if hostname != "" {
			hosts = []string{hostname}
		}
		return servedListener(name, hostname, nil,
			servedRule(c.source(infraNS, "site", 0), hosts, everything, forwardTo(group(1, infraV1...))))
	}

	run(t, []scenario{
		{
			name: "the policies a listener names guard its port, in the order given",
			cluster: conformanceBase().add(policy("keys"), policy("limits"),
				gateway("guarded", web("http")), routed("guarded", "http")),
			gateway:   "guarded",
			filters:   filtersOn(on("http", runs("limits"), runs("keys"), runs("limits"))),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{
					guarded(port(80, ir.ProtocolHTTP, siteOn(c, "http", "")), "limits", "keys", "limits"),
				}}
			},
		},
		{
			name: "listeners that share a port and ask for the same policies are all served",
			cluster: conformanceBase().add(policy("keys"),
				gateway("guarded", web("a", gatewayv1.Hostname("a.example.com")), web("b", gatewayv1.Hostname("b.example.com"))),
				routed("guarded", "a", "b")),
			gateway:   "guarded",
			filters:   filtersOn(on("a", runs("keys")), on("b", runs("keys"))),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("a", 1), healthy("b", 1)},
			routes:    []routeWant{{namespace: infraNS, name: "site", parents: [][]want{{routeAccepted, routeResolved}, {routeAccepted, routeResolved}}}},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{guarded(port(80, ir.ProtocolHTTP,
					siteOn(c, "a", "a.example.com"), siteOn(c, "b", "b.example.com")), "keys")}}
			},
		},
		{
			// what guards a port guards every request to it, so the listener
			// that asks is left out rather than have its policy forced on
			// the other or dropped
			name: "a listener that asks for policies another on its port does not is not served",
			cluster: conformanceBase().add(policy("keys"),
				gateway("split", web("guarded", gatewayv1.Hostname("a.example.com")), web("open")),
				routed("split", "guarded", "open")),
			gateway:  "split",
			filters:  filtersOn(on("guarded", runs("keys"))),
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				unserved("guarded", 1, unsupportedValue, listenerResolved, notConflicted),
				healthy("open", 1),
			},
			// attachment does not wait on the listener
			routes: []routeWant{{namespace: infraNS, name: "site", parents: [][]want{
				{routeAccepted, routeResolved}, {routeAccepted, routeResolved},
			}}},
			// and what is its is not handed to the listener beside it
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{
					withholding(port(80, ir.ProtocolHTTP, siteOn(c, "open", "")), "guarded", "a.example.com"),
				}}
			},
		},
		{
			name: "listeners of one port that ask for different policies are none of them served",
			cluster: conformanceBase().add(policy("keys"), policy("limits"),
				gateway("split", web("a", gatewayv1.Hostname("a.example.com")), web("b", gatewayv1.Hostname("b.example.com")),
					listener("other", gatewayv1.HTTPProtocolType, 8080, gatewayv1.NamespacesFromSame)),
				routed("split", "other")),
			gateway:  "split",
			filters:  filtersOn(on("a", runs("keys")), on("b", runs("keys"), runs("limits")), on("other", runs("limits"))),
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				unserved("a", 0, unsupportedValue, listenerResolved, notConflicted),
				unserved("b", 0, unsupportedValue, listenerResolved, notConflicted),
				healthy("other", 1),
			},
			routes: []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{guarded(port(8080, ir.ProtocolHTTP, siteOn(c, "other", "")), "limits")}}
			},
		},
		{
			// requests would pass without it, so nothing is served
			name: "a listener whose policy does not exist is not served",
			cluster: conformanceBase().add(policy("keys"),
				gateway("unguarded", web("http")), routed("unguarded", "http")),
			gateway:   "unguarded",
			filters:   filtersOn(on("http", runs("keys"), runs("gone"))),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{unserved("http", 1, listenerAccepted, unresolvedFilter, notConflicted)},
			routes:    []routeWant{accepted(infraNS, "site")},
			served:    nothingServed,
		},
		{
			name: "a reference to anything but a Policy does not resolve",
			cluster: conformanceBase().add(policy("keys"),
				gateway("unguarded", web("http")), routed("unguarded", "http")),
			gateway:   "unguarded",
			filters:   filtersOn(on("http", extension("example.com", "Policy", "keys"), extension(praxisv1alpha1.Group, "Proxy", "keys"))),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{unserved("http", 1, listenerAccepted, unresolvedFilter, notConflicted)},
			routes:    []routeWant{accepted(infraNS, "site")},
			served:    nothingServed,
		},
		{
			name: "a listener with an ExternalAuth filter is refused",
			cluster: conformanceBase().add(policy("keys"),
				gateway("refused", web("http"), listener("other", gatewayv1.HTTPProtocolType, 8080, gatewayv1.NamespacesFromSame)),
				routed("refused", "http", "other")),
			gateway:  "refused",
			filters:  filtersOn(on("http", runs("keys"), externalAuth())),
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				unserved("http", 1, unsupportedValue, listenerResolved, notConflicted),
				healthy("other", 1),
			},
			// attachment does not wait on the listener
			routes: []routeWant{{namespace: infraNS, name: "site", parents: [][]want{
				{routeAccepted, routeResolved}, {routeAccepted, routeResolved},
			}}},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(8080, ir.ProtocolHTTP, siteOn(c, "other", ""))}}
			},
		},
		{
			// one refused for its own fault asks nothing of the port
			name: "a refused listener's filters do not split its port",
			cluster: conformanceBase().add(policy("keys"),
				gateway("guarded", web("a", gatewayv1.Hostname("a.example.com")), web("b", gatewayv1.Hostname("b.example.com"))),
				routed("guarded", "b")),
			gateway:  "guarded",
			filters:  filtersOn(on("a", externalAuth()), on("b", runs("keys"))),
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				unserved("a", 0, unsupportedValue, listenerResolved, notConflicted),
				healthy("b", 1),
			},
			routes: []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{withholding(
					guarded(port(80, ir.ProtocolHTTP, siteOn(c, "b", "b.example.com")), "keys"), "a", "a.example.com")}}
			},
		},
		{
			// the publisher is asked, and says why
			name: "a listener whose policy cannot be run is not served",
			cluster: conformanceBase().add(policy("keys"), policy("broken"),
				gateway("unguarded", web("http"), listener("other", gatewayv1.HTTPProtocolType, 8080, gatewayv1.NamespacesFromSame)),
				routed("unguarded", "http", "other")),
			gateway:  "unguarded",
			filters:  filtersOn(on("http", runs("keys"), runs("broken")), on("other", runs("keys"))),
			problems: map[string]string{"broken": "its document is not yaml", "unnamed": "nothing names it"},
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{
				unserved("http", 1, listenerAccepted, unresolvedFilter, notConflicted),
				healthy("other", 1),
			},
			routes: []routeWant{{namespace: infraNS, name: "site", parents: [][]want{
				{routeAccepted, routeResolved}, {routeAccepted, routeResolved},
			}}},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{guarded(port(8080, ir.ProtocolHTTP, siteOn(c, "other", "")), "keys")}}
			},
		},
		{
			name: "an https listener is guarded as an http one is",
			cluster: conformanceBase().add(suiteSecrets(), policy("keys"),
				gateway("guarded", listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame,
					certificateRef(infraCertificate, infraNS))),
				routed("guarded", "https")),
			gateway:   "guarded",
			filters:   filtersOn(on("https", runs("keys"))),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("https", 1)},
			routes:    []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				certificate := &ir.SecretRef{Namespace: infraNS, Name: infraCertificate}
				return &ir.Gateway{Ports: []ir.Port{guarded(port(443, ir.ProtocolHTTPS, servedListener("https", "", certificate,
					servedRule(c.source(infraNS, "site", 0), anyHost, everything, forwardTo(group(1, infraV1...))))), "keys")}}
			},
		},
		{
			// what a listener reports does not turn on whether the one it
			// shares the port with has its certificate yet
			name: "a valid listener that is not served splits its port all the same",
			cluster: conformanceBase().add(suiteSecrets(), policy("keys"),
				gateway("split",
					listener("guarded", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame,
						gatewayv1.Hostname("a.example.com"), certificateRef(infraCertificate, infraNS)),
					listener("uncertified", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame,
						gatewayv1.Hostname("b.example.com"), certificateRef("does-not-exist", ""))),
				routed("split", "guarded")),
			gateway:  "split",
			filters:  filtersOn(on("guarded", runs("keys"))),
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				unserved("guarded", 1, unsupportedValue, listenerResolved, notConflicted),
				unserved("uncertified", 0, listenerAccepted,
					unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef), notConflicted),
			},
			routes: []routeWant{accepted(infraNS, "site")},
			served: nothingServed,
		},
		{
			// whatever keeps it from being served: here its certificate
			name: "a guarded listener that is not served keeps its hostname from a wider one",
			cluster: conformanceBase().add(suiteSecrets(), policy("keys"),
				gateway("guarded",
					listener("narrow", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame,
						gatewayv1.Hostname("a.example.com"), certificateRef("does-not-exist", "")),
					listener("wide", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame,
						certificateRef(infraCertificate, infraNS))),
				routed("guarded", "wide")),
			gateway:  "guarded",
			filters:  filtersOn(on("narrow", runs("keys")), on("wide", runs("keys"))),
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{
				unserved("narrow", 0, listenerAccepted,
					unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef), notConflicted, overlapping),
				healthy("wide", 1, overlapping),
			},
			routes: []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				certificate := &ir.SecretRef{Namespace: infraNS, Name: infraCertificate}
				return &ir.Gateway{Ports: []ir.Port{withholding(guarded(port(443, ir.ProtocolHTTPS,
					servedListener("wide", "", certificate,
						servedRule(c.source(infraNS, "site", 0), anyHost, everything, forwardTo(group(1, infraV1...))))),
					"keys"), "narrow", "a.example.com")}}
			},
		},
		{
			name: "an empty list of filters asks for nothing",
			cluster: conformanceBase().add(
				gateway("open", web("http"), web("other", gatewayv1.Hostname("b.example.com"))), routed("open", "http")),
			gateway:   "open",
			filters:   filtersOn(on("http")),
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1), healthy("other", 0)},
			routes:    []routeWant{accepted(infraNS, "site")},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP,
					siteOn(c, "http", ""), servedListener("other", "b.example.com", nil))}}
			},
		},
	})
}

// what a listener reports names the filter by its place in the list, as
// gep-5224 asks
func TestListenerRequestFilterMessages(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		filters  []ListenerFilter
		problems map[string]string
		kind     gatewayv1.ListenerConditionType
		reason   gatewayv1.ListenerConditionReason
		want     string
	}{
		"a policy that does not exist": {
			filters: []ListenerFilter{runs("keys"), runs("gone")},
			kind:    gatewayv1.ListenerConditionResolvedRefs,
			reason:  ReasonInvalidListenerFilterRef,
			want:    "filters.requests[1]: Policy gone does not exist in namespace " + infraNS,
		},
		"another kind": {
			filters: []ListenerFilter{extension("example.com", "Guard", "keys")},
			kind:    gatewayv1.ListenerConditionResolvedRefs,
			reason:  ReasonInvalidListenerFilterRef,
			want:    "filters.requests[0]: example.com/Guard keys is not a filter this Gateway can run: only a praxis.io/Policy is",
		},
		"external auth": {
			filters: []ListenerFilter{runs("keys"), externalAuth()},
			kind:    gatewayv1.ListenerConditionAccepted,
			reason:  gatewayv1.ListenerReasonUnsupportedValue,
			want:    "filters.requests[1]: ExternalAuth request filters are not supported",
		},
		"an unknown type": {
			filters: []ListenerFilter{{Type: "Mirror"}},
			kind:    gatewayv1.ListenerConditionAccepted,
			reason:  gatewayv1.ListenerReasonUnsupportedValue,
			want:    "filters.requests[0]: request filter type Mirror is not supported",
		},
		"a reference left out": {
			filters: []ListenerFilter{{Type: "ExtensionRef"}},
			kind:    gatewayv1.ListenerConditionAccepted,
			reason:  reasonInvalidListenerFilter,
			want:    "filters.requests[0]: an ExtensionRef filter needs extensionRef",
		},
		// the api refuses it, and neither half is run on a guess
		"a reference beside an auth server": {
			filters: []ListenerFilter{{
				Type: "ExtensionRef", ExtensionRef: runs("keys").ExtensionRef, ExternalAuth: externalAuth().ExternalAuth,
			}},
			kind:   gatewayv1.ListenerConditionAccepted,
			reason: reasonInvalidListenerFilter,
			want:   "filters.requests[0]: an ExtensionRef filter may not set externalAuth",
		},
		"more than the api allows": {
			filters: slicesRepeat(runs("keys"), 17),
			kind:    gatewayv1.ListenerConditionAccepted,
			reason:  reasonInvalidListenerFilter,
			want:    "filters.requests holds 17 filters, and a listener may have 16",
		},
		"a policy that cannot be run": {
			filters:  []ListenerFilter{runs("keys")},
			problems: map[string]string{"keys": "secret api-keys does not exist"},
			kind:     gatewayv1.ListenerConditionResolvedRefs,
			reason:   ReasonInvalidListenerFilterRef,
			want:     "filters.requests[0]: Policy keys cannot be run: secret api-keys does not exist",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			in := conformanceBase().add(policy("keys"),
				gateway("guarded", listener("http", gatewayv1.HTTPProtocolType, 80))).input("guarded")
			in.ListenerFilters, in.PolicyProblems = filtersOn(on("http", test.filters...)), test.problems
			out := mustAttach(t, in)

			for _, condition := range out.Listeners[0].Conditions {
				if condition.Type == string(test.kind) {
					if condition.Status != metav1.ConditionFalse || condition.Reason != string(test.reason) ||
						condition.Message != test.want {
						t.Errorf("%s is %s/%s: %q, want False/%s: %q",
							test.kind, condition.Status, condition.Reason, condition.Message, test.reason, test.want)
					}
					return
				}
			}
			t.Errorf("no %s condition", test.kind)
		})
	}

	t.Run("a split names the listeners that differ", func(t *testing.T) {
		t.Parallel()

		in := conformanceBase().add(policy("keys"), gateway("split",
			listener("a", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("a.example.com")),
			listener("b", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("b.example.com")),
			listener("c", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("c.example.com")),
		)).input("split")
		in.ListenerFilters = filtersOn(on("a", runs("keys")), on("c", runs("keys")))
		out := mustAttach(t, in)

		message := out.Listeners[0].Conditions[0].Message
		want := "Port 80 is shared with listener b, which does not ask for the same request filters"
		if !strings.HasPrefix(message, want) {
			t.Errorf("message %q, want it to start %q", message, want)
		}
		// the api keeps Conflicted for hostnames and protocols, so it stays
		// False and points at Accepted
		conflicted := out.Listeners[0].Conditions[2]
		if conflicted.Type != string(gatewayv1.ListenerConditionConflicted) || conflicted.Status != metav1.ConditionFalse ||
			!strings.Contains(conflicted.Message, "Accepted says what it shares its port with") {
			t.Errorf("Conflicted is %s: %q, want False and a pointer to Accepted", conflicted.Status, conflicted.Message)
		}
	})
}

func slicesRepeat(filter ListenerFilter, count int) []ListenerFilter {
	filters := make([]ListenerFilter, 0, count)
	for range count {
		filters = append(filters, filter)
	}
	return filters
}
