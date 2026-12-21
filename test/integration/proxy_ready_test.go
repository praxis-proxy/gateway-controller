package integration

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

var _ = Describe("Proxy readiness publication context", func() {
	It("explains rejected publication without changing workload observations and clears on recovery",
		func(ctx context.Context) {
			proxy := validProxy("ready-publication")
			valid := proxy.DeepCopy()
			createProxy(ctx, proxy)
			key := client.ObjectKeyFromObject(proxy)
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// envtest has no Deployment controller. Model a completed rollout to
			// test persisted status semantics, without claiming real pod readiness.
			setDeploymentStatus(ctx, key, func(deployment *appsv1.Deployment) {
				deployment.Status.Replicas, deployment.Status.UpdatedReplicas, deployment.Status.ReadyReplicas = 1, 1, 1
			})
			var published string
			var publishedGeneration int64
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs", "Programmed", "Ready"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				gom.Expect(meta.FindStatusCondition(current.Status.Conditions, "Ready").Message).To(Equal("1/1 replicas ready"))
				gom.Expect(current.Status.DesiredRevision).To(Equal(current.Status.PublishedRevision))
				published, publishedGeneration = current.Status.PublishedRevision, current.Generation
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
			originalDeployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, originalDeployment)).To(Succeed())
			updateSpec := func(edit func(*praxisv1alpha1.ProxySpec)) {
				Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
					current := &praxisv1alpha1.Proxy{}
					if err := k8sClient.Get(ctx, key, current); err != nil {
						return err
					}
					edit(&current.Spec)
					return k8sClient.Update(ctx, current)
				})).To(Succeed())
			}
			expectRejected := func(gom Gomega, readyStatus metav1.ConditionStatus, readyReason, message string) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
					gom.Expect(condition.Reason).To(Equal("ConfigRenderError"))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				programmed := meta.FindStatusCondition(current.Status.Conditions, "Programmed")
				gom.Expect(programmed).NotTo(BeNil())
				gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(programmed.Reason).To(Equal("ConfigPublished"))
				gom.Expect(programmed.ObservedGeneration).To(Equal(publishedGeneration))
				gom.Expect(current.Status.DesiredRevision).To(Equal(published))
				gom.Expect(current.Status.PublishedRevision).To(Equal(published))
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Status).To(Equal(readyStatus))
				gom.Expect(ready.Reason).To(Equal(readyReason))
				gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
				gom.Expect(ready.Message).To(Equal(message))
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec).To(Equal(originalDeployment.Spec),
					"rejected publication must leave the existing workload unchanged")
			}

			By("reporting a rejected filter update alongside the ready workload")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters = append(spec.FilterChains[0].Filters, policyRefEntry(proxy.Name+"-missing"))
			})
			Eventually(func(gom Gomega) {
				expectRejected(gom, metav1.ConditionTrue, "DeploymentReady",
					"1/1 replicas ready. Configuration publication is blocked by Accepted=False (ConfigRenderError); "+
						"the ready workload matches the requested startup settings, "+
						"which does not confirm the latest filter configuration is active")
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			By("explaining blocked workload changes without claiming a rollout started")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) { spec.Listeners[0].Port++ })
			Eventually(func(gom Gomega) {
				expectRejected(gom, metav1.ConditionFalse, "RollingOut",
					"1/1 updated, 1/1 ready. Configuration publication is blocked by Accepted=False (ConfigRenderError); "+
						"resolve the publication failure before further workload changes can be applied")
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			By("clearing blocked context when the valid configuration is restored")
			updateSpec(func(spec *praxisv1alpha1.ProxySpec) { *spec = valid.Spec })
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				for _, conditionType := range []string{"Accepted", "ResolvedRefs", "Programmed", "Ready"} {
					condition := meta.FindStatusCondition(current.Status.Conditions, conditionType)
					gom.Expect(condition).NotTo(BeNil())
					gom.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					gom.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				}
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready.Reason).To(Equal("DeploymentReady"))
				gom.Expect(ready.Message).To(Equal("1/1 replicas ready"))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		})

	It("distinguishes a stalled rollout from a normal one and clears on recovery",
		func(ctx context.Context) {
			proxy := validProxy("ready-stalled-rollout")
			createProxy(ctx, proxy)
			key := client.ObjectKeyFromObject(proxy)
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			observe := func(mutate func(deployment *appsv1.Deployment)) {
				GinkgoHelper()
				setDeploymentStatus(ctx, key, func(deployment *appsv1.Deployment) {
					deployment.Status.Replicas = 1
					mutate(deployment)
				})
			}
			expectReady := func(reason string, deadlineMessage bool) {
				GinkgoHelper()
				Eventually(func(gom Gomega) {
					current := &praxisv1alpha1.Proxy{}
					gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
					ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
					gom.Expect(ready).NotTo(BeNil())
					gom.Expect(ready.Reason).To(Equal(reason))
					gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
					gom.Expect(strings.Contains(strings.ToLower(ready.Message), "progress deadline")).
						To(Equal(deadlineMessage))
				}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
			}
			progressing := func(status corev1.ConditionStatus, reason string) appsv1.DeploymentCondition {
				return appsv1.DeploymentCondition{
					Type: appsv1.DeploymentProgressing, Status: status, Reason: reason,
				}
			}

			By("reporting a normal in-progress rollout as RollingOut")
			observe(func(deployment *appsv1.Deployment) {
				deployment.Status.ReadyReplicas = 1
				deployment.Status.UpdatedReplicas = 0
				deployment.Status.Conditions = []appsv1.DeploymentCondition{
					progressing(corev1.ConditionTrue, "ReplicaSetUpdated"),
				}
			})
			expectReady("RollingOut", false)

			By("reporting a stalled rollout with a distinct RolloutFailed reason")
			observe(func(deployment *appsv1.Deployment) {
				deployment.Status.ReadyReplicas = 1
				deployment.Status.UpdatedReplicas = 0
				deployment.Status.Conditions = []appsv1.DeploymentCondition{
					progressing(corev1.ConditionFalse, "ProgressDeadlineExceeded"),
				}
			})
			expectReady("RolloutFailed", true)

			By("falling back to RollingOut once progress resumes")
			observe(func(deployment *appsv1.Deployment) {
				deployment.Status.ReadyReplicas = 1
				deployment.Status.UpdatedReplicas = 0
				deployment.Status.Conditions = []appsv1.DeploymentCondition{
					progressing(corev1.ConditionTrue, "ReplicaSetUpdated"),
				}
			})
			expectReady("RollingOut", false)

			By("reporting DeploymentReady once the rollout completes, even if a stale deadline condition lingers")
			observe(func(deployment *appsv1.Deployment) {
				deployment.Status.ReadyReplicas = 1
				deployment.Status.UpdatedReplicas = 1
				deployment.Status.Conditions = []appsv1.DeploymentCondition{
					progressing(corev1.ConditionFalse, "ProgressDeadlineExceeded"),
				}
			})
			expectReady("DeploymentReady", false)
		})

	It("does not attribute a previously published Deployment's stall to a blocked generation",
		func(ctx context.Context) {
			proxy := validProxy("ready-blocked-stalled")
			createProxy(ctx, proxy)
			key := client.ObjectKeyFromObject(proxy)
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				gom.Expect(current.Status.PublishedRevision).NotTo(BeEmpty())
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// Model the published Deployment as stalled. Publication succeeded for
			// this generation, so the normal path attributes the stall and reports
			// RolloutFailed.
			setDeploymentStatus(ctx, key, func(deployment *appsv1.Deployment) {
				deployment.Status.Replicas, deployment.Status.ReadyReplicas, deployment.Status.UpdatedReplicas = 1, 1, 0
				deployment.Status.Conditions = []appsv1.DeploymentCondition{{
					Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
				}}
			})
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Reason).To(Equal("RolloutFailed"))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// Block publication at a new generation. The Deployment is not rewritten,
			// so the blocked readiness path inherits the stalled previous revision and
			// must not report its stall as the current generation's RolloutFailed.
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &praxisv1alpha1.Proxy{}
				if err := k8sClient.Get(ctx, key, current); err != nil {
					return err
				}
				filters := &current.Spec.FilterChains[0].Filters
				*filters = append(*filters, policyRefEntry(proxy.Name+"-missing"))
				return k8sClient.Update(ctx, current)
			})).To(Succeed())
			Eventually(func(gom Gomega) {
				current := &praxisv1alpha1.Proxy{}
				gom.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
				accepted := meta.FindStatusCondition(current.Status.Conditions, "Accepted")
				gom.Expect(accepted).NotTo(BeNil())
				gom.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(accepted.Reason).To(Equal("ConfigRenderError"))
				gom.Expect(accepted.ObservedGeneration).To(Equal(current.Generation))
				ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
				gom.Expect(ready).NotTo(BeNil())
				gom.Expect(ready.Reason).To(Equal("RollingOut"))
				gom.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
				// The deadline stays as message context alongside the blocked note.
				gom.Expect(strings.ToLower(ready.Message)).To(ContainSubstring("progress deadline"))
				gom.Expect(ready.Message).To(ContainSubstring("publication is blocked"))
			}).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		})
})
