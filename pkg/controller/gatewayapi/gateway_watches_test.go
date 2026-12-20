package gatewayapi

import (
	"context"
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// watchedCluster is what the watch mappings are tested against: two gateways
// of the test class in infra, one of which takes its certificate from certs,
// and routes in apps and backends that name them.
func watchedCluster(t *testing.T) (*GatewayReconciler, map[string]client.Object) {
	t.Helper()

	inNamespace := func(name string) *gatewayv1.Namespace { return new(gatewayv1.Namespace(name)) }
	backend := func(name, namespace string) gatewayv1.HTTPBackendRef {
		ref := gatewayv1.HTTPBackendRef{}
		ref.Name = gatewayv1.ObjectName(name)
		if namespace != "" {
			ref.Namespace = inNamespace(namespace)
		}
		return ref
	}

	edge := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Listeners = append(gateway.Spec.Listeners, gatewayv1.Listener{
			Name: "https", Port: 8443, Protocol: gatewayv1.HTTPSProtocolType,
			TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{
				{Name: "shared", Namespace: inNamespace("certs")},
			}},
		})
	})
	plain := testGateway(func(gateway *gatewayv1.Gateway) { gateway.Name, gateway.UID = "plain", "plain-uid" })
	theirsGateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Name, gateway.Namespace, gateway.Spec.GatewayClassName = "theirs", "apps", "other"
	})

	app := testRoute("app", gatewayv1.ParentReference{Name: "edge", Namespace: inNamespace(testNamespace)})
	app.Namespace = "apps"
	app.Spec.Rules = []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{
		backend("web", ""), backend("api", "backends"),
	}}}
	stale := testRoute("stale")
	stale.Namespace = "apps"
	stale.Status.Parents = []gatewayv1.RouteParentStatus{
		{ParentRef: gatewayv1.ParentReference{Name: "plain", Namespace: inNamespace(testNamespace)}, ControllerName: ControllerName},
		{ParentRef: gatewayv1.ParentReference{Name: "theirs"}, ControllerName: otherController},
	}
	local := testRoute("local", gatewayv1.ParentReference{Name: "plain", Namespace: inNamespace(testNamespace)})
	local.Namespace = "backends"
	local.Spec.Rules = []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{backend("api", "")}}}

	objects := map[string]client.Object{
		"edge": edge, "plain": plain, "theirs": theirsGateway, "app": app, "stale": stale, "local": local,
	}
	c := workloadClient(t, interceptor.Funcs{}, edge, plain, theirsGateway, app, stale, local)
	return gatewayReconciler(t, c, &translation{}), objects
}

func requests(names ...string) []reconcile.Request {
	out := make([]reconcile.Request, 0, len(names))
	for _, name := range names {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: name}})
	}
	return out
}

func requireRequests(t *testing.T, what string, got, want []reconcile.Request) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s maps to %v, want %v", what, got, want)
	}
}

func TestGatewaysOfRoute(t *testing.T) {
	t.Parallel()

	r, objects := watchedCluster(t)

	requireRequests(t, "a route", r.gatewaysOfRoute(t.Context(), asRaw(t, objects["app"])), requests("edge"))
	// a parentRef that has gone still leaves the status this controller wrote
	requireRequests(t, "a route with only a status", r.gatewaysOfRoute(t.Context(), asRaw(t, objects["stale"])), requests("plain"))
}

func TestGatewaysOfClass(t *testing.T) {
	t.Parallel()

	r, _ := watchedCluster(t)

	requireRequests(t, "the class", r.gatewaysOfClass(t.Context(), asRaw(t, testClass(ControllerName))), requests("edge", "plain"))
}

// indexedGateways answers a list of raw gateways by the policy index as the
// manager's cache would, over gateways whose request filters the fake client
// cannot store.
type indexedGateways struct {
	client.Reader
	gateways []*unstructured.Unstructured
}

