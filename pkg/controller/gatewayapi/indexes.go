package gatewayapi

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
)

const (
	// httproutes by the "namespace/name" of every gateway a parentRef names
	indexRouteParents = ".spec.parentRefs.gateway"
	// httproutes by the gateways this controller wrote a parent status for
	indexRouteStatuses = ".status.parents.gateway"
	// httproutes by the "namespace/name" of every service a backendRef names
	indexRouteBackends = ".spec.rules.backendRefs.service"
	// gateways by the name of their class
	indexGatewayClass = ".spec.gatewayClassName"
	// gateways by the name of every policy their listeners' request filters name
	indexGatewayPolicies = ".spec.listeners.filters.requests.policy"
	// configmaps, serviceaccounts, deployments and services by the name of the
	// gateway that controls them
	indexOwnerGateway = ".metadata.ownerReferences.gateway"
	// endpointslices by the name of their service
	indexSliceService = ".metadata.labels.serviceName"
)

const (
	kindGateway        = "Gateway"
	kindHTTPRoute      = "HTTPRoute"
	kindService        = "Service"
	kindSecret         = "Secret"
	kindConfigMap      = "ConfigMap"
	kindServiceAccount = "ServiceAccount"
)

// setupIndexes registers the layer's indexes: on the manager's cache for the
// gateway api kinds and the objects the layer publishes, and on the layer's
// own cache for endpointslices.
func setupIndexes(ctx context.Context, shared, backends client.FieldIndexer) error {
	indexes := []struct {
		indexer client.FieldIndexer
		object  client.Object
		field   string
		extract client.IndexerFunc
	}{
		{shared, raw(httpRouteKind), indexRouteParents, routeParentKeys},
		{shared, raw(httpRouteKind), indexRouteStatuses, routeStatusKeys},
		{shared, raw(httpRouteKind), indexRouteBackends, routeBackendKeys},
		{shared, raw(gatewayKind), indexGatewayClass, gatewayClassKeys},
		{shared, raw(gatewayKind), indexGatewayPolicies, gatewayPolicyKeys},
		{shared, configMapMeta(), indexOwnerGateway, ownerGatewayKeys},
		{shared, metaOf(kindServiceAccount), indexOwnerGateway, ownerGatewayKeys},
		{shared, &appsv1.Deployment{}, indexOwnerGateway, ownerGatewayKeys},
		{shared, &corev1.Service{}, indexOwnerGateway, ownerGatewayKeys},
		{backends, &discoveryv1.EndpointSlice{}, indexSliceService, sliceServiceKeys},
	}
	for _, index := range indexes {
		if err := index.indexer.IndexField(ctx, index.object, index.field, index.extract); err != nil {
			// a raw object says its kind, a typed one its type
			what := fmt.Sprintf("%T", index.object)
			if kind := index.object.GetObjectKind().GroupVersionKind().Kind; kind != "" {
				what = kind
			}
			return fmt.Errorf("index %s by %s: %w", what, index.field, err)
		}
	}
	return nil
}

// configMapMeta is a configmap as the manager's cache holds one: its metadata
// alone. a typed read there would start an informer on the contents of every
// configmap in the cluster.
func configMapMeta() *metav1.PartialObjectMetadata {
	return metaOf(kindConfigMap)
}

// metaOf is an object of a core kind the manager's cache holds as metadata
// alone: a configmap or a serviceaccount.
func metaOf(kind string) *metav1.PartialObjectMetadata {
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind))
	return obj
}

// metaListOf lists objects of such a kind.
func metaListOf(kind string) *metav1.PartialObjectMetadataList {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind + "List"))
	return list
}

// parentGateway returns the gateway a parentRef names. an unset namespace is
// the route's own.
func parentGateway(routeNamespace string, ref gatewayv1.ParentReference) (types.NamespacedName, bool) {
	if ref.Group != nil && *ref.Group != gatewayv1.GroupName {
		return types.NamespacedName{}, false
	}
	if ref.Kind != nil && *ref.Kind != kindGateway {
		return types.NamespacedName{}, false
	}
	return named(routeNamespace, ref.Namespace, ref.Name), true
}

// backendService returns the service a backendRef names. an unset namespace
// is the route's own.
func backendService(routeNamespace string, ref gatewayv1.BackendObjectReference) (types.NamespacedName, bool) {
	if ref.Group != nil && *ref.Group != corev1.GroupName {
		return types.NamespacedName{}, false
	}
	if ref.Kind != nil && *ref.Kind != kindService {
		return types.NamespacedName{}, false
	}
	return named(routeNamespace, ref.Namespace, ref.Name), true
}

// certificateSecret returns the secret a certificateRef names. an unset
// namespace is the gateway's own.
func certificateSecret(gatewayNamespace string, ref gatewayv1.SecretObjectReference) (types.NamespacedName, bool) {
	if ref.Group != nil && *ref.Group != corev1.GroupName {
		return types.NamespacedName{}, false
	}
	if ref.Kind != nil && *ref.Kind != kindSecret {
		return types.NamespacedName{}, false
	}
	return named(gatewayNamespace, ref.Namespace, ref.Name), true
}

func named(local string, namespace *gatewayv1.Namespace, name gatewayv1.ObjectName) types.NamespacedName {
	if namespace != nil {
		local = string(*namespace)
	}
	return types.NamespacedName{Namespace: local, Name: string(name)}
}

