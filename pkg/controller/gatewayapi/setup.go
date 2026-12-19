package gatewayapi

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
)

const ControllerName = "praxis.io/gateway-controller"

type Options struct {
	// praxis image the gateways run
	ProxyImage string
	// replaces the read of the config revision each pod serves, where there
	// are no pods to read, as in envtest; nil reads the pods
	LaggingPods LaggingPods
}

func AddToScheme(scheme *runtime.Scheme) error {
	// v1 carries every kind the layer uses: gatewayclass, gateway, httproute
	// and referencegrant, which the standard channel serves there from v1.5
	return gatewayv1.Install(scheme)
}

func AddToManager(mgr ctrl.Manager, opts Options) error {
	if opts.ProxyImage == "" {
		return errors.New("proxy image is required")
	}

	if err := (&GatewayClassReconciler{
		Client: mgr.GetClient(),
		cache:  mgr.GetCache(),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup gatewayclass controller: %w", err)
	}

	if err := (&GatewayReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		ProxyImage: opts.ProxyImage,
		lagging:    opts.LaggingPods,
		translator: translator{
			Attach:       attach.Attach,
			MarkUnserved: (*attach.Output).MarkUnserved,
			Compile:      compile.Compile,
		},
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setup gateway controller: %w", err)
	}

	return nil
}
