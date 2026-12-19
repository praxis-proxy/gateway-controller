package gatewayapi

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

const (
	testNamespace = "infra"
	testRouteName = "app"
	testImage     = "registry.example/praxis:1"
	// what the test gateway publishes under: <gateway>-<class>
	testWorkload = "edge-praxis"
)

var (
	testGatewayKey  = types.NamespacedName{Namespace: testNamespace, Name: "edge"}
	testWorkloadKey = types.NamespacedName{Namespace: testNamespace, Name: testWorkload}
)

// testConfigKey is where the test gateway's config ConfigMap is published. the
// publisher names it after the workload and its mount layout, which is the same
// for every test gateway, so it is read off one published on a client of its own.
func testConfigKey(t *testing.T) types.NamespacedName {
	t.Helper()

	c := workloadClient(t, interceptor.Funcs{}, testGateway())
	mustReconcileGateway(t, c, &translation{})
	return mountedConfigKey(t, stored(t, c, &appsv1.Deployment{}, testWorkloadKey))
}

// mountedConfigKey is the config configmap the test gateway's published
// deployment mounts.
func mountedConfigKey(t *testing.T, deploy *appsv1.Deployment) types.NamespacedName {
	t.Helper()

	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.ConfigMap != nil && strings.HasPrefix(volume.ConfigMap.Name, testWorkload+"-config-") {
			return types.NamespacedName{Namespace: testNamespace, Name: volume.ConfigMap.Name}
		}
	}
	t.Fatal("the published deployment mounts no config configmap")
	return types.NamespacedName{}
}

// workloadScheme knows the gateway api kinds and what a workload is made of.
func workloadScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := testScheme(t)
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	if err := praxisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	return scheme
}

// testGateway is a gateway of the test class as the apiserver hands it over:
// the crd defaults both conditions to Unknown until a controller writes them.
func testGateway(mutate ...func(*gatewayv1.Gateway)) *gatewayv1.Gateway {
	pending := func(conditionType gatewayv1.GatewayConditionType) metav1.Condition {
		return metav1.Condition{
			Type:               string(conditionType),
			Status:             metav1.ConditionUnknown,
			Reason:             string(gatewayv1.GatewayReasonPending),
			Message:            "Waiting for controller",
			LastTransitionTime: metav1.Unix(0, 0),
		}
	}
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name: testGatewayKey.Name, Namespace: testGatewayKey.Namespace, UID: "edge-uid", Generation: 1,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "praxis",
			Listeners: []gatewayv1.Listener{{
				Name: "http", Port: 8080, Protocol: gatewayv1.HTTPProtocolType,
			}},
		},
		Status: gatewayv1.GatewayStatus{Conditions: []metav1.Condition{
			pending(gatewayv1.GatewayConditionAccepted),
			pending(gatewayv1.GatewayConditionProgrammed),
		}},
	}
	for _, change := range mutate {
		change(gateway)
	}
	return gateway
}

// testRoute is a route in the gateway's namespace whose parentRefs name the
// gateways given.
func testRoute(name string, parents ...gatewayv1.ParentReference) *gatewayv1.HTTPRoute {
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Generation: 1},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parents},
		},
	}
}

func parentRef(name string) gatewayv1.ParentReference {
	return gatewayv1.ParentReference{Name: gatewayv1.ObjectName(name)}
}

func condition(conditionType string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: reason}
}

// theirs is a condition of a type no gateway api controller answers for.
func theirs() metav1.Condition {
	return metav1.Condition{
		Type:               "example.net/Audited",
		Status:             metav1.ConditionTrue,
		Reason:             "Audited",
		Message:            "audited",
		ObservedGeneration: 1,
		LastTransitionTime: metav1.Unix(0, 0),
	}
}

// translation is a translator whose outcomes a test sets. left alone it
// accepts the gateway, its listeners and every parentRef that names it, and
// compiles one listener on port 8080.
type translation struct {
	// what attach was given on its last call
	input *attach.Input
	// what compile was given on its last call
	compiledFrom *ir.Gateway
	// changes what attach returns
	attached func(*attach.Output)
	// replaces what compile returns
	compiled *compile.Output
	// replaces what compile returns, from what it is given
	compileFrom func(*ir.Gateway) *compile.Output
	// the calls made to MarkUnserved
	unserved []compile.Unserved
	// returned by the step of that name
	attachErr, compileErr error
}

