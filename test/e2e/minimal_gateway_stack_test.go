package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// Minimal gateway stack scenario for issue #32: https://github.com/praxis-proxy/gateway-controller/issues/32
//
// This scenario exercises a minimal but functional gateway configuration:
// - Tenant: basic configuration, no authentication
// - AIGateway: single inference endpoint with ChatCompletions
//
// The specs carry what that story needs and no more. This is a minimal happy
// path, not a survey of every field Tenant and AIGateway accept: a populated
// spec round-trip is the integration suite's job. Capabilities tracked under
// a separate Feature belong to that Feature's scenario.
//
// As the system grows, this scenario will evolve to include:
// - ModelProvider: minimal configuration pointing to a model service
// - Model: minimal configuration to publish the model through the gateway
var _ = Describe("Minimal gateway stack", func() {
	const timeout = time.Second * 30

	It("deploys a complete minimal gateway configuration", func(ctx context.Context) {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "minimal-gateway-"},
		}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})

		// Create Tenant: basic configuration, no authentication.
		tenant := &aigatewayv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-team",
				Namespace: ns.Name,
			},
			Spec: aigatewayv1alpha1.TenantSpec{},
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())

		// Verify Tenant is ready (no dependencies to resolve).
		Eventually(func(gom Gomega, ctx context.Context) {
			t := &aigatewayv1alpha1.Tenant{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tenant), t)).To(Succeed())
			cond := meta.FindStatusCondition(t.Status.Conditions, aigatewayv1alpha1.ConditionTypeReady)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal(aigatewayv1alpha1.ReasonReady))
		}).WithContext(ctx).WithTimeout(timeout).Should(Succeed())

		// Create AIGateway: minimal configuration with ChatCompletions inference.
		gw := &aigatewayv1alpha1.AIGateway{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-gateway",
				Namespace: ns.Name,
			},
			Spec: aigatewayv1alpha1.AIGatewaySpec{
				TenantRef: aigatewayv1alpha1.LocalObjectReference{Name: "example-team"},
				Endpoint: aigatewayv1alpha1.EndpointSpec{
					Port: 8080,
				},
				Inference: &aigatewayv1alpha1.InferenceSpec{
					ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
				},
			},
		}
		Expect(k8sClient.Create(ctx, gw)).To(Succeed())

		// The gateway owns a Proxy, which must reach Ready on its own before
		// the gateway can. Waiting on the Proxy first means a failure here
		// names the runtime rather than the gateway that is waiting for it.
		By("provisioning a Proxy owned by the gateway")
		proxy := &praxisv1alpha1.Proxy{}
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gw), proxy)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(proxy, gw)).To(BeTrue())
			cond := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
				"the generated Proxy should reach Ready: %s", condMessage(cond))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		// Verify AIGateway is ready: Tenant resolved, spec valid, configuration
		// applied, and the runtime behind it reporting ready for it.
		By("reporting the gateway ready once its runtime is")
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &aigatewayv1alpha1.AIGateway{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gw), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, aigatewayv1alpha1.ConditionTypeReady)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
				"the gateway should be ready: %s", condMessage(cond))
			gom.Expect(cond.Reason).To(Equal(aigatewayv1alpha1.ReasonReady))
			gom.Expect(cond.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(timeout).Should(Succeed())

		// The point of the endpoint is that it answers. Chat Completions is
		// selected but unimplemented, so the generated dispatch routes to a
		// chain that replies 501 — which proves the listener is serving on the
		// configured port and the method/path dispatch selected the right
		// chain, short of the inference processing itself.
		By("serving the configured endpoint")
		clientImage := os.Getenv("E2E_CLIENT_IMAGE")
		Expect(clientImage).NotTo(BeEmpty(), "set E2E_CLIENT_IMAGE to an HTTP client image available to the cluster")
		hostPort := fmt.Sprintf("%s.%s.svc.cluster.local:%d", gw.Name, ns.Name, gw.Spec.Endpoint.Port)

		// Retried rather than probed once: a Proxy reporting Ready has passed
		// its readiness probe, but the Service endpoint behind it is
		// programmed by a separate controller, so the first request can
		// arrive before there is anything to route it to.
		Eventually(func(gom Gomega, ctx context.Context) {
			status, err := curlStatus(ctx, ns.Name, clientImage, hostPort, "POST", "/v1/chat/completions")
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(status).To(Equal("501"),
				"a selected but unimplemented capability should answer 501")
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(proxyPollInterval).Should(Succeed())
	})

	It("removes the Proxy it owns when the gateway goes away", func(ctx context.Context) {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "gateway-cleanup-"},
		}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})

		tenant := &aigatewayv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "cleanup-team", Namespace: ns.Name},
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())

		gw := &aigatewayv1alpha1.AIGateway{
			ObjectMeta: metav1.ObjectMeta{Name: "cleanup-gateway", Namespace: ns.Name},
			Spec: aigatewayv1alpha1.AIGatewaySpec{
				TenantRef: aigatewayv1alpha1.LocalObjectReference{Name: "cleanup-team"},
				Endpoint:  aigatewayv1alpha1.EndpointSpec{Port: 8080},
				MCP:       &aigatewayv1alpha1.MCPSpec{},
			},
		}
		Expect(k8sClient.Create(ctx, gw)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gw), &praxisv1alpha1.Proxy{})).To(Succeed())
		}).WithContext(ctx).WithTimeout(timeout).Should(Succeed())

		// Deletion is the cluster's to perform, through the owner reference
		// the controller set. Nothing in the controller deletes a Proxy, and
		// it holds no RBAC to.
		Expect(k8sClient.Delete(ctx, gw)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gw), &praxisv1alpha1.Proxy{})
			gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the owned Proxy should be garbage collected")
		}).WithContext(ctx).WithTimeout(timeout).Should(Succeed())
	})
})

