package attach

import (
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/diff"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// shuffles is how many reorderings of each input must give the same output.
const shuffles = 8

// want is a condition by type, status and reason, which is all the suite
// compares.
type want struct {
	kind   string
	status metav1.ConditionStatus
	reason string
}

func holds[Kind, Reason ~string](kind Kind, reason Reason) want {
	return want{kind: string(kind), status: metav1.ConditionTrue, reason: string(reason)}
}

func fails[Kind, Reason ~string](kind Kind, reason Reason) want {
	return want{kind: string(kind), status: metav1.ConditionFalse, reason: string(reason)}
}

var (
	gatewayAcceptedWant = holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonAccepted)

	listenerAccepted = holds(gatewayv1.ListenerConditionAccepted, gatewayv1.ListenerReasonAccepted)
	listenerResolved = holds(gatewayv1.ListenerConditionResolvedRefs, gatewayv1.ListenerReasonResolvedRefs)
	notConflicted    = fails(gatewayv1.ListenerConditionConflicted, gatewayv1.ListenerReasonNoConflicts)
	overlapping      = holds(gatewayv1.ListenerConditionOverlappingTLSConfig, gatewayv1.ListenerReasonOverlappingHostnames)

	routeAccepted    = holds(gatewayv1.RouteConditionAccepted, gatewayv1.RouteReasonAccepted)
	routeResolved    = holds(gatewayv1.RouteConditionResolvedRefs, gatewayv1.RouteReasonResolvedRefs)
	partiallyInvalid = holds(gatewayv1.RouteConditionPartiallyInvalid, gatewayv1.RouteReasonUnsupportedValue)

	httpRouteKinds = []gatewayv1.RouteGroupKind{routeKind("HTTPRoute")}
)

func unresolvedListener(reason gatewayv1.ListenerConditionReason) want {
	return fails(gatewayv1.ListenerConditionResolvedRefs, reason)
}

func refusedListener(reason gatewayv1.ListenerConditionReason) want {
	return fails(gatewayv1.ListenerConditionAccepted, reason)
}

func unresolvedRoute(reason gatewayv1.RouteConditionReason) want {
	return fails(gatewayv1.RouteConditionResolvedRefs, reason)
}

func rejectedRoute(reason gatewayv1.RouteConditionReason) want {
	return fails(gatewayv1.RouteConditionAccepted, reason)
}

// listenerWant is a listener status: every condition it carries is listed.
type listenerWant struct {
	name       string
	kinds      []gatewayv1.RouteGroupKind
	attached   int32
	conditions []want
}

// healthy is a listener that takes HTTPRoutes and has nothing wrong with it.
func healthy(name string, attached int32, extra ...want) listenerWant {
	return listenerWant{
		name:       name,
		kinds:      httpRouteKinds,
		attached:   attached,
		conditions: append([]want{listenerAccepted, listenerResolved, notConflicted}, extra...),
	}
}

// routeWant is a route's status entries for the Gateway, one list of
// conditions per parentRef that names it, every condition listed.
type routeWant struct {
	namespace string
	name      string
	parents   [][]want
}

func accepted(namespace, name string) routeWant {
	return routeWant{namespace: namespace, name: name, parents: [][]want{{routeAccepted, routeResolved}}}
}

// scenario is one Gateway of a cluster and everything Attach must say
// about it.
type scenario struct {
	name    string
	cluster *cluster
	gateway string
	// filters are the request filters of the Gateway's listeners, by name
	filters map[gatewayv1.SectionName][]ListenerFilter
	// problems says why each Policy named cannot be run
	problems  map[string]string
	accepted  want
	listeners []listenerWant
	routes    []routeWant
	served    func(c *cluster) *ir.Gateway
}

func run(t *testing.T, scenarios []scenario) {
	t.Helper()

	for _, current := range scenarios {
		t.Run(current.name, func(t *testing.T) {
			in := current.cluster.input(current.gateway)
			in.ListenerFilters, in.PolicyProblems = current.filters, current.problems
			out := mustAttach(t, in)
			requireConditions(t, "Gateway", out.Conditions, in.Gateway.Generation, []want{current.accepted})
			requireListeners(t, in, out, current.listeners)
			requireRoutes(t, in, out, current.routes)
			requireServed(t, out, current.served(current.cluster))
		})
	}
}

