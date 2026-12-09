package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// deletionTimeout bounds the post-delete waits. The measured teardown of a
// running workload is a few seconds; the margin covers a loaded kind node,
// including the pod's termination grace period. publishTimeout bounds the
// waits before the delete, where publication precedes any rollout.
const (
	deletionTimeout = 2 * time.Minute
	deletionPoll    = 2 * time.Second
	publishTimeout  = 2 * time.Minute
	deletionPort    = int32(18080)
)

var _ = Describe("Proxy deletion", func() {
	// The spec timeout exceeds the sum of the per-phase budgets — two
	// publication waits, the rollout, and two post-delete waits — so an
	// expired wait reports the phase that blocked rather than the spec.
	It("prunes policy tracking and garbage-collects the owned children and their workload",
		SpecTimeout(12*time.Minute), func(ctx context.Context) {
			image := praxisImage()

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-deletion-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			policy := &praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "tracked", Namespace: namespace.Name},
				Spec: praxisv1alpha1.PolicySpec{
					Document: "engine_settings:\n  dispatch: policy\n",
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: namespace.Name},
				Spec: praxisv1alpha1.ProxySpec{
					// Stated rather than left to the CRD default, because
					// the workload has to exist for this story.
					Image: image, Replicas: new(int32(1)),
					Listeners: []praxisv1alpha1.Listener{{
						Name: "http", Port: deletionPort, FilterChains: []string{"main"},
					}},
					FilterChains: []praxisv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []praxisv1alpha1.FilterEntry{
							{
								Name: "policy",
								Ref: &praxisv1alpha1.FilterReference{
									Group: praxisv1alpha1.Group,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  policy.Name,
								},
							},
							{Name: "response", InlineFilter: staticResponse(policyResponseBody)},
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			By("waiting for the owned children to exist and be controlled by the proxy")
			children := proxyOwnedChildren(ctx, key)

			By("waiting for the policy to record the proxy")
			Eventually(func(gom Gomega, ctx context.Context) {
				gotPolicy := &praxisv1alpha1.Policy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), gotPolicy)).To(Succeed())
				gom.Expect(gotPolicy.Status.ProgrammedBy).To(ConsistOf(key.String()))
				cond := meta.FindStatusCondition(gotPolicy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
				gom.Expect(cond).NotTo(BeNil())
				gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				gom.Expect(cond.Reason).To(Equal("Rendered"))
			}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("waiting for the workload to roll out")
			// The Proxy is deleted with its runtime serving, so a
			// ReplicaSet and a pod exist at deletion time. They are the
			// hops the garbage collector reaches through the Deployment,
			// which nothing short of a real rollout can exercise.
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(deletionPoll).Should(Succeed())

			replicaSets, pods, err := proxyWorkload(ctx, key)
			Expect(err).NotTo(HaveOccurred())
			// Recorded before the delete: teardown is quick enough that a
			// later list could be empty because nothing ever ran.
			//
			// Not HaveLen(1) for the ReplicaSets: revisionHistoryLimit
			// retains superseded ones, so a rollout between readiness and
			// this list would fail the test's premise rather than the
			// cleanup it is here to prove.
			Expect(replicaSets).NotTo(BeEmpty(), "expected a ReplicaSet before deletion")
			Expect(pods).To(HaveLen(1), "expected the one ready pod before deletion")

			By("deleting the proxy, keeping the namespace")
			Expect(k8sClient.Delete(ctx, proxy)).To(Succeed())

			By("waiting for the owned children, the ReplicaSet and the pod to be collected")
			// envtest runs no kube-controller-manager, so only this
			// suite can prove the chain unwinds past the Deployment.
			Eventually(func(gom Gomega, ctx context.Context) {
				expectChildrenCollected(gom, ctx, children)
				expectWorkloadCollected(gom, ctx, key)
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("waiting for the policy to prune the tracking entry")
			// Only the policy reconcile mapped from the delete event
			// can prune the entry.
			Eventually(func(gom Gomega, ctx context.Context) {
				gotPolicy := &praxisv1alpha1.Policy{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), gotPolicy)).To(Succeed())
				gom.Expect(gotPolicy.Status.ProgrammedBy).To(BeEmpty())
				cond := meta.FindStatusCondition(gotPolicy.Status.Conditions, praxisv1alpha1.ConditionTypeProgrammed)
				gom.Expect(cond).NotTo(BeNil())
				gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(cond.Reason).To(Equal("NotRendered"))
				gom.Expect(gotPolicy.Status.UsedBy).To(BeEmpty())
			}).WithContext(ctx).WithTimeout(deletionTimeout).WithPolling(deletionPoll).Should(Succeed())

			By("confirming the namespace outlived the assertions")
			expectNamespaceAlive(ctx, namespace.Name)
		})
})

// ownedChild is a child object a Proxy owns; kind names it in failures.
type ownedChild struct {
	kind string
	obj  client.Object
	key  client.ObjectKey
}

