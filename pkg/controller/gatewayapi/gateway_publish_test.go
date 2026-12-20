package gatewayapi

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// refusing fails the creation of objects of the child's kind for as long as
// on is set.
func refusing(on *bool, child client.Object, refusal error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if *on && reflect.TypeOf(obj) == reflect.TypeOf(child) {
				return refusal
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

// a child write the api server refuses is reported on the gateway by the stage
// it failed at, as a proxy reports its own, with nothing of what the api server
// said of it, and returned for a retry. the pass that gets through no longer
// says so.
func TestReconcileReportsAFailedChildWrite(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		child   client.Object
		refusal error
		reason  string
		stage   string
	}{
		{
			name:  "the config, refused by an admission policy",
			child: &corev1.ConfigMap{},
			refusal: apierrors.NewForbidden(corev1.Resource("configmaps"), testWorkload,
				errors.New("a policy of the cluster's says no")),
			reason: "ConfigMapPublicationFailed", stage: "configmap",
		},
		{
			name:    "the deployment, with the api server away",
			child:   &appsv1.Deployment{},
			refusal: apierrors.NewServiceUnavailable("etcd is unavailable"),
			reason:  "DeploymentPublicationFailed", stage: "deployment",
		},
		{
			name:  "the service, called invalid",
			child: &corev1.Service{},
			refusal: apierrors.NewInvalid(schema.GroupKind{Kind: kindService}, testWorkload,
				field.ErrorList{field.Invalid(field.NewPath("spec", "ports"), 8080, "is taken")}),
			reason: "ServicePublicationFailed", stage: "service",
		},
		{
			name:    "the serviceaccount, timed out",
			child:   &corev1.ServiceAccount{},
			refusal: apierrors.NewTimeoutError("the write timed out", 1),
			reason:  "ServiceAccountPublicationFailed", stage: "serviceaccount",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			refuses := true
			c := workloadClient(t, refusing(&refuses, tt.child, tt.refusal), testGateway())
			tr := &translation{}

			if _, err := reconcileGateway(t, c, tr); !errors.Is(err, tt.refusal) {
				t.Fatalf("Reconcile() error = %v, want the refused write returned for a retry", err)
			}
			programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse,
				gatewayv1.GatewayConditionReason(tt.reason), gatewayv1.ListenerReasonPending)
			if want := "Publication failed at stage " + tt.stage + ". The controller will retry."; programmed.Message != want {
				t.Errorf("message = %q, want %q", programmed.Message, want)
			}

			refuses = false
			mustReconcileGateway(t, c, tr)
			requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
				gatewayv1.ListenerReasonPending)
		})
	}
}

// a route is told where it stands while what it attached to cannot be written
func TestReconcileWritesRouteStatusWhileAChildWriteFails(t *testing.T) {
	t.Parallel()

	refuses := true
	refusal := apierrors.NewServiceUnavailable("etcd is unavailable")
	c := workloadClient(t, refusing(&refuses, &appsv1.Deployment{}, refusal), testGateway(),
		testRoute(testRouteName, parentRef("edge")))

	if _, err := reconcileGateway(t, c, &translation{}); !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want the refused write returned for a retry", err)
	}
	parents := storedRoute(t, c).Status.Parents
	if len(parents) != 1 {
		t.Fatalf("parents = %+v, want the gateway's", parents)
	}
	requireCondition(t, parents[0].Conditions, string(gatewayv1.RouteConditionAccepted), metav1.ConditionTrue,
		string(gatewayv1.RouteReasonAccepted), 1)
}

// a config its configmap could not hold is found before any of the workload
// is written and reported once, as a proxy's is: the api server would refuse
// it on every retry
func TestReconcileFindsAConfigTooLargeBeforeWritingIt(t *testing.T) {
	t.Parallel()

	var writes sent
	c := workloadClient(t, writes.funcs(), testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)
	written := writes.creates + writes.updates + writes.deletes

	tr.compiled = compiledListener("")
	tr.compiled.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
		Raw: []byte(`{"body":"` + strings.Repeat("a", corev1.MaxSecretSize) + `"}`),
	}
	mustReconcileGateway(t, c, tr)

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, "ConfigMapSizeLimitExceeded",
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "ConfigMap requires") || !strings.Contains(programmed.Message, "limit is 1048576 bytes") {
		t.Errorf("message = %q, want the size asked for and the limit", programmed.Message)
	}
	if got := writes.creates + writes.updates + writes.deletes; got != written {
		t.Errorf("%d writes for a config that cannot be published, want none: what was published goes on serving", got-written)
	}
}

// a rollout the deployment gave up on is said on the gateway, as on a proxy
func TestReconcileSaysWhenTheRolloutStalled(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	deploy.Status.ObservedGeneration = deploy.Generation
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
	}}
	if err := c.Status().Update(t.Context(), deploy); err != nil {
		t.Fatalf("report the stalled rollout: %v", err)
	}
	mustReconcileGateway(t, c, tr)

	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "replicas ready. Deployment progress deadline exceeded") {
		t.Errorf("message = %q, want it to say the rollout stalled", programmed.Message)
	}
}

