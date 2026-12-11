package integration

import (
	"context"
	"net"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/aigateway"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// gatewayProxyImage is the image the suite's manager gives Gateways. Nothing
// pulls it: envtest runs no kubelet.
const gatewayProxyImage = "registry.example/praxis:integration"

var (
	k8sClient client.Client
	mgrClient client.Client
	// mgrCache is the manager's cache, read directly by specs that
	// assert what the informers hold rather than what the API server
	// returns.
	mgrCache cache.Cache
	// restConfig reaches the suite's control plane as its admin, for specs
	// that need a client of their own.
	restConfig *rest.Config
	// metricsURL is the suite manager's metrics endpoint, scraped by
	// the metrics spec.
	metricsURL string
)

func TestIntegration(t *testing.T) {
	RegisterFailHandler(Fail)

	var cfg *rest.Config
	k8sClient, cfg = utils.StartEnvtest(t)
	restConfig = cfg

	// The suite's manager serves metrics on a real listener so the
	// metrics spec can scrape the endpoint the way an operator's
	// Prometheus would. The metricsserver API offers no way to
	// discover the bound address after the fact, so the port is
	// pre-allocated: listen on an ephemeral port, close it, and hand
	// the address to the manager. The window between close and bind
	// is a TOCTOU race, acceptable for a local test listener.
	metricsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate metrics port: %v", err)
	}
	metricsURL = "http://" + metricsLn.Addr().String() + "/metrics"
	if err := metricsLn.Close(); err != nil {
		t.Fatalf("release metrics port: %v", err)
	}

	mgr, err := ctrl.NewManager(cfg, praxis.ManagerOptions(
		utils.NewScheme(t), metricsLn.Addr().String(), "", false))
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Both layers register through the same entry point a downstream
	// controller uses, so the suite covers the supported wiring rather than
	// a parallel copy of it. The praxis call installs the field indexes as a
	// side effect, which is why they are not set up separately here:
	// installing them twice is an indexer conflict.
	if err := praxis.AddToManager(mgr, praxis.Options{}); err != nil {
		t.Fatalf("add praxis controllers: %v", err)
	}

	if err := aigateway.AddToManager(mgr, aigateway.Options{PraxisImage: testPraxisImage}); err != nil {
		t.Fatalf("add aigateway controllers: %v", err)
	}

	// the gateway api layer registers the way cmd/main.go does it with
	// --enable-gateway-api: only once the cluster serves what it needs and
	// permits what it watches.
	dc, err := discovery.NewDiscoveryClientForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
	if err != nil {
		t.Fatalf("create discovery client: %v", err)
	}
	unserved, err := gatewayapi.UnservedResources(ctx, dc)
	if err != nil {
		t.Fatalf("discover gateway api resources: %v", err)
	}
	if len(unserved) > 0 {
		t.Fatalf("envtest does not serve %v", unserved)
	}
	denied, err := gatewayapi.DeniedWatches(ctx, mgr.GetClient())
	if err != nil {
		t.Fatalf("review gateway api watches: %v", err)
	}
	if len(denied) > 0 {
		t.Fatalf("the suite's manager is denied %v", denied)
	}
	if err := gatewayapi.AddToManager(mgr, gatewayapi.Options{
		ProxyImage:  gatewayProxyImage,
		LaggingPods: lagging.read,
	}); err != nil {
		t.Fatalf("add gateway api controllers: %v", err)
	}

	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("start manager: %v", err)
		}
	}()

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache sync failed")
	}

	mgrClient = mgr.GetClient()
	mgrCache = mgr.GetCache()

	RunSpecs(t, "Integration Suite")
}
