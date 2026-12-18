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
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/pkg/features"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

const routingTimeout = 8 * time.Minute
const testModel = "llmd-test-model"

//go:embed fixtures/epp-flow-control.yaml
var flowControlConfig string

func TestLLMDRouting(t *testing.T) {
	g := NewWithT(t)

	kube := testEnv.EnvConf().Client()
	r := kube.Resources(fixtureNamespace)
	core, err := typedcorev1.NewForConfig(kube.RESTConfig())
	g.Expect(err).NotTo(HaveOccurred())
	ready := conditions.New(r)

	t.Cleanup(func() {
		if t.Failed() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			printFixtureDiagnostics(t, ctx, r, core)
		}
	})

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Reach the Vind LoadBalancer directly, without a host HTTP proxy.
	client := &http.Client{Transport: transport, Timeout: 2 * time.Minute}
	t.Cleanup(client.CloseIdleConnections)

	feature := features.New("endpoint-picker")
	feature.Assess("prefix-cache", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)

		t.Log("waiting for EPP to discover both vLLM workers")
		var pods corev1.PodList
		g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(workerSelector))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(2))

		workers := map[string]string{}
		for _, pod := range pods.Items {
			workers[net.JoinHostPort(pod.Status.PodIP, "8000")] = pod.Name
		}
		g.Eventually(func() ([]string, error) {
			return pickerEndpoints(ctx, core)
		}).
			WithContext(ctx).
			WithTimeout(time.Minute).
			Should(HaveLen(2))

		send := func(prompt string) (string, int) {
			t.Helper()
			id := envconf.RandomName("cache", 32)
			status, body := requestPrompt(t, ctx, client, id, prompt)
			g.Expect(status).To(Equal(http.StatusOK), "request %s: %s", id, body)

			var reply struct {
				Choices []json.RawMessage
				Usage   struct {
					Details *struct {
						Cached *int `json:"cached_tokens"`
					} `json:"prompt_tokens_details"`
				}
			}
			g.Expect(json.Unmarshal(body, &reply)).To(Succeed())
			g.Expect(reply.Choices).NotTo(BeEmpty())
			g.Expect(reply.Usage.Details).NotTo(BeNil(), "expected vLLM prompt token details: %s", body)

			g.Expect(reply.Usage.Details.Cached).NotTo(BeNil(), "vLLM must report cached_tokens")

			var worker string
			g.Eventually(func(g Gomega) {
				logs, err := deploymentLogs(ctx, r, core, fixtureNamespace, pickerDeployment, &corev1.PodLogOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				target := selectedEndpoint(string(logs), id)
				g.Expect(workers).To(HaveKey(target))
				worker = workers[target]
				ingress, err := core.Pods(fixtureNamespace).GetLogs(worker, &corev1.PodLogOptions{}).DoRaw(ctx)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(string(ingress)).To(ContainSubstring(fmt.Sprintf("real-epp chat request %q", id)))
			}).WithContext(ctx).WithTimeout(15 * time.Second).WithPolling(time.Second).Should(Succeed())
			t.Logf("%s: EPP selected %s, worker received request, cached tokens=%d", id, worker, *reply.Usage.Details.Cached)
			return worker, *reply.Usage.Details.Cached
		}

		t.Log("warming a distinct prefix on each worker and checking for zero cache hits")
		warmed := map[string]string{}
		for attempt := 0; attempt < 16 && len(warmed) < 2; attempt++ {
			prefix := envconf.RandomName("doc", 32) + " " + strings.Repeat("The notebook sits near the lamp. ", 96)
			worker, hits := send(prefix + "Say yes.")
			g.Expect(hits).To(BeZero(), "fresh prefix")
			warmed[worker] = prefix
		}
		g.Expect(warmed).To(HaveLen(2), "warm a distinct prefix on each worker")

		t.Log("repeating each prefix with new endings to verify worker affinity and cache hits")
		for worker, prefix := range warmed {
			for _, ending := range []string{"Say no.", "Say maybe."} {
				picked, hits := send(prefix + ending)
				g.Expect(picked).To(Equal(worker))
				g.Expect(hits).To(BeNumerically(">", 0), "repeated prefix")
			}
		}

		return ctx
	})
	feature.Assess("trusted-routing-headers", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		for _, tc := range []struct {
			name        string
			conflicting bool
		}{
			{name: "normal-request"},
			{name: "conflicting-client-headers", conflicting: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := NewWithT(t)
				var requestID string
				g.Eventually(func() int {
					requestID = envconf.RandomName("trusted-routing", 32)
					req := newChatRequest(t, ctx, requestID, "hello", 1, false)
					if tc.conflicting {
						// Invalid placeholders exercise header handling without naming a routable target.
						req.Header.Set("X-Gateway-Model-Name", "not a fixture model")
						req.Header.Set("X-Gateway-Destination-Endpoint", "not an endpoint")
					}
					status, body := sendChatRequest(t, client, req)
					if status != http.StatusOK && (status != http.StatusServiceUnavailable || len(body) != 0) {
						StopTrying("unexpected routing response").Attach("status", status).Attach("body", string(body)).Now()
					}
					return status
				}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal(http.StatusOK))

				g.Eventually(func(g Gomega) {
					logs, err := deploymentLogs(ctx, r, core, fixtureNamespace, pickerDeployment, &corev1.PodLogOptions{})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(pickerIncomingModel(string(logs), requestID)).To(Equal(testModel))

					var pods corev1.PodList
					g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(workerSelector))).To(Succeed())
					workers := make(map[string]string, len(pods.Items))
					for _, pod := range pods.Items {
						workers[net.JoinHostPort(pod.Status.PodIP, "8000")] = pod.Name
					}
					target := selectedEndpoint(string(logs), requestID)
					g.Expect(workers).To(HaveKey(target))
					worker := workers[target]
					ingress, err := core.Pods(fixtureNamespace).GetLogs(worker, &corev1.PodLogOptions{}).DoRaw(ctx)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(string(ingress)).To(ContainSubstring(fmt.Sprintf("real-epp chat request %q", requestID)))
					t.Logf("%s: EPP received model %q and worker %s received the request", requestID, testModel, worker)
				}).WithContext(ctx).WithTimeout(15 * time.Second).WithPolling(time.Second).Should(Succeed())

			})
		}

		return featureCtx
	})

	feature.Assess("epp-down", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		t.Log("confirming the healthy workers are discoverable before stopping EPP")
		g.Eventually(func(g Gomega) {
			endpoints, err := pickerEndpoints(ctx, core)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(endpoints).To(HaveLen(workerCount))
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

		t.Log("scaling EPP to zero without removing the workers")
		restore := stopPicker(t, ctx, r)
		waitForNoPods(t, ctx, r, pickerSelector)

		g.Expect(wait.For(ready.DeploymentAvailable(workerDeployment, fixtureNamespace),
			wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())).
			To(Succeed(), "%s should remain available", workerDeployment)

		requestID := envconf.RandomName("epp-down", 32)
		status, body := requestCompletion(t, ctx, client, requestID)
		g.Expect(status).To(Equal(http.StatusServiceUnavailable), "response: %s", body)

		var pods corev1.PodList
		g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(workerSelector))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(workerCount))
		for _, pod := range pods.Items {
			ingress, err := core.Pods(fixtureNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(ingress)).NotTo(ContainSubstring(requestID), "failed request must not reach %s", pod.Name)
		}
		t.Logf("EPP unavailable: HTTP %d; neither worker received %s", status, requestID)

		restore(ctx)
		checkRecovered(t, ctx, client, core)

		return featureCtx
	})

	feature.Assess("flow-control", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		g.Expect(wait.For(ready.DeploymentAvailable(pickerDeployment, fixtureNamespace),
			wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())).
			To(Succeed(), "baseline EPP must be available")

		t.Log("enabling a tiny EPP queue budget with both workers discoverable")
		configurePicker(t, ctx, r, flowControlConfig)

		g.Eventually(func(g Gomega) {
			endpoints, err := pickerEndpoints(ctx, core)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(endpoints).To(HaveLen(workerCount))
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

		t.Log("sending one normal inference request through the Praxis LoadBalancer")
		requestID := envconf.RandomName("llmd-request", 32)
		status, body := requestCompletion(t, ctx, client, requestID)
		g.Expect(status).To(Equal(429), "response: %s", body)

		g.Eventually(func(g Gomega) {
			logs, err := deploymentLogs(ctx, r, core, fixtureNamespace, pickerDeployment, &corev1.PodLogOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(queueCapacityRejection(logs, requestID)).To(BeTrue(), "EPP must log queue rejection for %s", requestID)
		}).WithContext(ctx).WithTimeout(15 * time.Second).WithPolling(time.Second).Should(Succeed())

		t.Logf("EPP rejected request %s at queue capacity: HTTP %d: %s\n", requestID, status, body)

		return featureCtx
	})

	feature.Assess("queue-expiry", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		config := strings.Replace(prefixPicker, "plugins:\n", `plugins:
  - type: concurrency-detector
    parameters: {maxConcurrency: 1, headroom: 0.0}
`, 1) + `
featureGates: [flowControl]
flowControl:
  defaultRequestTTL: 1s
  saturationDetector:
    pluginRef: concurrency-detector
`
		configurePicker(t, ctx, r, config)
		g.Eventually(func() ([]string, error) { return pickerEndpoints(ctx, core) }).
			WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(HaveLen(workerCount))

		t.Log("keeping both vLLM workers busy so a third request expires in EPP's queue")
		type completion struct {
			status int
			err    error
		}
		holders := make(chan completion, workerCount)
		for i := range workerCount {
			req := newChatRequest(t, ctx, envconf.RandomName("holder", 32),
				fmt.Sprintf("Count upwards from %d.", i*100), 32, true)
			go func() {
				resp, err := client.Do(req)
				if err != nil {
					holders <- completion{err: err}
					return
				}
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				holders <- completion{status: resp.StatusCode, err: err}
			}()

			g.Eventually(func(g Gomega) {
				g.Expect(holders).NotTo(Receive(), "a holder finished before saturating the pool")
				metrics, err := core.Services(fixtureNamespace).ProxyGet("", pickerService, "metrics", "metrics", nil).DoRaw(ctx)
				g.Expect(err).NotTo(HaveOccurred())
				var running float64
				for line := range strings.SplitSeq(string(metrics), "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 2 && (fields[0] == "llm_d_epp_request_running" ||
						strings.HasPrefix(fields[0], "llm_d_epp_request_running{")) {
						value, err := strconv.ParseFloat(fields[1], 64)
						g.Expect(err).NotTo(HaveOccurred())
						running += value
					}
				}
				g.Expect(running).To(Equal(float64(i + 1)))
			}).WithContext(ctx).WithTimeout(15 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
		}

		requestID := envconf.RandomName("queue-expiry", 32)
		requestCtx, cancelRequest := context.WithTimeout(ctx, 10*time.Second)
		defer cancelRequest()
		resp, err := client.Do(newChatRequest(t, requestCtx, requestID, "Say yes.", 1, false))
		g.Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests), "response: %s", body)
		g.Expect(resp.Header.Get("X-Llm-D-Request-Dropped-Reason")).To(Equal("rejected-ttl-expired"))
		t.Logf("EPP expired queued request %s: HTTP %d", requestID, resp.StatusCode)

		for range workerCount {
			var result completion
			g.Eventually(holders).WithContext(ctx).WithTimeout(time.Minute).Should(Receive(&result))
			g.Expect(result.err).NotTo(HaveOccurred())
			g.Expect(result.status).To(Equal(http.StatusOK))
		}
		return featureCtx
	})

	feature.Assess("workers-not-ready", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		var pods corev1.PodList
		g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(workerSelector))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(workerCount))

		t.Log("failing both readiness probes without stopping vLLM")
		setReadiness := func(ctx context.Context, command []string) {
			for _, pod := range pods.Items {
				var stdout, stderr bytes.Buffer
				g.Expect(r.ExecInPod(ctx, fixtureNamespace, pod.Name, "main", command, &stdout, &stderr)).
					To(Succeed(), "%s: %s", pod.Name, stderr.String())
			}
		}
		restore := func(ctx context.Context) {
			setReadiness(ctx, []string{"rm", "-f", "/tmp/llmd-not-ready"})
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			restore(ctx)
		})
		setReadiness(ctx, []string{"touch", "/tmp/llmd-not-ready"})

		g.Eventually(func(g Gomega) {
			for _, pod := range pods.Items {
				current, err := core.Pods(fixtureNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(current.UID).To(Equal(pod.UID))
				g.Expect(current.Status.Phase).To(Equal(corev1.PodRunning))
				g.Expect(current.Status.Conditions).To(ContainElement(And(
					HaveField("Type", corev1.PodReady),
					HaveField("Status", corev1.ConditionFalse),
				)))
			}
			endpoints, err := pickerEndpoints(ctx, core)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(endpoints).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

		status, body := requestCompletion(t, ctx, client, envconf.RandomName("not-ready", 32))
		g.Expect(status).To(Equal(http.StatusServiceUnavailable), "response: %s", body)
		t.Log("both running workers are NotReady: HTTP 503")

		restore(ctx)
		checkRecovered(t, ctx, client, core)
		return featureCtx
	})

	feature.Assess("empty-pool", func(featureCtx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(featureCtx, routingTimeout)
		defer cancel()

		t.Log("scaling the workers to zero while keeping EPP available")
		restore := scaleModel(t, ctx, r, "replicas")
		probeCtx, cancelProbe := context.WithTimeout(ctx, 15*time.Second)
		defer cancelProbe()
		probeID := envconf.RandomName("scaling-down", 32)
		probe, probeErr := client.Do(newChatRequest(t, probeCtx, probeID, "hello", 1, false))
		if probe != nil {
			t.Logf("scale-down probe %s: HTTP %d", probeID, probe.StatusCode)
			probe.Body.Close()
		}
		waitForNoPods(t, ctx, r, workerSelector)

		g.Eventually(func(g Gomega) {
			endpoints, err := pickerEndpoints(ctx, core)
			g.Expect(err).NotTo(HaveOccurred(), "EPP must remain reachable")
			g.Expect(endpoints).To(BeEmpty(), "EPP must see an empty pool")
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

		status, body := requestCompletion(t, ctx, client, envconf.RandomName("llmd-request", 32))
		g.Expect(status).To(Equal(503), "response: %s", body)

		t.Logf("empty pool: HTTP %d: %s", status, body)
		restore(ctx)
		checkRecovered(t, ctx, client, core)
		g.Expect(probeErr).NotTo(HaveOccurred(), "scale-down request %s must finish within 15s", probeID)
		g.Expect(probe.StatusCode).To(BeElementOf(http.StatusOK, http.StatusBadGateway, http.StatusServiceUnavailable),
			"bounded response during scale-down")

		return featureCtx
	})

	testEnv.Test(t, feature.Feature())
}

func queueCapacityRejection(logs []byte, requestID string) bool {
	for line := range strings.SplitSeq(string(logs), "\n") {
		var event struct {
			Body      string
			RequestID string `json:"x-request-id"`
			Outcome   string
		}

		if json.Unmarshal([]byte(line), &event) == nil &&
			event.Body == "Flow control outcome" && event.RequestID == requestID &&
			event.Outcome == "RejectedCapacity" {
			return true
		}
	}
	return false
}

func requestCompletion(t *testing.T, ctx context.Context, client *http.Client, requestID string) (int, []byte) {
	t.Helper()
	return requestPrompt(t, ctx, client, requestID, "hello")
}

func requestPrompt(t *testing.T, ctx context.Context, client *http.Client, requestID, prompt string) (int, []byte) {
	t.Helper()
	return sendChatRequest(t, client, newChatRequest(t, ctx, requestID, prompt, 1, false))
}

func sendChatRequest(t *testing.T, client *http.Client, request *http.Request) (int, []byte) {
	t.Helper()
	g := NewWithT(t)

	response, err := client.Do(request)
	g.Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	g.Expect(err).NotTo(HaveOccurred())

	return response.StatusCode, body
}

func newChatRequest(t *testing.T, ctx context.Context, requestID, prompt string, maxTokens int, ignoreEOS bool) *http.Request {
	t.Helper()
	g := NewWithT(t)
	params := map[string]any{"model": testModel, "messages": []map[string]string{{"role": "user", "content": prompt}}, "temperature": 0, "max_tokens": maxTokens, "ignore_eos": ignoreEOS, "stream": false}
	payload, err := json.Marshal(params)
	g.Expect(err).NotTo(HaveOccurred())

	baseURL, ok := ctx.Value(gatewayURLKey{}).(string)
	g.Expect(ok).To(BeTrue(), "expected a Praxis LoadBalancer URL from suite setup")

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(payload))
	g.Expect(err).NotTo(HaveOccurred())
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", requestID)

	return request
}

func pickerEndpoints(ctx context.Context, core typedcorev1.CoreV1Interface) ([]string, error) {
	output, err := core.Services(fixtureNamespace).ProxyGet("", pickerService, "metrics", "v1/endpoints", nil).DoRaw(ctx)
	if err != nil {
		return nil, err
	}

	var inventory struct {
		Endpoints []struct{ Address, Port string }
	}
	if err := json.Unmarshal(output, &inventory); err != nil {
		return nil, fmt.Errorf("decode EPP inventory %q: %w", output, err)
	}

	endpoints := make([]string, 0, len(inventory.Endpoints))
	for _, endpoint := range inventory.Endpoints {
		endpoints = append(endpoints, net.JoinHostPort(endpoint.Address, endpoint.Port))
	}
	return endpoints, nil
}

func checkRecovered(t *testing.T, ctx context.Context, client *http.Client, core typedcorev1.CoreV1Interface) {
	t.Helper()
	g := NewWithT(t)

	t.Log("waiting for EPP to rediscover both workers and a gateway request to succeed")
	g.Eventually(func(g Gomega) {
		endpoints, err := pickerEndpoints(ctx, core)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(endpoints).To(HaveLen(workerCount))
	}).WithContext(ctx).WithTimeout(12 * time.Minute).WithPolling(time.Second).Should(Succeed())

	g.Eventually(func() int {
		status, body := requestCompletion(t, ctx, client, envconf.RandomName("recovered", 32))
		if status != http.StatusOK && status != http.StatusServiceUnavailable {
			StopTrying("unexpected recovery response").Attach("status", status).Attach("body", string(body)).Now()
		}
		return status
	}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal(http.StatusOK))
	t.Log("gateway recovered: HTTP 200")
}

func waitForNoPods(t *testing.T, ctx context.Context, r *resources.Resources, selector string) {
	t.Helper()
	g := NewWithT(t)

	// ResourceListN checks a minimum, so passing zero would not test absence.
	g.Expect(wait.For(func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		err := r.List(ctx, &pods, resources.WithLabelSelector(selector))
		return len(pods.Items) == 0, err
	}, wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())).
		To(Succeed(), "remove all pods matching %s", selector)
}

