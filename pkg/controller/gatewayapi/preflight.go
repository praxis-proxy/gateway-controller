package gatewayapi

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// a watch that cannot sync stops the whole manager once the wait times out,
// and a refused one keeps every controller from starting until then, because
// the manager's cache is shared. so before the layer registers, what it
// needs has to be served and what it watches has to be permitted.

// what the layer needs served, all at gatewayv1.GroupVersion
var requiredResources = []string{"gatewayclasses", "gateways", "httproutes", "referencegrants"}

// what its controllers watch, in the manager's cache or the layer's own. a
// kind gains an entry here with the controller that watches it, alongside the
// rbac marker granting the watch.
var watchedResources = []schema.GroupResource{
	{Group: gatewayv1.GroupName, Resource: "gatewayclasses"},
	{Group: gatewayv1.GroupName, Resource: "gateways"},
	{Group: gatewayv1.GroupName, Resource: "httproutes"},
	{Group: gatewayv1.GroupName, Resource: "referencegrants"},
	{Group: corev1.GroupName, Resource: "services"},
	{Group: corev1.GroupName, Resource: "configmaps"},
	{Group: corev1.GroupName, Resource: "serviceaccounts"},
	{Group: corev1.GroupName, Resource: "namespaces"},
	{Group: appsv1.GroupName, Resource: "deployments"},
	{Group: discoveryv1.GroupName, Resource: "endpointslices"},
	{Group: praxisv1alpha1.Group, Resource: "policies"},
}

func UnservedResources(ctx context.Context, dc discovery.ServerResourcesInterfaceWithContext) ([]string, error) {
	groupVersion := gatewayv1.GroupVersion

	list, err := dc.ServerResourcesForGroupVersionWithContext(ctx, groupVersion.String())
	// not found is an answer: the cluster serves nothing at this version
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("discover %s: %w", groupVersion, err)
	}

	served := sets.New[string]()
	if list != nil {
		for _, resource := range list.APIResources {
			served.Insert(resource.Name)
		}
	}

	var unserved []string
	for _, resource := range requiredResources {
		if !served.Has(resource) {
			unserved = append(unserved, fmt.Sprintf("%s.%s.%s", resource, groupVersion.Version, groupVersion.Group))
		}
	}
	return unserved, nil
}

// +kubebuilder:rbac:groups=authorization.k8s.io,resources=selfsubjectaccessreviews,verbs=create

func DeniedWatches(ctx context.Context, c client.Writer) ([]string, error) {
	var denied []string
	for _, resource := range watchedResources {
		for _, verb := range []string{"list", "watch"} {
			review := &authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Group:    resource.Group,
						Resource: resource.Resource,
						Verb:     verb,
					},
				},
			}

			err := c.Create(ctx, review)
			// an identity that may not even ask is not known to be allowed
			if err != nil && !apierrors.IsForbidden(err) {
				return nil, fmt.Errorf("review %s on %s: %w", verb, resource, err)
			}
			if err != nil || !review.Status.Allowed {
				denied = append(denied, verb+" "+resource.String())
			}
		}
	}
	return denied, nil
}
