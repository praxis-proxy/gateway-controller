package integration

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const policyReconcileTimeout = 5 * time.Second

var _ = Describe("Policy Controller", func() {
	var policy *praxisv1alpha1.Policy

	BeforeEach(func(ctx context.Context) {
		policy = &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-policy-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	})

	AfterEach(func(ctx context.Context) {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, policy))).To(Succeed())
	})

	It("should set Accepted condition and compute revision", func(ctx context.Context) {
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.EffectiveRevision).NotTo(BeEmpty())

			accepted := meta.FindStatusCondition(policy.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(accepted.Reason).To(Equal("Valid"))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should enqueue the policy when a referencing proxy is created and record it in usedBy", func(ctx context.Context) {
		// Let the policy's own reconcile finish before the proxy exists,
		// so the only thing that can enqueue the policy afterwards is the
		// proxy watch this spec covers.
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())

		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-proxy-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				Listeners: []praxisv1alpha1.PraxisListener{{
					Name: "http",
					Port: 8080,
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.PraxisFilterEntry{{
						Name: "policy",
						Ref: &praxisv1alpha1.PraxisFilterReference{
							Group: praxisv1alpha1.PraxisGroup,
							Kind:  praxisv1alpha1.PolicyKind,
							Name:  policy.Name,
						},
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.UsedBy).To(ContainElement(policy.Namespace + "/" + proxy.Name))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should clear usedBy when no proxy references the policy", func(ctx context.Context) {
		// ObservedGeneration is the sync point: without it an empty
		// usedBy would also match the status before the controller has
		// written anything at all.
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.UsedBy).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should not include a proxy with an inline filter in usedBy", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "inline-proxy-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				Listeners: []praxisv1alpha1.PraxisListener{{
					Name: "http",
					Port: 8080,
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.PraxisFilterEntry{{
						Name: "inline",
						InlineFilter: &praxisv1alpha1.PraxisInlineFilter{
							Type: "rate_limit",
						},
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		// An inline filter enqueues no policy, so the reconcile that has
		// to see this proxy is the one the document change below drives.
		// Waiting for the manager cache first stops that reconcile from
		// listing no proxies and the assertion passing for that reason.
		Eventually(func(ctx context.Context) error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(proxy), &praxisv1alpha1.Proxy{})
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())

		// Patched rather than updated, because the controller writes
		// status concurrently and a full update would conflict.
		patch := client.MergeFrom(policy.DeepCopy())
		policy.Spec.Document = "engine_settings:\n  log_level: warn\n"
		Expect(k8sClient.Patch(ctx, policy, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.UsedBy).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should not include a proxy referencing a different policy in usedBy", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "other-ref-proxy-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				Listeners: []praxisv1alpha1.PraxisListener{{
					Name: "http",
					Port: 8080,
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.PraxisFilterEntry{{
						Name: "policy",
						Ref: &praxisv1alpha1.PraxisFilterReference{
							Group: praxisv1alpha1.PraxisGroup,
							Kind:  praxisv1alpha1.PolicyKind,
							Name:  "some-other-policy",
						},
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		// The proxy references another policy, so it enqueues nothing
		// for this one: the document change below drives the reconcile
		// that has to see it.
		Eventually(func(ctx context.Context) error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(proxy), &praxisv1alpha1.Proxy{})
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())

		patch := client.MergeFrom(policy.DeepCopy())
		policy.Spec.Document = "engine_settings:\n  log_level: warn\n"
		Expect(k8sClient.Patch(ctx, policy, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.UsedBy).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should produce a stable revision that changes when spec changes", func(ctx context.Context) {
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.EffectiveRevision).NotTo(BeEmpty())
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
		firstRevision := policy.Status.EffectiveRevision

		patch := client.MergeFrom(policy.DeepCopy())
		policy.Spec.Document = "engine_settings:\n  log_level: debug\n"
		Expect(k8sClient.Patch(ctx, policy, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.EffectiveRevision).NotTo(Equal(firstRevision))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())

		// Restoring the original document has to restore the original
		// revision, or consumers would see a change where there is none.
		patch = client.MergeFrom(policy.DeepCopy())
		policy.Spec.Document = "engine_settings:\n  log_level: info\n"
		Expect(k8sClient.Patch(ctx, policy, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
			gom.Expect(policy.Status.EffectiveRevision).To(Equal(firstRevision))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should enqueue the policy for every referencing proxy and aggregate usedBy", func(ctx context.Context) {
		// Let the policy's own reconcile finish before the proxies exist,
		// so the only thing that can enqueue the policy afterwards is the
		// proxy watch this spec covers.
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())

		createRefProxy := func(namePrefix string) *praxisv1alpha1.Proxy {
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: namePrefix,
					Namespace:    "default",
				},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "ghcr.io/praxis-proxy/praxis:latest",
					Listeners: []praxisv1alpha1.PraxisListener{{
						Name: "http",
						Port: 8080,
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "chain",
						Filters: []praxisv1alpha1.PraxisFilterEntry{{
							Name: "policy",
							Ref: &praxisv1alpha1.PraxisFilterReference{
								Group: praxisv1alpha1.PraxisGroup,
								Kind:  praxisv1alpha1.PolicyKind,
								Name:  policy.Name,
							},
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
			})
			return proxy
		}

		proxyA := createRefProxy("multi-a-")
		proxyB := createRefProxy("multi-b-")

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.UsedBy).To(HaveLen(2))
			gom.Expect(policy.Status.UsedBy).To(ContainElement("default/" + proxyA.Name))
			gom.Expect(policy.Status.UsedBy).To(ContainElement("default/" + proxyB.Name))

			// Verify sorted order
			gom.Expect(policy.Status.UsedBy[0] < policy.Status.UsedBy[1]).To(BeTrue(),
				"usedBy should be sorted, got %v", policy.Status.UsedBy)
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})

	It("should set Accepted to False for an invalid YAML document", func(ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "invalid-doc-proxy-",
				Namespace:    "default",
			},
			Spec: praxisv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				Listeners: []praxisv1alpha1.PraxisListener{{
					Name: "http",
					Port: 8080,
				}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{
					Name: "chain",
					Filters: []praxisv1alpha1.PraxisFilterEntry{{
						Name: "policy",
						Ref: &praxisv1alpha1.PraxisFilterReference{
							Group: praxisv1alpha1.PraxisGroup,
							Kind:  praxisv1alpha1.PolicyKind,
							Name:  policy.Name,
						},
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		patch := client.MergeFrom(policy.DeepCopy())
		policy.Spec.Document = "{{invalid yaml"
		Expect(k8sClient.Patch(ctx, policy, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			gom.Expect(policy.Status.ObservedGeneration).To(Equal(policy.Generation))

			accepted := meta.FindStatusCondition(policy.Status.Conditions, praxisv1alpha1.ConditionTypeAccepted)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(accepted.Reason).To(Equal("InvalidDocument"))

			gom.Expect(policy.Status.UsedBy).To(ContainElement("default/" + proxy.Name))
		}).WithContext(ctx).WithTimeout(policyReconcileTimeout).Should(Succeed())
	})
})
