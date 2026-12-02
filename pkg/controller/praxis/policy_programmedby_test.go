package praxis

import (
	"context"
	"reflect"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// policyPruneTestReconciler builds a policy reconciler whose fake
// client carries the IndexPolicyRef index the referencing list reads.
func policyPruneTestReconciler(t *testing.T, objects ...client.Object) (*PolicyReconciler, client.Client) {
	t.Helper()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).
		WithObjects(objects...).
		WithIndex(&praxisv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		Build()
	return &PolicyReconciler{Client: cl, Scheme: scheme}, cl
}

// policyFixtureGeneration is the generation the prune fixtures record renders at.
const policyFixtureGeneration = 3

// renderedCondition returns a True/Rendered Programmed condition as
// the proxy controller writes it alongside a ProgrammedBy entry.
func renderedCondition() metav1.Condition {
	return metav1.Condition{
		Type:               praxisv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             "Rendered",
		Message:            "Policy is rendered into published proxy configurations",
		ObservedGeneration: policyFixtureGeneration,
	}
}

func TestPolicyReconcilePrunesDeletedProxy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The recorded proxy does not exist.
	policy := programmedByTestPolicy("default", policyFixtureGeneration, "default/gw")
	policy.Status.Conditions = []metav1.Condition{renderedCondition()}
	r, cl := policyPruneTestReconciler(t, policy)

	key := types.NamespacedName{Namespace: "default", Name: "policy-a"}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile policy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, key)
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want empty", got.Status.ProgrammedBy)
	}
	if len(got.Status.UsedBy) != 0 {
		t.Errorf("usedBy = %v, want empty", got.Status.UsedBy)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotRendered" {
		t.Errorf("programmed condition = %+v, want False/NotRendered", cond)
	}
	if cond != nil && cond.ObservedGeneration != policyFixtureGeneration {
		t.Errorf("programmed condition observedGeneration = %d, want the policy generation %d", policyFixtureGeneration, cond.ObservedGeneration)
	}
}

func TestPolicyReconcilePrunesProxyThatDroppedReference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The proxy exists but no longer references the policy.
	policy := programmedByTestPolicy("default", policyFixtureGeneration, "default/gw")
	policy.Status.Conditions = []metav1.Condition{renderedCondition()}
	proxy := programmedByTestProxy()
	r, cl := policyPruneTestReconciler(t, policy, proxy)

	key := types.NamespacedName{Namespace: "default", Name: "policy-a"}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile policy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, key)
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want empty", got.Status.ProgrammedBy)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotRendered" {
		t.Errorf("programmed condition = %+v, want False/NotRendered", cond)
	}
}

func TestPolicyReconcileKeepsProgrammedByWhileProxyReferences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", policyFixtureGeneration, "default/gw")
	policy.Status.Conditions = []metav1.Condition{renderedCondition()}
	proxy := programmedByTestProxy("policy-a")
	r, cl := policyPruneTestReconciler(t, policy, proxy)

	key := types.NamespacedName{Namespace: "default", Name: "policy-a"}
	// A second reconcile proves the prune is idempotent.
	for range 2 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile policy: %v", err)
		}
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, key)
	if want := []string{"default/gw"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
	if want := []string{"default/gw"}; !reflect.DeepEqual(got.Status.UsedBy, want) {
		t.Errorf("usedBy = %v, want %v", got.Status.UsedBy, want)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Rendered" {
		t.Errorf("programmed condition = %+v, want the proxy writer's True/Rendered untouched", cond)
	}
}

func TestPolicyReconcileKeepsConditionWhileAnotherProxyReferences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", policyFixtureGeneration, "default/gw", "default/other")
	policy.Status.Conditions = []metav1.Condition{renderedCondition()}
	other := programmedByTestProxy("policy-a")
	other.Name = "other"
	r, cl := policyPruneTestReconciler(t, policy, other)

	key := types.NamespacedName{Namespace: "default", Name: "policy-a"}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile policy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, key)
	if want := []string{"default/other"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Rendered" {
		t.Errorf("programmed condition = %+v, want True/Rendered for the remaining proxy", cond)
	}
}

func TestPolicyReconcilePrunesForeignProgrammedByEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// ProgrammedBy is user-writable status: entries naming
	// non-referencing proxies, or no proxy at all, are pruned.
	policy := programmedByTestPolicy("default", policyFixtureGeneration, "default/ghost", "not-a-key")
	r, cl := policyPruneTestReconciler(t, policy)

	key := types.NamespacedName{Namespace: "default", Name: "policy-a"}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile policy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, key)
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want empty", got.Status.ProgrammedBy)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotRendered" {
		t.Errorf("programmed condition = %+v, want False/NotRendered", cond)
	}
}