func (tr *translation) steps() translator {
	return translator{Attach: tr.attach, MarkUnserved: tr.markUnserved, Compile: tr.compile}
}

func (tr *translation) attach(input *attach.Input) (*attach.Output, error) {
	tr.input = input
	if tr.attachErr != nil {
		return nil, tr.attachErr
	}

	gateway := input.Gateway
	out := &attach.Output{
		Gateway: &ir.Gateway{},
		Conditions: []metav1.Condition{condition(string(gatewayv1.GatewayConditionAccepted),
			metav1.ConditionTrue, string(gatewayv1.GatewayReasonAccepted))},
	}
	for i := range gateway.Spec.Listeners {
		listener := &gateway.Spec.Listeners[i]
		out.Gateway.Ports = append(out.Gateway.Ports, ir.Port{
			Number:    listener.Port,
			Protocol:  ir.ProtocolHTTP,
			Listeners: []ir.Listener{{Name: string(listener.Name)}},
		})
		out.Listeners = append(out.Listeners, gatewayv1.ListenerStatus{
			Name:           listener.Name,
			AttachedRoutes: int32(len(input.Routes)), //nolint:gosec // a handful of routes
			Conditions: []metav1.Condition{
				condition(string(gatewayv1.ListenerConditionAccepted), metav1.ConditionTrue,
					string(gatewayv1.ListenerReasonAccepted)),
				condition(string(gatewayv1.ListenerConditionResolvedRefs), metav1.ConditionTrue,
					string(gatewayv1.ListenerReasonResolvedRefs)),
			},
		})
	}
	for _, route := range input.Routes {
		status := attach.RouteStatus{Namespace: route.Namespace, Name: route.Name}
		for _, ref := range route.Spec.ParentRefs {
			if named, ok := parentGateway(route.Namespace, ref); !ok || named != client.ObjectKeyFromObject(gateway) {
				continue
			}
			status.Parents = append(status.Parents, gatewayv1.RouteParentStatus{
				ParentRef:      ref,
				ControllerName: gatewayv1.GatewayController(input.ControllerName),
				Conditions: []metav1.Condition{condition(string(gatewayv1.RouteConditionAccepted),
					metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted))},
			})
		}
		out.Routes = append(out.Routes, status)
	}
	if tr.attached != nil {
		tr.attached(out)
	}
	return out, nil
}

// markUnserved records the call and, as the real one does, reports the rule
// on its route's parent statuses.
func (tr *translation) markUnserved(attached *attach.Output, listener string, rule ir.RuleSource, message string) {
	tr.unserved = append(tr.unserved, compile.Unserved{Listener: listener, Source: rule, Message: message})
	for i := range attached.Routes {
		route := &attached.Routes[i]
		if route.Namespace != rule.Namespace || route.Name != rule.Name {
			continue
		}
		for j := range route.Parents {
			meta.SetStatusCondition(&route.Parents[j].Conditions, metav1.Condition{
				Type:    string(gatewayv1.RouteConditionResolvedRefs),
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.RouteReasonUnsupportedValue),
				Message: message,
			})
		}
	}
}

func (tr *translation) compile(gateway *ir.Gateway, opts compile.Options) (*compile.Output, error) {
	tr.compiledFrom = gateway
	if tr.compileErr != nil {
		return nil, tr.compileErr
	}
	if tr.compiled != nil {
		return tr.compiled, nil
	}
	if tr.compileFrom != nil {
		return tr.compileFrom(gateway), nil
	}
	return compiledListener(opts.Image), nil
}

// compiledListener is what compile returns for one plain listener that
// serves on its container port.
func compiledListener(image string) *compile.Output {
	return &compile.Output{
		Spec: &praxisv1alpha1.ProxySpec{
			Image: image,
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "routes",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "respond", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "static_response"},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "port-8080", Port: 8080, FilterChains: []string{"routes"}}},
		},
		Listeners: map[string]compile.ListenerExtras{"port-8080": {ServicePort: 8080}},
	}
}

// sent counts the calls that change the cluster, by what they do.
type sent struct {
	creates, updates, deletes, statuses int
	// the preconditions each delete carried, by objectKey
	deleted map[string]metav1.Preconditions
}

