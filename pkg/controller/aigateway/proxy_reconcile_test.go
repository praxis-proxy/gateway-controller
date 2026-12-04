package aigateway

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func aigatewayTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := aigatewayv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register aigateway types: %v", err)
	}
	if err := praxisv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register proxy types: %v", err)
	}
	return scheme
}

func TestReconcileProxy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		gatewayName string
		existing    *praxisv1alpha1.Proxy
		wantReady   bool
		wantReason  string
		wantProxy   bool // a Proxy controlled by the gateway exists afterwards
	}{
		{
			// Applying the Proxy is not the end of it: the gateway waits for
			// the runtime behind it, and a Proxy this reconcile just created
			// has reported nothing yet.
			name:        "applies a Proxy, and waits for it to become ready",
			gatewayName: "team-alpha-gw",
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantProxy:   true,
		},
		{
			name:        "rejects a name the Proxy CRD cannot carry",
			gatewayName: strings.Repeat("a", 64),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonInvalid,
			wantProxy:   false,
		},
		{
			name:        "rejects a dotted name, which is not a DNS label",
			gatewayName: "team.alpha.gw",
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonInvalid,
			wantProxy:   false,
		},
		{
			name:        "refuses to adopt a Proxy it does not control",
			gatewayName: "team-alpha-gw",
			existing: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "team-alpha-gw",
					Namespace: "team-alpha",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "apps/v1",
						Kind:       "Deployment",
						Name:       "someone-else",
						UID:        types.UID("other-uid"),
						Controller: new(true),
					}},
				},
				Spec: praxisv1alpha1.ProxySpec{
					Image: "someone-elses-image:latest",
					Listeners: []praxisv1alpha1.Listener{
						{Name: "http", Port: 80},
					},
				},
			},
			wantReady:  false,
			wantReason: aigatewayv1alpha1.ReasonConflict,
			wantProxy:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := testGateway(nil)
			gw.Name = tt.gatewayName
			gw.UID = types.UID("gateway-uid")

			scheme := aigatewayTestScheme(t)
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.existing != nil {
				builder = builder.WithObjects(tt.existing)
			}
			cl := builder.Build()

			r := &AIGatewayReconciler{Client: cl, Scheme: scheme, PraxisImage: testImage}

			verdict, err := r.reconcileProxy(context.Background(), gw)
			if err != nil {
				t.Fatalf("reconcileProxy: %v", err)
			}
			if verdict.ready != tt.wantReady {
				t.Errorf("ready = %v, want %v (message: %s)", verdict.ready, tt.wantReady, verdict.message)
			}
			if verdict.reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", verdict.reason, tt.wantReason)
			}
			if verdict.message == "" {
				t.Error("verdict carries no message")
			}

			proxy := &praxisv1alpha1.Proxy{}
			key := types.NamespacedName{Name: tt.gatewayName, Namespace: gw.Namespace}
			err = cl.Get(context.Background(), key, proxy)
			switch {
			case tt.wantProxy && err != nil:
				t.Fatalf("expected a Proxy at %s: %v", key, err)
			case tt.wantProxy:
				if !metav1.IsControlledBy(proxy, gw) {
					t.Errorf("Proxy is not controlled by the gateway: %+v", proxy.OwnerReferences)
				}
				if proxy.Spec.Image != testImage {
					t.Errorf("Proxy image = %q, want %q", proxy.Spec.Image, testImage)
				}
			case tt.existing != nil:
				// The conflicting Proxy must be left exactly as it was.
				if err != nil {
					t.Fatalf("the conflicting Proxy was removed: %v", err)
				}
				if proxy.Spec.Image != tt.existing.Spec.Image {
					t.Errorf("the conflicting Proxy was overwritten: image = %q", proxy.Spec.Image)
				}
			case err == nil:
				t.Errorf("a Proxy was created for an invalid gateway name %q", tt.gatewayName)
			}
		})
	}
}

// TestReconcileProxy_IsIdempotent covers the hot-loop guard end to end: a
// second reconcile over unchanged inputs must not write the Proxy again.
func TestReconcileProxy_IsIdempotent(t *testing.T) {
	t.Parallel()

	gw := testGateway(nil)
	gw.UID = types.UID("gateway-uid")

	scheme := aigatewayTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &AIGatewayReconciler{Client: cl, Scheme: scheme, PraxisImage: testImage}

	ctx := context.Background()
	key := client.ObjectKey{Name: gw.Name, Namespace: gw.Namespace}

	if _, err := r.reconcileProxy(ctx, gw); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	first := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, first); err != nil {
		t.Fatalf("get proxy: %v", err)
	}

	for i := range 3 {
		if _, err := r.reconcileProxy(ctx, gw); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
	}

	after := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, key, after); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	if first.ResourceVersion != after.ResourceVersion {
		t.Errorf("Proxy was rewritten by a no-op reconcile: resourceVersion %s -> %s",
			first.ResourceVersion, after.ResourceVersion)
	}
}
