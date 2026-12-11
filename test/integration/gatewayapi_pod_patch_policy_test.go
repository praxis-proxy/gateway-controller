package integration

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// The layer's role lets the manager patch any pod, for prompt delivery, and
// config/gateway-api bounds that with a ValidatingAdmissionPolicy. This spec
// installs the role, its binding and the policy as config/gateway-api renders
// them, and acts as the manager's service account.
var _ = Describe("Gateway API pod patch policy", func() {
	const managedBy = "app.kubernetes.io/managed-by"

	It("lets the manager change only the prompt annotations, and only on pods it manages", func(ctx context.Context) {
		manager, account, rendered := actAsManager(ctx)
		// the annotations the policy allows, a cel list of single-quoted strings
		var prompts []string
		for _, obj := range rendered {
			if obj.GetKind() != "ValidatingAdmissionPolicy" {
				continue
			}
			variables, _, err := unstructured.NestedSlice(obj.Object, "spec", "variables")
			Expect(err).NotTo(HaveOccurred())
			for _, variable := range variables {
				if fields, _ := variable.(map[string]any); fields["name"] == "prompts" {
					expression, _ := fields["expression"].(string)
					Expect(json.Unmarshal([]byte(strings.ReplaceAll(expression, "'", `"`)), &prompts)).To(Succeed())
				}
			}
		}
		Expect(prompts).NotTo(BeEmpty(), "config/gateway-api renders no policy that lists the prompt annotations")

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "pod-patch-policy-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})
		// envtest runs no controller to make the namespace's default service
		// account, which a pod needs
		Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns.Name},
		})).To(Succeed())
		createPod := func(name string, labels map[string]string) *corev1.Pod {
			GinkgoHelper()

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: ns.Name, Labels: labels,
					Annotations: map[string]string{"example.com/note": "kept"},
				},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					Containers:                   []corev1.Container{{Name: "proxy", Image: "registry.example/proxy:1"}},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			return pod
		}
		ours := createPod("ours", map[string]string{managedBy: "gateway-controller", "app.kubernetes.io/name": "praxis-gateway"})
		foreign := createPod("foreign", map[string]string{"app.kubernetes.io/name": "foreign"})

		// a role wider than the layer's, as a later change might grant: the
		// policy still holds the manager to patching
		wider := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "wider", Namespace: ns.Name},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"delete"}}},
		}
		Expect(k8sClient.Create(ctx, wider)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "wider", Namespace: ns.Name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: wider.Name},
			Subjects: []rbacv1.Subject{{
				Kind: rbacv1.ServiceAccountKind, Namespace: account.GetNamespace(), Name: account.GetName(),
			}},
		})).To(Succeed())

		patch := func(patchType types.PatchType, change map[string]any) client.Patch {
			GinkgoHelper()

			data, err := json.Marshal(change)
			Expect(err).NotTo(HaveOccurred())
			return client.RawPatch(patchType, data)
		}
		annotate := func(annotations map[string]any) client.Patch {
			return patch(types.MergePatchType, map[string]any{"metadata": map[string]any{"annotations": annotations}})
		}
		// as a prompt writes them
		prompted := map[string]any{}
		for _, key := range prompts {
			prompted[key] = "1"
		}
		image := patch(types.StrategicMergePatchType, map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "proxy", "image": "registry.example/elsewhere:1"}},
		}})
		denied := func(err error, says string) {
			GinkgoHelper()

			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(says))
		}

		// the role and the policy each take effect through their own watch;
		// a dry run asks the policy without changing the pod
		Eventually(func(gom Gomega, ctx context.Context) {
			err := manager.Patch(ctx, ours.DeepCopy(), image, client.DryRunAll)
			gom.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			gom.Expect(err.Error()).To(ContainSubstring("may not change a pod's spec"))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		Expect(manager.Patch(ctx, ours.DeepCopy(), annotate(prompted))).To(Succeed())

		denied(manager.Patch(ctx, ours.DeepCopy(), image), "may not change a pod's spec")
		denied(manager.Patch(ctx, ours.DeepCopy(), annotate(map[string]any{"example.com/note": "changed"})),
			"may change no annotation of a pod but "+strings.Join(prompts, ", "))
		denied(manager.Patch(ctx, ours.DeepCopy(), annotate(map[string]any{"example.com/note": nil})),
			"may change no annotation of a pod but "+strings.Join(prompts, ", "))
		denied(manager.Patch(ctx, ours.DeepCopy(), patch(types.MergePatchType, map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"app.kubernetes.io/name": "elsewhere"}},
		})), "may not change a pod's labels")
		denied(manager.Patch(ctx, foreign.DeepCopy(), annotate(prompted)),
			"may only patch pods labelled "+managedBy+"=gateway-controller")
		denied(manager.Patch(ctx, foreign.DeepCopy(), image), "may only patch pods labelled")
		Eventually(func(gom Gomega, ctx context.Context) {
			err := manager.Delete(ctx, ours.DeepCopy(), client.DryRunAll)
			gom.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			gom.Expect(err.Error()).To(ContainSubstring("may only patch pods, to change their config prompt annotations, not DELETE them"))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		got := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ours), got)).To(Succeed())
		want := map[string]string{"example.com/note": "kept"}
		for _, key := range prompts {
			want[key] = "1"
		}
		Expect(got.Annotations).To(Equal(want))
		Expect(got.Labels).To(Equal(ours.Labels))
		Expect(got.Spec.Containers[0].Image).To(Equal("registry.example/proxy:1"))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
		Expect(got.Annotations).To(Equal(map[string]string{"example.com/note": "kept"}))

		// anyone else is left alone
		Expect(k8sClient.Patch(ctx, foreign.DeepCopy(), image)).To(Succeed())
	})
})

// actAsManager installs the policies, and the layer's role and binding, as
// config/gateway-api renders them, and returns a client that acts as the
// manager's service account, the account, and what was rendered. the core
// roles grant none of the writes the policies bound.
func actAsManager(ctx context.Context) (client.Client, *unstructured.Unstructured, []*unstructured.Unstructured) {
	GinkgoHelper()

	rendered, err := utils.Kustomize(ctx, "config/gateway-api")
	Expect(err).NotTo(HaveOccurred())
	installed := func(obj *unstructured.Unstructured) bool {
		switch obj.GetKind() {
		case "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding":
			return true
		case "ClusterRole", "ClusterRoleBinding":
			return strings.HasPrefix(obj.GetName(), "gateway-controller-gatewayapi-")
		}
		return false
	}
	var account *unstructured.Unstructured
	for _, obj := range rendered {
		if obj.GetKind() == "ServiceAccount" {
			account = obj
		}
		if !installed(obj) {
			continue
		}
		Expect(k8sClient.Create(ctx, obj.DeepCopy())).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, obj.DeepCopy()))
		})
	}
	Expect(account).NotTo(BeNil(), "config/gateway-api renders no service account")

	cfg := rest.CopyConfig(restConfig)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + account.GetNamespace() + ":" + account.GetName(),
		Groups: []string{
			"system:serviceaccounts", "system:serviceaccounts:" + account.GetNamespace(), "system:authenticated",
		},
	}
	manager, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	return manager, account, rendered
}
