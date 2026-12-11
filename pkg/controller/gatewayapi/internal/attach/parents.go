package attach

import (
	"fmt"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type routeFinding = finding[gatewayv1.RouteConditionReason]

// routeState is one route and what was decided about it.
type routeState struct {
	spec    *gatewayv1.HTTPRoute
	rules   []ruleState
	refs    references
	parents []parentState
}

// parentState is one parentRef that names the Gateway.
type parentState struct {
	ref gatewayv1.ParentReference
	// rejected is why no listener took the route, when none did.
	rejected  *routeFinding
	listeners []*listenerState
}

func (w *world) route(spec *gatewayv1.HTTPRoute, listeners []*listenerState) *routeState {
	state := &routeState{spec: spec}
	for idx := range spec.Spec.Rules {
		state.rules = append(state.rules, w.rule(spec, idx, &state.refs))
	}
	for _, ref := range w.parentRefs(spec) {
		state.parents = append(state.parents, w.attachTo(spec, ref, listeners))
	}
	return state
}

// parentRefs returns the parentRefs that name the Gateway, as the route
// gives them, since each is reported under its own value.
func (w *world) parentRefs(route *gatewayv1.HTTPRoute) []gatewayv1.ParentReference {
	var refs []gatewayv1.ParentReference
	for idx := range route.Spec.ParentRefs {
		ref := &route.Spec.ParentRefs[idx]
		group, kind := deref(ref.Group, gatewayv1.GroupName), deref(ref.Kind, kindGateway)
		namespace := orDefault(ref.Namespace, gatewayv1.Namespace(route.Namespace))
		if group == gatewayv1.GroupName && kind == kindGateway &&
			string(ref.Name) == w.gateway.Name && string(namespace) == w.gateway.Namespace {
			refs = append(refs, *ref.DeepCopy())
		}
	}
	return refs
}

// attachTo finds the listeners that take a route under one parentRef. A
// listener takes it on what the listener allows and the hostnames the two
// share, whether or not the listener itself serves.
func (w *world) attachTo(
	route *gatewayv1.HTTPRoute, ref gatewayv1.ParentReference, listeners []*listenerState,
) parentState {
	parent := parentState{ref: ref}
	section, port := orDefault(ref.SectionName, ""), orDefault(ref.Port, 0)

	var selected, admitted int
	for _, listener := range listeners {
		if (section != "" && listener.spec.Name != section) || (port != 0 && listener.spec.Port != port) {
			continue
		}
		selected++
		if !listener.takesRoutes() || !w.admits(listener, route.Namespace) {
			continue
		}
		admitted++
		if len(effectiveHostnames(listener.hostname, route.Spec.Hostnames)) > 0 {
			parent.listeners = append(parent.listeners, listener)
		}
	}

	switch {
	case selected == 0:
		parent.rejected = &routeFinding{
			reason:  gatewayv1.RouteReasonNoMatchingParent,
			message: "Gateway has no listener " + describeSelection(section, port),
		}
	case admitted == 0:
		parent.rejected = &routeFinding{
			reason: gatewayv1.RouteReasonNotAllowedByListeners,
			message: fmt.Sprintf("No listener the parentRef selects takes HTTPRoutes from namespace %s",
				route.Namespace),
		}
	case len(parent.listeners) == 0:
		parent.rejected = &routeFinding{
			reason:  gatewayv1.RouteReasonNoMatchingListenerHostname,
			message: "No listener that takes the route shares a hostname with it",
		}
	}
	return parent
}

func describeSelection(section gatewayv1.SectionName, port gatewayv1.PortNumber) string {
	switch {
	case section != "" && port != 0:
		return fmt.Sprintf("named %s on port %d", section, port)
	case section != "":
		return fmt.Sprintf("named %s", section)
	case port != 0:
		return fmt.Sprintf("on port %d", port)
	}
	return "at all"
}

// admits reports whether a listener allows routes from a namespace.
func (w *world) admits(listener *listenerState, namespace string) bool {
	switch listener.from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSame:
		return namespace == w.gateway.Namespace
	case gatewayv1.NamespacesFromSelector:
		object, known := w.namespaces[types.NamespacedName{Name: namespace}]
		return known && listener.selector.Matches(labels.Set(object.Labels))
	case gatewayv1.NamespacesFromNone:
		return false
	default:
		return false
	}
}