// proxyOwnedChildren pins a published Proxy's owned children by name and
// asserts the Proxy controls each one, so a later collection assertion means
// the garbage collector followed a reference that was known to be there.
//
// ConfigMap names are read off the live Deployment, not constructed: they
// carry a mount-layout key suffix only when the proxy mounts policy documents
// or file projections (mountLayoutKey). A proxy mounting no policy document
// publishes no policies ConfigMap, so this helper requires a Policy reference.
func proxyOwnedChildren(ctx context.Context, key client.ObjectKey) []ownedChild {
	GinkgoHelper()
	var children []ownedChild
	Eventually(func(gom Gomega, ctx context.Context) {
		proxy := &praxisv1alpha1.Proxy{}
		gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())

		deployment := &appsv1.Deployment{}
		gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
		configName := configVolumeConfigMapName(deployment)
		gom.Expect(configName).NotTo(BeEmpty())
		gom.Expect(deployment.Spec.Template.Spec.Containers).NotTo(BeEmpty())

		policiesName := ""
		for _, mount := range deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
			if mount.MountPath != policyMountDir {
				continue
			}
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == mount.Name && volume.ConfigMap != nil {
					policiesName = volume.ConfigMap.Name
				}
			}
		}
		gom.Expect(policiesName).NotTo(BeEmpty())
		gom.Expect(policiesName).NotTo(Equal(configName))

		resolved := []ownedChild{
			{"config ConfigMap", &corev1.ConfigMap{}, client.ObjectKey{Namespace: key.Namespace, Name: configName}},
			{"policies ConfigMap", &corev1.ConfigMap{}, client.ObjectKey{Namespace: key.Namespace, Name: policiesName}},
			{"Deployment", &appsv1.Deployment{}, key},
			{"Service", &corev1.Service{}, key},
		}
		for _, child := range resolved {
			gom.Expect(k8sClient.Get(ctx, child.key, child.obj)).To(Succeed())
			gom.Expect(metav1.IsControlledBy(child.obj, proxy)).To(BeTrue(),
				"%s must be controlled by the Proxy for the garbage collector to collect it", child.kind)
		}
		children = resolved
	}).WithContext(ctx).WithTimeout(publishTimeout).WithPolling(deletionPoll).Should(Succeed())
	return children
}

// expectChildrenCollected asserts every child is gone. It takes a Gomega so
// callers can poll it inside their own Eventually beside other assertions.
func expectChildrenCollected(gom Gomega, ctx context.Context, children []ownedChild) {
	GinkgoHelper()
	gom.Expect(children).NotTo(BeEmpty(), "no children were resolved, so collecting them proves nothing")
	for _, child := range children {
		err := k8sClient.Get(ctx, child.key, child.obj)
		gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"%s should be garbage-collected with its owner, get returned %v", child.kind, err)
	}
}

// proxyWorkloadSelector restates proxyLabels from pkg/controller/praxis,
// which are unexported: the pod template carries them, so the ReplicaSet and
// Pods do too. pod-template-hash is excluded — it changes on every rollout.
func proxyWorkloadSelector(key client.ObjectKey) []client.ListOption {
	return []client.ListOption{
		client.InNamespace(key.Namespace),
		client.MatchingLabels{
			"app.kubernetes.io/name":       "praxis",
			"app.kubernetes.io/instance":   key.Name,
			"app.kubernetes.io/managed-by": "gateway-controller",
		},
	}
}

// proxyWorkload returns the ReplicaSet and Pod names under a Proxy's
// Deployment. The Proxy owns neither — Deployment owns the ReplicaSet, which
// owns the Pods — so collecting them is two further garbage-collector hops.
func proxyWorkload(ctx context.Context, key client.ObjectKey) ([]string, []string, error) {
	selector := proxyWorkloadSelector(key)

	replicaSetList := &appsv1.ReplicaSetList{}
	if err := k8sClient.List(ctx, replicaSetList, selector...); err != nil {
		return nil, nil, fmt.Errorf("list ReplicaSets for Proxy %s: %w", key, err)
	}
	replicaSets := make([]string, 0, len(replicaSetList.Items))
	for _, replicaSet := range replicaSetList.Items {
		replicaSets = append(replicaSets, replicaSet.Name)
	}

	podList := &corev1.PodList{}
	if err := k8sClient.List(ctx, podList, selector...); err != nil {
		return nil, nil, fmt.Errorf("list Pods for Proxy %s: %w", key, err)
	}
	pods := make([]string, 0, len(podList.Items))
	for _, pod := range podList.Items {
		pods = append(pods, pod.Name)
	}

	return replicaSets, pods, nil
}

// expectWorkloadCollected asserts no ReplicaSet or Pod of the Proxy survives.
// A terminating Pod still lists, so emptiness is the assertion — one wedged in
// Terminating is the leak this covers. The ReplicaSet goes while its Pods are
// still shutting down, so neither kind can be inferred from the other.
//
// Callers must assert the workload is present before the delete: on its own
// this passes vacuously if proxyWorkloadSelector drifts from proxyLabels.
func expectWorkloadCollected(gom Gomega, ctx context.Context, key client.ObjectKey) {
	GinkgoHelper()
	replicaSets, pods, err := proxyWorkload(ctx, key)
	gom.Expect(err).NotTo(HaveOccurred())
	gom.Expect(replicaSets).To(BeEmpty(), "ReplicaSets outlived the Proxy: %v", replicaSets)
	gom.Expect(pods).To(BeEmpty(), "Pods outlived the Proxy: %v", pods)
}

// expectNamespaceAlive pins the invariant the collection assertions rest on:
// the objects went because ownership drove the garbage collector, not because
// the namespace went. Teardown is deferred to DeferCleanup and so cannot run
// mid-spec today — this keeps the assertions honest if cleanup ever moves.
func expectNamespaceAlive(ctx context.Context, name string) {
	GinkgoHelper()
	namespace := &corev1.Namespace{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, namespace)).To(Succeed())
	Expect(namespace.DeletionTimestamp).To(BeNil(), "the namespace must outlive the deletion assertions")
}
