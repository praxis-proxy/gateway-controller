package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The layer's role lets the manager write any Secret, to copy a listener
// certificate from another namespace into a Gateway's, and config/gateway-api
// bounds that with a ValidatingAdmissionPolicy. This spec installs both as
// config/gateway-api renders them and acts as the manager's service account.
var _ = Describe("Gateway API certificate copy policy", func() {
	It("lets the manager write only certificate copies a Gateway controls", func(ctx context.Context) {
		manager, _, _ := actAsManager(ctx)

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "secret-copy-policy-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})

		// copyOf is a Secret as the controller copies one, changed as given
		copyOf := func(name string, change ...func(*corev1.Secret)) *corev1.Secret {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: ns.Name,
					Labels: map[string]string{"app.kubernetes.io/managed-by": "gateway-controller", "praxis.io/certificate-copy": "true"},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Name: "edge",
						UID: types.UID("gateway-uid"), Controller: new(true), BlockOwnerDeletion: new(true),
					}},
				},
				Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{corev1.TLSCertKey: []byte("certificate"), corev1.TLSPrivateKeyKey: []byte("key")},
			}
			for _, apply := range change {
				apply(secret)
			}
			return secret
		}
		denied := func(err error, says string) {
			GinkgoHelper()

			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(says))
		}

		// the role and the policy each take effect through their own watch;
		// a dry run asks the policy without writing
		Eventually(func(gom Gomega, ctx context.Context) {
			err := manager.Create(ctx, copyOf("probe", func(secret *corev1.Secret) { secret.Type = corev1.SecretTypeOpaque }),
				client.DryRunAll)
			gom.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			gom.Expect(err.Error()).To(ContainSubstring("only write Secrets of type kubernetes.io/tls"))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		// a copy is created, updated and deleted
		copied := copyOf("copied")
		Expect(manager.Create(ctx, copied)).To(Succeed())
		copied.Data[corev1.TLSCertKey] = []byte("rotated")
		Expect(manager.Update(ctx, copied)).To(Succeed())
		Expect(manager.Delete(ctx, copied)).To(Succeed())

		// anything else is not
		for _, refused := range []struct {
			secret *corev1.Secret
			says   string
		}{
			{copyOf("opaque", func(secret *corev1.Secret) { secret.Type = corev1.SecretTypeOpaque }),
				"only write Secrets of type kubernetes.io/tls"},
			{copyOf("more", func(secret *corev1.Secret) { secret.Data["ca.crt"] = []byte("ca") }),
				"no key into a Secret but tls.crt and tls.key"},
			{copyOf("unlabelled", func(secret *corev1.Secret) { delete(secret.Labels, "praxis.io/certificate-copy") }),
				"only write Secrets labelled app.kubernetes.io/managed-by=gateway-controller and praxis.io/certificate-copy=true"},
			{copyOf("unowned", func(secret *corev1.Secret) { secret.OwnerReferences = nil }),
				"only write Secrets a Gateway controls"},
			{copyOf("owned", func(secret *corev1.Secret) { secret.OwnerReferences[0].Controller = new(false) }),
				"only write Secrets a Gateway controls"},
			{copyOf("configmap", func(secret *corev1.Secret) {
				secret.OwnerReferences[0].APIVersion, secret.OwnerReferences[0].Kind = "v1", "ConfigMap"
			}), "only write Secrets a Gateway controls"},
		} {
			denied(manager.Create(ctx, refused.secret), refused.says)
		}

		// a Secret that is not already a copy is neither updated into one nor
		// deleted, and the policy leaves anyone else alone
		theirs := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns.Name},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: []byte("theirs"), corev1.TLSPrivateKeyKey: []byte("theirs")},
		}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())
		takeover := copyOf("theirs")
		takeover.ResourceVersion = theirs.ResourceVersion
		denied(manager.Update(ctx, takeover), "only update a Secret that already carries its copy labels")
		denied(manager.Delete(ctx, theirs.DeepCopy()), "only write Secrets labelled")
		got := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(theirs), got)).To(Succeed())
		Expect(got.Labels).To(BeEmpty())
		Expect(string(got.Data[corev1.TLSCertKey])).To(Equal("theirs"))
	})
})
