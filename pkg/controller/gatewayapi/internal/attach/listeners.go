package attach

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

type (
	gatewayFinding  = finding[gatewayv1.GatewayConditionReason]
	listenerFinding = finding[gatewayv1.ListenerConditionReason]
)

// listenerState is one listener and what was decided about it.
type listenerState struct {
	spec     *gatewayv1.Listener
	hostname string
	// protocol is empty when the listener's protocol is not served.
	protocol ir.Protocol
	// kinds holds HTTPRoute or nothing.
	kinds    []gatewayv1.RouteGroupKind
	from     gatewayv1.FromNamespaces
	selector labels.Selector
	// defect is what is wrong with the listener on its own.
	defect *listenerFinding
	// conflict is what it shares with another listener and may not.
	conflict *listenerFinding
	// split is that it asks for request filters and another listener on its
	// port does not ask for the same.
	split *listenerFinding
	// unresolved are the references that do not resolve.
	unresolved  []listenerFinding
	certificate *ir.SecretRef
	// guards says it asks for request filters.
	guards bool
	// requested are the request filters it asks for, as they are compared
	// across a port, and policies are the Policies they name, in order.
	requested, policies []string
	// unguarded says a request filter does not resolve, so requests would
	// pass without it.
	unguarded bool
	// overlaps names the HTTPS listeners on the port that take some of the
	// same hosts.
	overlaps []string
	// withheld says the Gateway as a whole is not accepted.
	withheld bool
}

// refuse returns why the Gateway is not accepted whatever its listeners.
func refuse(gateway *gatewayv1.Gateway) *gatewayFinding {
	if infra := gateway.Spec.Infrastructure; infra != nil && infra.ParametersRef != nil {
		return &gatewayFinding{
			reason:  gatewayv1.GatewayReasonInvalidParameters,
			message: "spec.infrastructure.parametersRef is set, but Gateway parameters are not supported",
		}
	}
	return nil
}

func (w *world) listeners(withheld bool) []*listenerState {
	specs := w.gateway.Spec.Listeners
	states := make([]*listenerState, 0, len(specs))
	for idx := range specs {
		state := w.listener(&specs[idx])
		state.withheld = withheld
		states = append(states, state)
	}
	markConflicts(states)
	markSplitFilters(states)
	markOverlaps(states)
	return states
}

func (w *world) listener(spec *gatewayv1.Listener) *listenerState {
	state := &listenerState{
		spec:     spec,
		hostname: string(orDefault(spec.Hostname, "")),
		protocol: servedProtocol(spec.Protocol),
		guards:   len(w.filters[spec.Name]) > 0,
	}

	var badKinds []listenerFinding
	state.kinds, badKinds = routeKinds(spec.AllowedRoutes, state.protocol)
	if state.protocol == "" {
		state.defect = &listenerFinding{
			reason:  gatewayv1.ListenerReasonUnsupportedProtocol,
			message: fmt.Sprintf("Protocol %s is not supported: only HTTP and HTTPS are", spec.Protocol),
		}
		state.unresolved = badKinds
		return state
	}

	var badPolicy *listenerFinding
	state.from, state.selector, badPolicy = namespacePolicy(spec.AllowedRoutes)
	filters := w.requestFilters(spec.Name)
	state.defect = cmp.Or(w.tlsDefect(spec, state.protocol), badPolicy, filters.defect)
	if state.protocol == ir.ProtocolHTTPS && spec.TLS != nil {
		state.certificate, state.unresolved = w.certificates(spec.TLS.CertificateRefs)
	}
	state.requested, state.policies, state.unguarded = filters.requested, filters.policies, len(filters.unresolved) > 0
	state.unresolved = append(state.unresolved, filters.unresolved...)
	state.unresolved = append(state.unresolved, badKinds...)
	return state
}

func servedProtocol(protocol gatewayv1.ProtocolType) ir.Protocol {
	switch protocol {
	case gatewayv1.HTTPProtocolType:
		return ir.ProtocolHTTP
	case gatewayv1.HTTPSProtocolType:
		return ir.ProtocolHTTPS
	case gatewayv1.TLSProtocolType, gatewayv1.TCPProtocolType, gatewayv1.UDPProtocolType:
		return ""
	default:
		return ""
	}
}

// routeKinds returns the route kinds a listener takes, which the api wants
// listed even when the listener names others it cannot take.
func routeKinds(allowed *gatewayv1.AllowedRoutes, protocol ir.Protocol) ([]gatewayv1.RouteGroupKind, []listenerFinding) {
	httpRoute := gatewayv1.RouteGroupKind{Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: kindHTTPRoute}
	if allowed == nil || len(allowed.Kinds) == 0 {
		if protocol == "" {
			return []gatewayv1.RouteGroupKind{}, nil
		}
		return []gatewayv1.RouteGroupKind{httpRoute}, nil
	}

	kinds := []gatewayv1.RouteGroupKind{}
	var unknown []string
	for _, kind := range allowed.Kinds {
		group := deref(kind.Group, gatewayv1.GroupName)
		switch {
		case protocol == "" || group != gatewayv1.GroupName || kind.Kind != kindHTTPRoute:
			unknown = append(unknown, describeKind(group, kind.Kind))
		case len(kinds) == 0:
			kinds = append(kinds, httpRoute)
		}
	}
	if len(unknown) == 0 {
		return kinds, nil
	}
	return kinds, []listenerFinding{{
		reason: gatewayv1.ListenerReasonInvalidRouteKinds,
		message: fmt.Sprintf("allowedRoutes.kinds names %s, which this listener cannot take",
			strings.Join(unknown, ", ")),
	}}
}