// mustAttach attaches, and fails unless the input is left as it was and
// every reordering of its slices gives the same output.
func mustAttach(t *testing.T, in *Input) *Output {
	t.Helper()

	before := snapshot(in)
	out, err := Attach(in)
	if err != nil {
		t.Fatalf("Attach() error = %v", err)
	}
	if !reflect.DeepEqual(before, snapshot(in)) {
		t.Fatal("Attach() changed its input")
	}

	requireOrderFree(t, in, out, shuffles)
	return out
}

// requireOrderFree fails unless reorderings of the input's slices give the
// output given.
func requireOrderFree(t *testing.T, in *Input, out *Output, reorderings int) {
	t.Helper()

	rng := rand.New(rand.NewPCG(1, uint64(len(in.Routes)))) //nolint:gosec // reorderings must be reproducible, not secret
	for range reorderings {
		reordered := *in
		reordered.Routes = shuffle(rng, in.Routes)
		reordered.Namespaces = shuffle(rng, in.Namespaces)
		reordered.ReferenceGrants = shuffle(rng, in.ReferenceGrants)
		reordered.Services = shuffle(rng, in.Services)
		reordered.EndpointSlices = shuffle(rng, in.EndpointSlices)
		reordered.Secrets = shuffle(rng, in.Secrets)
		reordered.Policies = shuffle(rng, in.Policies)
		again, err := Attach(&reordered)
		if err != nil {
			t.Fatalf("Attach() of reordered input error = %v", err)
		}
		requireSameOutput(t, out, again)
	}
}

func shuffle[Item any](rng *rand.Rand, items []Item) []Item {
	shuffled := slices.Clone(items)
	rng.Shuffle(len(shuffled), func(left, right int) {
		shuffled[left], shuffled[right] = shuffled[right], shuffled[left]
	})
	return shuffled
}

// snapshot deep copies every object an Input points to.
func snapshot(in *Input) []any {
	copies := make([]any, 0, 2+len(in.Routes)+len(in.Namespaces)+len(in.ReferenceGrants)+
		len(in.Services)+len(in.EndpointSlices)+len(in.Secrets))
	copies = append(copies, in.ControllerName, in.Gateway.DeepCopy())
	for _, route := range in.Routes {
		copies = append(copies, route.DeepCopy())
	}
	for _, object := range in.Namespaces {
		copies = append(copies, object.DeepCopy())
	}
	for _, object := range in.ReferenceGrants {
		copies = append(copies, object.DeepCopy())
	}
	for _, object := range in.Services {
		copies = append(copies, object.DeepCopy())
	}
	for _, object := range in.EndpointSlices {
		copies = append(copies, object.DeepCopy())
	}
	for _, object := range in.Secrets {
		copies = append(copies, object.DeepCopy())
	}
	for _, object := range in.Policies {
		copies = append(copies, object.DeepCopy())
	}
	for _, name := range slices.Sorted(maps.Keys(in.ListenerFilters)) {
		copies = append(copies, name)
		for _, filter := range in.ListenerFilters[name] {
			copies = append(copies, filter.Type, runtime.DeepCopyJSON(filter.ExternalAuth), filter.ExtensionRef.DeepCopy())
		}
	}
	return copies
}

// requireSameOutput compares two outputs whose routes may come in another
// order.
func requireSameOutput(t *testing.T, want, got *Output) {
	t.Helper()

	if !reflect.DeepEqual(want.Gateway, got.Gateway) {
		t.Fatalf("reordered input served differently:\n%s", diff.Diff(want.Gateway, got.Gateway))
	}
	if !reflect.DeepEqual(want.Conditions, got.Conditions) || !reflect.DeepEqual(want.Listeners, got.Listeners) {
		t.Fatalf("reordered input reported the Gateway differently:\n%s",
			diff.Diff([]any{want.Conditions, want.Listeners}, []any{got.Conditions, got.Listeners}))
	}
	if len(want.Routes) != len(got.Routes) {
		t.Fatalf("reordered input reported %d routes, want %d", len(got.Routes), len(want.Routes))
	}
	for _, route := range want.Routes {
		at := slices.IndexFunc(got.Routes, func(other RouteStatus) bool {
			return other.Namespace == route.Namespace && other.Name == route.Name
		})
		if at < 0 || !reflect.DeepEqual(route, got.Routes[at]) {
			t.Fatalf("reordered input reported HTTPRoute %s/%s differently", route.Namespace, route.Name)
		}
	}
}

