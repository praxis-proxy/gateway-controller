package praxis

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestWorkloadPublisher_FailedChildWrite stops Publish at each child of a workload that is not a Proxy's. Asked about the
// error, the publisher counts it by stage and says how a Programmed condition reports it; Publish alone counts nothing, as
// which errors are failures is the caller's to say.
func TestWorkloadPublisher_FailedChildWrite(t *testing.T) {
	t.Parallel()

	refused := apierrors.NewForbidden(corev1.Resource("children"), "edge", errors.New("a policy says no"))
	for _, tc := range []struct {
		child  client.Object
		stage  publicationStage
		reason string
	}{
		{child: &corev1.ConfigMap{}, stage: stageConfigMap, reason: "ConfigMapPublicationFailed"},
		{child: &corev1.ServiceAccount{}, stage: stageServiceAccount, reason: "ServiceAccountPublicationFailed"},
		{child: &appsv1.Deployment{}, stage: stageDeployment, reason: "DeploymentPublicationFailed"},
		{child: &corev1.Service{}, stage: stageService, reason: "ServicePublicationFailed"},
	} {
		t.Run(string(tc.stage), func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			scheme := proxyTestScheme(t)
			workload, owner := nonProxyWorkload()
			workload.Spec.ServiceAccountName = "edge-identity"
			workload.PublishServiceAccount = true
			cl := proxyTestClientBuilder(scheme).WithObjects(owner).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if reflect.TypeOf(obj) == reflect.TypeOf(tc.child) {
						return refused
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			rec := newMetricsRecorder(prometheus.NewRegistry())
			publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme, metrics: rec}
			rendered, renderErr, err := publisher.Render(ctx, workload)
			if renderErr != nil || err != nil {
				t.Fatalf("render: %v, %v", renderErr, err)
			}

			_, err = publisher.Publish(ctx, workload, rendered)
			if !errors.Is(err, refused) {
				t.Fatalf("publish = %v, want the refused write", err)
			}
			if got := testutil.ToFloat64(rec.publicationFailures.WithLabelValues(string(tc.stage))); got != 0 {
				t.Errorf("publication failures at stage %s = %v before the publisher is asked, want none", tc.stage, got)
			}
			want := PublicationFailure{
				Reason:  tc.reason,
				Message: fmt.Sprintf("Publication failed at stage %s. The controller will retry.", tc.stage),
			}
			if failure, ok := publisher.FailedPublication(err); !ok || failure != want {
				t.Errorf("FailedPublication() = %+v, %t, want %+v", failure, ok, want)
			}
			if got := testutil.ToFloat64(rec.publicationFailures.WithLabelValues(string(tc.stage))); got != 1 {
				t.Errorf("publication failures at stage %s = %v, want 1", tc.stage, got)
			}
		})
	}

	rec := newMetricsRecorder(prometheus.NewRegistry())
	publisher := &WorkloadPublisher{metrics: rec}
	if failure, ok := publisher.FailedPublication(fmt.Errorf("get deployment: %w", refused)); ok {
		t.Errorf("FailedPublication() of a failed read = %+v, want none", failure)
	}
	if got := testutil.CollectAndCount(rec.publicationFailures); got != 0 {
		t.Errorf("%d stages counted for a failed read, want none", got)
	}
	// a stage without a reason of its own is still reported as a failure
	failure, ok := publisher.FailedPublication(&publishError{stage: "pods", err: refused})
	if !ok || failure.Reason != "PublicationFailed" {
		t.Errorf("FailedPublication() of an unmapped stage = %+v, %t, want it reported as PublicationFailed", failure, ok)
	}
}

// TestWorkloadPublisher_ReadinessOfAStalledRollout says what stopped a rollout the Deployment gave up on, in the words a
// Proxy's status has for its own, and nothing of a failure an older generation was left with.
func TestWorkloadPublisher_ReadinessOfAStalledRollout(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).WithStatusSubresource(&appsv1.Deployment{}).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered := publishWorkload(t, publisher, workload)

	stall := func(observed int64) {
		t.Helper()
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		deploy.Status.ObservedGeneration = observed
		deploy.Status.Conditions = []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
		}}
		if err := cl.Status().Update(ctx, deploy); err != nil {
			t.Fatalf("update deployment status: %v", err)
		}
	}
	for observed, want := range map[int64]string{0: "Deployment progress deadline exceeded", -1: ""} {
		stall(observed)
		readiness, err := publisher.Readiness(ctx, workload, rendered)
		if err != nil || readiness.Ready || readiness.RolloutFailure != want {
			t.Errorf("readiness with generation %d observed = %+v, %v, want RolloutFailure %q", observed, readiness, err, want)
		}
	}
}