// objectKey tells apart objects of different kinds that share a name. a
// configmap or a serviceaccount is one whether it comes typed or as metadata.
func objectKey(obj client.Object) string {
	if partial, ok := obj.(*metav1.PartialObjectMetadata); ok {
		switch partial.Kind {
		case kindConfigMap:
			obj = &corev1.ConfigMap{ObjectMeta: partial.ObjectMeta}
		case kindServiceAccount:
			obj = &corev1.ServiceAccount{ObjectMeta: partial.ObjectMeta}
		}
	}
	return fmt.Sprintf("%T %s", obj, obj.GetName())
}

func (s *sent) total() int {
	return s.creates + s.updates + s.deletes + s.statuses
}

func (s *sent) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			s.creates++
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			s.updates++
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption,
		) error {
			s.updates++
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			s.deletes++
			options := &client.DeleteOptions{}
			options.ApplyOptions(opts)
			if s.deleted == nil {
				s.deleted = map[string]metav1.Preconditions{}
			}
			if options.Preconditions != nil {
				s.deleted[objectKey(obj)] = *options.Preconditions
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption,
		) error {
			s.statuses++
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			s.statuses++
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}
}

// workloadClient is a client with the layer's indexes, holding the test
// class and whatever else it is given.
func workloadClient(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) client.Client {
	t.Helper()

	return fake.NewClientBuilder().
		WithScheme(workloadScheme(t)).
		WithStatusSubresource(&gatewayv1.Gateway{}, &gatewayv1.HTTPRoute{}, &appsv1.Deployment{}, &corev1.Service{}).
		WithIndex(raw(httpRouteKind), indexRouteParents, routeParentKeys).
		WithIndex(raw(httpRouteKind), indexRouteStatuses, routeStatusKeys).
		WithIndex(raw(httpRouteKind), indexRouteBackends, routeBackendKeys).
		WithIndex(raw(gatewayKind), indexGatewayClass, gatewayClassKeys).
		WithIndex(raw(gatewayKind), indexGatewayPolicies, gatewayPolicyKeys).
		WithIndex(&corev1.ConfigMap{}, indexOwnerGateway, ownerGatewayKeys).
		WithIndex(&corev1.ServiceAccount{}, indexOwnerGateway, ownerGatewayKeys).
		WithIndex(&appsv1.Deployment{}, indexOwnerGateway, ownerGatewayKeys).
		WithIndex(&corev1.Service{}, indexOwnerGateway, ownerGatewayKeys).
		WithIndex(&discoveryv1.EndpointSlice{}, indexSliceService, sliceServiceKeys).
		WithObjects(testClass(ControllerName)).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		Build()
}

// gatewayReconciler reads everything through the one client, as the caches
// it has in a manager are views of the same cluster, and has every pod serve
// whatever was published, as the fake client runs none.
func gatewayReconciler(t *testing.T, c client.Client, tr *translation) *GatewayReconciler {
	return &GatewayReconciler{
		Client:     readsChecked{Client: c, t: t},
		Scheme:     c.Scheme(),
		ProxyImage: testImage,
		translator: tr.steps(),
		backends:   c,
		cache:      readsChecked{Client: c, t: t, cache: true},
		live:       c,
		lagging:    (&podsServing{ready: 1}).read,
	}
}

// readsChecked fails a test whose reconciler reads a gateway api kind the
// way a manager would not serve it from the raw informers: typed from the
// cache, which starts a second informer beside the raw one, or through the
// client, whose unstructured reads go to the apiserver. it also fails one
// that reads a configmap or a serviceaccount typed from the cache, which
// holds their metadata alone: a typed read starts an informer on the whole
// of every one.
type readsChecked struct {
	client.Client
	t *testing.T
	// whether this stands for the manager's cache rather than its client
	cache bool
}

func (r readsChecked) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.check(obj)
	return r.Client.Get(ctx, key, obj, opts...)
}

func (r readsChecked) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.check(list)
	return r.Client.List(ctx, list, opts...)
}