func (r indexedGateways) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	asked := &client.ListOptions{}
	asked.ApplyOptions(opts)
	policy, exact := asked.FieldSelector.RequiresExactMatch(indexGatewayPolicies)
	if !exact {
		return fmt.Errorf("listed gateways by %v, want the policy index", asked.FieldSelector)
	}
	found := list.(*unstructured.UnstructuredList)
	for _, gateway := range r.gateways {
		if gateway.GetNamespace() == asked.Namespace && slices.Contains(gatewayPolicyKeys(gateway), policy) {
			found.Items = append(found.Items, *gateway)
		}
	}
	return nil
}

func TestGatewaysOfPolicy(t *testing.T) {
	t.Parallel()

	guarded := func(name, namespace string, policies ...string) *unstructured.Unstructured {
		gateway := asRaw(t, testGateway(func(gateway *gatewayv1.Gateway) { gateway.Name, gateway.Namespace = name, namespace }))
		policyFilters(t, policies...)(gateway.Object)
		return gateway
	}
	r := &GatewayReconciler{cache: indexedGateways{gateways: []*unstructured.Unstructured{
		guarded("edge", testNamespace, "keys", "limits"),
		guarded("plain", testNamespace, "limits"),
		guarded("open", testNamespace),
		// a policy is named from its own namespace alone
		guarded("theirs", "apps", "keys"),
	}}}
	policy := func(name, namespace string) *praxisv1alpha1.Policy {
		return &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}

	requireRequests(t, "a policy two gateways name", r.gatewaysOfPolicy(t.Context(), policy("limits", testNamespace)),
		requests("edge", "plain"))
	requireRequests(t, "a policy one gateway names", r.gatewaysOfPolicy(t.Context(), policy("keys", testNamespace)),
		requests("edge"))
	requireRequests(t, "a policy no gateway names", r.gatewaysOfPolicy(t.Context(), policy("audit", testNamespace)), requests())
	requireRequests(t, "a policy of the name in a namespace without the gateways",
		r.gatewaysOfPolicy(t.Context(), policy("limits", "backends")), requests())
}

func TestGatewaysOfGrant(t *testing.T) {
	t.Parallel()

	r, _ := watchedCluster(t)
	grant := func(namespace, kind, from string) *gatewayv1.ReferenceGrant {
		return &gatewayv1.ReferenceGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "grant", Namespace: namespace},
			Spec: gatewayv1.ReferenceGrantSpec{From: []gatewayv1.ReferenceGrantFrom{{
				Group: gatewayv1.GroupName, Kind: gatewayv1.Kind(kind), Namespace: gatewayv1.Namespace(from),
			}}},
		}
	}
	other := grant("backends", kindHTTPRoute, "apps")
	other.Spec.From[0].Group = "example.net"

	requireRequests(t, "a grant to routes", r.gatewaysOfGrant(t.Context(), asRaw(t, grant("backends", kindHTTPRoute, "apps"))),
		requests("edge"))
	requireRequests(t, "a grant to gateways", r.gatewaysOfGrant(t.Context(), asRaw(t, grant("certs", kindGateway, testNamespace))),
		requests("edge"))
	requireRequests(t, "a grant into a namespace nothing refers to",
		r.gatewaysOfGrant(t.Context(), asRaw(t, grant("elsewhere", kindHTTPRoute, "apps"))), requests())
	requireRequests(t, "a grant to another group's kinds", r.gatewaysOfGrant(t.Context(), asRaw(t, other)), requests())
	// one that grants nothing now, for a field the controller does not know,
	// still has to reach the gateways it granted to
	newer := asRaw(t, grant("backends", kindHTTPRoute, "apps"))
	setField(t, newer.Object, "spec.extension", "on")
	requireRequests(t, "a grant with a field the controller does not know", r.gatewaysOfGrant(t.Context(), newer),
		requests("edge"))
}

