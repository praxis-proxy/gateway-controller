package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/aigateway"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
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
	var enableGatewayAPI bool

	flag.StringVar(&praxisImage, "praxis-image", aigateway.ResolveImage(os.Getenv(aigateway.ImageEnvVar)),
		"The Praxis runtime image Gateways run and the AIGateway controller renders into the Proxy resources it owns. "+
			"Defaults to "+aigateway.ImageEnvVar+" when set, otherwise to the image this build was pinned to.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to. Serves plain HTTP; :8080 is the "+
			"shipped default in the manager Deployment, 0 disables.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager, ensuring only one active controller manager.")
	flag.BoolVar(&enableGatewayAPI, "enable-gateway-api", false,
		"Run the Gateway API controllers. They start only if the cluster serves the Gateway API CRDs "+
			"and the gatewayapi ClusterRole, which the default install leaves out, is bound to the manager.")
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

	if enableGatewayAPI {
		utilruntime.Must(gatewayapi.AddToScheme(scheme))
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(),
		managerOptions(scheme, metricsAddr, probeAddr, enableLeaderElection))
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

	ctx := ctrl.SetupSignalHandler()

	if enableGatewayAPI {
		if err := addGatewayAPI(ctx, mgr, gatewayAPIOptions(praxisImage)); err != nil {
			setupLog.Error(err, "unable to add gateway api controllers")
			os.Exit(1)
		}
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
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// managerOptions adds to the shared options what only this binary can promise.
func managerOptions(scheme *runtime.Scheme, metricsAddr, probeAddr string, leaderElect bool) ctrl.Options {
	opts := praxis.ManagerOptions(scheme, metricsAddr, probeAddr, leaderElect)
	// main returns as soon as the manager stops, so the lease can go at once
	// and the next pod need not wait for it to expire
	opts.LeaderElectionReleaseOnCancel = true
	return opts
}

// gatewayAPIOptions gives gateways the image resolved for --praxis-image.
func gatewayAPIOptions(praxisImage string) gatewayapi.Options {
	return gatewayapi.Options{ProxyImage: praxisImage}
}

// addGatewayAPI registers the gateway api layer, unless the cluster cannot run
// it. a controller whose watch is not served or not permitted stops the whole
// manager, core controllers included, so the layer stays off and says why.
func addGatewayAPI(ctx context.Context, mgr ctrl.Manager, opts gatewayapi.Options) error {
	log := ctrl.Log.WithName("setup")

	dc, err := discovery.NewDiscoveryClientForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
	if err != nil {
		return fmt.Errorf("create discovery client: %w", err)
	}

	unserved, err := gatewayapi.UnservedResources(ctx, dc)
	if err != nil {
		return err
	}
	if len(unserved) > 0 {
		log.Info("gateway api controllers not started: the cluster does not serve the resources they need; "+
			"install the gateway api crds and restart the manager", "unserved", unserved)
		return nil
	}

	denied, err := gatewayapi.DeniedWatches(ctx, mgr.GetClient())
	if err != nil {
		return err
	}
	if len(denied) > 0 {
		log.Info("gateway api controllers not started: the manager is not allowed to watch the resources "+
			"they need; bind the gatewayapi clusterrole and restart the manager", "denied", denied)
		return nil
	}

	return gatewayapi.AddToManager(mgr, opts)
}
