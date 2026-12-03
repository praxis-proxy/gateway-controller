package aigateway

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
)

// Options configures the AI Gateway controllers. It mirrors the praxis
// package's Options so both layers register the same way.
type Options struct{}

// AddToScheme registers the AI Gateway API types.
func AddToScheme(scheme *runtime.Scheme) error {
	return aigatewayv1alpha1.AddToScheme(scheme)
}

// AddToManager registers the AI Gateway controllers with mgr. This layer sits
// on top of praxis: a manager running these must also run the praxis
// controllers, because the AIGateway controller owns the Proxy resources they
// reconcile.
func AddToManager(mgr ctrl.Manager, _ Options) error {
	if err := (&AIGatewayReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup aigateway controller: %w", err)
	}

	if err := (&TenantReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup tenant controller: %w", err)
	}

	return nil
}
