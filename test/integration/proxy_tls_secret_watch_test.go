package integration

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// In each spec below the proxy never changes, so only a Secret event
// can enqueue it, and proxyReconcileTimeout is far below the 30s
// unresolved-reference poll: a pass means the watch did the work.

// tlsProxy returns a proxy whose single listener terminates TLS with
// the named same-namespace Secret.
func tlsProxy(name, certificateRef string) *praxisv1alpha1.Proxy {
	proxy := validProxy(name)
	proxy.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{
		CertificateRef: praxisv1alpha1.LocalReference{Name: certificateRef},
	}
	return proxy
}

// createCertificateSecret creates a Secret carrying the given keys,
// whose values are placeholders: the controller resolves key presence
// and never parses the material. Specs that add or remove a key pass
// SecretTypeOpaque, since the apiserver rejects a kubernetes.io/tls
// Secret missing either key and the type cannot change on update.
func createCertificateSecret(
	ctx context.Context, name string, secretType corev1.SecretType, keys ...string,
) *corev1.Secret {
	GinkgoHelper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Type:       secretType,
		Data:       map[string][]byte{},
	}
	for _, key := range keys {
		secret.Data[key] = []byte("placeholder")
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, secret))
	})
	return secret
}

// setCertificateSecretKey adds or removes one key of an existing Secret,
// rereading it first so the update applies to the current revision.
func setCertificateSecretKey(ctx context.Context, secret *corev1.Secret, key string, present bool) {
	GinkgoHelper()
	Eventually(func(ctx context.Context) error {
		current := &corev1.Secret{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), current); err != nil {
			return err
		}
		if present {
			current.Data[key] = []byte("placeholder")
		} else {
			delete(current.Data, key)
		}
		return k8sClient.Update(ctx, current)
	}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
}

// expectResolvedRefs waits for the proxy's ResolvedRefs condition to
// reach status and returns its message.
func expectResolvedRefs(ctx context.Context, proxy *praxisv1alpha1.Proxy, status metav1.ConditionStatus) string {
	GinkgoHelper()
	var message string
	Eventually(func(gom Gomega, ctx context.Context) {
		got := &praxisv1alpha1.Proxy{}
		gom.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
		condition := meta.FindStatusCondition(got.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
		gom.Expect(condition).NotTo(BeNil(), "the proxy must report ResolvedRefs")
		gom.Expect(condition.Status).To(Equal(status))
		message = condition.Message
	}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	return message
}

var _ = Describe("Listener TLS Secret watch", func() {
	It("resolves a proxy when its missing certificate Secret is created", func(ctx context.Context) {
		proxy := tlsProxy("tls-watch-create", "late-cert")
		createProxy(ctx, proxy)

		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring(`listener "http"`),
			"an unresolved reference must name the affected listener")
		Expect(message).To(ContainSubstring("late-cert"))

		createCertificateSecret(ctx, "late-cert", corev1.SecretTypeTLS,
			corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)
	})

	It("resolves a proxy when a missing required key is restored", func(ctx context.Context) {
		secret := createCertificateSecret(ctx, "partial-cert", corev1.SecretTypeOpaque,
			corev1.TLSCertKey)
		proxy := tlsProxy("tls-watch-key", secret.Name)
		createProxy(ctx, proxy)

		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring(corev1.TLSPrivateKeyKey),
			"a missing key must be named in the condition")
		Expect(message).NotTo(ContainSubstring("placeholder"),
			"no Secret value may appear in status")

		setCertificateSecretKey(ctx, secret, corev1.TLSPrivateKeyKey, true)
		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)
	})

	It("caches no annotations for a watched Secret", func(ctx context.Context) {
		// kubectl apply records the whole object, data included, in
		// this annotation, so caching it would cache the private key.
		secret := createCertificateSecret(ctx, "annotated-cert", corev1.SecretTypeTLS,
			corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
		proxy := tlsProxy("tls-watch-annotations", secret.Name)
		createProxy(ctx, proxy)
		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)

		current := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), current)).To(Succeed())
		current.Annotations = map[string]string{
			"kubectl.kubernetes.io/last-applied-configuration": `{"data":{"tls.key":"cGxhY2Vob2xkZXI="}}`,
		}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		cached := &metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		}
		Eventually(func(gom Gomega, ctx context.Context) {
			gom.Expect(mgrCache.Get(ctx, client.ObjectKeyFromObject(secret), cached)).To(Succeed())
			gom.Expect(cached.ResourceVersion).To(Equal(current.ResourceVersion),
				"the informer has not yet observed the annotated revision")
			gom.Expect(cached.Annotations).To(BeEmpty())
			gom.Expect(cached.ManagedFields).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("reports a resolved proxy whose certificate Secret loses a required key", func(ctx context.Context) {
		secret := createCertificateSecret(ctx, "shrinking-cert", corev1.SecretTypeOpaque,
			corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
		proxy := tlsProxy("tls-watch-regress", secret.Name)
		createProxy(ctx, proxy)
		expectResolvedRefs(ctx, proxy, metav1.ConditionTrue)

		setCertificateSecretKey(ctx, secret, corev1.TLSPrivateKeyKey, false)

		message := expectResolvedRefs(ctx, proxy, metav1.ConditionFalse)
		Expect(message).To(ContainSubstring(corev1.TLSPrivateKeyKey))
	})
})
