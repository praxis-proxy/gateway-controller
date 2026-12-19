package gatewayapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// published returns what the test gateway published, nil where it did not.
func published(t *testing.T, c client.Client) []client.Object {
	t.Helper()

	var found []client.Object
	for key, obj := range map[types.NamespacedName]client.Object{
		testConfigKey(t): &corev1.ConfigMap{},
		testWorkloadKey:  &appsv1.Deployment{},
	} {
		if err := c.Get(t.Context(), key, obj); err == nil {
			found = append(found, obj)
		} else if !apierrors.IsNotFound(err) {
			t.Fatalf("get %T %s: %v", obj, key, err)
		}
	}
	for _, obj := range []client.Object{&corev1.Service{}, &corev1.ServiceAccount{}} {
		if err := c.Get(t.Context(), testWorkloadKey, obj); err == nil {
			found = append(found, obj)
		} else if !apierrors.IsNotFound(err) {
			t.Fatalf("get %T: %v", obj, err)
		}
	}
	return found
}

func TestReconcilePublishesAWorkloadTheGatewayOwns(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway())
	tr := &translation{}

	mustReconcileGateway(t, c, tr)

	if got := published(t, c); len(got) != 4 {
		t.Fatalf("published %d objects, want a configmap, a serviceaccount, a deployment and a service", len(got))
	}
	for _, obj := range published(t, c) {
		owner := metav1.GetControllerOf(obj)
		if owner == nil || owner.Kind != kindGateway || owner.Name != testGatewayKey.Name || owner.UID != "edge-uid" {
			t.Errorf("%T controller = %+v, want the gateway", obj, owner)
		}
		if obj.GetLabels()[managedByLabel] != managedByValue {
			t.Errorf("%T labels = %v, want the managed-by label the manager's caches select on", obj, obj.GetLabels())
		}
	}
	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	if !maps.Equal(deploy.Spec.Selector.MatchLabels, workloadLabels(testWorkload)) {
		t.Errorf("deployment selector = %v, want %v", deploy.Spec.Selector.MatchLabels, workloadLabels(testWorkload))
	}
	if image := deploy.Spec.Template.Spec.Containers[0].Image; image != testImage {
		t.Errorf("image = %q, want %q", image, testImage)
	}
	// a stopping pod goes on accepting until its endpoints are gone
	if lifecycle := deploy.Spec.Template.Spec.Containers[0].Lifecycle; lifecycle == nil || lifecycle.PreStop == nil ||
		lifecycle.PreStop.Sleep == nil {
		t.Errorf("lifecycle = %+v, want a preStop sleep", lifecycle)
	}
	service := stored(t, c, &corev1.Service{}, testWorkloadKey)
	if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Errorf("service type = %s, want LoadBalancer", service.Spec.Type)
	}
	// the pods have an identity of their own, which no other gateway shares
	if account := deploy.Spec.Template.Spec.ServiceAccountName; account != testWorkload {
		t.Errorf("pods run as %q, want the gateway's serviceaccount %q", account, testWorkload)
	}
	account := stored(t, c, &corev1.ServiceAccount{}, testWorkloadKey)
	if account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Errorf("automountServiceAccountToken = %v, want false", account.AutomountServiceAccountToken)
	}

	// what attach decided is reported as it said, and the rollout is awaited
	gateway := storedGateway(t, c)
	requireCondition(t, gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.GatewayReasonAccepted), 1)
	requireProgrammed(t, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonPending, gatewayv1.ListenerReasonPending)
	if len(gateway.Status.Addresses) != 0 {
		t.Errorf("addresses = %v before the load balancer gave one", gateway.Status.Addresses)
	}

	markReady(t, c)
	mustReconcileGateway(t, c, tr)
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonAddressNotAssigned,
		gatewayv1.ListenerReasonPending)

	assignAddress(t, c)
	mustReconcileGateway(t, c, tr)
	gateway = storedGateway(t, c)
	requireProgrammed(t, gateway, metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed, gatewayv1.ListenerReasonProgrammed)
	want := []gatewayv1.GatewayStatusAddress{{Type: new(gatewayv1.IPAddressType), Value: "192.0.2.10"}}
	if !equality.Semantic.DeepEqual(gateway.Status.Addresses, want) {
		t.Errorf("addresses = %+v, want %+v", gateway.Status.Addresses, want)
	}

	// nothing has changed, so a further pass has nothing to send
	writes = sent{}
	mustReconcileGateway(t, c, tr)
	if writes.total() != 0 {
		t.Errorf("an unchanged pass sent %+v", writes)
	}
}

// the controller cannot ask the load balancer for an address, so a request
// for one it was not given is reported rather than ignored
func TestReconcileReportsAnAddressAskedForAndNotGiven(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		requested string
		status    metav1.ConditionStatus
		reason    gatewayv1.GatewayConditionReason
		listener  gatewayv1.ListenerConditionReason
	}{
		{"192.0.2.10", metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed, gatewayv1.ListenerReasonProgrammed},
		{"192.0.2.99", metav1.ConditionFalse, gatewayv1.GatewayReasonAddressNotUsable, gatewayv1.ListenerReasonPending},
	} {
		t.Run(tt.requested, func(t *testing.T) {
			t.Parallel()

			gateway := testGateway(func(gateway *gatewayv1.Gateway) {
				gateway.Spec.Addresses = []gatewayv1.GatewaySpecAddress{{Value: tt.requested}}
			})
			c := workloadClient(t, interceptor.Funcs{}, gateway)
			mustReconcileGateway(t, c, &translation{})
			markReady(t, c)
			assignAddress(t, c)
			mustReconcileGateway(t, c, &translation{})

			programmed := requireProgrammed(t, storedGateway(t, c), tt.status, tt.reason, tt.listener)
			if tt.status == metav1.ConditionFalse && !strings.Contains(programmed.Message, "IPAddress "+tt.requested) {
				t.Errorf("message = %q, want the address asked for", programmed.Message)
			}
		})
	}
}

