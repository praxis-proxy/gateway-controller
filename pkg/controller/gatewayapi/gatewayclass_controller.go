package gatewayapi

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/consts"
)

type GatewayClassReconciler struct {
	client.Client
	// the manager's cache, which holds the classes raw
	cache client.Reader
}

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses/status,verbs=patch

func (r *GatewayClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return requeueConflicts(ctrl.Result{}, r.reconcile(ctx, req))
}

func (r *GatewayClassReconciler) reconcile(ctx context.Context, req ctrl.Request) error {
	log := logf.FromContext(ctx)

	log.V(1).Info("reconciling gatewayclass")

	rawClass := raw(gatewayClassKind)
	if err := r.cache.Get(ctx, req.NamespacedName, rawClass); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil
		}
		return fmt.Errorf("get gatewayclass: %w", err)
	}
	class, unknown, err := decode[gatewayv1.GatewayClass](rawClass)
	if err != nil {
		return err
	}
	// the watch already filters, but nothing below may ever write to a
	// class another controller owns
	if !managed(class) {
		return nil
	}

	original := class.DeepCopy()
	setStatus(class, unknown)
	if equality.Semantic.DeepEqual(original.Status, class.Status) {
		return nil
	}

	// a merge patch replaces the conditions list whole, so lock on the
	// version read: a stale read conflicts and is retried rather than
	// dropping a condition another writer added
	patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
	if err := r.Status().Patch(ctx, class, patch); err != nil {
		return fmt.Errorf("patch gatewayclass status: %w", err)
	}
	return nil
}

func managed(class *gatewayv1.GatewayClass) bool {
	return class.Spec.ControllerName == ControllerName
}

// classRefusal says why the controller does not provision gateways of the
// class, which is what its Accepted condition reports, given the fields of the
// class it does not know; empty when it does.
func classRefusal(class *gatewayv1.GatewayClass, unknown []string) (gatewayv1.GatewayClassConditionReason, string) {
	switch {
	case len(unknown) > 0:
		// only CRDs newer than the api the controller is built against give a
		// class fields its types do not know
		return gatewayv1.GatewayClassReasonUnsupportedVersion, notUnderstood("GatewayClass", unknown) +
			". The controller is built for Gateway API " + consts.BundleVersion
	case class.Spec.ParametersRef != nil:
		return gatewayv1.GatewayClassReasonInvalidParameters,
			"spec.parametersRef is set, but GatewayClass parameters are not supported yet"
	}
	return "", ""
}

func setStatus(class *gatewayv1.GatewayClass, unknown []string) {
	if reason, refusal := classRefusal(class, unknown); refusal != "" {
		class.Status.SupportedFeatures = nil
		meta.SetStatusCondition(&class.Status.Conditions, metav1.Condition{
			Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: class.Generation,
			Reason:             string(reason),
			Message:            truncate(refusal),
		})
		return
	}

	class.Status.SupportedFeatures = publishedFeatures()
	meta.SetStatusCondition(&class.Status.Conditions, metav1.Condition{
		Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: class.Generation,
		Reason:             string(gatewayv1.GatewayClassReasonAccepted),
		Message:            "Accepted by " + ControllerName,
	})
}

func publishedFeatures() []gatewayv1.SupportedFeature {
	published := make([]gatewayv1.SupportedFeature, 0, len(supportedFeatures))
	for _, name := range supportedFeatures {
		published = append(published, gatewayv1.SupportedFeature{Name: gatewayv1.FeatureName(name)})
	}
	return published
}

func (r *GatewayClassReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ours := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		class, ok := decodeLoose[gatewayv1.GatewayClass](obj)
		return ok && managed(class)
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(raw(gatewayClassKind), builder.WithPredicates(ours)).
		Named("gatewayclass").
		Complete(r)
}
