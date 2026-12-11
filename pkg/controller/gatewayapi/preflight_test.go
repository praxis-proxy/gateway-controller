package gatewayapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
)

// discoveryServing returns a discovery client whose gateway.networking.k8s.io/v1
// serves the given resources. With none, the group version is not served.
func discoveryServing(resources ...string) *fakediscovery.FakeDiscovery {
	dc := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	if len(resources) == 0 {
		return dc
	}

	list := &metav1.APIResourceList{GroupVersion: "gateway.networking.k8s.io/v1"}
	for _, resource := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: resource})
	}
	dc.Resources = []*metav1.APIResourceList{list}
	return dc
}

func TestUnservedResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		served []string
		want   []string
	}{
		{
			name:   "a cluster serving more than the layer needs",
			served: []string{"gatewayclasses", "gateways", "grpcroutes", "httproutes", "referencegrants"},
			want:   nil,
		},
		{
			name:   "a cluster without the group version",
			served: nil,
			want: []string{
				"gatewayclasses.v1.gateway.networking.k8s.io",
				"gateways.v1.gateway.networking.k8s.io",
				"httproutes.v1.gateway.networking.k8s.io",
				"referencegrants.v1.gateway.networking.k8s.io",
			},
		},
		{
			// bundles before v1.5 serve referencegrants at v1beta1 only
			name:   "a cluster serving every kind but referencegrants",
			served: []string{"gatewayclasses", "gateways", "httproutes"},
			want:   []string{"referencegrants.v1.gateway.networking.k8s.io"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := UnservedResources(t.Context(), discoveryServing(tt.served...))
			if err != nil {
				t.Fatalf("UnservedResources() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("UnservedResources() = %v, want %v", got, tt.want)
			}
		})
	}
}

// only not found means unserved: any other failure says nothing about the
// cluster and must not be read as one.
func TestUnservedResourcesReturnsDiscoveryFailures(t *testing.T) {
	t.Parallel()

	failure := errors.New("apiserver unavailable")
	dc := discoveryServing()
	dc.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, failure
	})

	got, err := UnservedResources(t.Context(), dc)
	if !errors.Is(err, failure) {
		t.Fatalf("UnservedResources() error = %v, want %v", err, failure)
	}
	if got != nil {
		t.Errorf("UnservedResources() = %v alongside an error, want nil", got)
	}
}

// reviewing returns a client that answers each access review with answer and
// records what was asked.
func reviewing(asked *[]authorizationv1.ResourceAttributes,
	answer func(authorizationv1.ResourceAttributes) (bool, error),
) client.Client {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				return errors.New("not an access review")
			}
			*asked = append(*asked, *review.Spec.ResourceAttributes)

			allowed, err := answer(*review.Spec.ResourceAttributes)
			review.Status.Allowed = allowed
			return err
		},
	}).Build()
}

// deniedFor is what DeniedWatches reports when every watched resource is
// refused the verbs given.
func deniedFor(verbs ...string) []string {
	var denied []string
	for _, resource := range watchedResources {
		for _, verb := range []string{"list", "watch"} {
			if slices.Contains(verbs, verb) {
				denied = append(denied, verb+" "+resource.String())
			}
		}
	}
	return denied
}

func TestDeniedWatches(t *testing.T) {
	t.Parallel()

	forbidden := apierrors.NewForbidden(
		schema.GroupResource{Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews"}, "", nil)

	tests := []struct {
		name   string
		answer func(authorizationv1.ResourceAttributes) (bool, error)
		want   []string
	}{
		{
			name:   "an identity allowed to list and watch",
			answer: func(authorizationv1.ResourceAttributes) (bool, error) { return true, nil },
			want:   nil,
		},
		{
			name:   "an identity allowed neither",
			answer: func(authorizationv1.ResourceAttributes) (bool, error) { return false, nil },
			want:   deniedFor("list", "watch"),
		},
		{
			name: "an identity allowed to list but not to watch",
			answer: func(asked authorizationv1.ResourceAttributes) (bool, error) {
				return asked.Verb == "list", nil
			},
			want: deniedFor("watch"),
		},
		{
			name:   "an identity that may not ask",
			answer: func(authorizationv1.ResourceAttributes) (bool, error) { return false, forbidden },
			want:   deniedFor("list", "watch"),
		},
		{
			name: "an identity allowed everything but the backends the layer caches itself",
			answer: func(asked authorizationv1.ResourceAttributes) (bool, error) {
				return asked.Group != "discovery.k8s.io", nil
			},
			want: []string{"list endpointslices.discovery.k8s.io", "watch endpointslices.discovery.k8s.io"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var asked []authorizationv1.ResourceAttributes
			got, err := DeniedWatches(t.Context(), reviewing(&asked, tt.answer))
			if err != nil {
				t.Fatalf("DeniedWatches() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("DeniedWatches() = %v, want %v", got, tt.want)
			}

			// the informers are cluster-wide, so the reviews must be too
			for _, attributes := range asked {
				if attributes.Namespace != "" || attributes.Name != "" || attributes.Subresource != "" {
					t.Errorf("review %+v is narrower than the watch it stands for", attributes)
				}
			}
		})
	}
}

// only a refusal to answer reads as denied: any other failure says nothing
// about the identity.
func TestDeniedWatchesReturnsReviewFailures(t *testing.T) {
	t.Parallel()

	failure := errors.New("apiserver unavailable")
	var asked []authorizationv1.ResourceAttributes
	c := reviewing(&asked, func(authorizationv1.ResourceAttributes) (bool, error) { return false, failure })

	got, err := DeniedWatches(t.Context(), c)
	if !errors.Is(err, failure) {
		t.Fatalf("DeniedWatches() error = %v, want %v", err, failure)
	}
	if got != nil {
		t.Errorf("DeniedWatches() = %v alongside an error, want nil", got)
	}
}

// a watch the role grants means an informer in the shared cache. one the
// preflight does not review can still keep every controller from starting,
// so the two lists have to agree.
func TestWatchedResourcesMatchTheGeneratedRole(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "rbac", "gatewayapi", "role.yaml"))
	if err != nil {
		t.Fatalf("read the generated role: %v", err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(data, &role); err != nil {
		t.Fatalf("parse the generated role: %v", err)
	}

	verbs := map[schema.GroupResource]sets.Set[string]{}
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				granted := schema.GroupResource{Group: group, Resource: resource}
				verbs[granted] = verbs[granted].Union(sets.New(rule.Verbs...))
			}
		}
	}

	watchable := sets.New[schema.GroupResource]()
	for granted, allowed := range verbs {
		if allowed.Has("watch") {
			watchable.Insert(granted)
		}
	}

	watched := sets.New(watchedResources...)
	if missing := watchable.Difference(watched); missing.Len() > 0 {
		t.Errorf("the role grants watch on %v, which the preflight does not review", missing.UnsortedList())
	}
	for _, resource := range watchedResources {
		if !verbs[resource].HasAll("list", "watch") {
			t.Errorf("the preflight reviews list and watch on %s, which the role does not grant", resource)
		}
	}
}
