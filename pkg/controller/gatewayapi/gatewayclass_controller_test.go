package gatewayapi

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/consts"
)

const otherController = "example.net/gateway-controller"

// testClass is a class as the apiserver hands it over: the crd defaults
// Accepted to Unknown until a controller claims the class.
func testClass(controller gatewayv1.GatewayController) *gatewayv1.GatewayClass {
	return &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "praxis", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: controller},
		Status: gatewayv1.GatewayClassStatus{
			Conditions: []metav1.Condition{{
				Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
				Status:             metav1.ConditionUnknown,
				Reason:             string(gatewayv1.GatewayClassReasonPending),
				Message:            "Waiting for controller",
				LastTransitionTime: metav1.Unix(0, 0),
			}},
		},
	}
}

func parametersRef() *gatewayv1.ParametersReference {
	return &gatewayv1.ParametersReference{
		Kind:      "ConfigMap",
		Name:      "parameters",
		Namespace: new(gatewayv1.Namespace("default")),
	}
}

func featureNames(class *gatewayv1.GatewayClass) []string {
	names := make([]string, 0, len(class.Status.SupportedFeatures))
	for _, feature := range class.Status.SupportedFeatures {
		names = append(names, string(feature.Name))
	}
	return names
}

func supportedFeatureNames() []string {
	supported := SupportedFeatures()
	names := make([]string, 0, len(supported))
	for _, name := range supported {
		names = append(names, string(name))
	}
	return names
}

func requireAccepted(t *testing.T, class *gatewayv1.GatewayClass) {
	t.Helper()

	accepted := meta.FindStatusCondition(class.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	if accepted == nil {
		t.Fatal("no Accepted condition")
	}
	if accepted.Status != metav1.ConditionTrue || accepted.Reason != string(gatewayv1.GatewayClassReasonAccepted) {
		t.Errorf("Accepted = %s/%s, want True/Accepted", accepted.Status, accepted.Reason)
	}
	if accepted.ObservedGeneration != class.Generation {
		t.Errorf("observedGeneration = %d, want %d", accepted.ObservedGeneration, class.Generation)
	}
	if accepted.Message == "" {
		t.Error("Accepted has no message")
	}
	if got, want := featureNames(class), supportedFeatureNames(); !slices.Equal(got, want) {
		t.Errorf("supportedFeatures = %v, want %v", got, want)
	}
}

// requireRefused checks a class is not accepted for the reason given, with a
// message that says each of says.
func requireRefused(t *testing.T, class *gatewayv1.GatewayClass, reason gatewayv1.GatewayClassConditionReason, says ...string) {
	t.Helper()

	accepted := meta.FindStatusCondition(class.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	if accepted == nil {
		t.Fatal("no Accepted condition")
	}
	if accepted.Status != metav1.ConditionFalse || accepted.Reason != string(reason) {
		t.Errorf("Accepted = %s/%s, want False/%s", accepted.Status, accepted.Reason, reason)
	}
	if accepted.ObservedGeneration != class.Generation {
		t.Errorf("observedGeneration = %d, want %d", accepted.ObservedGeneration, class.Generation)
	}
	for _, said := range says {
		if !strings.Contains(accepted.Message, said) {
			t.Errorf("message %q does not say %q", accepted.Message, said)
		}
	}
	if got := featureNames(class); len(got) != 0 {
		t.Errorf("supportedFeatures = %v on a refused class, want none", got)
	}
}

func requireParametersRefused(t *testing.T, class *gatewayv1.GatewayClass) {
	t.Helper()

	requireRefused(t, class, gatewayv1.GatewayClassReasonInvalidParameters, "not supported yet")
}

func TestSetStatus(t *testing.T) {
	t.Parallel()

	t.Run("accepts a class and publishes the supported features", func(t *testing.T) {
		t.Parallel()

		class := testClass(ControllerName)
		setStatus(class, nil)

		requireAccepted(t, class)
	})

	t.Run("refuses a class that sets parametersRef", func(t *testing.T) {
		t.Parallel()

		class := testClass(ControllerName)
		class.Spec.ParametersRef = parametersRef()
		setStatus(class, nil)

		requireParametersRefused(t, class)
	})

	t.Run("refuses a class with fields the controller does not know", func(t *testing.T) {
		t.Parallel()

		class := testClass(ControllerName)
		// the fields outrank parametersRef: what they ask is unknown
		class.Spec.ParametersRef = parametersRef()
		setStatus(class, []string{"spec.extension", "spec.tiers[0].name"})

		requireRefused(t, class, gatewayv1.GatewayClassReasonUnsupportedVersion,
			"spec.extension and spec.tiers[0].name are fields the controller does not understand",
			"Gateway API "+consts.BundleVersion)
	})

	t.Run("follows the spec from accepted to refused and back", func(t *testing.T) {
		t.Parallel()

		class := testClass(ControllerName)
		setStatus(class, nil)

		class.Spec.ParametersRef = parametersRef()
		class.Generation = 2
		setStatus(class, nil)
		requireParametersRefused(t, class)

		class.Spec.ParametersRef = nil
		class.Generation = 3
		setStatus(class, nil)
		requireAccepted(t, class)
	})

	t.Run("leaves the conditions of other writers alone", func(t *testing.T) {
		t.Parallel()

		theirs := metav1.Condition{
			Type:               "example.net/Audited",
			Status:             metav1.ConditionTrue,
			Reason:             "Audited",
			LastTransitionTime: metav1.Unix(0, 0),
		}
		class := testClass(ControllerName)
		class.Status.Conditions = append(class.Status.Conditions, theirs)
		setStatus(class, nil)

		requireAccepted(t, class)
		if got := meta.FindStatusCondition(class.Status.Conditions, theirs.Type); got == nil || *got != theirs {
			t.Errorf("another writer's condition = %v, want %v", got, theirs)
		}
	})

	t.Run("computes the same status on a second pass", func(t *testing.T) {
		t.Parallel()

		class := testClass(ControllerName)
		setStatus(class, nil)
		first := class.Status.DeepCopy()
		setStatus(class, nil)

		if !equality.Semantic.DeepEqual(*first, class.Status) {
			t.Errorf("status = %+v on a second pass, was %+v", class.Status, *first)
		}
	})
}

// writes counts every call that could change a class, so a test can assert
// on what Reconcile sent rather than on what the object looks like after.
type writes struct {
	status int
	other  int
}

func (w *writes) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			w.other++
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption,
		) error {
			w.other++
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption,
		) error {
			w.other++
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if subResourceName == "status" {
				w.status++
			} else {
				w.other++
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}
}

func testClient(t *testing.T, funcs interceptor.Funcs, class *gatewayv1.GatewayClass) client.Client {
	t.Helper()

	return fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithStatusSubresource(&gatewayv1.GatewayClass{}).
		WithObjects(class).
		WithInterceptorFuncs(funcs).
		Build()
}

func classReconciler(t *testing.T, c client.Client) *GatewayClassReconciler {
	return &GatewayClassReconciler{Client: readsChecked{Client: c, t: t}, cache: readsChecked{Client: c, t: t, cache: true}}
}

func reconcileClass(t *testing.T, c client.Client) error {
	t.Helper()

	_, err := classReconciler(t, c).Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "praxis"}})
	return err
}