// requireConditions checks that the conditions are exactly those wanted,
// each current and explained.
func requireConditions(t *testing.T, what string, got []metav1.Condition, generation int64, wants []want) {
	t.Helper()

	if len(got) != len(wants) {
		t.Errorf("%s has conditions %s, want %s", what, describe(got), wantsString(wants))
		return
	}
	for _, wanted := range wants {
		at := slices.IndexFunc(got, func(condition metav1.Condition) bool { return condition.Type == wanted.kind })
		if at < 0 {
			t.Errorf("%s has no %s condition", what, wanted.kind)
			continue
		}
		condition := got[at]
		if condition.Status != wanted.status || condition.Reason != wanted.reason {
			t.Errorf("%s %s = %s/%s (%q), want %s/%s",
				what, wanted.kind, condition.Status, condition.Reason, condition.Message, wanted.status, wanted.reason)
		}
		if condition.ObservedGeneration != generation {
			t.Errorf("%s %s observedGeneration = %d, want %d", what, wanted.kind, condition.ObservedGeneration, generation)
		}
		if condition.Message == "" {
			t.Errorf("%s %s has no message", what, wanted.kind)
		}
	}
}

func describe(conditions []metav1.Condition) string {
	described := make([]want, 0, len(conditions))
	for _, condition := range conditions {
		described = append(described, want{kind: condition.Type, status: condition.Status, reason: condition.Reason})
	}
	return wantsString(described)
}

func wantsString(wants []want) string {
	var text string
	for _, wanted := range wants {
		text += "[" + wanted.kind + " " + string(wanted.status) + " " + wanted.reason + "]"
	}
	return text
}

func requireListeners(t *testing.T, in *Input, out *Output, wants []listenerWant) {
	t.Helper()

	if len(out.Listeners) != len(wants) {
		t.Fatalf("%d listener statuses, want %d", len(out.Listeners), len(wants))
	}
	for idx, wanted := range wants {
		got := out.Listeners[idx]
		if string(got.Name) != wanted.name {
			t.Errorf("listener status %d is %s, want %s", idx, got.Name, wanted.name)
			continue
		}
		if len(got.SupportedKinds) != len(wanted.kinds) ||
			(len(wanted.kinds) > 0 && !reflect.DeepEqual(got.SupportedKinds, wanted.kinds)) {
			t.Errorf("listener %s supportedKinds:\n%s", wanted.name, diff.Diff(wanted.kinds, got.SupportedKinds))
		}
		if got.SupportedKinds == nil {
			t.Errorf("listener %s supportedKinds is nil, which the schema refuses", wanted.name)
		}
		if got.AttachedRoutes != wanted.attached {
			t.Errorf("listener %s attachedRoutes = %d, want %d", wanted.name, got.AttachedRoutes, wanted.attached)
		}
		requireConditions(t, "listener "+wanted.name, got.Conditions, in.Gateway.Generation, wanted.conditions)
	}
}

