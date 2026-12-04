package aigateway

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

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

// proxyGeneration is the generation of the Proxy fixtures below. It is not 1
// so that proxyGeneration-1 is a genuine earlier generation rather than the
// zero value: the superseded-generation case must test a condition observed at
// an older spec, not one that never recorded a generation at all.
const proxyGeneration = 4

// ownedProxy builds a Proxy the gateway controls, at proxyGeneration,
// reporting one Ready condition over resolved references — the state a
// published Proxy holds, where Ready is the only thing left to decide the
// verdict. Only the fields a readiness verdict turns on are parameters; the
// condition's type and transition time are fixed, so a case states its status,
// observed generation, reason and message and nothing else. Cases about
// references call ownedProxyWithRefs instead.
func ownedProxy(ready metav1.Condition) *praxisv1alpha1.Proxy {
	return ownedProxyWithRefs(metav1.Condition{
		Status:             metav1.ConditionTrue,
		ObservedGeneration: proxyGeneration,
		Reason:             "ResolvedRefs",
		Message:            "All references resolved",
	}, ready)
}

// ownedProxyWithRefs is ownedProxy with the ResolvedRefs condition stated too.
//
// The spec is the one the reconcile renders, so reconciling leaves it
// untouched and the fixture's generation is one a real apiserver would also
// have held. A fixture with an empty spec would be rewritten, bumping
// generation past the conditions' observedGeneration in a real cluster while
// the fake client — which never assigns a generation — still reported ready.
// Readiness against a changed spec is the superseded-generation case below.
func ownedProxyWithRefs(resolved, ready metav1.Condition) *praxisv1alpha1.Proxy {
	resolved.Type = praxisv1alpha1.ConditionTypeResolvedRefs
	resolved.LastTransitionTime = metav1.Now()
	ready.Type = praxisv1alpha1.ConditionTypeReady
	ready.LastTransitionTime = metav1.Now()
	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-alpha-gw",
			Namespace:  "team-alpha",
			Generation: proxyGeneration,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: aigatewayv1alpha1.GroupVersion.String(),
				Kind:       "AIGateway",
				Name:       "team-alpha-gw",
				UID:        types.UID("gateway-uid"),
				Controller: new(true),
			}},
		},
		Spec:   renderProxy(testGateway(nil), testImage).Spec,
		Status: praxisv1alpha1.ProxyStatus{Conditions: []metav1.Condition{resolved, ready}},
	}
}