func storedClass(t *testing.T, c client.Client) *gatewayv1.GatewayClass {
	t.Helper()

	class := &gatewayv1.GatewayClass{}
	if err := c.Get(t.Context(), types.NamespacedName{Name: "praxis"}, class); err != nil {
		t.Fatalf("get class: %v", err)
	}
	return class
}

func TestReconcileAcceptsItsOwnClassWithOneStatusWrite(t *testing.T) {
	t.Parallel()

	var sent writes
	c := testClient(t, sent.funcs(), testClass(ControllerName))

	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	requireAccepted(t, storedClass(t, c))

	// the status is current now, so a second pass has nothing to send
	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if sent.status != 1 || sent.other != 0 {
		t.Errorf("sent %d status and %d other writes over two passes, want 1 and 0", sent.status, sent.other)
	}
}

// a class read from a newer CRD with a field the controller does not know is
// refused, naming the field, rather than accepted for what the controller
// can read of it
func TestReconcileRefusesFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	c := testClient(t, servedNewer(gatewayClassKind, types.NamespacedName{Name: "praxis"}, func(obj map[string]any) {
		setField(t, obj, "spec.extension", map[string]any{"mode": "strict"})
		// fields under status are what controllers report, and do not count
		setField(t, obj, "status.observedBundle", "v9")
	}), testClass(ControllerName))

	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	class := storedClass(t, c)
	requireRefused(t, class, gatewayv1.GatewayClassReasonUnsupportedVersion,
		"spec.extension is a field the controller does not understand, so it does not act on this GatewayClass")
	accepted := meta.FindStatusCondition(class.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	if strings.Contains(accepted.Message, "status.") {
		t.Errorf("message %q counts a status field", accepted.Message)
	}
}

func TestReconcileNeverWritesToAnotherControllersClass(t *testing.T) {
	t.Parallel()

	var sent writes
	c := testClient(t, sent.funcs(), testClass(otherController))
	before := storedClass(t, c)

	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if sent.status != 0 || sent.other != 0 {
		t.Errorf("sent %d status and %d other writes to another controller's class", sent.status, sent.other)
	}
	if after := storedClass(t, c); after.ResourceVersion != before.ResourceVersion {
		t.Errorf("resourceVersion = %s, want %s", after.ResourceVersion, before.ResourceVersion)
	}
}

func TestReconcileIgnoresADeletedClass(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()

	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
}

// the status patch replaces the conditions list whole, so one computed from a
// read that predates another writer's condition has to conflict, not land,
// and the conflict is retried rather than reported as a failure.
func TestReconcileConflictsOnAStaleRead(t *testing.T) {
	t.Parallel()

	theirs := metav1.Condition{
		Type:               "example.net/Audited",
		Status:             metav1.ConditionTrue,
		Reason:             "Audited",
		LastTransitionTime: metav1.Unix(0, 0),
	}
	raced := false
	c := testClient(t, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if !raced {
				raced = true
				current := &gatewayv1.GatewayClass{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}
				current.Status.Conditions = append(current.Status.Conditions, theirs)
				if err := c.Status().Update(ctx, current); err != nil {
					return err
				}
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}, testClass(ControllerName))

	result, err := classReconciler(t, c).Reconcile(t.Context(),
		ctrl.Request{NamespacedName: types.NamespacedName{Name: "praxis"}})
	if err != nil || result.RequeueAfter != conflictRetry {
		t.Fatalf("Reconcile() = %+v, %v, want a retry after %s and no error", result, err, conflictRetry)
	}
	if got := meta.FindStatusCondition(storedClass(t, c).Status.Conditions, theirs.Type); got == nil {
		t.Fatal("the stale write dropped another writer's condition")
	}

	// the retry reads the other writer's condition and keeps it
	if err := reconcileClass(t, c); err != nil {
		t.Fatalf("retried Reconcile() error = %v", err)
	}
	class := storedClass(t, c)
	requireAccepted(t, class)
	if got := meta.FindStatusCondition(class.Status.Conditions, theirs.Type); got == nil {
		t.Error("the retry dropped another writer's condition")
	}
}