func TestReconcileNeverTouchesAGatewayOfAnotherClass(t *testing.T) {
	t.Parallel()

	class := testClass(otherController)
	class.Name = "other"
	gateway := testGateway(func(gateway *gatewayv1.Gateway) { gateway.Spec.GatewayClassName = "other" })
	var writes sent
	c := workloadClient(t, writes.funcs(), class, gateway, testRoute(testRouteName, parentRef("edge")))
	before := storedGateway(t, c)
	tr := &translation{}

	mustReconcileGateway(t, c, tr)

	if writes.total() != 0 {
		t.Errorf("sent %+v for a gateway of another class", writes)
	}
	if tr.input != nil {
		t.Error("attached a gateway of another class")
	}
	if after := storedGateway(t, c); after.ResourceVersion != before.ResourceVersion {
		t.Errorf("resourceVersion = %s, want %s", after.ResourceVersion, before.ResourceVersion)
	}
	if got := published(t, c); len(got) != 0 {
		t.Errorf("published %d objects for a gateway of another class", len(got))
	}
}

func TestReconcileWritesAndTakesBackRouteParentStatus(t *testing.T) {
	t.Parallel()

	foreign := gatewayv1.RouteParentStatus{
		ParentRef:      parentRef("edge"),
		ControllerName: otherController,
		Conditions:     []metav1.Condition{theirs()},
	}
	otherGateway := gatewayv1.RouteParentStatus{
		ParentRef:      parentRef("other"),
		ControllerName: ControllerName,
		Conditions: []metav1.Condition{{
			Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue,
			Reason: string(gatewayv1.RouteReasonAccepted), ObservedGeneration: 1, LastTransitionTime: metav1.Unix(0, 0),
		}},
	}
	route := testRoute(testRouteName, parentRef("edge"), parentRef("other"))
	route.Status.Parents = []gatewayv1.RouteParentStatus{foreign, otherGateway}
	c := workloadClient(t, interceptor.Funcs{}, testGateway(), route)
	tr := &translation{}

	mustReconcileGateway(t, c, tr)

	parents := storedRoute(t, c).Status.Parents
	if len(parents) != 3 {
		t.Fatalf("parents = %+v, want the two found and one for the gateway", parents)
	}
	if !equality.Semantic.DeepEqual(parents[0], foreign) || !equality.Semantic.DeepEqual(parents[1], otherGateway) {
		t.Errorf("parents kept = %+v, want them as found and in place", parents[:2])
	}
	ours := parents[2]
	if ours.ControllerName != ControllerName || !equality.Semantic.DeepEqual(ours.ParentRef, parentRef("edge")) {
		t.Errorf("parent written = %+v, want this controller's for edge", ours)
	}
	requireCondition(t, ours.Conditions, string(gatewayv1.RouteConditionAccepted), metav1.ConditionTrue,
		string(gatewayv1.RouteReasonAccepted), 1)

	// the route stops naming the gateway
	route = storedRoute(t, c)
	route.Spec.ParentRefs = []gatewayv1.ParentReference{parentRef("other")}
	route.Generation = 2
	if err := c.Update(t.Context(), route); err != nil {
		t.Fatalf("update route: %v", err)
	}
	mustReconcileGateway(t, c, tr)

	parents = storedRoute(t, c).Status.Parents
	if want := []gatewayv1.RouteParentStatus{foreign, otherGateway}; !equality.Semantic.DeepEqual(parents, want) {
		t.Errorf("parents = %+v, want only the ones the gateway did not write: %+v", parents, want)
	}
	if len(tr.input.Routes) != 0 {
		t.Errorf("attached %d routes after the only one stopped naming the gateway", len(tr.input.Routes))
	}
}

// a config the gateway published under a name its mount layout no longer
// gives, as before config names carried the layout, goes once the deployment
// that mounted it has rolled out, and is looked at again until then
func TestReconcilePrunesTheConfigMapOfAnEarlierLayout(t *testing.T) {
	t.Parallel()

	earlier := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: testWorkload + "-config", Namespace: testNamespace,
		Labels: map[string]string{managedByLabel: managedByValue},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: gatewayv1.GroupVersion.String(), Kind: kindGateway, Name: testGatewayKey.Name,
			UID: "edge-uid", Controller: new(true), BlockOwnerDeletion: new(true),
		}},
	}}
	c := workloadClient(t, interceptor.Funcs{}, testGateway(), earlier)
	key := client.ObjectKeyFromObject(earlier)

	// the deployment that mounts the current config has not rolled out
	if result := mustReconcileGateway(t, c, &translation{}); result.RequeueAfter != prunePoll {
		t.Errorf("requeue after %s, want %s while the earlier configmap is kept", result.RequeueAfter, prunePoll)
	}
	if err := c.Get(t.Context(), key, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("the earlier configmap before the rollout: %v", err)
	}

	markReady(t, c)
	mustReconcileGateway(t, c, &translation{})
	if err := c.Get(t.Context(), key, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("the earlier configmap after the rollout: %v, want it gone", err)
	}
	if got := published(t, c); len(got) != 4 {
		t.Errorf("published %d objects after the prune, want a configmap, a serviceaccount, a deployment and a service", len(got))
	}
}

func TestReconcileRefusesANameAnotherOwnerHolds(t *testing.T) {
	t.Parallel()

	var writes sent
	configName := testConfigKey(t).Name
	c := workloadClient(t, writes.funcs(), testGateway(),
		controlledByProxy(&corev1.ConfigMap{}, configName),
		controlledByProxy(&appsv1.Deployment{}, testWorkload),
		controlledByProxy(&corev1.Service{}, testWorkload))
	versions := map[string]string{}
	for _, obj := range published(t, c) {
		versions[objectKey(obj)] = obj.GetResourceVersion()
	}

	result := mustReconcileGateway(t, c, &translation{})

	// the gateway is valid; what it needs cannot be created
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
		gatewayv1.ListenerReasonPending)
	if want := fmt.Sprintf(`ConfigMap %q exists and is controlled by Proxy "edge-praxis"`, configName); !strings.Contains(programmed.Message, want) {
		t.Errorf("message = %q, want it to name the holder: %s", programmed.Message, want)
	}
	if result.RequeueAfter != clashPoll {
		t.Errorf("requeue after %s, want %s: no watch reports the name coming free", result.RequeueAfter, clashPoll)
	}
	if writes.creates != 0 || writes.updates != 0 || writes.deletes != 0 {
		t.Errorf("sent %+v to objects another owner holds", writes)
	}
	for _, obj := range published(t, c) {
		if obj.GetResourceVersion() != versions[objectKey(obj)] {
			t.Errorf("%s was written to", objectKey(obj))
		}
	}
}

