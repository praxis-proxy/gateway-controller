package llmd

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/pkg/features"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/typed/apis/v1"
)

const (
	testModel        = "llmd-test-model"
	overlayCanary    = "llmd-canary"
	overlayProxy     = "llmd-single"
	overlayRoute     = "llmd-canary-weights"
	overlayConfigMap = "llmd-revisions"
)

func TestLLMDOverlay(t *testing.T) {
	fixture := &overlayFixture{}
	feature := features.New("weighted-routing").Setup(fixture.setup)

	feature.Assess("initial-weights", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		// Both pools must serve requests, but stable should have a clear majority.
		hits := fixture.measure(ctx, t, 100, 1)
		NewWithT(t).Expect(hits).To(SatisfyAll(
			BeNumerically(">", 0),
			BeNumerically("<=", 40),
		))
		return ctx
	})

	feature.Assess("reverse-weights", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		fixture.setCanaryWeight(ctx, t, 16)
		hits := fixture.measure(ctx, t, 100, 16)
		NewWithT(t).Expect(hits).To(SatisfyAll(
			BeNumerically(">=", 60),
			BeNumerically("<", 100),
		))

		fixture.expectSameProxy(ctx, t)
		return ctx
	})

	feature.Assess("zero-canary-weight", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		// Leave the canary running so this proves routing withdrawal, not scale-down.
		fixture.setCanaryWeight(ctx, t, 0)
		hits := fixture.measure(ctx, t, 20, 0)
		NewWithT(t).Expect(hits).To(BeZero(), "no new requests should reach canary after its weight is zero")

		fixture.expectSameProxy(ctx, t)
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

type overlayFixture struct {
	resources *resources.Resources
	core      *typedcorev1.CoreV1Client
	routes    gatewayclient.HTTPRouteInterface
	client    *http.Client
	pools     [2]string
	watchErr  chan error
	pod       corev1.Pod
}

func (f *overlayFixture) setup(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
	t.Helper()
	g := NewWithT(t)
	kube := cfg.Client()
	f.resources = kube.Resources(fixtureNamespace)

	core, err := typedcorev1.NewForConfig(kube.RESTConfig())
	g.Expect(err).NotTo(HaveOccurred())
	f.core = core

	gateway, err := gatewayclient.NewForConfig(kube.RESTConfig())
	g.Expect(err).NotTo(HaveOccurred())
	f.routes = gateway.HTTPRoutes(fixtureNamespace)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	f.client = &http.Client{Transport: transport, Timeout: 30 * time.Second}
	t.Cleanup(f.client.CloseIdleConnections)

	f.pools = [2]string{modelService + "-inference-pool", overlayCanary + "-inference-pool"}
	f.watchErr = make(chan error, 1)

	providers := []struct{ Name, PickerURL string }{
		{Name: "stable"},
		{Name: "canary"},
	}
	overlay := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: overlayConfigMap, Namespace: fixtureNamespace}}
	apply := decoder.ApplyHandler(f.resources, func(opts *metav1.PatchOptions) { opts.FieldManager = "llmd-e2e" })

	t.Logf("Model setup: applying canary LLMInferenceService %s/%s with 1 vLLM replica (stable %s was installed by suite setup)", fixtureNamespace, overlayCanary, modelService)
	g.Expect(applyModel(ctx, apply, overlayCanary, 1)).To(Succeed())

	t.Logf("Model setup: waiting for KServe to create the worker Deployment, EPP Deployment and Service, and InferencePool for %s", overlayCanary)
	g.Expect(waitForModelChildren(ctx, f.resources, overlayCanary)).To(Succeed())

	ready := conditions.New(f.resources)
	for i, pool := range f.pools {
		url, err := resolvePickerURL(ctx, f.resources, pool)
		g.Expect(err).NotTo(HaveOccurred())
		providers[i].PickerURL = url
		t.Logf("Picker discovery: %s InferencePool %s/%s -> EPP %s", providers[i].Name, fixtureNamespace, pool, url)
	}

	t.Logf("Routing setup: creating overlay ConfigMap %s/%s", overlay.Namespace, overlay.Name)
	g.Expect(f.resources.Create(ctx, overlay)).To(Succeed())

	group := gatewayv1.Group("inference.networking.k8s.io")
	kind := gatewayv1.Kind("InferencePool")
	var backends []gatewayv1.HTTPBackendRef
	for i, pool := range f.pools {
		weight := [2]int32{4, 1}[i]
		backends = append(backends, gatewayv1.HTTPBackendRef{BackendRef: gatewayv1.BackendRef{
			BackendObjectReference: gatewayv1.BackendObjectReference{
				Group: &group, Kind: &kind, Name: gatewayv1.ObjectName(pool),
			},
			Weight: &weight,
		}})
	}

	// This route is configuration input only. It has no parent Gateway.
	t.Logf("Routing setup: creating HTTPRoute %s/%s with %s=4 and %s=1 (no parent Gateway)", fixtureNamespace, overlayRoute, f.pools[0], f.pools[1])
	_, err = f.routes.Create(ctx, &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: overlayRoute, Namespace: fixtureNamespace},
		Spec:       gatewayv1.HTTPRouteSpec{Rules: []gatewayv1.HTTPRouteRule{{BackendRefs: backends}}},
	}, metav1.CreateOptions{})
	g.Expect(err).NotTo(HaveOccurred())

	t.Logf("Routing setup: watching HTTPRoute %s and waiting for 4:1 weights in ConfigMap %s", overlayRoute, overlay.Name)
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		f.watchErr <- watchRouteWeights(watchCtx, f.routes, f.resources, overlayRoute, overlay.Name, f.pools)
	}()
	waitForOverlay(t, ctx, f.resources, overlay.Name, weightedOverlay(4, 1), f.watchErr)

	t.Logf("Proxy setup: applying Proxy %s/%s with both pickers and mounting %s/overlay.json", fixtureNamespace, overlayProxy, overlay.Name)
	manifest, err := renderFixture("single-proxy.yaml.tmpl", map[string]any{"Image": praxisImage(), "Providers": providers})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(decoder.DecodeEach(ctx, bytes.NewReader(manifest), apply)).To(Succeed())

	t.Logf("Proxy setup: waiting for Proxy %s to be ready", overlayProxy)
	g.Expect(waitForProxyReady(ctx, ready, overlayProxy)).To(Succeed())

	for _, deployment := range []string{overlayCanary + "-kserve", overlayCanary + "-kserve-router-scheduler"} {
		t.Logf("Model setup: waiting for Deployment %s/%s to be available", fixtureNamespace, deployment)
		g.Expect(wait.For(ready.DeploymentAvailable(deployment, fixtureNamespace),
			wait.WithContext(ctx),
			wait.WithTimeout(12*time.Minute),
		)).To(Succeed())
	}

	url, err := waitForPraxisListener(ctx, cfg, overlayProxy, "inference")
	g.Expect(err).NotTo(HaveOccurred())

	pods, err := f.core.Pods(fixtureNamespace).List(ctx, metav1.ListOptions{})
	g.Expect(err).NotTo(HaveOccurred())
	for _, candidate := range pods.Items {
		if strings.HasPrefix(candidate.Name, overlayProxy+"-") {
			f.pod = candidate
		}
	}
	g.Expect(f.pod.UID).NotTo(BeEmpty())
	t.Logf("Proxy setup: ready to send inference requests to %v (pod %s)", url, f.pod.Name)
	return context.WithValue(ctx, gatewayURLKey{}, url)
}