func TestReconcileProxy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		gatewayName string
		existing    *praxisv1alpha1.Proxy
		wantReady   bool
		wantReason  string
		// wantMessage is the verdict's message in full. Left unset where the
		// text comes from outside this package and asserting it would pin
		// someone else's wording; every verdict is still required to carry a
		// message.
		wantMessage string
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
			wantMessage: `Proxy "team-alpha-gw" is not ready: no Ready condition reported yet`,
			wantProxy:   true,
		},
		{
			// The only path to a ready gateway: the Proxy it owns reports
			// Ready for the generation the gateway's configuration produced.
			name:        "reports ready once the Proxy it owns is ready for the applied configuration",
			gatewayName: "team-alpha-gw",
			existing: ownedProxy(metav1.Condition{
				Status:             metav1.ConditionTrue,
				ObservedGeneration: proxyGeneration,
				Reason:             "Ready",
				Message:            "the runtime is serving",
			}),
			wantReady:   true,
			wantReason:  aigatewayv1alpha1.ReasonReady,
			wantMessage: "Gateway configuration is applied and the runtime is ready.",
			wantProxy:   true,
		},
		{
			// A Ready condition from an earlier generation describes a
			// configuration that is no longer current.
			name:        "waits when the Proxy is ready for a superseded generation",
			gatewayName: "team-alpha-gw",
			existing: ownedProxy(metav1.Condition{
				Status:             metav1.ConditionTrue,
				ObservedGeneration: proxyGeneration - 1,
				Reason:             "Ready",
			}),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantMessage: `Proxy "team-alpha-gw" is not ready: the applied configuration has not been observed yet`,
			wantProxy:   true,
		},
		{
			// The Proxy's own message names the resource or condition behind
			// the problem, which is what there is to act on, so it is carried
			// through rather than reduced to the reason that classifies it.
			name:        "carries the Proxy's reason and message when it is not ready",
			gatewayName: "team-alpha-gw",
			existing: ownedProxy(metav1.Condition{
				Status:             metav1.ConditionFalse,
				ObservedGeneration: proxyGeneration,
				Reason:             "NoReadyReplicas",
				Message:            "0/1 replicas ready",
			}),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantMessage: `Proxy "team-alpha-gw" is not ready: NoReadyReplicas: 0/1 replicas ready`,
			wantProxy:   true,
		},
		{
			// A condition may carry a reason and no message. There is nothing
			// to append, and the reason must not be dressed up as one.
			name:        "reports the Proxy's reason alone when it carries no message",
			gatewayName: "team-alpha-gw",
			existing: ownedProxy(metav1.Condition{
				Status:             metav1.ConditionFalse,
				ObservedGeneration: proxyGeneration,
				Reason:             "NoReadyReplicas",
			}),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantMessage: `Proxy "team-alpha-gw" is not ready: NoReadyReplicas`,
			wantProxy:   true,
		},
		{
			// The Proxy controller stops before publishing when a reference
			// does not resolve and leaves Ready alone, so a Proxy that was
			// serving keeps Ready=True at the current generation. The
			// unresolved reference is what the gateway must report.
			name:        "waits when the Proxy's references do not resolve",
			gatewayName: "team-alpha-gw",
			existing: ownedProxyWithRefs(
				metav1.Condition{
					Status:             metav1.ConditionFalse,
					ObservedGeneration: proxyGeneration,
					Reason:             "UnresolvedRefs",
					Message:            `Secret "tls-cert" not found`,
				},
				metav1.Condition{
					Status:             metav1.ConditionTrue,
					ObservedGeneration: proxyGeneration,
					Reason:             "Ready",
					Message:            "the runtime is serving",
				}),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantMessage: `Proxy "team-alpha-gw" is not ready: UnresolvedRefs: Secret "tls-cert" not found`,
			wantProxy:   true,
		},
		{
			// References resolved for an earlier generation say nothing about
			// the configuration in hand, whatever Ready reports.
			name:        "waits when references resolved for a superseded generation",
			gatewayName: "team-alpha-gw",
			existing: ownedProxyWithRefs(
				metav1.Condition{
					Status:             metav1.ConditionTrue,
					ObservedGeneration: proxyGeneration - 1,
					Reason:             "ResolvedRefs",
				},
				metav1.Condition{
					Status:             metav1.ConditionTrue,
					ObservedGeneration: proxyGeneration,
					Reason:             "Ready",
				}),
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			wantMessage: `Proxy "team-alpha-gw" is not ready: the applied configuration has not been observed yet`,
			wantProxy:   true,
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
			wantReady:   false,
			wantReason:  aigatewayv1alpha1.ReasonConflict,
			wantMessage: `Proxy "team-alpha-gw" already exists and is controlled by Deployment "someone-else"; refusing to adopt it`,
			wantProxy:   false,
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
			if tt.wantMessage != "" && verdict.message != tt.wantMessage {
				t.Errorf("message = %q, want %q", verdict.message, tt.wantMessage)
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

// TestReconcileProxy_MergesLabels covers the label policy on the owned Proxy:
// the labels identifying it are asserted on every reconcile, and labels
// another actor placed on it are left alone.
func TestReconcileProxy_MergesLabels(t *testing.T) {
	t.Parallel()

	gw := testGateway(nil)
	gw.UID = types.UID("gateway-uid")

	scheme := aigatewayTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      gw.Name,
				Namespace: gw.Namespace,
				Labels: map[string]string{
					"example.com/cost-centre":    "research",
					"app.kubernetes.io/instance": "stale",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: aigatewayv1alpha1.GroupVersion.String(),
					Kind:       "AIGateway",
					Name:       gw.Name,
					UID:        types.UID("gateway-uid"),
					Controller: new(true),
				}},
			},
		}).
		Build()
	r := &AIGatewayReconciler{Client: cl, Scheme: scheme, PraxisImage: testImage}

	if _, err := r.reconcileProxy(context.Background(), gw); err != nil {
		t.Fatalf("reconcileProxy: %v", err)
	}

	proxy := &praxisv1alpha1.Proxy{}
	key := client.ObjectKey{Name: gw.Name, Namespace: gw.Namespace}
	if err := cl.Get(context.Background(), key, proxy); err != nil {
		t.Fatalf("get proxy: %v", err)
	}

	want := map[string]string{
		"example.com/cost-centre":      "research",
		"app.kubernetes.io/name":       "aigateway",
		"app.kubernetes.io/instance":   "team-alpha-gw",
		"app.kubernetes.io/managed-by": "gateway-controller",
	}
	for k, v := range want {
		if got := proxy.Labels[k]; got != v {
			t.Errorf("label %q = %q, want %q", k, got, v)
		}
	}
}

