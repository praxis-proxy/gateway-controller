package integration

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// The Gateway CRD of Gateway API v1.7.0's experimental channel, as that
// release ships it: the first to give a listener request filters.
const experimentalGatewayCRDs = "testdata/gateway-api-v1.7.0-experimental"

// The suite's control plane serves the Gateway API version go.mod builds
// against, whose Gateway has no listener filters: its apiserver drops them.
// This one serves the Gateway CRD that has them, so the layer reads the field
// off stored objects through the manager's cache: the raw read, the index of
// raw Gateways by the Policies they name, and the watch on Policies.
func TestGatewayRunsThePoliciesItsListenerNames(t *testing.T) {
	gom := NewWithT(t)
	ctx := t.Context()
	c, cfg, gatewayAPICRDs := utils.StartEnvtestWithoutGatewayAPI(t)
	installGatewayAPIWithListenerFilters(t, cfg, gatewayAPICRDs)

	options := praxis.ManagerOptions(utils.NewScheme(t), "0", "", false)
	// other tests in this process register controllers with these names
	options.Controller.SkipNameValidation = new(true)
	mgr, err := ctrl.NewManager(cfg, options)
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Expect(praxis.AddToManager(mgr, praxis.Options{})).To(Succeed())
	// envtest runs no pods, so one ready pod serves whatever is published
	gom.Expect(gatewayapi.AddToManager(mgr, gatewayapi.Options{
		ProxyImage: gatewayProxyImage,
		LaggingPods: func(context.Context, *praxis.Workload, string) (int, []string, error) {
			return 1, nil, nil
		},
	})).To(Succeed())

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

	const namespace = "default"
	gom.Expect(c.Create(ctx, &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "praxis"},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName},
	})).To(Succeed())
	backend := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "echo", Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "echo"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(3000)}},
		},
	}
	gom.Expect(c.Create(ctx, backend)).To(Succeed())
	gom.Expect(c.Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "echo-hand", Namespace: namespace,
			Labels: map[string]string{discoveryv1.LabelServiceName: backend.Name},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(3000))}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{"10.244.0.10"}, Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
		}},
	})).To(Succeed())
	gom.Expect(c.Create(ctx, &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: namespace},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "edge"}}},
			Rules: []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{
				BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
					Name: gatewayv1.ObjectName(backend.Name), Port: new(gatewayv1.PortNumber(8080)),
				}},
			}}}},
		},
	})).To(Succeed())

	keys := func(document string) *praxisv1alpha1.Policy {
		return &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Name: "keys", Namespace: namespace},
			Spec:       praxisv1alpha1.PolicySpec{Document: document},
		}
	}
	const first, second = "engine_settings:\n  dispatch: policy\n", "engine_settings:\n  dispatch: first_match\n"
	gom.Expect(c.Create(ctx, keys(first))).To(Succeed())

	// the Gateway type cannot hold the field, so the Gateway is written raw:
	// a listener behind the Policy, and one on another port behind none
	gateway := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gatewayv1.GroupVersion.String(),
		"kind":       "Gateway",
		"metadata":   map[string]any{"name": "edge", "namespace": namespace},
		"spec": map[string]any{
			"gatewayClassName": "praxis",
			"listeners": []any{
				map[string]any{
					"name": "guarded", "port": int64(80), "protocol": "HTTP",
					"filters": map[string]any{"requests": []any{map[string]any{
						"type": "ExtensionRef",
						"extensionRef": map[string]any{
							"group": praxisv1alpha1.Group, "kind": praxisv1alpha1.PolicyKind, "name": "keys",
						},
					}}},
				},
				map[string]any{"name": "open", "port": int64(8080), "protocol": "HTTP"},
			},
		},
	}}
	gom.Expect(c.Create(ctx, gateway)).To(Succeed())
	// the schema is the release's own, so what it refuses is refused here
	both := gateway.DeepCopy()
	both.SetName("both")
	listeners, _, err := unstructured.NestedSlice(both.Object, "spec", "listeners")
	gom.Expect(err).NotTo(HaveOccurred())
	requests := listeners[0].(map[string]any)["filters"].(map[string]any)["requests"].([]any)
	requests[0].(map[string]any)["externalAuth"] = map[string]any{
		"protocol": "HTTP", "http": map[string]any{}, "backendRef": map[string]any{"name": "echo", "port": int64(8080)},
	}
	gom.Expect(unstructured.SetNestedSlice(both.Object, listeners, "spec", "listeners")).To(Succeed())
	gom.Expect(c.Create(ctx, both)).To(MatchError(ContainSubstring("externalAuth must be nil")),
		"the apiserver took a filter that sets both an ExtensionRef and an ExternalAuth")

	workload := client.ObjectKey{Namespace: namespace, Name: "edge-praxis"}
	// the ConfigMap the published Deployment mounts for its config, or for
	// its policy documents
	mounted := func(assert Gomega, kind string) *corev1.ConfigMap {
		deploy := &appsv1.Deployment{}
		assert.Expect(c.Get(ctx, workload, deploy)).To(Succeed())
		name := ""
		for _, volume := range deploy.Spec.Template.Spec.Volumes {
			if volume.ConfigMap != nil && strings.HasPrefix(volume.ConfigMap.Name, workload.Name+"-"+kind+"-") {
				name = volume.ConfigMap.Name
			}
		}
		assert.Expect(name).NotTo(BeEmpty(), "the Deployment mounts no %s ConfigMap", kind)
		configMap := &corev1.ConfigMap{}
		assert.Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, configMap)).To(Succeed())
		return configMap
	}
	// the chains each published listener runs, in order, by listener name
	chains := func(assert Gomega) map[string][]string {
		var config struct {
			Listeners []struct {
				Name         string   `json:"name"`
				FilterChains []string `json:"filter_chains"`
			} `json:"listeners"`
		}
		assert.Expect(yaml.Unmarshal([]byte(mounted(assert, "config").Data["config.yaml"]), &config)).To(Succeed())
		run := map[string][]string{}
		for _, listener := range config.Listeners {
			run[listener.Name] = listener.FilterChains
		}
		return run
	}
	servicePorts := func(assert Gomega) []int32 {
		service := &corev1.Service{}
		assert.Expect(c.Get(ctx, workload, service)).To(Succeed())
		ports := make([]int32, 0, len(service.Spec.Ports))
		for _, port := range service.Spec.Ports {
			ports = append(ports, port.Port)
		}
		return ports
	}
	expectGuarded := func(document string) {
		t.Helper()
		gom.Eventually(func(assert Gomega) {
			run := chains(assert)
			// the Policy ahead of the router on its listener, and on no other
			assert.Expect(run).To(HaveKeyWithValue("port-80", []string{"port-80-policies", "port-80-routing"}))
			assert.Expect(run).To(HaveKeyWithValue("port-8080", []string{"port-8080-routing"}))
			assert.Expect(mounted(assert, "config").Data["config.yaml"]).To(
				ContainSubstring("config_path: /etc/praxis/policies/default_keys.yaml"))
			assert.Expect(mounted(assert, "policies").Data).To(HaveKeyWithValue("default_keys.yaml", document))
			assert.Expect(servicePorts(assert)).To(ConsistOf(int32(80), int32(8080)))
		}, envtestReconcileTimeout).Should(Succeed())
	}
	listenerCondition := func(assert Gomega, conditionType gatewayv1.ListenerConditionType) *metav1.Condition {
		got := &gatewayv1.Gateway{}
		assert.Expect(c.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
		assert.Expect(got.Status.Listeners).To(HaveLen(2))
		assert.Expect(got.Status.Listeners[0].Name).To(BeEquivalentTo("guarded"))
		condition := meta.FindStatusCondition(got.Status.Listeners[0].Conditions, string(conditionType))
		assert.Expect(condition).NotTo(BeNil(), "%s", conditionType)
		assert.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
		return condition
	}

	// the Policy runs ahead of the router, and its document is published
	expectGuarded(first)
	gom.Eventually(func(assert Gomega) {
		resolved := listenerCondition(assert, gatewayv1.ListenerConditionResolvedRefs)
		assert.Expect(resolved.Status).To(Equal(metav1.ConditionTrue), resolved.Message)
	}, envtestReconcileTimeout).Should(Succeed())

	// a change to what the Policy says is published again
	changed := keys(second)
	gom.Expect(c.Get(ctx, client.ObjectKeyFromObject(changed), changed)).To(Succeed())
	changed.Spec.Document = second
	gom.Expect(c.Update(ctx, changed)).To(Succeed())
	expectGuarded(second)

	// without its Policy the listener is not served, and the other is: the
	// Gateway hears of the deletion through the watch and the index
	gom.Expect(c.Delete(ctx, changed)).To(Succeed())
	gom.Eventually(func(assert Gomega) {
		resolved := listenerCondition(assert, gatewayv1.ListenerConditionResolvedRefs)
		assert.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
		assert.Expect(resolved.Reason).To(Equal("InvalidListenerFilterRef"))
		assert.Expect(resolved.Message).To(Equal("filters.requests[0]: Policy keys does not exist in namespace default"))
		programmed := listenerCondition(assert, gatewayv1.ListenerConditionProgrammed)
		assert.Expect(programmed.Status).To(Equal(metav1.ConditionFalse))
		assert.Expect(chains(assert)).To(Equal(map[string][]string{
			"port-8080": {"port-8080-routing"}, "readiness": {"readiness"},
		}))
		assert.Expect(servicePorts(assert)).To(ConsistOf(int32(8080)))
	}, envtestReconcileTimeout).Should(Succeed())

	// and it is served again once the Policy is back
	gom.Expect(c.Create(ctx, keys(first))).To(Succeed())
	expectGuarded(first)
	gom.Expect(stopped).NotTo(BeClosed(), "the manager stopped")
}