func (f *overlayFixture) measure(ctx context.Context, t *testing.T, sample, canaryWeight int) int {
	t.Helper()
	g := NewWithT(t)
	t.Logf("Traffic check (4:%d): sending %d inference requests through Praxis", canaryWeight, sample)
	ids := make([]string, sample)
	for i := range ids {
		ids[i] = envconf.RandomName("overlay", 32)
		status, body := requestCompletion(t, ctx, f.client, ids[i])
		g.Expect(status).To(Equal(http.StatusOK), "request %s: %s", ids[i], body)

		var reply struct{ Choices []json.RawMessage }
		g.Expect(json.Unmarshal(body, &reply)).To(Succeed())
		g.Expect(reply.Choices).NotTo(BeEmpty())
	}

	canaryHits := 0
	t.Logf("Traffic check (4:%d): matching request IDs in EPP decisions and vLLM worker logs", canaryWeight)
	g.Eventually(func(g Gomega) {
		pickers := make(map[string]string)
		workers := make(map[string]string)
		for _, model := range []string{modelService, overlayCanary} {
			logs, err := deploymentLogs(ctx, f.resources, f.core, fixtureNamespace, model+"-kserve-router-scheduler", &corev1.PodLogOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			pickers[model] = string(logs)

			pods, err := f.core.Pods(fixtureNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/name=" + model + ",kserve.io/component=workload",
			})
			g.Expect(err).NotTo(HaveOccurred())
			for _, worker := range pods.Items {
				logs, err := f.core.Pods(fixtureNamespace).GetLogs(worker.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
				g.Expect(err).NotTo(HaveOccurred())
				workers[model+"/"+net.JoinHostPort(worker.Status.PodIP, "8000")] = string(logs)
			}
		}

		canaryHits = 0
		for _, id := range ids {
			stableTarget := selectedEndpoint(pickers[modelService], id)
			canaryTarget := selectedEndpoint(pickers[overlayCanary], id)
			g.Expect(stableTarget == "").NotTo(Equal(canaryTarget == ""), "expected exactly one picker for %s", id)
			target := modelService + "/" + stableTarget
			if canaryTarget != "" {
				target = overlayCanary + "/" + canaryTarget
				canaryHits++
			}
			g.Expect(workers[target]).To(ContainSubstring(fmt.Sprintf("real-epp chat request %q", id)), "target %s", target)
		}
	}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
	t.Logf("verified %d EPP decisions against worker logs: stable=%d canary=%d", sample, sample-canaryHits, canaryHits)
	return canaryHits
}

// Change only the control-plane input. The watcher owns the overlay content.
func (f *overlayFixture) setCanaryWeight(ctx context.Context, t *testing.T, weight int32) {
	t.Helper()
	g := NewWithT(t)
	t.Logf("Weight update: setting canary pool %s to %d on HTTPRoute %s/%s (stable stays at 4)", f.pools[1], weight, fixtureNamespace, overlayRoute)
	since := metav1.Now()
	route, err := f.routes.Get(ctx, overlayRoute, metav1.GetOptions{})
	g.Expect(err).NotTo(HaveOccurred())

	for i := range route.Spec.Rules[0].BackendRefs {
		backend := &route.Spec.Rules[0].BackendRefs[i]
		if string(backend.Name) == f.pools[1] {
			backend.Weight = &weight
		}
	}

	_, err = f.routes.Update(ctx, route, metav1.UpdateOptions{})
	g.Expect(err).NotTo(HaveOccurred())

	t.Logf("Weight update: waiting for the watcher to write 4:%d weights to ConfigMap %s", weight, overlayConfigMap)
	waitForOverlay(t, ctx, f.resources, overlayConfigMap, weightedOverlay(4, int(weight)), f.watchErr)

	t.Logf("Weight update: waiting for Praxis pod %s to reload 4:%d weights", f.pod.Name, weight)
	g.Eventually(func(g Gomega) {
		logs, err := f.core.Pods(fixtureNamespace).GetLogs(f.pod.Name, &corev1.PodLogOptions{SinceTime: &since}).DoRaw(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(logs)).To(ContainSubstring("overlay reloaded"))
	}).WithContext(ctx).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

func (f *overlayFixture) expectSameProxy(ctx context.Context, t *testing.T) {
	t.Helper()
	g := NewWithT(t)
	current, err := f.core.Pods(fixtureNamespace).Get(ctx, f.pod.Name, metav1.GetOptions{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(current.UID).To(Equal(f.pod.UID))
	g.Expect(current.Status.ContainerStatuses[0].RestartCount).To(Equal(f.pod.Status.ContainerStatuses[0].RestartCount))
	t.Logf("same proxy pod %s, no restart", f.pod.Name)
}

func requestCompletion(t *testing.T, ctx context.Context, client *http.Client, requestID string) (int, []byte) {
	t.Helper()
	g := NewWithT(t)

	params := map[string]any{
		"model":       testModel,
		"messages":    []map[string]string{{"role": "user", "content": "hello"}},
		"temperature": 0,
		"max_tokens":  1,
		"ignore_eos":  false,
		"stream":      false,
	}
	payload, err := json.Marshal(params)
	g.Expect(err).NotTo(HaveOccurred())

	baseURL, ok := ctx.Value(gatewayURLKey{}).(string)
	g.Expect(ok).To(BeTrue(), "expected a Praxis LoadBalancer URL from proxy setup")

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(payload))
	g.Expect(err).NotTo(HaveOccurred())
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", requestID)

	response, err := client.Do(request)
	g.Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	g.Expect(err).NotTo(HaveOccurred())

	return response.StatusCode, body
}

func deploymentLogs(
	ctx context.Context, r *resources.Resources, core typedcorev1.CoreV1Interface,
	namespace, name string, options *corev1.PodLogOptions,
) ([]byte, error) {
	var deployment appsv1.Deployment
	if err := r.Get(ctx, name, namespace, &deployment); err != nil {
		return nil, err
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, err
	}
	pods, err := core.Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}

	// A completed rollout can still have terminating pods from the old revision.
	pods.Items = slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.DeletionTimestamp != nil
	})
	if len(pods.Items) != 1 {
		return nil, fmt.Errorf("expected one non-terminating pod for deployment %s/%s, found %d",
			namespace, name, len(pods.Items))
	}
	return core.Pods(namespace).GetLogs(pods.Items[0].Name, options).DoRaw(ctx)
}

func selectedEndpoint(logs, requestID string) string {
	for line := range strings.SplitSeq(logs, "\n") {
		var event struct {
			Body      string
			RequestID string `json:"x-request-id"`
			Endpoint  string
		}

		if json.Unmarshal([]byte(line), &event) == nil && event.Body == "Request handled" && event.RequestID == requestID {
			return strings.SplitN(event.Endpoint, ",", 2)[0]
		}
	}
	return ""
}

// The fixture route stands in for the published route and carries both pool weights.
func watchRouteWeights(ctx context.Context, routes gatewayclient.HTTPRouteInterface, r *resources.Resources, name string, overlay string, pools [2]string) error {
	selector := fields.OneTermEqualSelector("metadata.name", name).String()
	listWatch := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = selector
			return routes.List(ctx, opts)
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = selector
			return routes.Watch(ctx, opts)
		},
	}

	_, err := watchtools.UntilWithSync(ctx, listWatch, &gatewayv1.HTTPRoute{}, nil, func(event watch.Event) (bool, error) {
		route, ok := event.Object.(*gatewayv1.HTTPRoute)
		if !ok {
			return false, fmt.Errorf("unexpected HTTPRoute watch event %s", event.Type)
		}
		if event.Type == watch.Deleted {
			return false, fmt.Errorf("published HTTPRoute %s was deleted", name)
		}

		weights, err := routePoolWeights(route, pools)
		if err != nil {
			return false, err
		}

		var cm corev1.ConfigMap
		if err := r.Get(ctx, overlay, fixtureNamespace, &cm); err != nil {
			return false, err
		}

		document := weightedOverlay(weights[0], weights[1])
		if cm.Data["overlay.json"] == document {
			return false, nil
		}
		cm.Data = map[string]string{"overlay.json": document}
		return false, r.Update(ctx, &cm)
	})
	return err
}

