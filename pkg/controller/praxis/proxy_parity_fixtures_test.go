package praxis

import (
	"encoding/json"
	"os"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// parityFixture is a Proxy, and what it references, whose published workload must not depend on which controller build
// reconciles it. This file runs unchanged on upstream's tree, where TestWriteParityGolden records what upstream publishes. From
// the root of this repository, with $upstream the upstream commit it builds on:
//
//	dir=$(mktemp -d) && git archive "$upstream" | tar -x -C "$dir"
//	cp pkg/controller/praxis/proxy_parity_fixtures_test.go "$dir/pkg/controller/praxis/"
//	(cd "$dir" && PARITY_GOLDEN=1 go test -count=1 -run '^TestWriteParityGolden$' ./pkg/controller/praxis/)
//	cp "$dir/pkg/controller/praxis/testdata/upstream-proxy-workloads.json" pkg/controller/praxis/testdata/
type parityFixture struct {
	name    string
	proxy   *praxisv1alpha1.Proxy
	objects []client.Object
}

// parityGolden holds what upstream publishes for the parity fixtures, as TestWriteParityGolden records it.
const parityGolden = "testdata/upstream-proxy-workloads.json"

// parityResult is what a reconcile of a fixture published.
type parityResult struct {
	StartupRevision string                 `json:"startupRevision"`
	DesiredRevision string                 `json:"desiredRevision"`
	Template        corev1.PodTemplateSpec `json:"template"`
}

// parityProxy is a Proxy named for its fixture, with one chain and one listener on it.
func parityProxy(name string) *praxisv1alpha1.Proxy {
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: "parity-" + name, Namespace: "default", UID: "parity-uid", Generation: 1},
		Spec: praxisv1alpha1.ProxySpec{
			Image: "ghcr.io/praxis-proxy/praxis:v0.8.0",
			FilterChains: []praxisv1alpha1.ProxyFilterChain{{
				Name: "main",
				Filters: []praxisv1alpha1.FilterEntry{{
					Name: "rl", InlineFilter: &praxisv1alpha1.InlineFilter{
						Type: "rate_limit", Config: &runtime.RawExtension{Raw: []byte(`{"requests_per_second":10}`)},
					},
				}},
			}},
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
		},
	}
}

func paritySecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: data}
}