// TestMapProxyToGateway covers which Proxy events reach the gateway through
// the name-based watch. Proxies the gateway already controls arrive through
// Owns, so the watch exists for the ones that do not.
func TestMapProxyToGateway(t *testing.T) {
	t.Parallel()

	controlledBy := func(apiVersion, kind, name string) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: apiVersion,
			Kind:       kind,
			Name:       name,
			UID:        types.UID("owner-uid"),
			Controller: new(true),
		}}
	}

	tests := []struct {
		name     string
		owners   []metav1.OwnerReference
		wantReqs []reconcile.Request
	}{
		{
			// The conflict case the watch exists for: deleting this Proxy must
			// wake the gateway parked on ReasonConflict.
			name:   "enqueues a Proxy controlled by something else",
			owners: controlledBy("apps/v1", "Deployment", "someone-else"),
			wantReqs: []reconcile.Request{{
				NamespacedName: types.NamespacedName{Name: "team-alpha-gw", Namespace: "team-alpha"},
			}},
		},
		{
			name:   "enqueues a Proxy with no controller",
			owners: nil,
			wantReqs: []reconcile.Request{{
				NamespacedName: types.NamespacedName{Name: "team-alpha-gw", Namespace: "team-alpha"},
			}},
		},
		{
			name:     "drops a Proxy the gateway already controls, which Owns delivers",
			owners:   controlledBy(aigatewayv1alpha1.GroupVersion.String(), "AIGateway", "team-alpha-gw"),
			wantReqs: nil,
		},
		{
			// Owns enqueues the owner reference's name, so it reaches the
			// gateway this Proxy belongs to and never the one it blocks.
			name:   "enqueues a Proxy controlled by an AIGateway of another name",
			owners: controlledBy(aigatewayv1alpha1.GroupVersion.String(), "AIGateway", "team-beta-gw"),
			wantReqs: []reconcile.Request{{
				NamespacedName: types.NamespacedName{Name: "team-alpha-gw", Namespace: "team-alpha"},
			}},
		},
		{
			// Same kind, another group: not this controller's owner reference.
			name:   "enqueues a Proxy controlled by an AIGateway from another group",
			owners: controlledBy("example.com/v1", "AIGateway", "team-alpha-gw"),
			wantReqs: []reconcile.Request{{
				NamespacedName: types.NamespacedName{Name: "team-alpha-gw", Namespace: "team-alpha"},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := &AIGatewayReconciler{}
			proxy := &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "team-alpha-gw",
					Namespace:       "team-alpha",
					OwnerReferences: tt.owners,
				},
			}

			got := r.mapProxyToGateway(context.Background(), proxy)
			if !reflect.DeepEqual(got, tt.wantReqs) {
				t.Errorf("requests = %v, want %v", got, tt.wantReqs)
			}
		})
	}
}

// applyProxyCRDDefaults fills in the defaults the API server applies to a
// stored Proxy. The fake client performs no defaulting of its own, so without
// this the stored object is whatever the controller sent and an unrendered
// default compares equal to itself.
//
// The defaults are written out literally rather than taken from the render's
// own constants, so a render that drifts from the CRD is caught rather than
// followed.
func applyProxyCRDDefaults(proxy *praxisv1alpha1.Proxy) {
	if proxy.Spec.Replicas == nil {
		proxy.Spec.Replicas = new(int32(1))
	}
	for i := range proxy.Spec.Listeners {
		if proxy.Spec.Listeners[i].BindAddress == nil {
			proxy.Spec.Listeners[i].BindAddress = new("0.0.0.0")
		}
	}
	for i := range proxy.Spec.FilterChains {
		filters := proxy.Spec.FilterChains[i].Filters
		for j := range filters {
			if filters[j].FailureMode == nil {
				filters[j].FailureMode = new(praxisv1alpha1.FailureModeClosed)
			}
		}
	}
}

