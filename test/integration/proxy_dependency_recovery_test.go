package integration

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

// recoveryLogCounter counts the manager's dependency-resolution
// recovery log lines. The manager reconciles a single Proxy, so every
// "proxy references resolved" line belongs to it; no name filtering is
// needed to attribute the transition.
type recoveryLogCounter struct {
	count atomic.Int64
}

func (w *recoveryLogCounter) Write(p []byte) (int, error) {
	if n := strings.Count(string(p), "proxy references resolved"); n > 0 {
		w.count.Add(int64(n))
	}
	return len(p), nil
}

// TestProxyDependencyRecoveryLogged proves the controller logs the
// unresolved-to-resolved transition exactly once when a Proxy's missing
// reference becomes available. The recovery is otherwise visible only
// through status and the drop in the unresolved-reference gauge. A
// dedicated manager with a captured logger is used because the Ginkgo
// suite's manager does not expose its log stream.
func TestProxyDependencyRecoveryLogged(t *testing.T) {
	assertions := NewWithT(t)
	c, cfg := utils.StartEnvtest(t)

	recovery := &recoveryLogCounter{}
	opts := praxis.ManagerOptions(utils.NewScheme(t), "0", "", false)
	opts.Logger = zap.New(zap.UseDevMode(true), zap.WriteTo(recovery))
	// A sibling manager in the same process already registered the
	// "proxy" controller name; skip the global uniqueness check.
	opts.Controller = config.Controller{SkipNameValidation: new(true)}

	mgr, err := ctrl.NewManager(cfg, opts)
	assertions.Expect(err).NotTo(HaveOccurred())
	assertions.Expect(praxis.AddToManager(mgr, praxis.Options{})).To(Succeed())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stop manager: %v", err)
		}
	})
	assertions.Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())

	// The TLS certificate Secret is watched, so its creation enqueues the
	// Proxy; the test need not wait out the 30s unresolved-reference poll.
	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery-watch", Namespace: "default"},
		Spec: praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:latest",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name:         "rl",
					InlineFilter: &praxisv1alpha1.InlineFilter{Type: "rate_limit"},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{
				Name:         "http",
				Port:         8080,
				FilterChains: []string{"main"},
				TLS: &praxisv1alpha1.ListenerTLS{
					CertificateRef: praxisv1alpha1.LocalReference{Name: "late-cert"},
				},
			}},
		},
	}
	assertions.Expect(c.Create(ctx, proxy)).To(Succeed())

	waitResolvedRefs := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		assertions.Eventually(func(gom Gomega) {
			current := &praxisv1alpha1.Proxy{}
			gom.Expect(c.Get(ctx, client.ObjectKeyFromObject(proxy), current)).To(Succeed())
			cond := meta.FindStatusCondition(current.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(status))
			gom.Expect(cond.Reason).To(Equal(reason))
		}, proxyReconcileTimeout).Should(Succeed())
	}

	// The reference is unresolved, so nothing is logged yet.
	waitResolvedRefs(metav1.ConditionFalse, "UnresolvedRefs")
	assertions.Expect(recovery.count.Load()).To(BeZero(),
		"no recovery must be logged while the reference is unresolved")

	// Create the referenced Secret: the watch re-reconciles the Proxy,
	// its references resolve, and the transition is logged once.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "late-cert", Namespace: "default"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("placeholder"),
			corev1.TLSPrivateKeyKey: []byte("placeholder"),
		},
	}
	assertions.Expect(c.Create(ctx, secret)).To(Succeed())

	waitResolvedRefs(metav1.ConditionTrue, "ResolvedRefs")
	assertions.Eventually(recovery.count.Load, proxyReconcileTimeout).Should(BeEquivalentTo(1),
		"the recovery transition must be logged")
	assertions.Consistently(recovery.count.Load, time.Second).Should(BeEquivalentTo(1),
		"the recovery must be logged exactly once, not on every later reconcile")
}