func parityFixtures() []parityFixture {
	plain := parityProxy("http")

	tls := parityProxy("tls")
	tls.Spec.Listeners = []praxisv1alpha1.Listener{{
		Name: "https", Port: 8443, FilterChains: []string{"main"},
		TLS: &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "parity-tls"}},
	}}

	chains := parityProxy("two-chains")
	chains.Spec.FilterChains = append(chains.Spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
		Name:    "audit",
		Filters: []praxisv1alpha1.FilterEntry{{Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"}}},
	})
	chains.Spec.Listeners[0].FilterChains = []string{"main", "audit"}

	insecure := parityProxy("insecure")
	allow := true
	insecure.Spec.InsecureOptions = &praxisv1alpha1.InsecureOptions{AllowPrivateUpstreams: &allow, AllowUnboundedBody: &allow}
	insecure.Spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:9901"}

	identity := parityProxy("service-account")
	audience, lifetime := "api.example.com", int64(7200)
	identity.Spec.ServiceAccountName = "parity-caller"
	identity.Spec.ServiceAccountTokens = []praxisv1alpha1.ServiceAccountToken{{
		Name: "upstream-api", Audience: &audience, ExpirationSeconds: &lifetime,
	}}
	identity.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{
		Name: "API_TOKEN", SecretRef: praxisv1alpha1.SecretKeyRef{Name: "parity-env", Key: "token"},
	}}

	loopback := parityProxy("loopback")
	bind := "127.0.0.1"
	loopback.Spec.Listeners[0].BindAddress = &bind

	files := parityProxy("files-and-policy")
	key := "token"
	files.Spec.FilterChains[0].Filters = append(files.Spec.FilterChains[0].Filters,
		praxisv1alpha1.FilterEntry{Name: "keys", InlineFilter: &praxisv1alpha1.InlineFilter{
			Type:   "credential_injection",
			Config: &runtime.RawExtension{Raw: []byte(`{"key_file":"praxis://files/keys"}`)},
			Files: []praxisv1alpha1.FileReference{{
				Name: "keys", SecretRef: &praxisv1alpha1.FileSourceRef{Name: "parity-keys", Key: &key},
			}},
		}},
		praxisv1alpha1.FilterEntry{Name: "guard", Ref: &praxisv1alpha1.FilterReference{
			Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: "parity-guard",
		}},
	)

	// a metrics bind on the readiness port, which moves that port, and a
	// collector: both are part of what names the published ConfigMaps. the
	// log stream and the collector are part of the startup revision
	observed := parityProxy("observability")
	sampling, stream := int32(250000), "stderr"
	observed.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{
		Logging:      &praxisv1alpha1.RuntimeLogging{Output: &stream, NonBlocking: &allow},
		LogOverrides: []praxisv1alpha1.LogOverride{{Module: "praxis_filter", Level: "debug"}},
	}
	observed.Spec.Admin = &praxisv1alpha1.Admin{MetricsAddress: "0.0.0.0:19902"}
	observed.Spec.Metrics = &praxisv1alpha1.ProxyMetrics{FilterDuration: &allow}
	observed.Spec.Telemetry = &praxisv1alpha1.Telemetry{
		ServiceName: "parity", OTLPEndpoint: "http://collector.observability:4317", SamplingRatePpm: &sampling,
	}

	return []parityFixture{
		{name: "http", proxy: plain},
		{name: "observability", proxy: observed},
		{name: "tls", proxy: tls, objects: []client.Object{
			paritySecret("parity-tls", map[string][]byte{"tls.crt": []byte("certificate"), "tls.key": []byte("key")}),
		}},
		{name: "two-chains", proxy: chains},
		{name: "insecure", proxy: insecure},
		{name: "service-account", proxy: identity, objects: []client.Object{
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "parity-caller", Namespace: "default"}},
			paritySecret("parity-env", map[string][]byte{"token": []byte("value")}),
		}},
		{name: "loopback", proxy: loopback},
		{name: "files-and-policy", proxy: files, objects: []client.Object{
			paritySecret("parity-keys", map[string][]byte{"token": []byte("value")}),
			&praxisv1alpha1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: "parity-guard", Namespace: "default"},
				Spec:       praxisv1alpha1.PolicySpec{Document: "kind: guard\nv: 1\n"},
			},
		}},
	}
}

// parityPublish reconciles the fixture once, on an IPv4-primary cluster, and returns what was published.
func parityPublish(t *testing.T, fixture parityFixture) parityResult {
	t.Helper()
	scheme := proxyTestScheme(t)
	kubernetes := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Spec:       corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}},
	}
	objects := append([]client.Object{fixture.proxy.DeepCopy(), kubernetes}, fixture.objects...)
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(objects...).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(fixture.proxy)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("%s: reconcile: %v", fixture.name, err)
	}
	proxy := &praxisv1alpha1.Proxy{}
	if err := cl.Get(t.Context(), key, proxy); err != nil {
		t.Fatalf("%s: get proxy: %v", fixture.name, err)
	}
	deploy := &appsv1.Deployment{}
	if err := cl.Get(t.Context(), key, deploy); err != nil {
		t.Fatalf("%s: get deployment: %v", fixture.name, err)
	}
	return parityResult{
		StartupRevision: deploy.Spec.Template.Annotations[startupRevisionAnnotation],
		DesiredRevision: proxy.Status.DesiredRevision,
		Template:        deploy.Spec.Template,
	}
}

// TestWriteParityGolden records what each fixture publishes in parityGolden when PARITY_GOLDEN is set, and is skipped without it.
func TestWriteParityGolden(t *testing.T) {
	if os.Getenv("PARITY_GOLDEN") == "" {
		t.Skip("PARITY_GOLDEN is not set")
	}
	results := map[string]parityResult{}
	for _, fixture := range parityFixtures() {
		results[fixture.name] = parityPublish(t, fixture)
	}
	raw, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parityGolden, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
