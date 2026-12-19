package gatewayapi

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// keyedPolicy is a policy that reads its keys from a secret beside it.
func keyedPolicy(name string) *praxisv1alpha1.Policy {
	return &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "provider:\n  path: praxis://files/keys\n",
			Files: []praxisv1alpha1.FileReference{{
				Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "api-keys", Key: new("keys.yaml")},
			}},
		},
	}
}

func apiKeys() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "api-keys"},
		Data:       map[string][]byte{"keys.yaml": []byte("keys: []\n")},
	}
}

// a listener that is served and then names a policy that cannot be run yet
// is taken out of service: the config published before it named the policy
// would go on serving it without one. it comes back with the policy once
// what the policy reads is there.
func TestReconcileWithdrawsAListenerUntilItsNewPolicyCanRun(t *testing.T) {
	t.Parallel()

	loaded := loadCase(t, openCase(t, "testdata/golden/basic-http"))
	guarded := false
	var writes sent
	funcs := writes.funcs()
	newer := servedNewer(gatewayKind, testGatewayKey, func(obj map[string]any) {
		if guarded {
			policyFilters(t, "keys")(obj)
		}
	})
	funcs.Get, funcs.List = newer.Get, newer.List
	c := workloadClient(t, funcs, append(loaded.objects, kubernetesService())...)

	settle(t, c, &writes)
	config, found := publishedConfig(t, c)
	if !found || strings.Contains(config, "filter: policy") {
		t.Fatalf("published %t with config:\n%s\nwant the gateway served without a policy first", found, config)
	}

	// the policy is there, and the secret it reads its keys from is not
	if err := c.Create(t.Context(), keyedPolicy("keys")); err != nil {
		t.Fatal(err)
	}
	guarded = true
	settle(t, c, &writes)

	if _, found := publishedConfig(t, c); found {
		t.Error("the listener is still served, by the config that has no policy for it")
	}
	listener := storedGateway(t, c).Status.Listeners[0]
	resolved := meta.FindStatusCondition(listener.Conditions, string(gatewayv1.ListenerConditionResolvedRefs))
	if want := `filters.requests[0]: Policy keys cannot be run: file secret "api-keys" not found`; resolved == nil ||
		resolved.Status != metav1.ConditionFalse || resolved.Reason != "InvalidListenerFilterRef" || resolved.Message != want {
		t.Errorf("ResolvedRefs = %+v, want False: %s", resolved, want)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid, gatewayv1.ListenerReasonInvalid)

	if err := c.Create(t.Context(), apiKeys()); err != nil {
		t.Fatal(err)
	}
	settle(t, c, &writes)

	config, found = publishedConfig(t, c)
	if !found || !strings.Contains(config, "filter: policy") || !strings.Contains(config, "name: port-80-policies") {
		t.Errorf("published %t with config:\n%s\nwant the listener served behind its policy", found, config)
	}
	if documents, found := publishedPolicies(t, c); !found || strings.Contains(documents, "praxis://files") {
		t.Errorf("published policy documents %t:\n%s\nwant the policy's, with its file where the pod has it", found, documents)
	}
}

// while a listener is served behind a policy that reads a secret, the secret
// is read again now and then, and the listener stops being served once it
// has gone: a new pod could not start, and status would go on saying all is
// well.
func TestReconcileReadsAServedPolicysSourcesAgain(t *testing.T) {
	t.Parallel()

	loaded := loadCase(t, openCase(t, "testdata/golden/basic-http"))
	var writes sent
	funcs := writes.funcs()
	newer := servedNewer(gatewayKind, testGatewayKey, policyFilters(t, "keys"))
	funcs.Get, funcs.List = newer.Get, newer.List
	c := workloadClient(t, funcs, append(loaded.objects, kubernetesService(), keyedPolicy("keys"), apiKeys())...)
	settle(t, c, &writes)
	if _, found := publishedConfig(t, c); !found {
		t.Fatal("the gateway is not served behind its policy")
	}

	r := gatewayReconciler(t, c, &translation{})
	r.translator = realTranslator()
	result, err := r.Reconcile(t.Context(), reconcileRequest())
	if err != nil || result.RequeueAfter == 0 || result.RequeueAfter > rotationPoll {
		t.Fatalf("Reconcile() = %+v, %v, want another look within %s", result, err, rotationPoll)
	}

	if err := c.Delete(t.Context(), apiKeys()); err != nil {
		t.Fatal(err)
	}
	result, err = r.Reconcile(t.Context(), reconcileRequest())
	if err != nil || result.RequeueAfter == 0 || result.RequeueAfter > certificatePoll {
		t.Fatalf("Reconcile() = %+v, %v, want the secret looked for again within %s", result, err, certificatePoll)
	}
	if _, found := publishedConfig(t, c); found {
		t.Error("the listener is still served, although the secret its policy reads has gone")
	}
}

func TestPinnedPolicies(t *testing.T) {
	t.Parallel()

	stored := keyedPolicy("stored")
	c := pinnedPolicies{
		Client:   workloadClient(t, interceptor.Funcs{}, stored, apiKeys()),
		policies: []*praxisv1alpha1.Policy{keyedPolicy("keys")},
	}
	key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: testNamespace, Name: name} }

	var pinned praxisv1alpha1.Policy
	if err := c.Get(t.Context(), key("keys"), &pinned); err != nil || len(pinned.Spec.Files) != 1 {
		t.Errorf("Get() of a pinned policy = %+v, %v, want the one pinned", pinned.Spec, err)
	}
	// a copy: the publisher may not change what attach decided on
	pinned.Spec.Document = "changed"
	if c.policies[0].Spec.Document == "changed" {
		t.Error("Get() handed out the pinned policy itself")
	}
	// the cluster has it, and attach was not given it
	if err := c.Get(t.Context(), key("stored"), &praxisv1alpha1.Policy{}); !apierrors.IsNotFound(err) {
		t.Errorf("Get() of a policy that is not pinned = %v, want not found", err)
	}
	if err := c.Get(t.Context(), key("keys"), &praxisv1alpha1.Policy{}); err != nil {
		t.Errorf("Get() again = %v", err)
	}
	if err := c.Get(t.Context(), key("api-keys"), &corev1.Secret{}); err != nil {
		t.Errorf("Get() of another kind = %v, want it read from the client", err)
	}
}

func TestSourcesRead(t *testing.T) {
	t.Parallel()

	plain := &praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	for name, test := range map[string]struct {
		policies         []*praxisv1alpha1.Policy
		problems         map[string]string
		missing, present bool
	}{
		"no policy":                      {},
		"none reads a source":            {policies: []*praxisv1alpha1.Policy{plain}, problems: map[string]string{"plain": "broken"}},
		"one reads a source and can run": {policies: []*praxisv1alpha1.Policy{plain, keyedPolicy("keys")}, present: true},
		"one reads a source and cannot":  {policies: []*praxisv1alpha1.Policy{keyedPolicy("keys")}, problems: map[string]string{"keys": "no secret"}, missing: true},
		"one of each":                    {policies: []*praxisv1alpha1.Policy{keyedPolicy("keys"), keyedPolicy("more")}, problems: map[string]string{"more": "no secret"}, missing: true, present: true},
	} {
		if missing, present := sourcesRead(test.policies, test.problems); missing != test.missing || present != test.present {
			t.Errorf("%s: sourcesRead() = %t, %t, want %t, %t", name, missing, present, test.missing, test.present)
		}
	}
}
