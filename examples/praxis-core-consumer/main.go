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

	// It also owns its own manager options. The cache and client settings
	// this project ships are available to merge in, but are deliberately not
	// required for correctness; see docs/PRAXIS_CORE_IMPORT.md.
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{Scheme: scheme})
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