func routePoolWeights(route *gatewayv1.HTTPRoute, pools [2]string) ([2]int, error) {
	weights := [2]int{-1, -1}
	var backends []gatewayv1.HTTPBackendRef
	for _, rule := range route.Spec.Rules {
		if len(rule.BackendRefs) == len(pools) {
			if backends != nil {
				return weights, fmt.Errorf("HTTPRoute %s has multiple rollout rules", route.Name)
			}
			backends = rule.BackendRefs
		}
	}
	if backends == nil {
		return weights, fmt.Errorf("HTTPRoute %s must have a rule with two pool refs", route.Name)
	}

	for _, backend := range backends {
		if backend.Group == nil || *backend.Group != "inference.networking.k8s.io" ||
			backend.Kind == nil || *backend.Kind != "InferencePool" ||
			(backend.Namespace != nil && string(*backend.Namespace) != route.Namespace) {
			return weights, fmt.Errorf("HTTPRoute %s must reference local InferencePools", route.Name)
		}
		weight := 1
		if backend.Weight != nil {
			weight = int(*backend.Weight)
		}
		for i, pool := range pools {
			if pool == string(backend.Name) {
				weights[i] = weight
			}
		}
	}

	if weights[0] < 0 || weights[1] < 0 || weights[0]+weights[1] == 0 {
		return weights, fmt.Errorf("HTTPRoute %s must give both fixture pools nonnegative weights and at least one a positive weight", route.Name)
	}
	return weights, nil
}

