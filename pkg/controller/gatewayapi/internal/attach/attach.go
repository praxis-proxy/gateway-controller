package attach

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	kindGateway   gatewayv1.Kind  = "Gateway"
	kindHTTPRoute gatewayv1.Kind  = "HTTPRoute"
	kindService   gatewayv1.Kind  = "Service"
	kindSecret    gatewayv1.Kind  = "Secret"
	groupCore     gatewayv1.Group = ""
)

// world is an Input, indexed.
type world struct {
	gateway        *gatewayv1.Gateway
	namespaces     map[types.NamespacedName]*corev1.Namespace
	grants         []*gatewayv1.ReferenceGrant
	services       map[types.NamespacedName]*corev1.Service
	endpointSlices map[types.NamespacedName][]*discoveryv1.EndpointSlice
	secrets        map[types.NamespacedName]*corev1.Secret
	filters        map[gatewayv1.SectionName][]ListenerFilter
	policies       map[types.NamespacedName]*praxisv1alpha1.Policy
	policyProblems map[string]string
}

// Attach decides what the Gateway serves and what it and its routes report.
func Attach(in *Input) (*Output, error) {
	indexed, err := index(in)
	if err != nil {
		return nil, err
	}

	refusal := refuse(in.Gateway)
	listeners := indexed.listeners(refusal != nil)
	routes := make([]*routeState, 0, len(in.Routes))
	for _, route := range in.Routes {
		routes = append(routes, indexed.route(route, listeners))
	}

	generation := in.Gateway.Generation
	out := &Output{
		Gateway:    serve(listeners, routes),
		Conditions: []metav1.Condition{gatewayAccepted(generation, refusal, listeners)},
		Listeners:  make([]gatewayv1.ListenerStatus, 0, len(listeners)),
		Routes:     make([]RouteStatus, 0, len(routes)),
		plan:       &plan{routes: make(map[types.NamespacedName]*routePlan, len(routes))},
	}
	for _, listener := range listeners {
		out.Listeners = append(out.Listeners, listener.status(generation))
	}
	for _, route := range routes {
		status := RouteStatus{Namespace: route.spec.Namespace, Name: route.spec.Name}
		for _, parent := range route.parents {
			status.Parents = append(status.Parents, gatewayv1.RouteParentStatus{
				ParentRef:      parent.ref,
				ControllerName: gatewayv1.GatewayController(in.ControllerName),
			})
		}
		out.Routes = append(out.Routes, status)
		out.plan.routes[types.NamespacedName{Namespace: status.Namespace, Name: status.Name}] = route.plan()
	}
	out.report()
	return out, nil
}

// index refuses an Input whose answer would depend on the order of its
// slices: an object given twice is two answers to one lookup.
func index(in *Input) (*world, error) {
	if in == nil || in.Gateway == nil {
		return nil, errors.New("attach: no gateway given")
	}
	if in.ControllerName == "" {
		return nil, errors.New("attach: no controller name given")
	}

	indexed := &world{
		gateway:        in.Gateway,
		grants:         in.ReferenceGrants,
		endpointSlices: map[types.NamespacedName][]*discoveryv1.EndpointSlice{},
		filters:        in.ListenerFilters,
		policyProblems: in.PolicyProblems,
	}
	var err error
	if _, err = byName("HTTPRoute", in.Routes); err != nil {
		return nil, err
	}
	if indexed.namespaces, err = byName("Namespace", in.Namespaces); err != nil {
		return nil, err
	}
	if indexed.services, err = byName("Service", in.Services); err != nil {
		return nil, err
	}
	if indexed.secrets, err = byName("Secret", in.Secrets); err != nil {
		return nil, err
	}
	if indexed.policies, err = byName("Policy", in.Policies); err != nil {
		return nil, err
	}
	if slices.Contains(in.ReferenceGrants, nil) {
		return nil, errors.New("attach: a ReferenceGrant given is nil")
	}
	if _, err = byName("EndpointSlice", in.EndpointSlices); err != nil {
		return nil, err
	}
	for _, endpointSlice := range in.EndpointSlices {
		service := types.NamespacedName{
			Namespace: endpointSlice.Namespace,
			Name:      endpointSlice.Labels[discoveryv1.LabelServiceName],
		}
		indexed.endpointSlices[service] = append(indexed.endpointSlices[service], endpointSlice)
	}
	return indexed, nil
}

func byName[Object interface {
	comparable
	metav1.Object
}](kind string, objects []Object) (map[types.NamespacedName]Object, error) {
	var none Object
	named := make(map[types.NamespacedName]Object, len(objects))
	for _, object := range objects {
		if object == none {
			return nil, fmt.Errorf("attach: a %s given is nil", kind)
		}
		key := types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
		if _, twice := named[key]; twice {
			return nil, fmt.Errorf("attach: %s %s given twice", kind, key)
		}
		named[key] = object
	}
	return named, nil
}