// only what is reported as a failed write is counted as one: a name another
// owner holds and a write that lost a race are not. it is not parallel, as it
// reads the process's own metrics, which the parallel tests add to.
func TestReconcileCountsOnlyTheWritesItReportsAsFailed(t *testing.T) {
	counted := func() float64 {
		t.Helper()
		families, err := metrics.Registry.Gather()
		if err != nil {
			t.Fatalf("gather metrics: %v", err)
		}
		for _, family := range families {
			if family.GetName() != "gateway_controller_publication_failures_total" {
				continue
			}
			for _, series := range family.GetMetric() {
				for _, label := range series.GetLabel() {
					if label.GetName() == "stage" && label.GetValue() == "deployment" {
						return series.GetCounter().GetValue()
					}
				}
			}
		}
		return 0
	}

	refuses := true
	refusal := apierrors.NewServiceUnavailable("etcd is unavailable")
	before := counted()
	c := workloadClient(t, refusing(&refuses, &appsv1.Deployment{}, refusal), testGateway())
	if _, err := reconcileGateway(t, c, &translation{}); !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want the refused write", err)
	}
	if got := counted() - before; got != 1 {
		t.Errorf("counted %v failures for a refused write of the deployment, want 1", got)
	}

	before = counted()
	c = workloadClient(t, interceptor.Funcs{}, testGateway(), controlledByProxy(&appsv1.Deployment{}, testWorkload))
	mustReconcileGateway(t, c, &translation{})
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
		gatewayv1.ListenerReasonPending)
	if got := counted() - before; got != 0 {
		t.Errorf("counted %v failures for a name another owner holds, want none", got)
	}

	raced := false
	c = workloadClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && !raced {
				raced = true
				return apierrors.NewConflict(appsv1.Resource("deployments"), obj.GetName(), errors.New("modified"))
			}
			return c.Create(ctx, obj, opts...)
		},
	}, testGateway())
	before = counted()
	if result, err := reconcileGateway(t, c, &translation{}); err != nil || result.RequeueAfter != conflictRetry {
		t.Fatalf("Reconcile() = %+v, %v, want a retry after %s and no error", result, err, conflictRetry)
	}
	if got := counted() - before; got != 0 {
		t.Errorf("counted %v failures for a write that lost a race, want none", got)
	}
}

// a write that fails while the pods are awaited says nothing of what they
// serve: route status stays held, and the wait goes on from where it was
func TestReconcileKeepsRouteStatusHeldThroughAFailedWrite(t *testing.T) {
	t.Parallel()

	refuses := false
	refusal := apierrors.NewServiceUnavailable("etcd is unavailable")
	c := workloadClient(t, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && refuses {
				return refusal
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	now := time.Unix(1700000000, 0)
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = (&podsServing{ready: 1, lagging: []string{"edge-praxis-5d4f-x2k9q"}}).read
	r.now = func() time.Time { return now }
	if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Fatalf("parents = %+v before any pod serves the route", parents)
	}

	refuses = true
	now = now.Add(time.Second)
	if _, err := r.Reconcile(t.Context(), reconcileRequest()); !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want the refused read of the deployment", err)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, "DeploymentPublicationFailed",
		gatewayv1.ListenerReasonPending)
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v after a failed write, want the route's status still held", parents)
	}

	// had the wait started again, the route would be held for as long again
	refuses = false
	now = now.Add(servedBound)
	if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 1 {
		t.Errorf("parents = %+v once the wait is over, want the route's", parents)
	}
}

// a pass that could not publish may have changed what the pods load, so what
// they were seen to serve before it is not taken as served after it
func TestRevisionWaitsTakeNothingAsServedAfterAFailedPass(t *testing.T) {
	t.Parallel()

	var waits revisionWaits
	start := time.Unix(1700000000, 0)
	lagging := []string{"edge-praxis-5d4f-x2k9q"}
	if gate := waits.observe(testGatewayKey, "r1", 1, 1, nil, start); gate.holdRoutes {
		t.Fatalf("gate = %+v with every pod serving r1", gate)
	}
	if gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start); gate.holdRoutes {
		t.Fatalf("gate = %+v for a revision seen served, want nothing held", gate)
	}
	if gate := waits.standing(testGatewayKey, start); gate.holdRoutes {
		t.Errorf("gate = %+v on a failed pass with no wait in progress, want nothing held", gate)
	}
	if gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start); !gate.holdRoutes {
		t.Errorf("gate = %+v after a failed pass, want the pods looked at again", gate)
	}
}

// a certificate copy that cannot be written is reported as a failed write of
// the workload is, and retried
func TestReconcileReportsACopyThatCannotBeWritten(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	refuses := true
	refusal := apierrors.NewForbidden(corev1.Resource("secrets"), copyKey(source).Name,
		errors.New("a policy of the cluster's says no"))
	c := workloadClient(t, refusing(&refuses, &corev1.Secret{}, refusal), gateway, sourceSecret(source, "first"))

	if _, err := reconcileGateway(t, c, tr); !errors.Is(err, refusal) {
		t.Fatalf("Reconcile() error = %v, want the refused write returned for a retry", err)
	}
	got := storedGateway(t, c)
	programmed := requireCondition(t, got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed),
		metav1.ConditionFalse, string(reasonCertificatePublicationFailed), got.Generation)
	if programmed.Message != certificatePublicationFailed {
		t.Errorf("message = %q, want %q", programmed.Message, certificatePublicationFailed)
	}

	refuses = false
	mustReconcileGateway(t, c, tr)
	got = storedGateway(t, c)
	requireCondition(t, got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed), metav1.ConditionFalse,
		string(gatewayv1.GatewayReasonPending), got.Generation)
}