// the pods would run as an account of that name, whoever made it and whatever
// it is allowed, so one the gateway does not control stops the workload
func TestReconcileRefusesAServiceAccountAnotherOwnerHolds(t *testing.T) {
	t.Parallel()

	theirs := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: testWorkload, Namespace: testNamespace, CreationTimestamp: metav1.Unix(1, 0),
	}}
	c := workloadClient(t, interceptor.Funcs{}, testGateway(), theirs)

	result := mustReconcileGateway(t, c, &translation{})

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
		gatewayv1.ListenerReasonPending)
	if want := `ServiceAccount "edge-praxis" exists and has no controller`; !strings.Contains(programmed.Message, want) {
		t.Errorf("message = %q, want it to name the holder: %s", programmed.Message, want)
	}
	if result.RequeueAfter != clashPoll {
		t.Errorf("requeue after %s, want %s: no watch reports the name coming free", result.RequeueAfter, clashPoll)
	}
	if err := c.Get(t.Context(), testWorkloadKey, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("get deployment = %v, want none: its pods would run as the account", err)
	}
	if got := stored(t, c, &corev1.ServiceAccount{}, testWorkloadKey); got.ResourceVersion != theirs.ResourceVersion ||
		len(got.OwnerReferences) != 0 {
		t.Errorf("serviceaccount = %+v, want it left as it was", got.ObjectMeta)
	}
}

// the publisher checks the families only of a service the gateway controls,
// so a foreign service whose families differ is reported as held, not as a
// family change the gateway's owner could undo by deleting it.
func TestReconcileReportsAForeignServiceWithOtherFamiliesAsHeld(t *testing.T) {
	t.Parallel()

	service := controlledByProxy(&corev1.Service{}, testWorkload)
	service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
	c := workloadClient(t, interceptor.Funcs{}, testGateway(), service)

	mustReconcileGateway(t, c, &translation{})

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
		gatewayv1.ListenerReasonPending)
	if want := `Service "edge-praxis" exists and is controlled by Proxy`; !strings.Contains(programmed.Message, want) {
		t.Errorf("message = %q, want %s", programmed.Message, want)
	}
}

func TestReconcileTakesBackWhatADeletedGatewayLeft(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway(), testRoute(testRouteName, parentRef("edge")))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)
	versions := map[string]string{}
	for _, obj := range published(t, c) {
		versions[objectKey(obj)] = obj.GetResourceVersion()
	}

	if err := c.Delete(t.Context(), storedGateway(t, c)); err != nil {
		t.Fatalf("delete gateway: %v", err)
	}
	writes = sent{}
	mustReconcileGateway(t, c, tr)

	if got := published(t, c); len(got) != 0 {
		t.Errorf("%d published objects outlived the gateway", len(got))
	}
	if writes.deletes != 4 {
		t.Errorf("sent %d deletes, want one for each published object", writes.deletes)
	}
	// each delete is of the object as it was read
	for key, version := range versions {
		precondition := writes.deleted[key]
		if precondition.UID == nil || precondition.ResourceVersion == nil || *precondition.ResourceVersion != version {
			t.Errorf("delete of %s carried %+v, want its uid and resourceVersion %s", key, precondition, version)
		}
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v after the gateway went", parents)
	}
}

// the garbage collector removes a deleted gateway's objects as its deletion
// asks, so the controller only takes back the route statuses while it goes.
func TestReconcileLeavesAGoingGatewaysObjectsToTheGarbageCollector(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Finalizers = []string{"example.net/hold"}
	})
	c := workloadClient(t, interceptor.Funcs{}, gateway, testRoute(testRouteName, parentRef("edge")))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	if err := c.Delete(t.Context(), storedGateway(t, c)); err != nil {
		t.Fatalf("delete gateway: %v", err)
	}
	tr.input = nil
	mustReconcileGateway(t, c, tr)

	if got := published(t, c); len(got) != 4 {
		t.Errorf("%d published objects left, want all four for the garbage collector", len(got))
	}
	if tr.input != nil {
		t.Error("attached a gateway on its way out")
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v while the gateway goes", parents)
	}
}

// nothing can be created in a namespace being deleted, which takes the
// gateway and what it published with it
func TestReconcilePublishesNothingInANamespaceBeingDeleted(t *testing.T) {
	t.Parallel()

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: testNamespace, Finalizers: []string{"kubernetes"}, DeletionTimestamp: new(metav1.Now()),
	}}
	var writes sent
	route := testRoute(testRouteName, parentRef("edge"))
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef: parentRef("edge"), ControllerName: ControllerName,
		Conditions: []metav1.Condition{condition(string(gatewayv1.RouteConditionAccepted), metav1.ConditionTrue, "Accepted")},
	}}
	c := workloadClient(t, writes.funcs(), namespace, testGateway(), route)
	tr := &translation{}

	mustReconcileGateway(t, c, tr)

	if tr.input != nil || writes.creates+writes.updates+writes.deletes != 0 {
		t.Errorf("attached %v and sent %+v for a gateway whose namespace is being deleted", tr.input != nil, writes)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v while the gateway goes", parents)
	}
}

func TestReconcileTakesBackWhatAGatewayLeftWhenItMovesClass(t *testing.T) {
	t.Parallel()

	class := testClass(otherController)
	class.Name = "other"
	c := workloadClient(t, interceptor.Funcs{}, class, testGateway(), testRoute(testRouteName, parentRef("edge")))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	gateway := storedGateway(t, c)
	gateway.Spec.GatewayClassName = "other"
	if err := c.Update(t.Context(), gateway); err != nil {
		t.Fatalf("move the gateway to another class: %v", err)
	}
	moved := storedGateway(t, c)
	mustReconcileGateway(t, c, tr)

	if got := published(t, c); len(got) != 0 {
		t.Errorf("%d published objects outlived the move", len(got))
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v after the gateway moved", parents)
	}
	// its conditions are the new controller's to write now
	if after := storedGateway(t, c); after.ResourceVersion != moved.ResourceVersion {
		t.Errorf("wrote to the gateway after it moved class")
	}
}