// namespacePolicy reads which namespaces routes may attach from. A policy
// that cannot be read admits none.
func namespacePolicy(allowed *gatewayv1.AllowedRoutes) (gatewayv1.FromNamespaces, labels.Selector, *listenerFinding) {
	from := gatewayv1.NamespacesFromSame
	var selector *metav1.LabelSelector
	if allowed != nil && allowed.Namespaces != nil {
		from = orDefault(allowed.Namespaces.From, gatewayv1.NamespacesFromSame)
		selector = allowed.Namespaces.Selector
	}

	switch from {
	case gatewayv1.NamespacesFromAll, gatewayv1.NamespacesFromSame:
		return from, nil, nil
	case gatewayv1.NamespacesFromSelector:
		if selector == nil {
			return gatewayv1.NamespacesFromNone, nil, &listenerFinding{
				reason:  gatewayv1.ListenerReasonInvalid,
				message: "allowedRoutes.namespaces.selector is required when from is Selector",
			}
		}
		parsed, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			return gatewayv1.NamespacesFromNone, nil, &listenerFinding{
				reason:  gatewayv1.ListenerReasonInvalid,
				message: fmt.Sprintf("allowedRoutes.namespaces.selector is invalid: %v", err),
			}
		}
		return from, parsed, nil
	case gatewayv1.NamespacesFromNone:
		return gatewayv1.NamespacesFromNone, nil, nil
	default:
		return gatewayv1.NamespacesFromNone, nil, &listenerFinding{
			reason:  gatewayv1.ListenerReasonUnsupportedValue,
			message: fmt.Sprintf("allowedRoutes.namespaces.from %s is not supported", from),
		}
	}
}

// tlsDefect checks what the schema leaves to the implementation in an HTTPS
// listener's tls block, not what it refers to.
func (w *world) tlsDefect(spec *gatewayv1.Listener, protocol ir.Protocol) *listenerFinding {
	if protocol != ir.ProtocolHTTPS {
		return nil
	}
	unsupported := func(message string) *listenerFinding {
		return &listenerFinding{reason: gatewayv1.ListenerReasonUnsupportedValue, message: message}
	}

	config := spec.TLS
	switch {
	case config == nil:
		return &listenerFinding{reason: gatewayv1.ListenerReasonInvalid, message: "An HTTPS listener needs tls"}
	case len(config.Options) > 0:
		keys := make([]string, 0, len(config.Options))
		for _, key := range slices.Sorted(maps.Keys(config.Options)) {
			keys = append(keys, string(key))
		}
		return unsupported("tls.options are not supported: " + strings.Join(keys, ", "))
	case len(config.CertificateRefs) > 1:
		return unsupported("Only one tls.certificateRefs entry per listener is supported")
	case w.validatesClients(spec.Port):
		return unsupported("Client certificate validation (spec.tls.frontend) is not supported")
	}
	return nil
}

// validatesClients reports whether the Gateway asks for client certificates
// on a port.
func (w *world) validatesClients(port gatewayv1.PortNumber) bool {
	config := w.gateway.Spec.TLS
	if config == nil || config.Frontend == nil {
		return false
	}
	for _, override := range config.Frontend.PerPort {
		if override.Port == port {
			return override.TLS.Validation != nil
		}
	}
	return config.Frontend.Default.Validation != nil
}

// markConflicts refuses the listeners of a port that listeners of more than
// one protocol share: a port carries one protocol. Listeners whose protocol
// is not served are refused on their own and take no part.
func markConflicts(states []*listenerState) {
	for _, state := range states {
		if state.protocol == "" {
			continue
		}
		var sharing []string
		mixed := false
		for _, other := range states {
			if other.protocol == "" || other.spec.Port != state.spec.Port {
				continue
			}
			sharing = append(sharing, string(other.spec.Name))
			mixed = mixed || other.protocol != state.protocol
		}
		if mixed {
			state.conflict = &listenerFinding{
				reason:  gatewayv1.ListenerReasonProtocolConflict,
				message: fmt.Sprintf("Port %d is shared by %s, which differ in protocol", state.spec.Port, listed(sharing)),
			}
		}
	}
}

// markOverlaps finds the accepted HTTPS listeners of a port whose hostnames
// take some of the same hosts.
func markOverlaps(states []*listenerState) {
	terminating := func(state *listenerState) bool {
		return state.protocol == ir.ProtocolHTTPS && state.valid()
	}

	for _, state := range states {
		if !terminating(state) {
			continue
		}
		for _, other := range states {
			if other == state || !terminating(other) || other.spec.Port != state.spec.Port {
				continue
			}
			if _, shared := intersect(state.hostname, other.hostname); shared {
				state.overlaps = append(state.overlaps, string(other.spec.Name))
			}
		}
	}
}

