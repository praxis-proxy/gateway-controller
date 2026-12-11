package integration

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
)

// GatewayClass is cluster-scoped, so every spec creates its own under a
// generated name and deletes it afterwards.
var _ = Describe("GatewayClass Controller", func() {
	createClass := func(ctx context.Context, spec gatewayv1.GatewayClassSpec) *gatewayv1.GatewayClass {
		class := &gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "gatewayclass-test-"},
			Spec:       spec,
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, class))
		})
		return class
	}

	getClass := func(ctx context.Context, class *gatewayv1.GatewayClass) *gatewayv1.GatewayClass {
		got := &gatewayv1.GatewayClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(class), got)).To(Succeed())
		return got
	}

	acceptedCondition := func(class *gatewayv1.GatewayClass) *metav1.Condition {
		return meta.FindStatusCondition(class.Status.Conditions,
			string(gatewayv1.GatewayClassConditionStatusAccepted))
	}

	publishedFeatures := func(class *gatewayv1.GatewayClass) []string {
		names := make([]string, 0, len(class.Status.SupportedFeatures))
		for _, feature := range class.Status.SupportedFeatures {
			names = append(names, string(feature.Name))
		}
		return names
	}

	supportedFeatures := func() []string {
		supported := gatewayapi.SupportedFeatures()
		names := make([]string, 0, len(supported))
		for _, name := range supported {
			names = append(names, string(name))
		}
		return names
	}

	// expectAccepted waits for the class to be accepted at its current
	// generation with the layer's supported features published.
	expectAccepted := func(ctx context.Context, class *gatewayv1.GatewayClass) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			got := getClass(ctx, class)
			accepted := acceptedCondition(got)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(accepted.Reason).To(Equal(string(gatewayv1.GatewayClassReasonAccepted)))
			gom.Expect(accepted.Message).NotTo(BeEmpty())
			gom.Expect(accepted.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(got.Generation).To(Equal(class.Generation))
			gom.Expect(publishedFeatures(got)).To(Equal(supportedFeatures()))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	It("accepts a class naming this controller and publishes its supported features", func(ctx context.Context) {
		class := createClass(ctx, gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName})

		expectAccepted(ctx, class)

		// the apiserver takes any order, so the order the api requires is
		// only held by what the controller writes
		published := publishedFeatures(getClass(ctx, class))
		Expect(published).NotTo(BeEmpty())
		Expect(slices.IsSorted(published)).To(BeTrue(), "supportedFeatures must be ascending by name: %v", published)
	})

	It("follows the generation when the spec changes", func(ctx context.Context) {
		class := createClass(ctx, gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName})
		expectAccepted(ctx, class)
		created := class.Generation

		patch := client.MergeFrom(class.DeepCopy())
		class.Spec.Description = new("changed after acceptance")
		Expect(k8sClient.Patch(ctx, class, patch)).To(Succeed())
		Expect(class.Generation).To(BeNumerically(">", created))

		expectAccepted(ctx, class)
	})

	It("leaves a class naming another controller as the apiserver created it", func(ctx context.Context) {
		theirs := createClass(ctx, gatewayv1.GatewayClassSpec{ControllerName: "example.net/gateway-controller"})

		// A class created afterwards and accepted shows the controller has
		// been through the events up to and past the other one.
		ours := createClass(ctx, gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.ControllerName})
		expectAccepted(ctx, ours)

		Consistently(func(gom Gomega, ctx context.Context) {
			got := getClass(ctx, theirs)
			gom.Expect(got.ResourceVersion).To(Equal(theirs.ResourceVersion))
			gom.Expect(got.Status.SupportedFeatures).To(BeEmpty())

			// the crd defaults Accepted to Unknown, so a class nobody
			// claims still carries the condition
			accepted := acceptedCondition(got)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionUnknown))
			gom.Expect(accepted.Reason).To(Equal(string(gatewayv1.GatewayClassReasonPending)))
			gom.Expect(accepted.ObservedGeneration).To(BeZero())

			for _, entry := range got.ManagedFields {
				gom.Expect(entry.Subresource).To(BeEmpty(), "status written by %s", entry.Manager)
			}
		}).WithContext(ctx).WithTimeout(2 * time.Second).Should(Succeed())
	})

	It("refuses a class that sets parametersRef until it is removed", func(ctx context.Context) {
		class := createClass(ctx, gatewayv1.GatewayClassSpec{
			ControllerName: gatewayapi.ControllerName,
			ParametersRef: &gatewayv1.ParametersReference{
				Kind:      "ConfigMap",
				Name:      "gateway-parameters",
				Namespace: new(gatewayv1.Namespace("default")),
			},
		})

		Eventually(func(gom Gomega, ctx context.Context) {
			got := getClass(ctx, class)
			accepted := acceptedCondition(got)
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(accepted.Reason).To(Equal(string(gatewayv1.GatewayClassReasonInvalidParameters)))
			gom.Expect(accepted.Message).To(ContainSubstring("not supported yet"))
			gom.Expect(accepted.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(got.Status.SupportedFeatures).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		patch := client.MergeFrom(class.DeepCopy())
		class.Spec.ParametersRef = nil
		Expect(k8sClient.Patch(ctx, class, patch)).To(Succeed())

		expectAccepted(ctx, class)
	})
})