// mountedConfig is the config configmap the deployment of that name mounts.
func mountedConfig(t *testing.T, c client.Client, workload string) *corev1.ConfigMap {
	t.Helper()

	deploy := stored(t, c, &appsv1.Deployment{}, types.NamespacedName{Namespace: testNamespace, Name: workload})
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.ConfigMap != nil && strings.HasPrefix(volume.ConfigMap.Name, workload+"-config-") {
			return stored(t, c, &corev1.ConfigMap{}, types.NamespacedName{Namespace: testNamespace, Name: volume.ConfigMap.Name})
		}
	}
	t.Fatalf("deployment %s mounts no config configmap", workload)
	return nil
}

// a gateway moved to another class of this controller is published under that
// class's name, and what it published under the old one goes, each object as
// it was read. the record of its certificate copies stays, as the copies
// follow the gateway's name alone, and so does what it does not control.
func TestReconcileTakesBackTheOldWorkloadWhenAGatewayMovesToAnotherOfItsClasses(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	// the old workload's name starts with the new one's
	gateway.Spec.GatewayClassName = "praxis-internal"
	internal := testClass(ControllerName)
	internal.Name = "praxis-internal"
	// what an earlier gateway of the same name left for the garbage collector,
	// which the owner index finds by that name
	earlier := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "edge-retired", Namespace: testNamespace,
		Labels: map[string]string{managedByLabel: managedByValue},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: gatewayv1.GroupVersion.String(), Kind: kindGateway, Name: testGatewayKey.Name,
			UID: "earlier-uid", Controller: new(true), BlockOwnerDeletion: new(true),
		}},
	}}
	var writes sent
	c := workloadClient(t, writes.funcs(), internal, gateway, sourceSecret(source, "shared"), earlier)
	mustReconcileGateway(t, c, tr)
	old := types.NamespacedName{Namespace: testNamespace, Name: testWorkload + "-internal"}
	left := []client.Object{
		mountedConfig(t, c, old.Name), stored(t, c, &corev1.ServiceAccount{}, old), stored(t, c, &appsv1.Deployment{}, old),
		stored(t, c, &corev1.Service{}, old),
	}
	earlier = stored(t, c, &appsv1.Deployment{}, client.ObjectKeyFromObject(earlier))

	moved := storedGateway(t, c)
	moved.Spec.GatewayClassName = "praxis"
	if err := c.Update(t.Context(), moved); err != nil {
		t.Fatalf("move the gateway: %v", err)
	}
	writes = sent{}
	mustReconcileGateway(t, c, tr)

	mountedConfig(t, c, testWorkload)
	stored(t, c, &corev1.Service{}, testWorkloadKey)
	stored(t, c, &corev1.ServiceAccount{}, testWorkloadKey)
	if writes.deletes != len(left) {
		t.Errorf("sent %d deletes, want one for each object of the old workload", writes.deletes)
	}
	for _, obj := range left {
		key, version := objectKey(obj), obj.GetResourceVersion()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("get %s = %v after the move, want it gone", key, err)
		}
		if precondition := writes.deleted[key]; precondition.UID == nil || precondition.ResourceVersion == nil ||
			*precondition.ResourceVersion != version {
			t.Errorf("delete of %s carried %+v, want its uid and resourceVersion %s", key, precondition, version)
		}
	}
	stored(t, c, &corev1.Secret{}, copyKey(source))
	if got := recordedCopies(t, c); !slices.Equal(got, []string{copyKey(source).Name}) {
		t.Errorf("recorded %v after the move, want the copy the new workload serves", got)
	}
	if got := stored(t, c, &appsv1.Deployment{}, client.ObjectKeyFromObject(earlier)); got.ResourceVersion != earlier.ResourceVersion {
		t.Error("wrote to what an earlier gateway of the same name left")
	}

	// nothing has changed since, so a further pass has nothing to send
	writes = sent{}
	mustReconcileGateway(t, c, tr)
	if writes.total() != 0 {
		t.Errorf("an unchanged pass sent %+v", writes)
	}
}

// what a gateway published under its old class goes on serving until the
// workload of its new class is published, whatever stops that
func TestReconcileKeepsTheOldWorkloadUntilTheNewOneIsPublished(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// in the cluster before the gateway moves
		objects []client.Object
		funcs   interceptor.Funcs
		wantErr bool
	}{
		{
			name:    "another owner holds the new name",
			objects: []client.Object{controlledByProxy(&appsv1.Deployment{}, testWorkload)},
		},
		{
			name: "a write to the new workload fails",
			funcs: interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok && obj.GetName() == testWorkload {
						return apierrors.NewServiceUnavailable("etcd is unavailable")
					}
					return c.Create(ctx, obj, opts...)
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			internal := testClass(ControllerName)
			internal.Name = "praxis-internal"
			gateway := testGateway(func(gateway *gatewayv1.Gateway) { gateway.Spec.GatewayClassName = "praxis-internal" })
			c := workloadClient(t, tt.funcs, append([]client.Object{internal, gateway}, tt.objects...)...)
			tr := &translation{}
			mustReconcileGateway(t, c, tr)
			old := types.NamespacedName{Namespace: testNamespace, Name: testWorkload + "-internal"}
			left := []client.Object{
				mountedConfig(t, c, old.Name), stored(t, c, &appsv1.Deployment{}, old), stored(t, c, &corev1.Service{}, old),
			}

			moved := storedGateway(t, c)
			moved.Spec.GatewayClassName = "praxis"
			if err := c.Update(t.Context(), moved); err != nil {
				t.Fatalf("move the gateway: %v", err)
			}
			if _, err := reconcileGateway(t, c, tr); (err != nil) != tt.wantErr {
				t.Fatalf("Reconcile() error = %v, want an error: %t", err, tt.wantErr)
			}

			for _, obj := range left {
				key, version := objectKey(obj), obj.GetResourceVersion()
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil || obj.GetResourceVersion() != version {
					t.Errorf("get %s = %v, resourceVersion %s, want it as it was at %s", key, err, obj.GetResourceVersion(), version)
				}
			}
		})
	}
}

