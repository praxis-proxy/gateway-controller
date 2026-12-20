package integration

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
)

// The suite's own manager runs as an admin, so its preflight never sees a
// refusal. This spec asks as an identity with no bindings, which is what the
// manager is to Gateway API under the default install, and then binds the
// generated role the way config/gateway-api does.
var _ = Describe("Gateway API preflight", func() {
	const identity = "gatewayapi-preflight-test"

	It("reports the watches an identity is denied until the layer's role is bound", func(ctx context.Context) {
		cfg := rest.CopyConfig(restConfig)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: identity, Groups: []string{"system:authenticated"}}
		unbound, err := client.New(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		denied, err := gatewayapi.DeniedWatches(ctx, unbound)
		Expect(err).NotTo(HaveOccurred())
		Expect(denied).To(ContainElements(
			"list gatewayclasses.gateway.networking.k8s.io",
			"watch gatewayclasses.gateway.networking.k8s.io",
		))

		data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "gatewayapi", "role.yaml"))
		Expect(err).NotTo(HaveOccurred())
		role := &rbacv1.ClusterRole{}
		Expect(yaml.UnmarshalStrict(data, role)).To(Succeed())
		role.Name = ""
		role.GenerateName = identity + "-"
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, role))
		})

		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{GenerateName: identity + "-"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: identity}},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, binding))
		})

		// the authoriser learns of the binding through its own watch
		Eventually(func(gom Gomega, ctx context.Context) {
			denied, err := gatewayapi.DeniedWatches(ctx, unbound)
			gom.Expect(err).NotTo(HaveOccurred())
			gom.Expect(denied).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})
})