func requireRoutes(t *testing.T, in *Input, out *Output, wants []routeWant) {
	t.Helper()

	if len(out.Routes) != len(wants) {
		t.Fatalf("%d route statuses, want %d", len(out.Routes), len(wants))
	}
	for _, wanted := range wants {
		at := slices.IndexFunc(out.Routes, func(route RouteStatus) bool {
			return route.Namespace == wanted.namespace && route.Name == wanted.name
		})
		if at < 0 {
			t.Errorf("no status for HTTPRoute %s/%s", wanted.namespace, wanted.name)
			continue
		}
		got := out.Routes[at]
		refs := refsNaming(in.Routes[at], in.Gateway)
		if len(got.Parents) != len(wanted.parents) || len(refs) != len(wanted.parents) {
			t.Errorf("HTTPRoute %s/%s has %d parent statuses for %d parentRefs, want %d",
				wanted.namespace, wanted.name, len(got.Parents), len(refs), len(wanted.parents))
			continue
		}
		for idx, parentStatus := range got.Parents {
			what := "HTTPRoute " + wanted.namespace + "/" + wanted.name + " parent " + string(refs[idx].Name)
			if !reflect.DeepEqual(parentStatus.ParentRef, refs[idx]) {
				t.Errorf("%s reports parentRef\n%s", what, diff.Diff(refs[idx], parentStatus.ParentRef))
			}
			if parentStatus.ControllerName != testController {
				t.Errorf("%s controllerName = %s, want %s", what, parentStatus.ControllerName, testController)
			}
			requireConditions(t, what, parentStatus.Conditions, in.Routes[at].Generation, wanted.parents[idx])
		}
	}
}

// refsNaming returns a route's parentRefs that name the Gateway.
func refsNaming(route *gatewayv1.HTTPRoute, gateway *gatewayv1.Gateway) []gatewayv1.ParentReference {
	var refs []gatewayv1.ParentReference
	for _, ref := range route.Spec.ParentRefs {
		namespace := route.Namespace
		if ref.Namespace != nil {
			namespace = string(*ref.Namespace)
		}
		if string(ref.Name) == gateway.Name && namespace == gateway.Namespace {
			refs = append(refs, ref)
		}
	}
	return refs
}

func requireServed(t *testing.T, out *Output, want *ir.Gateway) {
	t.Helper()

	if !reflect.DeepEqual(out.Gateway, want) {
		t.Errorf("served:\n%s", diff.Diff(want, out.Gateway))
	}
}

// nothingServed is the intermediate form of a Gateway that serves nothing.
func nothingServed(*cluster) *ir.Gateway {
	return &ir.Gateway{}
}

func port(number int32, protocol ir.Protocol, listeners ...ir.Listener) ir.Port {
	return ir.Port{Number: number, Protocol: protocol, Listeners: listeners}
}

func servedListener(name, hostname string, certificate *ir.SecretRef, rules ...ir.Rule) ir.Listener {
	return ir.Listener{Name: name, Hostname: hostname, Certificate: certificate, Rules: rules}
}

func servedRule(source ir.RuleSource, hostnames []string, matches []ir.Match, backend ir.Backend, filters ...ir.Filter) ir.Rule {
	return ir.Rule{Source: source, Hostnames: hostnames, Matches: matches, Filters: filters, Backend: backend}
}

// group is the endpoints behind one backendRef, on the port every base
// Deployment listens on.
func group(weight int32, addresses ...string) ir.EndpointGroup {
	const targetPort = 3000
	built := ir.EndpointGroup{Weight: weight}
	for _, address := range addresses {
		built.Endpoints = append(built.Endpoints, ir.Endpoint{Address: address, Port: targetPort})
	}
	return built
}

func answering(status int) ir.Backend {
	return ir.Backend{Status: status}
}

func forwardTo(groups ...ir.EndpointGroup) ir.Backend {
	return ir.Backend{Groups: groups}
}

func matchExact(path string, headers ...ir.HeaderMatch) ir.Match {
	return ir.Match{Path: ir.PathMatch{Type: ir.PathExact, Value: path}, Headers: headers}
}

func matchPrefix(path string, headers ...ir.HeaderMatch) ir.Match {
	return ir.Match{Path: ir.PathMatch{Type: ir.PathPrefix, Value: path}, Headers: headers}
}

var (
	// anyHost is the hostnames of a route without any on a listener without one
	anyHost = []string{""}
	// everything is the match of a rule without matches
	everything = []ir.Match{matchPrefix("/")}

	infraCertificateRef = &ir.SecretRef{Namespace: infraNS, Name: infraCertificate}
)
