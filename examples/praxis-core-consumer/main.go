// Command core-consumer is a minimal stand-in for a downstream controller
// that embeds this project's praxis core layer in its own manager.
//
// It exists to be compiled, not run. CI builds it on every change so that a
// break in the import contract — an unexported symbol, a changed signature,
// a package moved back under internal/ — fails here rather than in the
// downstream repository. See docs/PRAXIS_CORE_IMPORT.md.
package main

import (
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"

	praxiscore "github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

func main() {
	setupLog := ctrl.Log.WithName("setup")

	// A downstream manager owns its own scheme and adds this layer's types.
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(praxiscore.AddToScheme(scheme))

	// It also owns its own manager options. The child-cache and client
	// settings this project ships are available to merge in and are not
	// required for correctness, but the Secret transform in CacheOptions()
	// is: the layer's metadata-only Secret watch runs in this manager's
	// cache, and without the transform that cache keeps annotations, which
	// kubectl apply fills with the Secret's own data. Adopting
	// ManagerOptions is the simplest way to get it; see
	// docs/PRAXIS_CORE_IMPORT.md for doing it by hand.
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(),
		praxiscore.ManagerOptions(scheme, "0", "", false))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := praxiscore.AddToManager(mgr, praxiscore.Options{}); err != nil {
		setupLog.Error(err, "unable to add praxis controllers")
		os.Exit(1)
	}

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
