package attach

import (
	"cmp"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// the one application protocol the intermediate form forwards with; a port
// that asks for another cannot be forwarded to as it asks
const appProtocolHTTP = "http"

// forwarding is what a rule's backendRefs come to.
type forwarding struct {
	backend ir.Backend
	// note says how the rule is answered when not as written.
	note string
	// guarded says a filter that decides whether requests may pass a
	// backend cannot run.
	guarded bool
	// problem is why the backendRefs cannot be served as written.
	problem *routeFinding
}

// forward resolves a rule's backendRefs. The proxy cannot answer a share of
// a rule's requests with an error, so one backend that cannot be used makes
// the whole rule answer 500.
func (w *world) forward(namespace, field string, specs []gatewayv1.HTTPBackendRef, refs *references) forwarding {
	var result forwarding
	var groups []ir.EndpointGroup
	var idle []string
	broken := 0

	for idx := range specs {
		spec := &specs[idx]
		at := fmt.Sprintf("%s.backendRefs[%d]", field, idx)
		for number := range spec.Filters {
			if blocked := guard(&spec.Filters[number]); blocked != nil {
				result.guarded = true
				refs.fail(blocked.reason, "%s.filters[%d]: %s", at, number, blocked.message)
				continue
			}
			result.problem = cmp.Or(result.problem,
				unsupported("backendRefs[%d]: filters on a backendRef are not supported", idx))
		}

		endpoints, service, problem := w.resolve(namespace, spec.BackendObjectReference)
		if problem != nil {
			refs.fail(problem.reason, "%s: %s", at, problem.message)
		}
		switch weight := deref(spec.Weight, 1); {
		case weight <= 0:
			// takes no requests, whatever state it is in
		case problem != nil:
			broken++
		case len(endpoints) == 0:
			idle = append(idle, service)
		default:
			groups = append(groups, ir.EndpointGroup{Weight: weight, Endpoints: endpoints})
		}
	}

	result.backend, result.note = answer(groups, idle, broken)
	return result
}

// answer decides how a rule that cannot forward as written is answered: 500
// for a backend that cannot be used or for none at all; 503 when no backend
// has a ready endpoint. A backend without ready endpoints beside others that
// have some gives up its share to them, since the api asks for 503 there
// only if it can be confined to that share, which the proxy cannot do.
func answer(groups []ir.EndpointGroup, idle []string, broken int) (ir.Backend, string) {
	switch {
	case broken > 0 && len(groups)+len(idle) > 0:
		return ir.Backend{Status: http.StatusInternalServerError}, "answers 500 as a whole, its other backends " +
			"included: the proxy cannot fail only the share of requests meant for the backends that cannot be used"
	case broken > 0:
		return ir.Backend{Status: http.StatusInternalServerError}, "answers 500: no backend can be used"
	case len(groups) == 0 && len(idle) == 0:
		return ir.Backend{Status: http.StatusInternalServerError}, "answers 500: it has no backend to forward to"
	case len(groups) == 0:
		return ir.Backend{Status: http.StatusServiceUnavailable},
			"answers 503: no ready endpoints behind " + strings.Join(idle, ", ")
	case len(idle) > 0:
		return ir.Backend{Groups: groups}, "forwards only to the backends with ready endpoints: " +
			strings.Join(idle, ", ") + " has none"
	}
	return ir.Backend{Groups: groups}, ""
}

// resolve returns the ready endpoints behind a backend reference and the
// name it goes by in messages, or why the reference cannot be used.
func (w *world) resolve(namespace string, ref gatewayv1.BackendObjectReference) ([]ir.Endpoint, string, *routeFinding) {
	invalid := func(reason gatewayv1.RouteConditionReason, format string, args ...any) ([]ir.Endpoint, string, *routeFinding) {
		return nil, "", &routeFinding{reason: reason, message: fmt.Sprintf(format, args...)}
	}

	group, kind := deref(ref.Group, groupCore), deref(ref.Kind, kindService)
	key := types.NamespacedName{
		Namespace: string(orDefault(ref.Namespace, gatewayv1.Namespace(namespace))),
		Name:      string(ref.Name),
	}
	if group != groupCore || kind != kindService {
		return invalid(gatewayv1.RouteReasonInvalidKind, "%s %s is not a Service, the only kind a backend can be",
			describeKind(group, kind), key)
	}

	name := fmt.Sprintf("Service %s", key)
	allowed := w.permitted(reference{
		fromKind:      kindHTTPRoute,
		fromNamespace: namespace,
		group:         group,
		kind:          kind,
		namespace:     key.Namespace,
		name:          ref.Name,
	})
	if !allowed {
		return invalid(gatewayv1.RouteReasonRefNotPermitted,
			"%s is in another namespace and no ReferenceGrant there lets HTTPRoutes in %s refer to it", name, namespace)
	}

	service, found := w.services[key]
	if !found {
		return invalid(gatewayv1.RouteReasonBackendNotFound, "%s not found", name)
	}
	port, problem := servicePort(service, ref.Port)
	if problem != nil {
		problem.message = fmt.Sprintf("%s %s", name, problem.message)
		return nil, "", problem
	}
	return w.endpoints(key, port), name, nil
}

// servicePort finds the Service port a reference names and checks that the
// proxy can forward to it.
func servicePort(service *corev1.Service, number *gatewayv1.PortNumber) (*corev1.ServicePort, *routeFinding) {
	invalid := func(reason gatewayv1.RouteConditionReason, format string, args ...any) (*corev1.ServicePort, *routeFinding) {
		return nil, &routeFinding{reason: reason, message: fmt.Sprintf(format, args...)}
	}

	if service.Spec.Type == corev1.ServiceTypeExternalName {
		// the api advises against ExternalName and leaves it to the
		// implementation, which treats it as a kind of its own
		return invalid(gatewayv1.RouteReasonInvalidKind, "is of type ExternalName, which is not supported")
	}
	if number == nil {
		return invalid(gatewayv1.RouteReasonBackendNotFound, "is referred to without a port")
	}
	at := slices.IndexFunc(service.Spec.Ports, func(port corev1.ServicePort) bool { return port.Port == *number })
	if at < 0 {
		return invalid(gatewayv1.RouteReasonBackendNotFound, "has no port %d", *number)
	}

	port := &service.Spec.Ports[at]
	if protocol := orDefault(&port.Protocol, corev1.ProtocolTCP); protocol != corev1.ProtocolTCP {
		return invalid(gatewayv1.RouteReasonUnsupportedProtocol, "port %d is %s, not TCP", *number, protocol)
	}
	if protocol := orDefault(port.AppProtocol, appProtocolHTTP); !strings.EqualFold(protocol, appProtocolHTTP) {
		return invalid(gatewayv1.RouteReasonUnsupportedProtocol,
			"port %d has appProtocol %s, and only plain HTTP is forwarded", *number, protocol)
	}
	return port, nil
}

// endpoints returns the ready addresses behind a Service port, taken from
// the Service's EndpointSlices, whoever wrote them.
func (w *world) endpoints(service types.NamespacedName, port *corev1.ServicePort) []ir.Endpoint {
	type address struct {
		ip   netip.Addr
		port int32
	}

	var addresses []address
	for _, endpointSlice := range w.endpointSlices[service] {
		target, served := slicePort(endpointSlice, port.Name)
		if !served {
			continue
		}
		for idx := range endpointSlice.Endpoints {
			endpoint := &endpointSlice.Endpoints[idx]
			// unset means ready, and no address after the first has a meaning
			if !deref(endpoint.Conditions.Ready, true) || len(endpoint.Addresses) == 0 {
				continue
			}
			ip, err := netip.ParseAddr(endpoint.Addresses[0])
			if err != nil || ip.Zone() != "" || ip.Is4() != (endpointSlice.AddressType == discoveryv1.AddressTypeIPv4) {
				continue
			}
			addresses = append(addresses, address{ip: ip, port: target})
		}
	}

	slices.SortFunc(addresses, func(left, right address) int {
		return cmp.Or(left.ip.Compare(right.ip), cmp.Compare(left.port, right.port))
	})
	addresses = slices.Compact(addresses)

	endpoints := make([]ir.Endpoint, 0, len(addresses))
	for _, found := range addresses {
		endpoints = append(endpoints, ir.Endpoint{Address: found.ip.String(), Port: found.port})
	}
	return endpoints
}

// slicePort returns the port an EndpointSlice gives a Service port, which it
// carries under the Service port's name.
func slicePort(endpointSlice *discoveryv1.EndpointSlice, name string) (int32, bool) {
	switch endpointSlice.AddressType {
	case discoveryv1.AddressTypeIPv4, discoveryv1.AddressTypeIPv6:
	case discoveryv1.AddressTypeFQDN:
		return 0, false
	default:
		return 0, false
	}
	for _, port := range endpointSlice.Ports {
		if deref(port.Name, "") != name || port.Port == nil || orDefault(port.Protocol, corev1.ProtocolTCP) != corev1.ProtocolTCP {
			continue
		}
		return *port.Port, true
	}
	return 0, false
}
