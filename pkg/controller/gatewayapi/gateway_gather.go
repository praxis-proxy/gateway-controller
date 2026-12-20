package gatewayapi

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
)

// gathering is what gather read: the input attach takes, and the routes that
// name the gateway as they were read, which their statuses are written
// against.
type gathering struct {
	*attach.Input
	routes []*unstructured.Unstructured
	// the parent statuses of the routes refused for fields the controller
	// does not know, which attach never sees
	refused []attach.RouteStatus
}

// gather reads what attaching a gateway's routes takes: the routes that name
// it and what they and its listeners refer to, the policies its listeners'
// request filters name among it. a referent that does not exist is left out,
// which is how attach learns it is missing, and so is a route or grant with a
// field the controller does not know. everything is in a fixed order, so the
// same cluster gives attach the same input.
func (r *GatewayReconciler) gather(ctx context.Context, gateway *gatewayv1.Gateway,
	filters map[gatewayv1.SectionName][]attach.ListenerFilter,
) (*gathering, error) {
	input := &attach.Input{ControllerName: ControllerName, Gateway: gateway, ListenerFilters: filters}
	found := &gathering{Input: input}

	key := client.ObjectKeyFromObject(gateway)
	routes := rawList(httpRouteKind)
	if err := r.cache.List(ctx, routes, client.MatchingFields{indexRouteParents: key.String()}); err != nil {
		return nil, fmt.Errorf("list httproutes: %w", err)
	}

	namespaces := []string{gateway.Namespace}
	granting := gatewayGrantNamespaces(gateway)
	var services []types.NamespacedName
	for i := range routes.Items {
		route, unknown, err := decode[gatewayv1.HTTPRoute](&routes.Items[i])
		if err != nil {
			return nil, err
		}
		found.routes = append(found.routes, &routes.Items[i])
		if len(unknown) > 0 {
			found.refused = append(found.refused, refusedRoute(route, key, notUnderstood(kindHTTPRoute, unknown)))
			continue
		}
		input.Routes = append(input.Routes, route)
		namespaces = append(namespaces, route.Namespace)
		granting = append(granting, routeGrantNamespaces(route)...)
		services = append(services, routeServices(route)...)
	}
	slices.SortFunc(input.Routes, func(a, b *gatewayv1.HTTPRoute) int {
		return compareNames(client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b))
	})

	for _, name := range sorted(namespaces, strings.Compare) {
		var namespace corev1.Namespace
		found, err := get(ctx, r.backends, types.NamespacedName{Name: name}, &namespace)
		if err != nil {
			return nil, err
		}
		if found {
			input.Namespaces = append(input.Namespaces, &namespace)
		}
	}

	for _, namespace := range sorted(granting, strings.Compare) {
		grants := rawList(referenceGrantKind)
		if err := r.cache.List(ctx, grants, client.InNamespace(namespace)); err != nil {
			return nil, fmt.Errorf("list referencegrants in %s: %w", namespace, err)
		}
		for i := range grants.Items {
			grant, unknown, err := decode[gatewayv1.ReferenceGrant](&grants.Items[i])
			if err != nil {
				return nil, err
			}
			// one with a field the controller does not know grants nothing
			if len(unknown) == 0 {
				input.ReferenceGrants = append(input.ReferenceGrants, grant)
			}
		}
	}
	slices.SortFunc(input.ReferenceGrants, func(a, b *gatewayv1.ReferenceGrant) int {
		return compareNames(client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b))
	})

	for _, name := range sorted(services, compareNames) {
		var service corev1.Service
		found, err := get(ctx, r.backends, name, &service)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		input.Services = append(input.Services, &service)

		var endpoints discoveryv1.EndpointSliceList
		if err := r.backends.List(ctx, &endpoints, client.InNamespace(name.Namespace),
			client.MatchingFields{indexSliceService: name.Name}); err != nil {
			return nil, fmt.Errorf("list endpointslices of service %s: %w", name, err)
		}
		for i := range endpoints.Items {
			input.EndpointSlices = append(input.EndpointSlices, &endpoints.Items[i])
		}
	}
	slices.SortFunc(input.EndpointSlices, func(a, b *discoveryv1.EndpointSlice) int {
		return compareNames(client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b))
	})

	// read directly: secrets are never cached
	for _, name := range sorted(gatewaySecrets(gateway), compareNames) {
		var secret corev1.Secret
		found, err := get(ctx, r.Client, name, &secret)
		if err != nil {
			return nil, err
		}
		if found {
			input.Secrets = append(input.Secrets, &secret)
		}
	}

	for _, name := range filterPolicies(filters) {
		var policy praxisv1alpha1.Policy
		found, err := get(ctx, r.cache, types.NamespacedName{Namespace: gateway.Namespace, Name: name}, &policy)
		if err != nil {
			return nil, err
		}
		if found {
			input.Policies = append(input.Policies, &policy)
		}
	}
	var err error
	if input.PolicyProblems, err = r.policyProblems(ctx, gateway, input.Policies); err != nil {
		return nil, err
	}

	return found, nil
}

// refusedRoute returns the parent statuses of a route the controller does not
// act on: not accepted by any parentRef that names the gateway, saying why.
func refusedRoute(route *gatewayv1.HTTPRoute, gateway types.NamespacedName, why string) attach.RouteStatus {
	status := attach.RouteStatus{Namespace: route.Namespace, Name: route.Name}
	for _, ref := range route.Spec.ParentRefs {
		if named, ok := parentGateway(route.Namespace, ref); !ok || named != gateway {
			continue
		}
		status.Parents = append(status.Parents, gatewayv1.RouteParentStatus{
			ParentRef:      ref,
			ControllerName: ControllerName,
			Conditions: []metav1.Condition{{
				Type:    string(gatewayv1.RouteConditionAccepted),
				Status:  metav1.ConditionFalse,
				Reason:  string(gatewayv1.RouteReasonUnsupportedValue),
				Message: why,
			}},
		})
	}
	return status
}

// get reads one object and reports whether it exists.
func get(ctx context.Context, reader client.Reader, name types.NamespacedName, obj client.Object) (bool, error) {
	err := reader.Get(ctx, name, obj)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get %T %s: %w", obj, name, err)
	}
	return true, nil
}

func compareNames(a, b types.NamespacedName) int {
	return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
}

// sorted returns the distinct values in order.
func sorted[T comparable](values []T, compare func(a, b T) int) []T {
	values = slices.Clone(values)
	slices.SortFunc(values, compare)
	return slices.Compact(values)
}