func waitForOverlay(t *testing.T, ctx context.Context, r *resources.Resources, name, document string, watchErr <-chan error) {
	t.Helper()
	NewWithT(t).Eventually(func(g Gomega) {
		select {
		case err := <-watchErr:
			StopTrying("HTTPRoute watcher stopped").Wrap(err).Now()
		default:
		}

		var cm corev1.ConfigMap
		g.Expect(r.Get(ctx, name, fixtureNamespace, &cm)).To(Succeed())
		g.Expect(cm.Data["overlay.json"]).To(Equal(document))
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
}

// A zero-weight backend receives no traffic. Praxis weighted candidates
// require positive weights, so leave a disabled backend out of the overlay.
func weightedOverlay(stable, canary int) string {
	var candidates []string
	for i, revision := range []string{"stable", "canary"} {
		weight := [2]int{stable, canary}[i]
		if weight == 0 {
			continue
		}
		candidates = append(candidates, fmt.Sprintf(`{"kind":"inference_model","name":%q,"site":%q,"cluster":%q,"fresh":true,
		 "stable_id":%q,"selection_group":0,"traffic_weight":%d}`, testModel, revision, revision, revision, weight))
	}
	return fmt.Sprintf(`{
		"network": "test",
		"local_site": "local",
		"selection_policy": {"mode": "weightedRandom"},
		"candidates": [%s]
	}`, strings.Join(candidates, ","))
}
