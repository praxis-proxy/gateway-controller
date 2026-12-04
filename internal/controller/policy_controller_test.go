package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestMapProxyToPolicies(t *testing.T) {
	t.Parallel()

	reconciler := &PolicyReconciler{}

	tests := []struct {
		name     string
		proxy    *praxisv1alpha1.Proxy
		wantKeys []types.NamespacedName
	}{
		{
			name: "two different policy refs produce two requests",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: praxisv1alpha1.ProxySpec{
					FilterChains: []praxisv1alpha1.ProxyFilterChain{
						{
							Name: "chain-a",
							Filters: []praxisv1alpha1.PraxisFilterEntry{{
								Name: "f1",
								Ref: &praxisv1alpha1.PraxisFilterReference{
									Group: praxisv1alpha1.PraxisGroup,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  "policy-a",
								},
							}},
						},
						{
							Name: "chain-b",
							Filters: []praxisv1alpha1.PraxisFilterEntry{{
								Name: "f2",
								Ref: &praxisv1alpha1.PraxisFilterReference{
									Group: praxisv1alpha1.PraxisGroup,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  "policy-b",
								},
							}},
						},
					},
				},
			},
			wantKeys: []types.NamespacedName{
				{Name: "policy-a", Namespace: "default"},
				{Name: "policy-b", Namespace: "default"},
			},
		},
		{
			name: "no policy refs returns empty slice",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: praxisv1alpha1.ProxySpec{
					FilterChains: []praxisv1alpha1.ProxyFilterChain{
						{
							Name: "chain",
							Filters: []praxisv1alpha1.PraxisFilterEntry{{
								Name: "f1",
								InlineFilter: &praxisv1alpha1.PraxisInlineFilter{
									Type: "rate_limit",
								},
							}},
						},
					},
				},
			},
			wantKeys: nil,
		},
		{
			name: "duplicate policy ref across chains produces one request",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: praxisv1alpha1.ProxySpec{
					FilterChains: []praxisv1alpha1.ProxyFilterChain{
						{
							Name: "chain-a",
							Filters: []praxisv1alpha1.PraxisFilterEntry{{
								Name: "f1",
								Ref: &praxisv1alpha1.PraxisFilterReference{
									Group: praxisv1alpha1.PraxisGroup,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  "same-policy",
								},
							}},
						},
						{
							Name: "chain-b",
							Filters: []praxisv1alpha1.PraxisFilterEntry{{
								Name: "f2",
								Ref: &praxisv1alpha1.PraxisFilterReference{
									Group: praxisv1alpha1.PraxisGroup,
									Kind:  praxisv1alpha1.PolicyKind,
									Name:  "same-policy",
								},
							}},
						},
					},
				},
			},
			wantKeys: []types.NamespacedName{
				{Name: "same-policy", Namespace: "default"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			requests := reconciler.mapProxyToPolicies(context.Background(), tt.proxy)

			if len(requests) != len(tt.wantKeys) {
				t.Fatalf("expected %d requests, got %d", len(tt.wantKeys), len(requests))
			}
			for i, want := range tt.wantKeys {
				if requests[i].NamespacedName != want {
					t.Errorf("request[%d] = %v, want %v", i, requests[i].NamespacedName, want)
				}
			}
		})
	}
}

// TestProxyWatchUpdateEnqueuesPolicies mirrors the generation
// predicate and map handler SetupWithManager registers for the Proxy
// watch, because the two only behave correctly together: the predicate
// drops the proxy's own status writes, and the map handler maps the
// old object as well as the new one, so a spec edit that drops a
// policyRef still reconciles the policy that lost the reference.
//
// The composition is restated here rather than borrowed, so this test
// does not prove SetupWithManager still registers that pair.
func TestProxyWatchUpdateEnqueuesPolicies(t *testing.T) {
	t.Parallel()

	referencingProxy := func(generation int64, policies ...string) *praxisv1alpha1.Proxy {
		filters := make([]praxisv1alpha1.PraxisFilterEntry, 0, len(policies))
		for i, name := range policies {
			filters = append(filters, praxisv1alpha1.PraxisFilterEntry{
				Name: fmt.Sprintf("f%d", i),
				Ref: &praxisv1alpha1.PraxisFilterReference{
					Group: praxisv1alpha1.PraxisGroup,
					Kind:  praxisv1alpha1.PolicyKind,
					Name:  name,
				},
			})
		}
		return &praxisv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw", Generation: generation},
			Spec: praxisv1alpha1.ProxySpec{
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "chain", Filters: filters}},
			},
		}
	}

	withStatus := func(proxy *praxisv1alpha1.Proxy, replicas int32) *praxisv1alpha1.Proxy {
		proxy = proxy.DeepCopy()
		proxy.Status.ServingReplicas = replicas
		return proxy
	}

	tests := []struct {
		name     string
		oldProxy *praxisv1alpha1.Proxy
		newProxy *praxisv1alpha1.Proxy
		wantKeys []types.NamespacedName
	}{
		{
			// A rollout's ServingReplicas write must not fan out to
			// every policy the proxy references: UsedBy is computed
			// from filter chains, which a status write cannot change.
			name:     "status-only update enqueues nothing",
			oldProxy: withStatus(referencingProxy(1, "policy-a"), 0),
			newProxy: withStatus(referencingProxy(1, "policy-a"), 3),
			wantKeys: nil,
		},
		{
			name:     "generation bump enqueues the referenced policies",
			oldProxy: referencingProxy(1, "policy-a"),
			newProxy: referencingProxy(2, "policy-a"),
			wantKeys: []types.NamespacedName{{Namespace: "default", Name: "policy-a"}},
		},
		{
			// The dropped policy is only reachable through the old
			// object: nothing else guarantees its UsedBy loses this
			// proxy when the proxy never programmed it.
			name:     "a dropped reference enqueues the policy losing it",
			oldProxy: referencingProxy(1, "policy-a", "policy-b"),
			newProxy: referencingProxy(2, "policy-b"),
			wantKeys: []types.NamespacedName{
				{Namespace: "default", Name: "policy-a"},
				{Namespace: "default", Name: "policy-b"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reconciler := &PolicyReconciler{}
			evt := event.UpdateEvent{ObjectOld: tt.oldProxy, ObjectNew: tt.newProxy}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()

			if (predicate.GenerationChangedPredicate{}).Update(evt) {
				handler.EnqueueRequestsFromMapFunc(reconciler.mapProxyToPolicies).
					Update(context.Background(), evt, queue)
			}

			var gotKeys []types.NamespacedName
			for queue.Len() > 0 {
				req, _ := queue.Get()
				gotKeys = append(gotKeys, req.NamespacedName)
				queue.Done(req)
			}
			slices.SortFunc(gotKeys, func(a, b types.NamespacedName) int {
				return strings.Compare(a.String(), b.String())
			})
			if !slices.Equal(gotKeys, tt.wantKeys) {
				t.Errorf("enqueued %v, want %v", gotKeys, tt.wantKeys)
			}
		})
	}
}