// the controller does not provision gateways of a class it does not accept,
// so one is left as if it had moved to another class, and told why.
func TestReconcileServesNoGatewayOfAClassItDoesNotAccept(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway(), testRoute(testRouteName, parentRef("edge")))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	setParameters := func(ref *gatewayv1.ParametersReference) {
		t.Helper()
		class := stored(t, c, &gatewayv1.GatewayClass{}, types.NamespacedName{Name: "praxis"})
		class.Spec.ParametersRef = ref
		if err := c.Update(t.Context(), class); err != nil {
			t.Fatalf("update class: %v", err)
		}
	}
	setParameters(parametersRef())
	tr.input = nil
	mustReconcileGateway(t, c, tr)

	if tr.input != nil {
		t.Error("attached a gateway of a class the controller does not accept")
	}
	if got := published(t, c); len(got) != 0 {
		t.Errorf("%d published objects outlived the class's acceptance", len(got))
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v for a gateway that is not served", parents)
	}
	gateway := storedGateway(t, c)
	accepted := requireCondition(t, gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionFalse, string(gatewayv1.GatewayReasonInvalid), 1)
	if want := `GatewayClass "praxis" is not accepted: spec.parametersRef is set`; !strings.Contains(accepted.Message, want) {
		t.Errorf("message = %q, want %s", accepted.Message, want)
	}
	requireProgrammed(t, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid, gatewayv1.ListenerReasonInvalid)

	// told once, it has nothing more to send
	writes = sent{}
	mustReconcileGateway(t, c, tr)
	if writes.total() != 0 {
		t.Errorf("a further pass sent %+v", writes)
	}

	// accepted again, it is served again
	setParameters(nil)
	mustReconcileGateway(t, c, tr)
	if got := published(t, c); len(got) != 4 {
		t.Errorf("published %d objects once the class is accepted again, want 4", len(got))
	}
	requireCondition(t, storedGateway(t, c).Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.GatewayReasonAccepted), 1)
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 1 {
		t.Errorf("parents = %+v once the class is accepted again", parents)
	}
}

func TestReconcileLooksAgainForACertificateThatDoesNotResolve(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway())
	tr := &translation{attached: func(out *attach.Output) {
		meta.SetStatusCondition(&out.Listeners[0].Conditions, condition(string(gatewayv1.ListenerConditionResolvedRefs),
			metav1.ConditionFalse, string(gatewayv1.ListenerReasonInvalidCertificateRef)))
	}}

	if result := mustReconcileGateway(t, c, tr); result.RequeueAfter != certificatePoll {
		t.Errorf("requeue after %s, want %s: secrets are not watched", result.RequeueAfter, certificatePoll)
	}

	tr.attached = nil
	if result := mustReconcileGateway(t, c, tr); result.RequeueAfter != 0 {
		t.Errorf("requeue after %s once the certificate resolves", result.RequeueAfter)
	}
}

func TestReconcileReportsTheRulesCompileLeavesOut(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	unserved := []compile.Unserved{{
		Listener: "http",
		Source:   ir.RuleSource{Namespace: testNamespace, Name: testRouteName, Index: 0},
		Message:  "query parameter matches are not supported",
	}}
	compiled := compiledListener(testImage)
	compiled.Unserved = unserved
	tr := &translation{compiled: compiled}

	mustReconcileGateway(t, c, tr)

	if !reflect.DeepEqual(tr.unserved, unserved) {
		t.Errorf("MarkUnserved got %+v, want %+v", tr.unserved, unserved)
	}
	// marked before the route status is written
	parents := storedRoute(t, c).Status.Parents
	if len(parents) != 1 {
		t.Fatalf("parents = %+v, want one", parents)
	}
	requireCondition(t, parents[0].Conditions, string(gatewayv1.RouteConditionResolvedRefs), metav1.ConditionFalse,
		string(gatewayv1.RouteReasonUnsupportedValue), 1)
}

func TestReconcileReportsACompileFailureAndKeepsWhatServes(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	tr.compileErr = errors.New("too many ports")
	writes = sent{}
	result, err := reconcileGateway(t, c, tr)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v, want neither a retry nor an error: the same input fails the same way", result, err)
	}

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid,
		gatewayv1.ListenerReasonInvalid)
	if !strings.Contains(programmed.Message, "too many ports") {
		t.Errorf("message = %q, want the compile error", programmed.Message)
	}
	if writes.creates != 0 || writes.updates != 0 || writes.deletes != 0 {
		t.Errorf("sent %+v to the published workload, which goes on serving", writes)
	}
}

func TestReconcileReturnsAnAttachFailure(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway())
	failure := errors.New("attach failed")

	if _, err := reconcileGateway(t, c, &translation{attachErr: failure}); !errors.Is(err, failure) {
		t.Fatalf("Reconcile() error = %v, want %v", err, failure)
	}
	if writes.total() != 0 {
		t.Errorf("sent %+v with nothing attached", writes)
	}
}

func TestReconcileTakesDownTheWorkloadWhenNothingIsServed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// attached changes what attach returns
		attached func(*attach.Output)
		message  string
	}{
		{
			name:     "attach serves no listener",
			attached: func(out *attach.Output) { out.Gateway.Ports = nil },
			message:  "No listener can be served",
		},
		{
			name:    "no valid listener compiles",
			message: "No valid listener compiles to Praxis configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := workloadClient(t, interceptor.Funcs{}, testGateway())
			tr := &translation{}
			mustReconcileGateway(t, c, tr)

			tr.attached, tr.compiled = tt.attached, &compile.Output{}
			mustReconcileGateway(t, c, tr)

			if got := published(t, c); len(got) != 0 {
				t.Errorf("%d published objects serve listeners that are no longer served", len(got))
			}
			programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid,
				gatewayv1.ListenerReasonInvalid)
			if !strings.Contains(programmed.Message, tt.message) {
				t.Errorf("message = %q, want %q", programmed.Message, tt.message)
			}
		})
	}
}