// valid reports whether the listener is accepted.
func (s *listenerState) valid() bool {
	return s.defect == nil && s.conflict == nil && s.split == nil
}

// takesRoutes reports whether HTTPRoutes may attach at all.
func (s *listenerState) takesRoutes() bool {
	return len(s.kinds) > 0
}

// serving reports whether the listener goes into the intermediate form.
// Route kinds it names and cannot take do not stop it serving the others.
func (s *listenerState) serving() bool {
	if s.withheld || !s.valid() || s.unguarded {
		return false
	}
	return s.protocol == ir.ProtocolHTTP || s.certificate != nil
}

func (s *listenerState) status(generation int64) gatewayv1.ListenerStatus {
	conditions := []metav1.Condition{s.accepted(generation), s.resolved(generation), s.conflicted(generation)}
	if len(s.overlaps) > 0 {
		// the api wants this one left out when it does not hold
		conditions = append(conditions, newCondition(
			gatewayv1.ListenerConditionOverlappingTLSConfig, true, gatewayv1.ListenerReasonOverlappingHostnames,
			generation, "Hostname takes some of the same hosts as "+listed(s.overlaps),
		))
	}

	return gatewayv1.ListenerStatus{
		Name:           s.spec.Name,
		SupportedKinds: s.kinds,
		Conditions:     conditions,
	}
}

func (s *listenerState) accepted(generation int64) metav1.Condition {
	switch {
	case s.defect != nil:
		return newCondition(gatewayv1.ListenerConditionAccepted, false, s.defect.reason, generation, s.defect.message)
	case s.conflict != nil:
		// the port is taken from it, which the api names PortUnavailable
		return newCondition(gatewayv1.ListenerConditionAccepted, false, gatewayv1.ListenerReasonPortUnavailable,
			generation, s.conflict.message)
	case s.split != nil:
		return newCondition(gatewayv1.ListenerConditionAccepted, false, s.split.reason, generation, s.split.message)
	}
	return newCondition(gatewayv1.ListenerConditionAccepted, true, gatewayv1.ListenerReasonAccepted,
		generation, "Listener is valid")
}

func (s *listenerState) resolved(generation int64) metav1.Condition {
	if len(s.unresolved) == 0 {
		return newCondition(gatewayv1.ListenerConditionResolvedRefs, true, gatewayv1.ListenerReasonResolvedRefs,
			generation, "All references are resolved")
	}

	messages := make([]string, 0, len(s.unresolved))
	for _, problem := range s.unresolved {
		messages = append(messages, problem.message)
	}
	return newCondition(gatewayv1.ListenerConditionResolvedRefs, false, s.unresolved[0].reason,
		generation, strings.Join(messages, "; "))
}

func (s *listenerState) conflicted(generation int64) metav1.Condition {
	if s.conflict != nil {
		return newCondition(gatewayv1.ListenerConditionConflicted, true, s.conflict.reason, generation, s.conflict.message)
	}
	message := "No conflict with another listener"
	if s.split != nil {
		// the api has this condition for hostnames and protocols alone
		message = "No hostname or protocol conflict with another listener: Accepted says what it shares its port with"
	}
	return newCondition(gatewayv1.ListenerConditionConflicted, false, gatewayv1.ListenerReasonNoConflicts,
		generation, message)
}

// gatewayAccepted follows the api: a Gateway stands while one listener does,
// and says so when some do not.
func gatewayAccepted(generation int64, refusal *gatewayFinding, states []*listenerState) metav1.Condition {
	if refusal != nil {
		return newCondition(gatewayv1.GatewayConditionAccepted, false, refusal.reason, generation, refusal.message)
	}

	var valid, invalid []string
	for _, state := range states {
		if state.valid() {
			valid = append(valid, string(state.spec.Name))
			continue
		}
		reason := gatewayv1.ListenerReasonPortUnavailable
		switch {
		case state.defect != nil:
			reason = state.defect.reason
		case state.conflict == nil:
			reason = state.split.reason
		}
		invalid = append(invalid, fmt.Sprintf("%s (%s)", state.spec.Name, reason))
	}

	switch {
	case len(states) == 0:
		return newCondition(gatewayv1.GatewayConditionAccepted, false, gatewayv1.GatewayReasonListenersNotValid,
			generation, "Gateway has no listeners")
	case len(valid) == 0:
		return newCondition(gatewayv1.GatewayConditionAccepted, false, gatewayv1.GatewayReasonListenersNotValid,
			generation, "No listener is valid: "+strings.Join(invalid, ", "))
	case len(invalid) > 0:
		return newCondition(gatewayv1.GatewayConditionAccepted, true, gatewayv1.GatewayReasonListenersNotValid,
			generation, fmt.Sprintf("Listeners not valid: %s; valid: %s",
				strings.Join(invalid, ", "), strings.Join(valid, ", ")))
	}
	return newCondition(gatewayv1.GatewayConditionAccepted, true, gatewayv1.GatewayReasonAccepted,
		generation, "All listeners are valid")
}