// installGatewayAPIWithListenerFilters installs the Gateway API CRDs in a
// directory, with the Gateway CRD among them replaced by the one that has
// listener filters.
func installGatewayAPIWithListenerFilters(t *testing.T, cfg *rest.Config, dir string) {
	t.Helper()

	read := func(dir string) []*apiextensionsv1.CustomResourceDefinition {
		options := envtest.CRDInstallOptions{Paths: []string{dir}, ErrorIfPathMissing: true}
		if err := envtest.ReadCRDFiles(&options); err != nil {
			t.Fatalf("read the crds in %s: %v", dir, err)
		}
		return options.CRDs
	}
	experimental, err := filepath.Abs(experimentalGatewayCRDs)
	if err != nil {
		t.Fatal(err)
	}
	replacements := read(experimental)
	if len(replacements) != 1 || replacements[0].Name != "gateways.gateway.networking.k8s.io" {
		t.Fatalf("%s holds %d crds, want the Gateway's alone", experimentalGatewayCRDs, len(replacements))
	}
	var crds []*apiextensionsv1.CustomResourceDefinition
	for _, crd := range read(dir) {
		if crd.Name != replacements[0].Name {
			crds = append(crds, crd)
		}
	}
	if _, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: append(crds, replacements...)}); err != nil {
		t.Fatalf("install the gateway api crds: %v", err)
	}
}