// serve builds the intermediate form: the listeners that serve, each with
// the rules of the routes it took, oldest route first as the api ranks them.
func serve(listeners []*listenerState, routes []*routeState) *ir.Gateway {
	ranked := slices.Clone(routes)
	slices.SortFunc(ranked, func(left, right *routeState) int {
		return cmp.Or(
			left.spec.CreationTimestamp.Compare(right.spec.CreationTimestamp.Time),
			cmp.Compare(left.spec.Namespace, right.spec.Namespace),
			cmp.Compare(left.spec.Name, right.spec.Name),
		)
	})

	gateway := &ir.Gateway{}
	for _, listener := range listeners {
		if !listener.serving() {
			continue
		}
		at := slices.IndexFunc(gateway.Ports, func(port ir.Port) bool { return port.Number == listener.spec.Port })
		if at < 0 {
			at = len(gateway.Ports)
			// the same for every listener served on the port
			gateway.Ports = append(gateway.Ports, ir.Port{
				Number: listener.spec.Port, Protocol: listener.protocol, Policies: listener.policies,
			})
		}

		served := ir.Listener{
			Name:        string(listener.spec.Name),
			Hostname:    listener.hostname,
			Certificate: listener.certificate,
		}
		for _, route := range ranked {
			if route.attachedTo(listener) {
				served.Rules = append(served.Rules, route.rulesOn(listener)...)
			}
		}
		gateway.Ports[at].Listeners = append(gateway.Ports[at].Listeners, served)
	}
	// a listener left out although it asks for request filters keeps its
	// hostname on a port others serve: what it would have guarded is not
	// handed to one of them
	for _, listener := range listeners {
		at := slices.IndexFunc(gateway.Ports, func(port ir.Port) bool { return port.Number == listener.spec.Port })
		if at >= 0 && listener.guards && !listener.serving() {
			gateway.Ports[at].Withheld = append(gateway.Ports[at].Withheld,
				ir.Withheld{Name: string(listener.spec.Name), Hostname: listener.hostname})
		}
	}

	slices.SortFunc(gateway.Ports, func(left, right ir.Port) int { return cmp.Compare(left.Number, right.Number) })
	return gateway
}

func (s *routeState) attachedTo(listener *listenerState) bool {
	return slices.ContainsFunc(s.parents, func(parent parentState) bool {
		return slices.Contains(parent.listeners, listener)
	})
}

// rulesOn returns the route's rules as one listener serves them. Nothing in
// them is shared with another listener's, or with the route.
func (s *routeState) rulesOn(listener *listenerState) []ir.Rule {
	var rules []ir.Rule
	for idx, rule := range s.rules {
		if rule.drop != nil {
			continue
		}
		rules = append(rules, ir.Rule{
			Source: ir.RuleSource{
				Namespace: s.spec.Namespace,
				Name:      s.spec.Name,
				Created:   s.spec.CreationTimestamp.Time,
				Index:     idx,
			},
			Hostnames: effectiveHostnames(listener.hostname, s.spec.Spec.Hostnames),
			Matches:   cloneMatches(rule.matches),
			Filters:   cloneFilters(rule.filters),
			Backend:   cloneBackend(rule.backend),
		})
	}
	return rules
}

func cloneMatches(matches []ir.Match) []ir.Match {
	cloned := slices.Clone(matches)
	for idx := range cloned {
		cloned[idx].Headers = slices.Clone(cloned[idx].Headers)
	}
	return cloned
}

func cloneFilters(filters []ir.Filter) []ir.Filter {
	cloned := slices.Clone(filters)
	for idx := range cloned {
		filter := &cloned[idx]
		filter.RequestHeaders = cloneModifier(filter.RequestHeaders)
		filter.ResponseHeaders = cloneModifier(filter.ResponseHeaders)
		if filter.Redirect != nil {
			filter.Redirect = new(*filter.Redirect)
			filter.Redirect.Path = clonePath(filter.Redirect.Path)
		}
		if filter.Rewrite != nil {
			filter.Rewrite = new(*filter.Rewrite)
			filter.Rewrite.Path = clonePath(filter.Rewrite.Path)
		}
	}
	return cloned
}

func cloneModifier(modifier *ir.HeaderModifier) *ir.HeaderModifier {
	if modifier == nil {
		return nil
	}
	return &ir.HeaderModifier{
		Set:    slices.Clone(modifier.Set),
		Add:    slices.Clone(modifier.Add),
		Remove: slices.Clone(modifier.Remove),
	}
}

func clonePath(path *ir.PathModifier) *ir.PathModifier {
	if path == nil {
		return nil
	}
	cloned := &ir.PathModifier{}
	if path.ReplaceFullPath != nil {
		cloned.ReplaceFullPath = new(*path.ReplaceFullPath)
	}
	if path.ReplacePrefixMatch != nil {
		cloned.ReplacePrefixMatch = new(*path.ReplacePrefixMatch)
	}
	return cloned
}

func cloneBackend(backend ir.Backend) ir.Backend {
	cloned := ir.Backend{Status: backend.Status, Groups: slices.Clone(backend.Groups)}
	for idx := range cloned.Groups {
		cloned.Groups[idx].Endpoints = slices.Clone(cloned.Groups[idx].Endpoints)
	}
	return cloned
}
