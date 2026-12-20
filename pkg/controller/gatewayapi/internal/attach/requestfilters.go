package attach

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// The reasons GEP-5224 gives a listener for its request filters, which
// Gateway API has no constants for yet.
const (
	// ReasonInvalidListenerFilterRef is for a reference that does not
	// resolve to something the listener can run.
	ReasonInvalidListenerFilterRef gatewayv1.ListenerConditionReason = "InvalidListenerFilterRef"
	// reasonInvalidListenerFilter is for a filter the schema should not
	// have let through.
	reasonInvalidListenerFilter gatewayv1.ListenerConditionReason = "InvalidListenerFilter"
)

const (
	filterExternalAuth = "ExternalAuth"
	filterExtensionRef = "ExtensionRef"
	// what the api allows a listener
	maxRequestFilters = 16
)

// requestFilters is what a listener's request filters come to.
type requestFilters struct {
	// requested has one entry per filter, the same for the same filter.
	requested []string
	// policies are the Policies the filters name, in order, when every one
	// resolves.
	policies []string
	// defect is a filter this Gateway cannot run.
	defect *listenerFinding
	// unresolved are the references that do not resolve.
	unresolved []listenerFinding
}

// requestFilters reads a listener's request filters. A listener is served
// with every one of them, in the order given, or not at all: none is
// skipped, and one named twice runs twice.
func (w *world) requestFilters(listener gatewayv1.SectionName) requestFilters {
	filters := w.filters[listener]
	var read requestFilters
	if len(filters) > maxRequestFilters {
		read.defect = &listenerFinding{
			reason: reasonInvalidListenerFilter,
			message: fmt.Sprintf("filters.requests holds %d filters, and a listener may have %d",
				len(filters), maxRequestFilters),
		}
		return read
	}

	for idx, filter := range filters {
		refuse := func(reason gatewayv1.ListenerConditionReason, format string, args ...any) {
			if read.defect == nil {
				read.defect = &listenerFinding{
					reason:  reason,
					message: fmt.Sprintf("filters.requests[%d]: ", idx) + fmt.Sprintf(format, args...),
				}
			}
		}
		ref := filter.ExtensionRef
		switch {
		case filter.Type == filterExternalAuth:
			refuse(gatewayv1.ListenerReasonUnsupportedValue, "ExternalAuth request filters are not supported")
		case filter.Type != filterExtensionRef:
			refuse(gatewayv1.ListenerReasonUnsupportedValue, "request filter type %s is not supported", filter.Type)
		case ref == nil:
			refuse(reasonInvalidListenerFilter, "an ExtensionRef filter needs extensionRef")
		case filter.ExternalAuth != nil:
			refuse(reasonInvalidListenerFilter, "an ExtensionRef filter may not set externalAuth")
		default:
			read.requested = append(read.requested, fmt.Sprintf("%s/%s/%s", ref.Group, ref.Kind, ref.Name))
			if problem := w.policy(ref); problem != "" {
				read.unresolved = append(read.unresolved, listenerFinding{
					reason:  ReasonInvalidListenerFilterRef,
					message: fmt.Sprintf("filters.requests[%d]: %s", idx, problem),
				})
				continue
			}
			read.policies = append(read.policies, string(ref.Name))
		}
	}
	if read.defect != nil || len(read.unresolved) > 0 {
		read.policies = nil
	}
	return read
}

// policy says why a request filter's reference does not resolve to a Policy
// in the Gateway's namespace, which is the only place it can name.
func (w *world) policy(ref *gatewayv1.LocalObjectReference) string {
	if ref.Group != praxisv1alpha1.Group || ref.Kind != praxisv1alpha1.PolicyKind {
		return fmt.Sprintf("%s %s is not a filter this Gateway can run: only a %s/%s is",
			describeKind(ref.Group, ref.Kind), ref.Name, praxisv1alpha1.Group, praxisv1alpha1.PolicyKind)
	}
	policy := w.policies[types.NamespacedName{Namespace: w.gateway.Namespace, Name: string(ref.Name)}]
	if policy == nil {
		return fmt.Sprintf("%s %s does not exist in namespace %s", praxisv1alpha1.PolicyKind, ref.Name, w.gateway.Namespace)
	}
	// a Proxy declares the tokens its pods are given, and a Gateway has no
	// way to: the document would name a file that is never there
	for _, file := range policy.Spec.Files {
		if file.ServiceAccountTokenRef != nil {
			return fmt.Sprintf("%s %s reads a service account token as file %s, and a Gateway's pods are given none",
				praxisv1alpha1.PolicyKind, ref.Name, file.Name)
		}
	}
	if problem := w.policyProblems[string(ref.Name)]; problem != "" {
		return fmt.Sprintf("%s %s cannot be run: %s", praxisv1alpha1.PolicyKind, ref.Name, problem)
	}
	return ""
}

// markSplitFilters refuses the listeners that ask for request filters on a
// port where another valid listener does not ask for the same ones. Praxis
// runs such a filter on every request to a port or on none, so the listener
// is left out rather than served without its filters, or with them forced on
// the other. Listeners refused on their own take no part. A valid listener
// counts whether or not it is served, so what a listener reports does not
// turn on another's certificate arriving.
func markSplitFilters(states []*listenerState) {
	splits := map[*listenerState][]string{}
	for _, state := range states {
		if !state.valid() || len(state.requested) == 0 {
			continue
		}
		for _, other := range states {
			if other != state && other.valid() && other.spec.Port == state.spec.Port &&
				!slices.Equal(other.requested, state.requested) {
				splits[state] = append(splits[state], string(other.spec.Name))
			}
		}
	}
	for state, others := range splits {
		verb := "does"
		if len(others) > 1 {
			verb = "do"
		}
		state.split = &listenerFinding{
			reason: gatewayv1.ListenerReasonUnsupportedValue,
			message: fmt.Sprintf("Port %d is shared with %s, which %s not ask for the same request filters, "+
				"and the filters of a port run on every request to it", state.spec.Port, listed(others), verb),
		}
	}
}