// condMessage renders a condition's reason and message for a failure report.
func condMessage(cond *metav1.Condition) string {
	if cond == nil {
		return "<no condition>"
	}
	return fmt.Sprintf("%s: %s", cond.Reason, cond.Message)
}

// curlStatus returns the HTTP status code a request to hostPort answers with,
// as a string. Unlike curlServiceBody it does not pass curl -f, so a response
// the gateway deliberately rejects is reported rather than failing the probe.
//
// The pod is awaited to a terminal phase rather than to success: curl exits
// non-zero when it cannot reach the endpoint at all, and waiting only for
// PodSucceeded would spend the whole timeout before surfacing a failure curl
// had already described. That case returns an error carrying curl's own
// output, which the caller can retry on.
func curlStatus(ctx context.Context, namespace, image, hostPort, method, path string) (string, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "curl-status-", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:  "curl",
				Image: image,
				Command: []string{
					"curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}",
					"-X", method,
					"--max-time", "10", "--connect-timeout", "5",
					"http://" + hostPort + path,
				},
			}},
		},
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		return "", fmt.Errorf("create client pod: %w", err)
	}
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, pod))
	})

	var phase corev1.PodPhase
	Eventually(func(gom Gomega, ctx context.Context) {
		got := &corev1.Pod{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)).To(Succeed())
		gom.Expect(got.Status.Phase).To(SatisfyAny(Equal(corev1.PodSucceeded), Equal(corev1.PodFailed)),
			"client pod must reach a terminal phase, pod: %s", podSummary(got))
		phase = got.Status.Phase
	}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(proxyPollInterval).Should(Succeed())

	logs, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: "curl"}).DoRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("read client pod logs: %w", err)
	}
	out := strings.TrimSpace(string(logs))
	if phase != corev1.PodSucceeded {
		return "", fmt.Errorf("client pod %s: %s", phase, out)
	}
	return out, nil
}