// a listener is programmed only where compile made something of its port and
// did not say it left the listener out or narrowed it, whatever attach
// thought of it
func TestReconcileProgramsOnlyTheListenersCompileServed(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Listeners = append(gateway.Spec.Listeners,
			gatewayv1.Listener{Name: "narrowed", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
			gatewayv1.Listener{Name: "https", Port: 8443, Protocol: gatewayv1.HTTPSProtocolType})
	})
	c := workloadClient(t, interceptor.Funcs{}, gateway)
	compiled := compiledListener(testImage)
	compiled.Spec.Listeners = append(compiled.Spec.Listeners,
		praxisv1alpha1.Listener{Name: "port-8081", Port: 8081, FilterChains: []string{"routes"}})
	compiled.Listeners["port-8081"] = compile.ListenerExtras{ServicePort: 8081}
	compiled.UnservedListeners = []compile.UnservedListener{{Name: "narrowed", Message: "serves fewer hostnames"}}

	mustReconcileGateway(t, c, &translation{compiled: compiled})
	markReady(t, c)
	assignAddress(t, c)
	mustReconcileGateway(t, c, &translation{compiled: compiled})

	stored := storedGateway(t, c)
	requireCondition(t, stored.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed), metav1.ConditionTrue,
		string(gatewayv1.GatewayReasonProgrammed), 1)
	if len(stored.Status.Listeners) != 3 {
		t.Fatalf("listeners = %+v, want three", stored.Status.Listeners)
	}
	http := stored.Status.Listeners[0]
	requireCondition(t, http.Conditions, string(gatewayv1.ListenerConditionProgrammed),
		metav1.ConditionTrue, string(gatewayv1.ListenerReasonProgrammed), 1)

	// compile's own word, and nothing else about the listener changed
	narrowed := stored.Status.Listeners[1]
	programmed := requireCondition(t, narrowed.Conditions, string(gatewayv1.ListenerConditionProgrammed),
		metav1.ConditionFalse, string(gatewayv1.ListenerReasonInvalid), 1)
	if programmed.Message != "serves fewer hostnames" {
		t.Errorf("narrowed message = %q, want compile's", programmed.Message)
	}
	requireCondition(t, narrowed.Conditions, string(gatewayv1.ListenerConditionAccepted), metav1.ConditionTrue,
		string(gatewayv1.ListenerReasonAccepted), 1)
	requireCondition(t, narrowed.Conditions, string(gatewayv1.ListenerConditionResolvedRefs), metav1.ConditionTrue,
		string(gatewayv1.ListenerReasonResolvedRefs), 1)
	if narrowed.AttachedRoutes != http.AttachedRoutes {
		t.Errorf("narrowed attachedRoutes = %d, want attach's %d", narrowed.AttachedRoutes, http.AttachedRoutes)
	}

	https := requireCondition(t, stored.Status.Listeners[2].Conditions, string(gatewayv1.ListenerConditionProgrammed),
		metav1.ConditionFalse, string(gatewayv1.ListenerReasonInvalid), 1)
	if !strings.Contains(https.Message, "Nothing on port 8443 compiles") {
		t.Errorf("https message = %q, want why port 8443 is not served", https.Message)
	}
}

// compile is never given a listener whose certificate is in another
// namespace, so a workload carrying one is refused whole should it get one
// runs reads the metadata of what the test gateway runs: each object it
// published, and the pod template.
func runs(t *testing.T, c client.Client) map[string]metav1.Object {
	t.Helper()

	metadata := map[string]metav1.Object{}
	for _, obj := range published(t, c) {
		metadata[fmt.Sprintf("%T", obj)] = obj
		if deploy, ok := obj.(*appsv1.Deployment); ok {
			metadata["pod template"] = &deploy.Spec.Template.ObjectMeta
		}
	}
	return metadata
}

// a gateway's infrastructure labels and annotations reach everything it runs,
// its pods included, and one taken off the gateway is taken off them all
func TestReconcilePutsTheInfrastructureMetadataOnWhatItRuns(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
			Labels:      map[gatewayv1.LabelKey]gatewayv1.LabelValue{"example.com/team": "edge", "tier": "frontend"},
			Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/owner": "edge-team"},
		}
	})
	var writes sent
	c := workloadClient(t, writes.funcs(), gateway)
	tr := &translation{}
	mustReconcileGateway(t, c, tr)
	// what was put on and recorded is put on and recorded the same again
	writes = sent{}
	mustReconcileGateway(t, c, tr)
	if writes.total() != 0 {
		t.Errorf("an unchanged pass sent %+v", writes)
	}

	want := map[string]string{
		"example.com/team":                 "edge",
		"tier":                             "frontend",
		gatewayv1.GatewayNameLabelKey:      testGatewayKey.Name,
		gatewayv1.GatewayClassNameLabelKey: "praxis",
	}
	found := runs(t, c)
	if len(found) != 5 {
		t.Fatalf("read %d objects and templates, want four objects and the pod template", len(found))
	}
	for what, obj := range found {
		for key, value := range want {
			if got, ok := obj.GetLabels()[key]; !ok || got != value {
				t.Errorf("%s label %s = %q, want %q", what, key, got, value)
			}
		}
		if got := obj.GetAnnotations()["example.com/owner"]; got != "edge-team" {
			t.Errorf("%s annotations = %v, want the infrastructure's", what, obj.GetAnnotations())
		}
	}

	updated := storedGateway(t, c)
	delete(updated.Spec.Infrastructure.Labels, "tier")
	if err := c.Update(t.Context(), updated); err != nil {
		t.Fatalf("update the gateway: %v", err)
	}
	mustReconcileGateway(t, c, tr)
	for what, obj := range runs(t, c) {
		if labels := obj.GetLabels(); labels["example.com/team"] != "edge" || labels["tier"] != "" {
			t.Errorf("%s labels = %v, want the one taken off the gateway gone and the other kept", what, labels)
		}
	}
}

func TestReconcileRefusesWhatTheWorkloadCannotCarryYet(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway())
	compiled := compiledListener(testImage)
	compiled.Listeners["port-8080"] = compile.ListenerExtras{ServicePort: 8080, Certificates: []compile.Certificate{
		{Secret: ir.SecretRef{Namespace: "certs", Name: "shared"}},
	}}

	mustReconcileGateway(t, c, &translation{compiled: compiled})

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid,
		gatewayv1.ListenerReasonInvalid)
	if !strings.Contains(programmed.Message, "certificate Secret certs/shared is not in the Gateway's namespace") {
		t.Errorf("message = %q, want the certificate it cannot serve", programmed.Message)
	}
	if writes.creates != 0 {
		t.Errorf("created %d objects for a workload it could not carry", writes.creates)
	}
}