// TestReconcileProxy_IsIdempotent covers the hot-loop guard end to end: a
// reconcile over unchanged inputs must send no Proxy update.
//
// The stored Proxy is defaulted the way the API server defaults it, because
// that is what CreateOrUpdate compares the render against. Rendering a Proxy
// that leaves a defaulted field unset passes a naive round trip and still
// writes on every reconcile in a real cluster.
func TestReconcileProxy_IsIdempotent(t *testing.T) {
	t.Parallel()

	gw := testGateway(func(gw *aigatewayv1alpha1.AIGateway) {
		gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
	})
	gw.UID = types.UID("gateway-uid")

	var proxyUpdates atomic.Int32
	scheme := aigatewayTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if proxy, ok := obj.(*praxisv1alpha1.Proxy); ok {
					applyProxyCRDDefaults(proxy)
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if proxy, ok := obj.(*praxisv1alpha1.Proxy); ok {
					proxyUpdates.Add(1)
					applyProxyCRDDefaults(proxy)
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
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
	proxyUpdates.Store(0)

	for i := range 3 {
		if _, err := r.reconcileProxy(ctx, gw); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
	}

	if n := proxyUpdates.Load(); n != 0 {
		t.Errorf("unchanged reconciles sent %d Proxy update requests, want 0", n)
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

// TestReconcileProxy_RaceWithUnownedProxy covers a Proxy landing between the
// ownership check and CreateOrUpdate's own read. CreateOrUpdate re-reads, so
// the check cannot speak for what the mutation receives, and a Proxy with no
// controller is the case the owner reference does not catch on its own:
// SetControllerReference rejects a different controller but adopts an object
// carrying none.
//
// The first Get reports NotFound, which is what the check saw a moment before
// the Proxy landed; every later Get, CreateOrUpdate's included, finds the
// stored object.
func TestReconcileProxy_RaceWithUnownedProxy(t *testing.T) {
	t.Parallel()

	gw := testGateway(nil)
	gw.UID = types.UID("gateway-uid")

	unowned := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: gw.Name, Namespace: gw.Namespace},
		Spec: praxisv1alpha1.ProxySpec{
			Image:     "someone-elses-image:latest",
			Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 80}},
		},
	}

	var proxyGets, proxyWrites atomic.Int32
	scheme := aigatewayTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(unowned).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*praxisv1alpha1.Proxy); ok && proxyGets.Add(1) == 1 {
					return apierrors.NewNotFound(
						praxisv1alpha1.GroupVersion.WithResource("proxies").GroupResource(), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				proxyWrites.Add(1)
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				proxyWrites.Add(1)
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	r := &AIGatewayReconciler{Client: cl, Scheme: scheme, PraxisImage: testImage}

	ctx := context.Background()
	verdict, err := r.reconcileProxy(ctx, gw)
	if err != nil {
		t.Fatalf("reconcileProxy: %v", err)
	}
	if verdict.ready {
		t.Error("gateway reported ready over a Proxy it does not control")
	}
	if verdict.reason != aigatewayv1alpha1.ReasonConflict {
		t.Errorf("reason = %q, want %q", verdict.reason, aigatewayv1alpha1.ReasonConflict)
	}
	want := `Proxy "team-alpha-gw" already exists and is controlled by none; refusing to adopt it`
	if verdict.message != want {
		t.Errorf("message = %q, want %q", verdict.message, want)
	}
	if n := proxyWrites.Load(); n != 0 {
		t.Errorf("the conflicting Proxy drew %d write requests, want 0", n)
	}

	stored := &praxisv1alpha1.Proxy{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(unowned), stored); err != nil {
		t.Fatalf("get proxy: %v", err)
	}
	if stored.Spec.Image != unowned.Spec.Image {
		t.Errorf("the conflicting Proxy was overwritten: image = %q", stored.Spec.Image)
	}
	if ref := metav1.GetControllerOf(stored); ref != nil {
		t.Errorf("the conflicting Proxy was adopted: controller = %s %q", ref.Kind, ref.Name)
	}
}
