package praxis

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// Options configures the praxis controllers. It carries no settings yet and
// exists so that adding one later does not change the AddToManager signature:
// downstream controllers embed this layer in their own manager, where a
// changed signature is a compile break in another repository.
type Options struct{}

// AddToScheme registers the praxis API types. A downstream manager needs this
// before AddToManager, alongside whatever else its own scheme carries.
func AddToScheme(scheme *runtime.Scheme) error {
	return praxisv1alpha1.AddToScheme(scheme)
}

// AddToManager registers the praxis controllers with mgr. It is the supported
// entry point for embedding this layer in another controller's manager; the
// reconciler types stay exported only so that tests can drive them directly.
//
// The Policy controller installs the field indexes both controllers rely on
// as a side effect of its own registration, so the indexes must not be
// installed separately.
//
// Correctness does not depend on how the caller configured the manager: the
// reconcilers read live where it matters.
func AddToManager(mgr ctrl.Manager, _ Options) error {
	if err := (&ProxyReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup proxy controller: %w", err)
	}

	if err := (&PolicyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup policy controller: %w", err)
	}

	return nil
}