// routeGateways returns the gateways a route's parentRefs name, each once.
func routeGateways(route *gatewayv1.HTTPRoute) []types.NamespacedName {
	var gateways []types.NamespacedName
	for _, ref := range route.Spec.ParentRefs {
		if gateway, ok := parentGateway(route.Namespace, ref); ok {
			gateways = appendNew(gateways, gateway)
		}
	}
	return gateways
}

// routeStatusGateways returns the gateways this controller wrote a parent
// status for on the route, each once.
func routeStatusGateways(route *gatewayv1.HTTPRoute) []types.NamespacedName {
	var gateways []types.NamespacedName
	for i := range route.Status.Parents {
		parent := &route.Status.Parents[i]
		if parent.ControllerName != ControllerName {
			continue
		}
		if gateway, ok := parentGateway(route.Namespace, parent.ParentRef); ok {
			gateways = appendNew(gateways, gateway)
		}
	}
	return gateways
}

// routeServices returns the services a route's backendRefs name, each once.
func routeServices(route *gatewayv1.HTTPRoute) []types.NamespacedName {
	var services []types.NamespacedName
	for i := range route.Spec.Rules {
		for _, ref := range route.Spec.Rules[i].BackendRefs {
			if service, ok := backendService(route.Namespace, ref.BackendObjectReference); ok {
				services = appendNew(services, service)
			}
		}
	}
	return services
}

// gatewayPolicyKeys indexes a raw gateway by the policies its listeners'
// request filters name, which are in its own namespace.
func gatewayPolicyKeys(obj client.Object) []string {
	rawGateway, isRaw := obj.(*unstructured.Unstructured)
	if !isRaw {
		return nil
	}
	_, filters, _, err := decodeGateway(rawGateway)
	if err != nil {
		return nil
	}
	return filterPolicies(filters)
}

// filterPolicies returns the names of the policies that listeners' request
// filters name, each once and in order.
func filterPolicies(filters map[gatewayv1.SectionName][]attach.ListenerFilter) []string {
	var names []string
	for _, requests := range filters {
		for _, filter := range requests {
			ref := filter.ExtensionRef
			if ref != nil && ref.Group == praxisv1alpha1.Group && ref.Kind == praxisv1alpha1.PolicyKind {
				names = append(names, string(ref.Name))
			}
		}
	}
	return sorted(names, strings.Compare)
}

// gatewaySecrets returns the secrets the gateway's listeners name as certificates.
func gatewaySecrets(gateway *gatewayv1.Gateway) []types.NamespacedName {
	var secrets []types.NamespacedName
	for i := range gateway.Spec.Listeners {
		tls := gateway.Spec.Listeners[i].TLS
		if tls == nil {
			continue
		}
		for _, ref := range tls.CertificateRefs {
			if secret, ok := certificateSecret(gateway.Namespace, ref); ok {
				secrets = append(secrets, secret)
			}
		}
	}
	return secrets
}

// gatewayGrantNamespaces returns the other namespaces the gateway's
// listeners refer into, where a referencegrant has to allow it.
func gatewayGrantNamespaces(gateway *gatewayv1.Gateway) []string {
	var namespaces []string
	for i := range gateway.Spec.Listeners {
		tls := gateway.Spec.Listeners[i].TLS
		if tls == nil {
			continue
		}
		for _, ref := range tls.CertificateRefs {
			if ref.Namespace != nil && string(*ref.Namespace) != gateway.Namespace {
				namespaces = append(namespaces, string(*ref.Namespace))
			}
		}
	}
	return namespaces
}

// routeGrantNamespaces returns the other namespaces the route's backendRefs
// refer into, where a referencegrant has to allow it.
func routeGrantNamespaces(route *gatewayv1.HTTPRoute) []string {
	var namespaces []string
	for i := range route.Spec.Rules {
		for _, ref := range route.Spec.Rules[i].BackendRefs {
			if ref.Namespace != nil && string(*ref.Namespace) != route.Namespace {
				namespaces = append(namespaces, string(*ref.Namespace))
			}
		}
	}
	return namespaces
}

func appendNew[T comparable](values []T, value T) []T {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

func keys(names []types.NamespacedName) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name.String())
	}
	return out
}

// the indexes of the gateway api kinds, over their raw objects
var (
	routeParentKeys = rawIndexer(func(route *gatewayv1.HTTPRoute) []string {
		return keys(routeGateways(route))
	})
	routeStatusKeys = rawIndexer(func(route *gatewayv1.HTTPRoute) []string {
		return keys(routeStatusGateways(route))
	})
	routeBackendKeys = rawIndexer(func(route *gatewayv1.HTTPRoute) []string {
		return keys(routeServices(route))
	})
	gatewayClassKeys = rawIndexer(func(gateway *gatewayv1.Gateway) []string {
		return []string{string(gateway.Spec.GatewayClassName)}
	})
)

// ownerGatewayKeys indexes an object by the gateway that controls it. the
// index holds the name alone: the owner is in the object's namespace.
func ownerGatewayKeys(obj client.Object) []string {
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.Kind != kindGateway {
		return nil
	}
	if group, err := schema.ParseGroupVersion(owner.APIVersion); err != nil || group.Group != gatewayv1.GroupName {
		return nil
	}
	return []string{owner.Name}
}

func sliceServiceKeys(obj client.Object) []string {
	name := obj.GetLabels()[discoveryv1.LabelServiceName]
	if name == "" {
		return nil
	}
	return []string{name}
}
