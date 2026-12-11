package attach

import (
	"crypto/tls"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// certificates resolves every certificate reference of a listener, so each
// is reported, and returns the certificate when there is exactly one to
// serve.
func (w *world) certificates(refs []gatewayv1.SecretObjectReference) (*ir.SecretRef, []listenerFinding) {
	var resolved []*ir.SecretRef
	var unresolved []listenerFinding
	for idx, ref := range refs {
		secret, problem := w.certificate(ref)
		if problem != nil {
			problem.message = fmt.Sprintf("tls.certificateRefs[%d]: %s", idx, problem.message)
			unresolved = append(unresolved, *problem)
			continue
		}
		resolved = append(resolved, secret)
	}

	if len(refs) != 1 || len(resolved) != 1 {
		return nil, unresolved
	}
	return resolved[0], unresolved
}

// certificate asks for permission before anything else, as the api wants,
// so that a reference into another namespace learns nothing about what is
// there.
func (w *world) certificate(ref gatewayv1.SecretObjectReference) (*ir.SecretRef, *listenerFinding) {
	key := types.NamespacedName{
		Namespace: string(orDefault(ref.Namespace, gatewayv1.Namespace(w.gateway.Namespace))),
		Name:      string(ref.Name),
	}
	group, kind := deref(ref.Group, groupCore), deref(ref.Kind, kindSecret)

	allowed := w.permitted(reference{
		fromKind:      kindGateway,
		fromNamespace: w.gateway.Namespace,
		group:         group,
		kind:          kind,
		namespace:     key.Namespace,
		name:          ref.Name,
	})
	if !allowed {
		return nil, &listenerFinding{
			reason: gatewayv1.ListenerReasonRefNotPermitted,
			message: fmt.Sprintf("%s %s is in another namespace and no ReferenceGrant there lets Gateways in %s refer to it",
				describeKind(group, kind), key, w.gateway.Namespace),
		}
	}

	invalid := func(format string, args ...any) (*ir.SecretRef, *listenerFinding) {
		return nil, &listenerFinding{
			reason:  gatewayv1.ListenerReasonInvalidCertificateRef,
			message: fmt.Sprintf(format, args...),
		}
	}
	if group != groupCore || kind != kindSecret {
		return invalid("%s %s is not a Secret, the only kind a certificate can be", describeKind(group, kind), key)
	}
	secret, found := w.secrets[key]
	if !found {
		return invalid("Secret %s not found", key)
	}
	if err := checkKeyPair(secret); err != nil {
		return invalid("Secret %s %v", key, err)
	}
	return &ir.SecretRef{Namespace: key.Namespace, Name: key.Name}, nil
}

// checkKeyPair checks that a Secret holds a certificate and the key that
// goes with it. It does not look at dates: the answer must not depend on
// when it is asked.
func checkKeyPair(secret *corev1.Secret) error {
	if secret.Type != corev1.SecretTypeTLS {
		return fmt.Errorf("is of type %q, not %s", secret.Type, corev1.SecretTypeTLS)
	}

	certificate, key := secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey]
	if len(certificate) == 0 || len(key) == 0 {
		return fmt.Errorf("needs both %s and %s", corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
	}
	if _, err := tls.X509KeyPair(certificate, key); err != nil {
		return fmt.Errorf("holds no usable certificate and key: %w", err)
	}
	return nil
}

func describeKind(group gatewayv1.Group, kind gatewayv1.Kind) string {
	if group == groupCore {
		return string(kind)
	}
	return fmt.Sprintf("%s/%s", group, kind)
}
