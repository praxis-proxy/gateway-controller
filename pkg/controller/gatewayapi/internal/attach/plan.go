package attach

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// plan is what the route conditions and attached route counts of an Output
// are derived from. MarkUnserved changes it and derives them again, so a
// rule reported late reads as if Attach had left it out.
type plan struct {
	// routes are by namespace and name rather than in Output.Routes' order,
	// which the caller may change.
	routes map[types.NamespacedName]*routePlan
}

type routePlan struct {
	generation int64
	rules      int
	// dropped are the rules Attach left out, by index.
	dropped map[int]routeFinding
	// unserved are the rules the caller could not serve, by listener and
	// index.
	unserved map[string]map[int]string
	resolved metav1.Condition
	// parents parallels RouteStatus.Parents.
	parents []parentPlan
}

type parentPlan struct {
	// rejected is why no listener took the route, when none did.
	rejected *routeFinding
	// listeners are the ones that took it, in spec order.
	listeners []string
	// silent are those of them that do not serve.
	silent []string
}

func (s *routeState) plan() *routePlan {
	planned := &routePlan{
		generation: s.spec.Generation,
		rules:      len(s.rules),
		dropped:    map[int]routeFinding{},
		unserved:   map[string]map[int]string{},
		resolved:   s.refs.condition(s.spec.Generation),
	}
	for idx, rule := range s.rules {
		if rule.drop != nil {
			planned.dropped[idx] = *rule.drop
		}
	}
	for _, parent := range s.parents {
		entry := parentPlan{rejected: parent.rejected}
		for _, listener := range parent.listeners {
			entry.listeners = append(entry.listeners, string(listener.spec.Name))
			if !listener.serving() {
				entry.silent = append(entry.silent, string(listener.spec.Name))
			}
		}
		planned.parents = append(planned.parents, entry)
	}
	return planned
}

// stands reports whether a parent keeps a rule on a listener that took the
// route. A listener that does not serve has not left any out, and a route
// without rules asks for nothing that cannot be served.
func (r *routePlan) stands(parent *parentPlan) bool {
	if r.rules == 0 {
		return len(parent.listeners) > 0
	}
	return slices.ContainsFunc(parent.listeners, func(listener string) bool {
		return len(r.dropped)+len(r.unserved[listener]) < r.rules
	})
}

// drops lists the rules a parent does without, in rule order, those left
// out everywhere first.
func (r *routePlan) drops(parent *parentPlan) []routeFinding {
	var drops []routeFinding
	for _, idx := range slices.Sorted(maps.Keys(r.dropped)) {
		drop := r.dropped[idx]
		drop.message = fmt.Sprintf("Dropped Rule %d: %s", idx, drop.message)
		drops = append(drops, drop)
	}
	for _, listener := range parent.listeners {
		for _, idx := range slices.Sorted(maps.Keys(r.unserved[listener])) {
			drops = append(drops, routeFinding{
				reason:  gatewayv1.RouteReasonUnsupportedValue,
				message: fmt.Sprintf("Dropped Rule %d on listener %s: %s", idx, listener, r.unserved[listener][idx]),
			})
		}
	}
	return drops
}

// conditions follows the api: a route with a rule that is served is
// accepted and says which rules were dropped, and a route with none is not.
func (r *routePlan) conditions(parent *parentPlan) []metav1.Condition {
	if parent.rejected != nil {
		return []metav1.Condition{
			newCondition(gatewayv1.RouteConditionAccepted, false, parent.rejected.reason,
				r.generation, parent.rejected.message),
			r.resolved,
		}
	}

	drops := r.drops(parent)
	messages := make([]string, 0, len(drops))
	for _, drop := range drops {
		messages = append(messages, drop.message)
	}
	if !r.stands(parent) {
		return []metav1.Condition{
			newCondition(gatewayv1.RouteConditionAccepted, false, drops[0].reason,
				r.generation, "No rule can be served. "+strings.Join(messages, "; ")),
			r.resolved,
		}
	}

	attached := "Attached to " + listed(parent.listeners)
	switch {
	// accepted all the same: attachment does not wait on the listener
	case len(parent.silent) == 1:
		attached += "; listener " + parent.silent[0] + " does not serve: see the Gateway's status"
	case len(parent.silent) > 1:
		attached += "; listeners " + strings.Join(parent.silent, ", ") + " do not serve: see the Gateway's status"
	}
	conditions := []metav1.Condition{
		newCondition(gatewayv1.RouteConditionAccepted, true, gatewayv1.RouteReasonAccepted, r.generation, attached),
		r.resolved,
	}
	if len(drops) > 0 {
		// the api wants this one left out unless a rule was dropped, and its
		// message to start "Dropped Rule"
		conditions = append(conditions, newCondition(
			gatewayv1.RouteConditionPartiallyInvalid, true, gatewayv1.RouteReasonUnsupportedValue,
			r.generation, strings.Join(messages, "; "),
		))
	}
	return conditions
}

// report derives the route conditions and attached route counts.
func (o *Output) report() {
	for at := range o.Routes {
		status := &o.Routes[at]
		route, known := o.plan.routes[types.NamespacedName{Namespace: status.Namespace, Name: status.Name}]
		if !known || len(route.parents) != len(status.Parents) {
			continue
		}
		for idx := range route.parents {
			status.Parents[idx].Conditions = route.conditions(&route.parents[idx])
		}
	}

	for at := range o.Listeners {
		listener := string(o.Listeners[at].Name)
		var attached int32
		for _, route := range o.plan.routes {
			counts := slices.ContainsFunc(route.parents, func(parent parentPlan) bool {
				return slices.Contains(parent.listeners, listener) && route.stands(&parent)
			})
			if counts {
				attached++
			}
		}
		o.Listeners[at].AttachedRoutes = attached
	}
}

// MarkUnserved takes a rule Attach put on a listener out of what is served
// and reports it on the route. It does nothing for any other rule.
func (o *Output) MarkUnserved(listener string, source ir.RuleSource, message string) {
	if o.plan == nil {
		return
	}
	route, known := o.plan.routes[types.NamespacedName{Namespace: source.Namespace, Name: source.Name}]
	if !known || !o.withdraw(listener, source) {
		return
	}

	if route.unserved[listener] == nil {
		route.unserved[listener] = map[int]string{}
	}
	route.unserved[listener][source.Index] = message
	o.report()
}

// withdraw removes a rule from a listener of the intermediate form and
// reports whether it was there.
func (o *Output) withdraw(listener string, source ir.RuleSource) bool {
	if o.Gateway == nil {
		return false
	}

	for port := range o.Gateway.Ports {
		listeners := o.Gateway.Ports[port].Listeners
		for idx := range listeners {
			if listeners[idx].Name != listener {
				continue
			}
			at := slices.IndexFunc(listeners[idx].Rules, func(rule ir.Rule) bool {
				return rule.Source.Namespace == source.Namespace &&
					rule.Source.Name == source.Name &&
					rule.Source.Index == source.Index
			})
			if at < 0 {
				return false
			}
			listeners[idx].Rules = slices.Delete(listeners[idx].Rules, at, at+1)
			if len(listeners[idx].Rules) == 0 {
				// as Attach leaves a listener without rules
				listeners[idx].Rules = nil
			}
			return true
		}
	}
	return false
}
