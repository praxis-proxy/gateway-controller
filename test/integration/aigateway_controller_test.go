package integration

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// testPraxisImage is the runtime image the suite configures the AIGateway
// reconciler with. envtest runs no pods, so nothing pulls it; it is a
// deliberately recognisable value so a Proxy carrying it proves the
// reconciler rendered the image it was configured with, rather than matching
// the shipped default by coincidence.
const testPraxisImage = "registry.test/praxis@sha256:integration"

// blockedOnProxy matches the Ready message of a gateway that has resolved
// everything it can and is waiting on its runtime. It is the furthest a
// gateway gets in this suite: envtest runs no kubelet or controller manager,
// so the Deployment behind a Proxy never reports a ready replica. Ready=True
// is an e2e assertion, on a cluster that can actually roll one out.
func blockedOnProxy(name string) string {
	return fmt.Sprintf("Proxy %q is not ready", name)
}

// The AIGatewayReconciler is registered against the suite's manager in
// integration_suite_test.go, so it reconciles through its own watches, exactly
// as it would in production. Specs act only through k8sClient and assert the
// result with Eventually, rather than invoking Reconcile directly.
//
// Ready requires the spec to validate, the Tenant to be ready, the generated
// Proxy to be applied, and that Proxy to report Ready for it. The last of
// those is out of reach here: envtest runs an apiserver without a controller
// manager or kubelet, so no Deployment ever reports a ready replica. These
// specs therefore assert the states a gateway can actually reach — which
// dependency blocks it, and that the blocking one changes as dependencies
// resolve. The transition to Ready=True belongs to the e2e suite, on a
// cluster that can roll a runtime out.
var _ = Describe("AIGateway Controller", func() {
	createTenant := func(
		ctx context.Context, namespace, name string, spec aigatewayv1alpha1.TenantSpec,
	) *aigatewayv1alpha1.Tenant {
		tenant := &aigatewayv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, tenant))
		})
		return tenant
	}

	createGateway := func(
		ctx context.Context, namespace, name string, spec aigatewayv1alpha1.AIGatewaySpec,
	) *aigatewayv1alpha1.AIGateway {
		gateway := &aigatewayv1alpha1.AIGateway{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, gateway))
		})
		return gateway
	}

	// gatewaySpec is the minimal valid spec: one inference API on a plain
	// endpoint. Specs needing more set fields on the returned value, so the
	// difference from minimal stays visible at the call site.
	gatewaySpec := func(tenantName string) aigatewayv1alpha1.AIGatewaySpec {
		return aigatewayv1alpha1.AIGatewaySpec{
			TenantRef: aigatewayv1alpha1.LocalObjectReference{Name: tenantName},
			Endpoint:  aigatewayv1alpha1.EndpointSpec{Port: 8443},
			Inference: &aigatewayv1alpha1.InferenceSpec{
				ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
			},
		}
	}

	gatewayReady := func(ctx context.Context, gateway *aigatewayv1alpha1.AIGateway) *metav1.Condition {
		got := &aigatewayv1alpha1.AIGateway{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
		return meta.FindStatusCondition(got.Status.Conditions, aigatewayv1alpha1.ConditionTypeReady)
	}

	tenantReady := func(ctx context.Context, tenant *aigatewayv1alpha1.Tenant) *metav1.Condition {
		got := &aigatewayv1alpha1.Tenant{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tenant), got)).To(Succeed())
		return meta.FindStatusCondition(got.Status.Conditions, aigatewayv1alpha1.ConditionTypeReady)
	}

	It("resolves its Tenant and waits on the runtime when the spec is valid", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		createTenant(ctx, namespace, "team-alpha", aigatewayv1alpha1.TenantSpec{
			AuthorizedIdentities: []aigatewayv1alpha1.AuthorizedIdentity{
				{Type: aigatewayv1alpha1.IdentityTypeOIDC},
			},
		})

		gateway := createGateway(ctx, namespace, "team-alpha-gw", gatewaySpec("team-alpha"))

		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring(blockedOnProxy(gateway.Name)),
				"a gateway past its Tenant should be waiting on its own runtime")
			gom.Expect(ready.ObservedGeneration).To(Equal(gateway.Generation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("records the observed generation and advances it on a spec change", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		createTenant(ctx, namespace, "observed-gen", aigatewayv1alpha1.TenantSpec{})
		gateway := createGateway(ctx, namespace, "observed-gen-gw", gatewaySpec("observed-gen"))

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &aigatewayv1alpha1.AIGateway{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
			gom.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &aigatewayv1alpha1.AIGateway{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
			got.Spec.Endpoint.Port = 9443
			gom.Expect(k8sClient.Update(ctx, got)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		// Generation moved, so an observedGeneration still matching is the
		// controller catching up rather than the field never being written.
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &aigatewayv1alpha1.AIGateway{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
			gom.Expect(got.Generation).To(BeNumerically(">", 1))
			gom.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("reports DependencyNotReady when the Tenant does not exist", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)

		gateway := createGateway(ctx, namespace, "orphan-gw", gatewaySpec("absent-tenant"))

		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring("absent-tenant"),
				"the message should name the unresolved Tenant")
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("reports DependencyNotReady while its Tenant is not ready", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		// The second Tenant in a namespace loses the ownership conflict, so it
		// never reaches Ready. Names are chosen so the owner wins whether the
		// creationTimestamps tie or not.
		createTenant(ctx, namespace, "aaa-owner", aigatewayv1alpha1.TenantSpec{})
		createTenant(ctx, namespace, "zzz-later", aigatewayv1alpha1.TenantSpec{})

		gateway := createGateway(ctx, namespace, "waiting-gw", gatewaySpec("zzz-later"))

		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring("is not ready"),
				"an existing but unready Tenant must not be reported as missing")
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("advances past its Tenant when that Tenant is created afterwards", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)

		gateway := createGateway(ctx, namespace, "early-gw", gatewaySpec("late-tenant"))

		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring("late-tenant"))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		createTenant(ctx, namespace, "late-tenant", aigatewayv1alpha1.TenantSpec{})

		// The blocking dependency moves from the Tenant to the runtime, which
		// is what proves the Tenant watch woke this gateway.
		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring(blockedOnProxy(gateway.Name)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	// Promotion is a status-only write on an existing Tenant, so this fails if
	// the Tenant watch ever filters Updates by generation.
	It("advances past its Tenant when that Tenant is promoted", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		owner := createTenant(ctx, namespace, "aaa-owner", aigatewayv1alpha1.TenantSpec{})
		survivor := createTenant(ctx, namespace, "zzz-later", aigatewayv1alpha1.TenantSpec{})

		gateway := createGateway(ctx, namespace, "promoted-gw", gatewaySpec("zzz-later"))

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(tenantReady(ctx, survivor)).NotTo(BeNil())
			gom.Expect(tenantReady(ctx, survivor).Reason).To(Equal(aigatewayv1alpha1.ReasonConflict))

			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		// Wait for the gateway to stop being written to, so promotion is the
		// only thing that can drive the assertion below. Pinning
		// resourceVersion catches any write, not just ones that change Ready.
		settled := &aigatewayv1alpha1.AIGateway{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), settled)).To(Succeed())
		Consistently(func(gom Gomega, ctx context.Context) {
			current := &aigatewayv1alpha1.AIGateway{}
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), current)).To(Succeed())
			gom.Expect(current.ResourceVersion).To(Equal(settled.ResourceVersion))
		}).WithContext(ctx).WithTimeout(500 * time.Millisecond).
			WithPolling(100 * time.Millisecond).Should(Succeed())

		Expect(k8sClient.Delete(ctx, owner)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			promoted := tenantReady(ctx, survivor)
			gom.Expect(promoted).NotTo(BeNil())
			gom.Expect(promoted.Status).To(Equal(metav1.ConditionTrue))

			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring(blockedOnProxy(gateway.Name)),
				"the promoted Tenant should no longer be the blocking dependency")
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("reports Invalid when an authentication type is not authorized by the Tenant", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		createTenant(ctx, namespace, "oidc-only", aigatewayv1alpha1.TenantSpec{
			AuthorizedIdentities: []aigatewayv1alpha1.AuthorizedIdentity{
				{Type: aigatewayv1alpha1.IdentityTypeOIDC},
			},
		})

		spec := gatewaySpec("oidc-only")
		spec.Governance = &aigatewayv1alpha1.GovernanceSpec{
			Authentication: []aigatewayv1alpha1.IdentityTypeSpec{
				{Type: aigatewayv1alpha1.IdentityTypeAPIKey, Header: "X-API-Key"},
			},
		}
		gateway := createGateway(ctx, namespace, "unauthorized-auth-gw", spec)

		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonInvalid))
			gom.Expect(ready.Message).To(ContainSubstring("APIKey"),
				"the message should name the unauthorized type")
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("accepts an authentication type the Tenant authorizes", func(ctx context.Context) {
		namespace := newTestNamespace(ctx)
		createTenant(ctx, namespace, "both-types", aigatewayv1alpha1.TenantSpec{
			AuthorizedIdentities: []aigatewayv1alpha1.AuthorizedIdentity{
				{Type: aigatewayv1alpha1.IdentityTypeOIDC},
				{Type: aigatewayv1alpha1.IdentityTypeAPIKey},
			},
		})

		spec := gatewaySpec("both-types")
		spec.Governance = &aigatewayv1alpha1.GovernanceSpec{
			Authentication: []aigatewayv1alpha1.IdentityTypeSpec{
				{Type: aigatewayv1alpha1.IdentityTypeOIDC, IssuerURL: "https://sso.example.com"},
			},
		}
		gateway := createGateway(ctx, namespace, "authorized-auth-gw", spec)

		// An authorized type is not rejected, so the gateway gets as far as
		// waiting on its runtime rather than reporting Invalid.
		Eventually(func(gom Gomega, ctx context.Context) {
			ready := gatewayReady(ctx, gateway)
			gom.Expect(ready).NotTo(BeNil())
			gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
			gom.Expect(ready.Message).To(ContainSubstring(blockedOnProxy(gateway.Name)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	Describe("the owned Proxy", func() {
		// Garbage collection is not asserted here: envtest runs an apiserver
		// without the controller manager, so nothing acts on an owner
		// reference. The e2e suite covers deletion on a real cluster.
		It("is created, owned by the gateway, and carries the configured endpoint", func(ctx context.Context) {
			namespace := newTestNamespace(ctx)
			tenant := createTenant(ctx, namespace, "proxy-owner", aigatewayv1alpha1.TenantSpec{})
			Eventually(func(gom Gomega, ctx context.Context) {
				gom.Expect(tenantReady(ctx, tenant)).NotTo(BeNil())
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			spec := gatewaySpec("proxy-owner")
			spec.MCP = &aigatewayv1alpha1.MCPSpec{}
			spec.Runtime = &aigatewayv1alpha1.RuntimeSpec{Replicas: new(int32(2))}
			gateway := createGateway(ctx, namespace, "proxy-owner-gw", spec)

			proxy := &praxisv1alpha1.Proxy{}
			Eventually(func(gom Gomega, ctx context.Context) {
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name: gateway.Name, Namespace: namespace,
				}, proxy)).To(Succeed())
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			Expect(metav1.IsControlledBy(proxy, gateway)).To(BeTrue(),
				"the Proxy should be controller-owned by its gateway")
			Expect(proxy.Spec.Image).To(Equal(testPraxisImage),
				"the Proxy should carry the image the reconciler was configured with")
			Expect(proxy.Spec.Replicas).To(HaveValue(Equal(int32(2))))

			Expect(proxy.Spec.Listeners).To(HaveLen(1))
			Expect(proxy.Spec.Listeners[0].Port).To(Equal(int32(8443)))
			Expect(proxy.Spec.Listeners[0].FilterChains).To(Equal([]string{"chat-completions", "mcp"}),
				"the listener should reference a chain per selected capability")

			// The Proxy controller reconciles the same object in this suite,
			// so a spec it rejects, or cannot render, surfaces on its own
			// conditions. Programmed covers the whole render: the generated
			// chains and listener became a native config, a ConfigMap, a
			// Deployment and a Service.
			//
			// Ready is not asserted and cannot be here. envtest runs an
			// apiserver without a controller manager or kubelet, so the
			// Deployment never reports a ready replica and the Proxy stays at
			// NoReadyReplicas. A runtime that actually serves is an e2e
			// question.
			Eventually(func(gom Gomega, ctx context.Context) {
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())

				accepted := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
				gom.Expect(accepted).NotTo(BeNil())
				gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue),
					"the generated Proxy spec should be accepted: %s", accepted.Message)

				programmed := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
				gom.Expect(programmed).NotTo(BeNil())
				gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue),
					"the generated Proxy should be programmed: %s", programmed.Message)
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			By("writing the workload the generated Proxy describes")
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deployment)).To(Succeed())
			Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal(testPraxisImage))
		})

		It("tracks a change to the gateway's endpoint", func(ctx context.Context) {
			namespace := newTestNamespace(ctx)
			createTenant(ctx, namespace, "proxy-update", aigatewayv1alpha1.TenantSpec{})
			gateway := createGateway(ctx, namespace, "proxy-update-gw", gatewaySpec("proxy-update"))

			Eventually(func(gom Gomega, ctx context.Context) {
				proxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), proxy)).To(Succeed())
				gom.Expect(proxy.Spec.Listeners[0].Port).To(Equal(int32(8443)))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			Eventually(func(gom Gomega, ctx context.Context) {
				got := &aigatewayv1alpha1.AIGateway{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), got)).To(Succeed())
				got.Spec.Endpoint.Port = 9443
				gom.Expect(k8sClient.Update(ctx, got)).To(Succeed())
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			Eventually(func(gom Gomega, ctx context.Context) {
				proxy := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gateway), proxy)).To(Succeed())
				gom.Expect(proxy.Spec.Listeners[0].Port).To(Equal(int32(9443)))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		})

		It("reports Conflict rather than adopting a Proxy it does not own", func(ctx context.Context) {
			namespace := newTestNamespace(ctx)
			createTenant(ctx, namespace, "proxy-conflict", aigatewayv1alpha1.TenantSpec{})

			// A Proxy of the gateway's name, owned by nobody, created first.
			foreign := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "proxy-conflict-gw", Namespace: namespace},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "someone-elses-image:latest",
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: 8080, FilterChains: []string{"noop"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "noop",
						Filters: []praxisv1alpha1.FilterEntry{{
							Name:         "noop",
							InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"},
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, foreign))
			})

			gateway := createGateway(ctx, namespace, "proxy-conflict-gw", gatewaySpec("proxy-conflict"))

			Eventually(func(gom Gomega, ctx context.Context) {
				ready := gatewayReady(ctx, gateway)
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonConflict))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			// Consistently, because the damage would be a later overwrite.
			Consistently(func(gom Gomega, ctx context.Context) {
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
				gom.Expect(got.Spec.Image).To(Equal("someone-elses-image:latest"))
				gom.Expect(metav1.GetControllerOf(got)).To(BeNil())
			}).WithContext(ctx).WithTimeout(2 * time.Second).Should(Succeed())

			// Removing the block must release the gateway, and only the
			// name-keyed watch on Proxies can tell it: Owns delivers events
			// for Proxies the gateway controls, and this one it never owned.
			// Nothing else would wake it before the resync, which is hours
			// away.
			By("deleting the blocking Proxy")
			Expect(k8sClient.Delete(ctx, foreign)).To(Succeed())

			Eventually(func(gom Gomega, ctx context.Context) {
				ready := gatewayReady(ctx, gateway)
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Reason).To(Equal(aigatewayv1alpha1.ReasonDependencyNotReady))
				gom.Expect(ready.Message).To(ContainSubstring(blockedOnProxy("proxy-conflict-gw")))

				// The gateway provisioned its own Proxy over the name the
				// foreign one held.
				got := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
				gom.Expect(metav1.IsControlledBy(got, gateway)).To(BeTrue())
				gom.Expect(got.Spec.Image).To(Equal(testPraxisImage))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		})
	})
})