func (r readsChecked) check(obj runtime.Object) {
	r.t.Helper()

	switch obj.(type) {
	case *corev1.ConfigMap, *corev1.ConfigMapList, *corev1.ServiceAccount, *corev1.ServiceAccountList:
		if r.cache {
			r.t.Errorf("read %T from the cache, which holds the metadata of its kind alone", obj)
		}
		return
	}
	kind, err := apiutil.GVKForObject(obj, r.Scheme())
	if err != nil || kind.Group != gatewayv1.GroupName {
		return
	}
	_, isRaw := obj.(runtime.Unstructured)
	switch {
	case !r.cache:
		r.t.Errorf("read %s through the manager's client, not its cache", kind.Kind)
	case !isRaw:
		r.t.Errorf("read %s typed, beside the raw informer", kind.Kind)
	}
}

// asRaw returns an object as the manager's cache holds it for the layer: raw,
// with its kind set.
func asRaw(t *testing.T, obj client.Object) *unstructured.Unstructured {
	t.Helper()

	var kind schema.GroupVersionKind
	switch obj.(type) {
	case *gatewayv1.GatewayClass:
		kind = gatewayClassKind
	case *gatewayv1.Gateway:
		kind = gatewayKind
	case *gatewayv1.HTTPRoute:
		kind = httpRouteKind
	case *gatewayv1.ReferenceGrant:
		kind = referenceGrantKind
	default:
		t.Fatalf("asRaw(%T): not a kind the layer reads raw", obj)
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatalf("asRaw(%T): %v", obj, err)
	}
	rawObj := &unstructured.Unstructured{Object: content}
	rawObj.SetGroupVersionKind(kind)
	return rawObj
}

// servedNewer has the fake apiserver serve one object as a CRD newer than the
// layer's types would, with what extend adds to it raw. the fake client keeps
// objects typed, so it cannot store such fields itself.
func servedNewer(kind schema.GroupVersionKind, name types.NamespacedName, extend func(obj map[string]any)) interceptor.Funcs {
	add := func(obj *unstructured.Unstructured) {
		if obj.GroupVersionKind() == kind && client.ObjectKeyFromObject(obj) == name {
			extend(obj.Object)
		}
	}
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if rawObj, ok := obj.(*unstructured.Unstructured); ok {
				add(rawObj)
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if rawList, ok := list.(*unstructured.UnstructuredList); ok {
				for i := range rawList.Items {
					add(&rawList.Items[i])
				}
			}
			return nil
		},
	}
}

// setField sets a field of a raw object by its path, which can index lists:
// "spec.listeners[0].filters".
func setField(t *testing.T, obj map[string]any, path string, value any) {
	t.Helper()

	var at any = obj
	steps := strings.Split(path, ".")
	for depth, step := range steps {
		name, index, indexed := strings.Cut(strings.TrimSuffix(step, "]"), "[")
		fields, ok := at.(map[string]any)
		if !ok {
			t.Fatalf("setField(%s): %s is not an object", path, strings.Join(steps[:depth], "."))
		}
		if depth == len(steps)-1 && !indexed {
			fields[name] = value
			return
		}
		at = fields[name]
		if indexed {
			items, ok := at.([]any)
			n, err := strconv.Atoi(index)
			if !ok || err != nil || n >= len(items) {
				t.Fatalf("setField(%s): no item %s in %s", path, index, name)
			}
			at = items[n]
		}
	}
	t.Fatalf("setField(%s): the path ends in a list item", path)
}

// podsServing fakes what the ready pods of a workload serve: ready of them,
// with lagging not serving the revision asked about yet.
type podsServing struct {
	ready   int
	lagging []string
	// the revisions asked about, in order
	asked []string
}

func (p *podsServing) read(_ context.Context, _ *praxis.Workload, revision string) (int, []string, error) {
	p.asked = append(p.asked, revision)
	return p.ready, p.lagging, nil
}

func reconcileRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: testGatewayKey}
}

func routeKey(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: testNamespace, Name: name}
}

func reconcileGateway(t *testing.T, c client.Client, tr *translation) (ctrl.Result, error) {
	t.Helper()

	return gatewayReconciler(t, c, tr).Reconcile(t.Context(), reconcileRequest())
}

func mustReconcileGateway(t *testing.T, c client.Client, tr *translation) ctrl.Result {
	t.Helper()

	result, err := reconcileGateway(t, c, tr)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	return result
}

func stored[T client.Object](t *testing.T, c client.Client, obj T, name types.NamespacedName) T {
	t.Helper()

	if err := c.Get(t.Context(), name, obj); err != nil {
		t.Fatalf("get %T %s: %v", obj, name, err)
	}
	return obj
}