func TestGatewaysOfBackend(t *testing.T) {
	t.Parallel()

	r, _ := watchedCluster(t)
	service := func(namespace, name string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}
	slice := func(namespace string, labels map[string]string) *discoveryv1.EndpointSlice {
		return &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "web-abcde", Namespace: namespace, Labels: labels}}
	}

	requireRequests(t, "a service two routes name", r.gatewaysOfService(t.Context(), service("backends", "api")),
		requests("edge", "plain"))
	requireRequests(t, "a service no route names", r.gatewaysOfService(t.Context(), service("apps", "api")), requests())
	requireRequests(t, "a service's endpoints",
		r.gatewaysOfSlice(t.Context(), slice("apps", map[string]string{discoveryv1.LabelServiceName: "web"})), requests("edge"))
	requireRequests(t, "endpoints of no service", r.gatewaysOfSlice(t.Context(), slice("apps", nil)), requests())
}

func TestGatewaysOfNamespace(t *testing.T) {
	t.Parallel()

	r, _ := watchedCluster(t)
	namespace := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	requireRequests(t, "a namespace of routes", r.gatewaysOfNamespace(t.Context(), namespace("apps")), requests("edge"))
	requireRequests(t, "a namespace without routes", r.gatewaysOfNamespace(t.Context(), namespace("certs")), requests())
}

func TestClassChanges(t *testing.T) {
	t.Parallel()

	passes := classChanges()
	class, other := testClass(ControllerName), testClass(otherController)
	withParameters := func(class *gatewayv1.GatewayClass) *gatewayv1.GatewayClass {
		class = class.DeepCopy()
		class.Spec.ParametersRef = parametersRef()
		return class
	}
	described := class.DeepCopy()
	described.Spec.Description = new("described")
	ours, theirs := asRaw(t, class), asRaw(t, other)
	refused, theirsRefused := asRaw(t, withParameters(class)), asRaw(t, withParameters(other))
	newer := asRaw(t, class)
	setField(t, newer.Object, "spec.extension", "on")

	if !passes.Create(event.CreateEvent{Object: ours}) || !passes.Delete(event.DeleteEvent{Object: ours}) {
		t.Error("a class of this controller coming or going does not pass")
	}
	if passes.Create(event.CreateEvent{Object: theirs}) || passes.Delete(event.DeleteEvent{Object: theirs}) {
		t.Error("another controller's class passes")
	}
	if !passes.Update(event.UpdateEvent{ObjectOld: ours, ObjectNew: refused}) ||
		!passes.Update(event.UpdateEvent{ObjectOld: refused, ObjectNew: ours}) {
		t.Error("a class that stops or starts being accepted does not pass")
	}
	if passes.Update(event.UpdateEvent{ObjectOld: ours, ObjectNew: asRaw(t, described)}) {
		t.Error("a change that leaves the class accepted passes")
	}
	if !passes.Update(event.UpdateEvent{ObjectOld: ours, ObjectNew: newer}) {
		t.Error("a class that gains a field the controller does not know does not pass")
	}
	if passes.Update(event.UpdateEvent{ObjectOld: theirs, ObjectNew: theirsRefused}) {
		t.Error("a change to another controller's class passes")
	}
}

func TestNamespaceLabelsChange(t *testing.T) {
	t.Parallel()

	passes := namespaceLabelsChange()
	before := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"team": "a"}}}
	relabelled := before.DeepCopy()
	relabelled.Labels["team"] = "b"
	annotated := before.DeepCopy()
	annotated.Annotations = map[string]string{"note": "changed"}

	if !passes.Update(event.TypedUpdateEvent[*corev1.Namespace]{ObjectOld: before, ObjectNew: relabelled}) {
		t.Error("a label change does not pass")
	}
	if passes.Update(event.TypedUpdateEvent[*corev1.Namespace]{ObjectOld: before, ObjectNew: annotated}) {
		t.Error("a change a namespace selector cannot see passes")
	}
	if !passes.Create(event.TypedCreateEvent[*corev1.Namespace]{Object: before}) {
		t.Error("a new namespace does not pass")
	}
}
