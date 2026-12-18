package llmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/pkg/features"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

func TestLLMDCanary(t *testing.T) {
	const (
		canary          = "llmd-canary"
		canaryProxyName = "llmd-canary-proxy"
		entryProxyName  = "llmd-entry-proxy"
	)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Reach Vind directly.
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	// KServe's native split is on HTTPRoute backendRefs. This spike instead
	// uses a Praxis frontend to select a revision, then each revision's Praxis
	// backend runs its own KServe-managed EPP. No Gateway API route serves traffic.
	feature := features.New("praxis-canary").Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		g := NewWithT(t)
		r := cfg.Client().Resources(fixtureNamespace)
		apply := decoder.ApplyHandler(r, func(opts *metav1.PatchOptions) {
			opts.FieldManager = "llmd-e2e"
		})

		t.Log("deploying a second KServe revision with its own EPP and vLLM worker")
		g.Expect(applyModel(ctx, apply, canary, 1)).To(Succeed())
		g.Expect(installPickerProxy(ctx, apply, canaryProxyName, canary, "ClusterIP")).To(Succeed())

		manifest, err := renderFixture("canary-proxy.yaml.tmpl", map[string]string{
			"Image":       praxisImage(),
			"Name":        entryProxyName,
			"StableProxy": stableProxyName,
			"CanaryProxy": canaryProxyName,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(decoder.DecodeEach(ctx, bytes.NewReader(manifest), apply)).To(Succeed())

		g.Expect(waitForModelChildren(ctx, r, canary)).To(Succeed())
		ready := conditions.New(r)
		for _, name := range []string{canary + "-kserve", canary + "-kserve-router-scheduler"} {
			g.Expect(wait.For(ready.DeploymentAvailable(name, fixtureNamespace),
				wait.WithContext(ctx), wait.WithTimeout(12*time.Minute), wait.WithInterval(time.Second),
				wait.WithImmediate())).To(Succeed(), "waiting for %s", name)
		}
		for _, name := range []string{canaryProxyName, entryProxyName} {
			g.Expect(waitForProxyReady(ctx, ready, name)).To(Succeed())
		}
		return ctx
	})

	for _, tc := range []struct {
		listener       string
		requests       int
		expectedCanary int
	}{
		{listener: "stable-only", requests: 5, expectedCanary: 0},
		{listener: "canary-only", requests: 5, expectedCanary: 5},
		{listener: "split", requests: 20, expectedCanary: 4},
	} {
		feature.Assess(tc.listener, func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			g := NewWithT(t)
			core, err := typedcorev1.NewForConfig(cfg.Client().RESTConfig())
			g.Expect(err).NotTo(HaveOccurred())
			pods := core.Pods(fixtureNamespace)

			url, err := waitForPraxisListener(ctx, cfg, entryProxyName, tc.listener)
			g.Expect(err).NotTo(HaveOccurred())
			ctx = context.WithValue(ctx, gatewayURLKey{}, url)

			g.Eventually(func() int {
				status, _ := requestCompletion(t, ctx, client, envconf.RandomName("warm", 32))
				return status
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Equal(http.StatusOK))

			t.Logf("sending %d requests to %s; expecting %d from canary", tc.requests, url, tc.expectedCanary)
			requestIDs := make([]string, 0, tc.requests)
			for range tc.requests {
				id := envconf.RandomName("rollout", 32)
				status, body := requestCompletion(t, ctx, client, id)
				g.Expect(status).To(Equal(http.StatusOK), "request %s: %s", id, body)
				requestIDs = append(requestIDs, id)
			}

			g.Eventually(func(g Gomega) {
				hits := make(map[string][]string)
				for _, revision := range []string{modelService, canary} {
					workers, err := pods.List(ctx, metav1.ListOptions{
						LabelSelector: "app.kubernetes.io/name=" + revision + ",kserve.io/component=workload",
					})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(workers.Items).NotTo(BeEmpty(), "expected vLLM workers for %s", revision)
					for _, worker := range workers.Items {
						logs, err := pods.GetLogs(worker.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
						g.Expect(err).NotTo(HaveOccurred())
						for _, id := range requestIDs {
							if strings.Contains(string(logs), fmt.Sprintf("real-epp chat request %q", id)) {
								hits[id] = append(hits[id], revision)
							}
						}
					}
				}

				canaryHits := 0
				for _, id := range requestIDs {
					g.Expect(hits[id]).To(HaveLen(1), "request %s must reach exactly one worker", id)
					if hits[id][0] == canary {
						canaryHits++
					}
				}
				g.Expect(canaryHits).To(Equal(tc.expectedCanary))
			}).WithContext(ctx).WithTimeout(20 * time.Second).WithPolling(time.Second).Should(Succeed())

			t.Logf("verified worker receipts: stable=%d canary=%d", tc.requests-tc.expectedCanary, tc.expectedCanary)
			return ctx
		})
	}
	testEnv.Test(t, feature.Feature())
}