// Use client-go for the log subresource; klient handles resource CRUD and waits.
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

func printFixtureDiagnostics(t *testing.T, ctx context.Context, r *resources.Resources, core typedcorev1.CoreV1Interface) {
	var events corev1.EventList
	if err := r.List(ctx, &events); err != nil {
		t.Logf("fixture events: %v\n", err)
	}
	for _, event := range events.Items {
		t.Logf("%s/%s: %s: %s\n",
			event.InvolvedObject.Kind, event.InvolvedObject.Name, event.Reason, event.Message)
	}

	options := &corev1.PodLogOptions{TailLines: new(int64(35))}
	for _, deployment := range []string{pickerDeployment, stableProxyName} {
		output, err := deploymentLogs(ctx, r, core, fixtureNamespace, deployment, options)
		t.Logf("%s logs: %s (%v)\n", deployment, output, err)
	}
	var workers corev1.PodList
	if err := r.List(ctx, &workers, resources.WithLabelSelector(workerSelector)); err != nil {
		t.Logf("list workers for diagnostics: %v", err)
	}
	for _, worker := range workers.Items {
		output, err := core.Pods(fixtureNamespace).GetLogs(worker.Name, options).DoRaw(ctx)
		t.Logf("%s logs: %s (%v)", worker.Name, output, err)
	}
	output, err := deploymentLogs(ctx, r, core, "kserve", "llmisvc-controller-manager", options)
	t.Logf("KServe logs: %s (%v)", output, err)
	output, err = deploymentLogs(ctx, r, core, managerNamespace, managerName, options)
	t.Logf("gateway-controller logs: %s (%v)\n", output, err)
}

// EPP v1.1.0 logs the destination emitted by the picker in the request-scoped
// "Request handled" event. Match the ID, not just the latest selection.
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

func pickerIncomingModel(logs, requestID string) string {
	for line := range strings.SplitSeq(logs, "\n") {
		var event struct {
			Body              string
			RequestID         string `json:"x-request-id"`
			IncomingModelName string
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Body == "LLM request assembled" && event.RequestID == requestID {
			return event.IncomingModelName
		}
	}
	return ""
}