func storedGateway(t *testing.T, c client.Client) *gatewayv1.Gateway {
	t.Helper()

	return stored(t, c, &gatewayv1.Gateway{}, testGatewayKey)
}

// storedRoute reads the route the reconcile tests attach.
func storedRoute(t *testing.T, c client.Client) *gatewayv1.HTTPRoute {
	t.Helper()

	return stored(t, c, &gatewayv1.HTTPRoute{}, types.NamespacedName{Namespace: testNamespace, Name: testRouteName})
}

func requireCondition(t *testing.T, conditions []metav1.Condition, conditionType string,
	status metav1.ConditionStatus, reason string, generation int64,
) *metav1.Condition {
	t.Helper()

	got := meta.FindStatusCondition(conditions, conditionType)
	if got == nil {
		t.Fatalf("no %s condition in %v", conditionType, conditions)
	}
	if got.Status != status || got.Reason != reason {
		t.Errorf("%s = %s/%s (%s), want %s/%s", conditionType, got.Status, got.Reason, got.Message, status, reason)
	}
	if got.ObservedGeneration != generation {
		t.Errorf("%s observedGeneration = %d, want %d", conditionType, got.ObservedGeneration, generation)
	}
	return got
}

// requireProgrammed checks the gateway's Programmed condition and that its
// listener follows it.
func requireProgrammed(t *testing.T, gateway *gatewayv1.Gateway, status metav1.ConditionStatus,
	reason gatewayv1.GatewayConditionReason, listenerReason gatewayv1.ListenerConditionReason,
) *metav1.Condition {
	t.Helper()

	programmed := requireCondition(t, gateway.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed),
		status, string(reason), gateway.Generation)
	if len(gateway.Status.Listeners) != 1 {
		t.Fatalf("listener statuses = %+v, want one", gateway.Status.Listeners)
	}
	requireCondition(t, gateway.Status.Listeners[0].Conditions, string(gatewayv1.ListenerConditionProgrammed),
		status, string(listenerReason), gateway.Generation)
	return programmed
}

// controlledByProxy is an object of that name that a proxy controls, as the
// apiserver stores it: with a creation time, which the publisher's ownership
// guard takes as the sign that it exists.
func controlledByProxy[T client.Object](obj T, name string) T {
	obj.SetName(name)
	obj.SetNamespace(testNamespace)
	obj.SetCreationTimestamp(metav1.Unix(1, 0))
	obj.SetLabels(map[string]string{managedByLabel: managedByValue})
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: praxisv1alpha1.GroupVersion.String(), Kind: "Proxy", Name: testWorkload,
		UID: "proxy-uid", Controller: new(true), BlockOwnerDeletion: new(true),
	}})
	return obj
}

// markReady reports the published deployment as rolled out and ready, which
// envtest and the fake client leave to a deployment controller.
func markReady(t *testing.T, c client.Client) {
	t.Helper()

	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	deploy.Status = appsv1.DeploymentStatus{
		ObservedGeneration: deploy.Generation,
		Replicas:           *deploy.Spec.Replicas,
		UpdatedReplicas:    *deploy.Spec.Replicas,
		ReadyReplicas:      *deploy.Spec.Replicas,
		AvailableReplicas:  *deploy.Spec.Replicas,
	}
	if err := c.Status().Update(t.Context(), deploy); err != nil {
		t.Fatalf("mark the deployment ready: %v", err)
	}
}

// scale sets the replica count of the published deployment, as kubectl scale
// and a horizontalpodautoscaler do.
func scale(t *testing.T, c client.Client, replicas int32) {
	t.Helper()

	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	deploy.Spec.Replicas = &replicas
	if err := c.Update(t.Context(), deploy); err != nil {
		t.Fatalf("scale the deployment: %v", err)
	}
}

// testAddress is what the load balancer gives the published service.
const testAddress = "192.0.2.10"

// assignAddress gives the published service a load balancer address, which
// no controller does in tests.
func assignAddress(t *testing.T, c client.Client) {
	t.Helper()

	service := stored(t, c, &corev1.Service{}, testWorkloadKey)
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: testAddress}}
	if err := c.Status().Update(t.Context(), service); err != nil {
		t.Fatalf("assign the service an address: %v", err)
	}
}