// tlsSecret is a kubernetes.io/tls Secret in the gateway's namespace.
func tlsSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": []byte(name + " certificate"), "tls.key": []byte(name + " key")},
	}
}

// what compile gives a gateway listening on 443 with a certificate for each of
// two hostnames: an unprivileged container port, and the Gateway port for the
// Service.
func compiledHTTPS(image string) *compile.Output {
	compiled := compiledListener(image)
	compiled.Spec.Listeners = []praxisv1alpha1.Listener{{Name: "port-443", Port: 8443, FilterChains: []string{"routes"}}}
	compiled.Listeners = map[string]compile.ListenerExtras{"port-443": {ServicePort: 443, Certificates: []compile.Certificate{
		{Secret: ir.SecretRef{Namespace: testNamespace, Name: "a"}, ServerNames: []string{"a.example.com"}},
		{Secret: ir.SecretRef{Namespace: testNamespace, Name: "b"}, ServerNames: []string{"b.example.com"}, Default: true},
	}}}
	return compiled
}

func TestReconcilePublishesAPrivilegedPortWithSeveralCertificates(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Listeners = []gatewayv1.Listener{{Name: "https", Port: 443, Protocol: gatewayv1.HTTPSProtocolType}}
	})
	c := workloadClient(t, interceptor.Funcs{}, gateway, tlsSecret("a"), tlsSecret("b"))

	result := mustReconcileGateway(t, c, &translation{compiled: compiledHTTPS(testImage)})

	service := stored(t, c, &corev1.Service{}, testWorkloadKey)
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 443 ||
		service.Spec.Ports[0].TargetPort.String() != "port-443" {
		t.Errorf("service ports = %+v, want 443 to the named container port", service.Spec.Ports)
	}
	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	secrets := []string{}
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.Secret != nil {
			secrets = append(secrets, volume.Secret.SecretName)
		}
	}
	if !slices.Equal(secrets, []string{"a", "b"}) {
		t.Errorf("mounted secrets = %v, want both certificates", secrets)
	}
	for _, obj := range published(t, c) {
		if got := obj.GetLabels()[gatewayv1.GatewayNameLabelKey]; got != testGatewayKey.Name {
			t.Errorf("%s gateway-name label = %q, want %q", objectKey(obj), got, testGatewayKey.Name)
		}
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	// the certificates are read only when praxis starts, so their secrets are
	// looked at again for a change that has to roll the pods
	if result.RequeueAfter != rotationPoll {
		t.Errorf("requeue after %s, want %s", result.RequeueAfter, rotationPoll)
	}

	// and still are while the load balancer has yet to give an address
	markReady(t, c)
	result = mustReconcileGateway(t, c, &translation{compiled: compiledHTTPS(testImage)})
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonAddressNotAssigned,
		gatewayv1.ListenerReasonPending)
	if result.RequeueAfter != rotationPoll {
		t.Errorf("requeue after %s without an address, want %s", result.RequeueAfter, rotationPoll)
	}
}

// livePod is a running pod of the test workload's deployment.
func livePod() *corev1.Pod {
	labels := workloadLabels(testWorkload)
	labels[appsv1.DefaultDeploymentUniqueLabelKey] = "5d4f"
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: testWorkload + "-5d4f-x2k9q", Namespace: testNamespace, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(), Kind: "ReplicaSet", Name: testWorkload + "-5d4f",
				UID: "replicaset-uid", Controller: new(true),
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// the manager's client reads pods from its cache, where the first list would
// start an informer on every pod in the cluster, so the publisher must read
// them some other way.
func TestReconcilePromptsThePodsReadingThemDirectly(t *testing.T) {
	t.Parallel()

	direct := workloadClient(t, interceptor.Funcs{}, testGateway(), livePod())
	cached := errors.New("pods read through the manager's client")
	patched := 0
	r := gatewayReconciler(t, interceptor.NewClient(direct.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				return cached
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return cached
			}
			return c.List(ctx, list, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				patched++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}), &translation{})
	r.live = direct

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: testGatewayKey}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	pod := stored(t, direct, &corev1.Pod{}, client.ObjectKeyFromObject(livePod()))
	if patched != 1 || len(pod.Annotations) == 0 {
		t.Errorf("patched the pod %d times, annotations %v, want it prompted once", patched, pod.Annotations)
	}

	reader := livePods{Client: r.Client, pods: direct}
	if err := reader.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{}); err != nil {
		t.Errorf("Get() of a pod = %v, want it read directly", err)
	}
	if err := reader.Get(t.Context(), testWorkloadKey, &appsv1.Deployment{}); err != nil {
		t.Errorf("Get() of a deployment = %v", err)
	}
}

