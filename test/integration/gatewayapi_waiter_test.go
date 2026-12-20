package integration

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// The suite's control plane serves Gateway API from the start, so its manager
// registers the layer before it starts. This one serves it only once the test
// installs the CRDs, after the manager has started and the Proxy controller
// has started the informers the layer indexes.
func TestGatewayAPIStartsOnceItsCRDsAreServed(t *testing.T) {
	gom := NewWithT(t)
	ctx := t.Context()
	c, cfg, gatewayAPICRDs := utils.StartEnvtestWithoutGatewayAPI(t)

	options := praxis.ManagerOptions(utils.NewScheme(t), "0", "", false)
	// other tests in this process register controllers with these names
	options.Controller.SkipNameValidation = new(true)
	mgr, err := ctrl.NewManager(cfg, options)
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Expect(praxis.AddToManager(mgr, praxis.Options{})).To(Succeed())

	// as cmd/main.go registers the layer with --enable-gateway-api. envtest
	// runs no pods, so one ready pod serves whatever is published.
	dc, err := discovery.NewDiscoveryClientForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
	gom.Expect(err).NotTo(HaveOccurred())
	waiter := gatewayapi.NewWaiter(mgr, gatewayapi.Options{
		ProxyImage: gatewayProxyImage,
		LaggingPods: func(context.Context, *praxis.Workload, string) (int, []string, error) {
			return 1, nil, nil
		},
	}, dc)
	waiter.Interval = 100 * time.Millisecond
	ready, err := waiter.Check(ctx)
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Expect(ready).To(BeFalse(), "the layer can start before its crds are installed")
	gom.Expect(mgr.Add(waiter)).To(Succeed())

	managerCtx, stopManager := context.WithCancel(ctx)
	stopped := make(chan struct{})
	var startErr error
	go func() {
		defer close(stopped)
		startErr = mgr.Start(managerCtx)
	}()
	t.Cleanup(func() {
		stopManager()
		<-stopped
		if startErr != nil {
			t.Errorf("stop manager: %v", startErr)
		}
	})

	expectProgrammed := func(proxy *praxisv1alpha1.Proxy) {
		t.Helper()
		gom.Eventually(func(assert Gomega) {
			got := &praxisv1alpha1.Proxy{}
			assert.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
			programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
			assert.Expect(programmed).NotTo(BeNil())
			assert.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
			assert.Expect(programmed.Reason).To(Equal("ConfigPublished"))
			assert.Expect(programmed.ObservedGeneration).To(Equal(got.Generation))
		}, proxyReconcileTimeout).Should(Succeed())
	}

	// the manager runs without the layer, and the proxy controller has started
	// its informers by the time a proxy is programmed
	before := validProxy("before-gateway-api")
	gom.Expect(c.Create(ctx, before)).To(Succeed())
	expectProgrammed(before)

	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{gatewayAPICRDs}, ErrorIfPathMissing: true})
	gom.Expect(err).NotTo(HaveOccurred())

	class := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "late-"},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName},
	}
	gom.Expect(c.Create(ctx, class)).To(Succeed())
	gom.Eventually(func(assert Gomega) {
		got := &gatewayv1.GatewayClass{}
		assert.Expect(c.Get(ctx, client.ObjectKeyFromObject(class), got)).To(Succeed())
		accepted := meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
		assert.Expect(accepted).NotTo(BeNil())
		assert.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
		assert.Expect(accepted.Reason).To(Equal(string(gatewayv1.GatewayClassReasonAccepted)))
		assert.Expect(accepted.ObservedGeneration).To(Equal(got.Generation))
	}, envtestReconcileTimeout).Should(Succeed())

	// a gateway of the class is served. its route's backend is read through
	// the layer's own cache, and what the gateway owns is listed through the
	// indexes the layer added to the informers the proxy controller started:
	// the route's status is written only after both.
	backend := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "echo", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "echo"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(3000)}},
		},
	}
	gom.Expect(c.Create(ctx, backend)).To(Succeed())
	gom.Expect(c.Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "echo-hand", Namespace: backend.Namespace,
			Labels: map[string]string{discoveryv1.LabelServiceName: backend.Name},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(3000))}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{"10.244.0.10"}, Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
		}},
	})).To(Succeed())
	gom.Expect(c.Create(ctx, &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: backend.Namespace},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(class.Name),
			Listeners:        []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	})).To(Succeed())
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: backend.Namespace},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "edge"}}},
			Rules: []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{
				BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
					Name: gatewayv1.ObjectName(backend.Name), Port: new(gatewayv1.PortNumber(8080)),
				}},
			}}}},
		},
	}
	gom.Expect(c.Create(ctx, route)).To(Succeed())
	gom.Eventually(func(assert Gomega) {
		got := &gatewayv1.HTTPRoute{}
		assert.Expect(c.Get(ctx, client.ObjectKeyFromObject(route), got)).To(Succeed())
		assert.Expect(got.Status.Parents).To(HaveLen(1))
		parent := got.Status.Parents[0]
		assert.Expect(parent.ControllerName).To(BeEquivalentTo(gatewayapi.ControllerName))
		for conditionType, reason := range map[gatewayv1.RouteConditionType]gatewayv1.RouteConditionReason{
			gatewayv1.RouteConditionAccepted:     gatewayv1.RouteReasonAccepted,
			gatewayv1.RouteConditionResolvedRefs: gatewayv1.RouteReasonResolvedRefs,
		} {
			condition := meta.FindStatusCondition(parent.Conditions, string(conditionType))
			assert.Expect(condition).NotTo(BeNil(), "%s", conditionType)
			assert.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s: %s", conditionType, condition.Message)
			assert.Expect(condition.Reason).To(BeEquivalentTo(reason))
			assert.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
		}
	}, envtestReconcileTimeout).Should(Succeed())

	// and the same manager goes on programming proxies
	after := validProxy("after-gateway-api")
	gom.Expect(c.Create(ctx, after)).To(Succeed())
	expectProgrammed(after)
	gom.Expect(stopped).NotTo(BeClosed(), "the manager stopped")
}
