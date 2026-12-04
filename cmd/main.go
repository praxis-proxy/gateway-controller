package main

import (
	"errors"
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/aigateway"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(praxis.AddToScheme(scheme))
	utilruntime.Must(aigateway.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var praxisImage string

	flag.StringVar(&praxisImage, "praxis-image", aigateway.ResolveImage(os.Getenv(aigateway.ImageEnvVar)),
		"The Praxis runtime image rendered into the Proxy resources the AIGateway controller owns. "+
			"Defaults to "+aigateway.ImageEnvVar+" when set, otherwise to the image this build was pinned to.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to. Serves plain HTTP; :8080 is the "+
			"shipped default in the manager Deployment, 0 disables.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager, ensuring only one active controller manager.")
	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	// Only an explicit --praxis-image="" reaches this: the flag's default is
	// never empty. Empty would fall back to the compiled-in default, which a
	// disconnected install will not have mirrored, surfacing as ImagePullBackOff
	// on the rendered Proxy long after the cause. Fail where it is visible.
	if praxisImage == "" {
		setupLog.Error(errors.New("missing required flag"), "--praxis-image must be non-empty")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), praxis.ManagerOptions(
		scheme, metricsAddr, probeAddr, enableLeaderElection))
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = praxis.AddToManager(mgr, praxis.Options{}); err != nil {
		setupLog.Error(err, "unable to add praxis controllers")
		os.Exit(1)
	}

	if err = aigateway.AddToManager(mgr, aigateway.Options{PraxisImage: praxisImage}); err != nil {
		setupLog.Error(err, "unable to add aigateway controllers")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