// a merge patch replaces each list whole, so a status computed from a read
// that predates another writer's change has to conflict, not land, and the
// conflict is retried rather than reported as a failure.
func TestReconcileGatewayConflictsOnAStaleRead(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// target is the kind whose first status write races another writer's
		target client.Object
		// race is that writer's change, made to a fresh read
		race func(obj client.Object)
		// kept checks the change survived the retry
		kept func(t *testing.T, c client.Client)
	}{
		{
			name:   "gateway",
			target: &gatewayv1.Gateway{},
			race: func(obj client.Object) {
				gateway := obj.(*gatewayv1.Gateway) //nolint:forcetypeassert // target says what it is
				gateway.Status.Conditions = append(gateway.Status.Conditions, theirs())
			},
			kept: func(t *testing.T, c client.Client) {
				t.Helper()
				if got := meta.FindStatusCondition(storedGateway(t, c).Status.Conditions, theirs().Type); got == nil {
					t.Error("another writer's condition was dropped")
				}
			},
		},
		{
			name:   "route",
			target: &gatewayv1.HTTPRoute{},
			race: func(obj client.Object) {
				route := obj.(*gatewayv1.HTTPRoute) //nolint:forcetypeassert // target says what it is
				route.Status.Parents = append(route.Status.Parents, gatewayv1.RouteParentStatus{
					ParentRef: parentRef("theirs"), ControllerName: otherController,
					Conditions: []metav1.Condition{theirs()},
				})
			},
			kept: func(t *testing.T, c client.Client) {
				t.Helper()
				parents := storedRoute(t, c).Status.Parents
				if len(parents) != 2 || parents[0].ControllerName != otherController {
					t.Errorf("parents = %+v, want another writer's entry kept beside this controller's", parents)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			raced := false
			c := workloadClient(t, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					// the layer writes route status raw, so the kind is what tells
					written, err := apiutil.GVKForObject(obj, c.Scheme())
					if err != nil {
						return err
					}
					target, err := apiutil.GVKForObject(tt.target, c.Scheme())
					if err != nil {
						return err
					}
					if !raced && written == target {
						raced = true
						fresh := tt.target.DeepCopyObject().(client.Object) //nolint:forcetypeassert // a copy of a client.Object
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
							return err
						}
						tt.race(fresh)
						if err := c.Status().Update(ctx, fresh); err != nil {
							return err
						}
					}
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}, testGateway(), testRoute(testRouteName, parentRef("edge")))
			tr := &translation{}

			if result, err := reconcileGateway(t, c, tr); err != nil || result.RequeueAfter != conflictRetry {
				t.Fatalf("Reconcile() = %+v, %v, want a retry after %s and no error", result, err, conflictRetry)
			}
			mustReconcileGateway(t, c, tr)
			tt.kept(t, c)
		})
	}
}

// a write to a published object that loses a race with another writer is
// retried, and not taken for a name some other owner holds.
func TestReconcileRetriesALostWriteToItsOwnObject(t *testing.T) {
	t.Parallel()

	raced := false
	c := workloadClient(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && !raced {
				raced = true
				return apierrors.NewConflict(appsv1.Resource("deployments"), obj.GetName(), errors.New("modified"))
			}
			return c.Update(ctx, obj, opts...)
		},
	}, testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	// a new image makes the next pass update the deployment, which races
	const image = "registry.example/praxis:2"
	tr.compiled = compiledListener(image)
	if result, err := reconcileGateway(t, c, tr); err != nil || result.RequeueAfter != conflictRetry {
		t.Fatalf("Reconcile() = %+v, %v, want a retry after %s and no error", result, err, conflictRetry)
	}
	// a lost race is no failed write, so status says what it said before
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	mustReconcileGateway(t, c, tr)

	if got := stored(t, c, &appsv1.Deployment{}, testWorkloadKey).Spec.Template.Spec.Containers[0].Image; got != image {
		t.Errorf("image = %s after the retry, want %s", got, image)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
}

// the replica count is set when the deployment is created and left to
// whoever scales it after, through a pass that rewrites the pod template too
func TestReconcileLeavesTheReplicaCountToWhoeverScales(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)
	if replicas := *stored(t, c, &appsv1.Deployment{}, testWorkloadKey).Spec.Replicas; replicas != 1 {
		t.Fatalf("replicas = %d on create, want 1", replicas)
	}

	scale(t, c, 3)
	const image = "registry.example/praxis:2"
	tr.compiled = compiledListener(image)
	mustReconcileGateway(t, c, tr)
	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	if got := deploy.Spec.Template.Spec.Containers[0].Image; *deploy.Spec.Replicas != 3 || got != image {
		t.Errorf("replicas = %d, image = %s, want the 3 scaled to kept through the new template", *deploy.Spec.Replicas, got)
	}
}

// a scale changes how many pods serve, not what they serve: the gateway stays
// programmed on the pods that are ready, and a pod that comes up serving
// another config holds it back like any other. a rollout is different: until
// every pod is of the current template, the ready one may be the old one.
func TestReconcileStaysProgrammedWhileItScalesAndWaitsOutARollout(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway())
	pods := &podsServing{}
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = pods.read
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}
	report := func(status appsv1.DeploymentStatus) {
		t.Helper()
		deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
		status.ObservedGeneration = deploy.Generation
		deploy.Status = status
		if err := c.Status().Update(t.Context(), deploy); err != nil {
			t.Fatalf("report the deployment's status: %v", err)
		}
	}
	reconcile()
	scale(t, c, 3)
	assignAddress(t, c)

	// two of the three ready
	report(appsv1.DeploymentStatus{Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 2, AvailableReplicas: 2, UnavailableReplicas: 1})
	pods.ready = 2
	reconcile()
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
		gatewayv1.ListenerReasonProgrammed)

	// the third ready, serving another config
	markReady(t, c)
	pods.ready, pods.lagging = 3, []string{"edge-praxis-5d4f-third"}
	reconcile()
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "edge-praxis-5d4f-third") {
		t.Errorf("message = %q, want the pod that does not serve the config named", programmed.Message)
	}

	pods.lagging = nil
	reconcile()
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
		gatewayv1.ListenerReasonProgrammed)

	// a rollout under way: a pod of the new template beside the three of the old
	report(appsv1.DeploymentStatus{Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 3, AvailableReplicas: 3})
	reconcile()
	programmed = requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "1 of 4 pods run the current settings") {
		t.Errorf("message = %q, want the rollout counted", programmed.Message)
	}
}

// a deployment scaled to zero leaves the gateway pending, saying so, with no
// pod to wait for and nothing to look at again: scaling it up is a change to
// the deployment, which brings the next pass
func TestReconcileReportsADeploymentScaledToZero(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = (&podsServing{}).read
	if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	scale(t, c, 0)
	markReady(t, c)
	assignAddress(t, c)

	result, err := r.Reconcile(t.Context(), reconcileRequest())
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v, want nothing to look at again", result, err)
	}
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "scaled to zero") {
		t.Errorf("message = %q, want it to say the deployment is scaled to zero", programmed.Message)
	}
	if replicas := *stored(t, c, &appsv1.Deployment{}, testWorkloadKey).Spec.Replicas; replicas != 0 {
		t.Errorf("replicas = %d, want the zero scaled to", replicas)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 1 {
		t.Errorf("parents = %+v, want the route's written, as there is no pod to wait for", parents)
	}
}
