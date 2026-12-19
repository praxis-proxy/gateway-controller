package gatewayapi

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
)

// the layer watches and reads the gateway api kinds raw, not as its types: a
// CRD newer than them can carry a field they do not know, which decoding into
// them drops without a word, and a field that narrows or guards what an
// object asks for must not be left out of what is served. raw objects are
// read from the manager's cache, never through its client, whose unstructured
// reads go to the apiserver.
var (
	gatewayClassKind   = schema.GroupVersion(gatewayv1.GroupVersion).WithKind("GatewayClass")
	gatewayKind        = schema.GroupVersion(gatewayv1.GroupVersion).WithKind(kindGateway)
	httpRouteKind      = schema.GroupVersion(gatewayv1.GroupVersion).WithKind(kindHTTPRoute)
	referenceGrantKind = schema.GroupVersion(gatewayv1.GroupVersion).WithKind("ReferenceGrant")
)

// raw returns an empty object of the kind, to read one into.
func raw(kind schema.GroupVersionKind) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(kind)
	return obj
}

// rawList returns an empty list of the kind, to read some into.
func rawList(kind schema.GroupVersionKind) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
	return list
}

// decode converts a raw object into the layer's type, and lists the fields
// the type does not know of what the object asks for. those under status and
// metadata are left out: status is what controllers report, and metadata is
// kubernetes' own, newer in a newer cluster without changing the request.
func decode[T any, PT interface {
	*T
	client.Object
}](obj *unstructured.Unstructured) (PT, []string, error) {
	typed := PT(new(T))
	fields, err := convertStrictly(obj.UnstructuredContent(), typed)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s %s: %w", obj.GetKind(), client.ObjectKeyFromObject(obj), err)
	}

	var unknown []string
	for _, field := range fields {
		if !under(field, "status") && !under(field, "metadata") {
			unknown = append(unknown, field)
		}
	}
	return typed, unknown, nil
}

// convertStrictly reads raw content into a type and returns the fields of
// the content the type does not know, by path.
func convertStrictly(content map[string]any, into any) ([]string, error) {
	err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(content, into, true)
	strict, isStrict := runtime.AsStrictDecodingError(err)
	if err != nil && !isStrict {
		return nil, err
	}

	var unknown []string
	if isStrict {
		for _, found := range strict.Errors() {
			unknown = append(unknown, strings.TrimSuffix(strings.TrimPrefix(found.Error(), `unknown field "`), `"`))
		}
	}
	return unknown, nil
}

// requestFilters is spec.listeners[].filters as gateway api v1.7.0 defines
// it, which the layer's gateway type predates: what every request to the
// listener passes before it is routed.
type requestFilters struct {
	Requests []attach.ListenerFilter `json:"requests,omitempty"`
}

// decodeGateway is decode for a gateway, with its listeners' request filters
// read as well and returned by listener name. a field of them the layer does
// not know is listed with the gateway's others, and so are filters it cannot
// read at all: what guards a listener is acted on in full or the gateway is
// not acted on.
func decodeGateway(obj *unstructured.Unstructured) (
	*gatewayv1.Gateway, map[gatewayv1.SectionName][]attach.ListenerFilter, []string, error,
) {
	// a copy, as the object is the cache's
	content := runtime.DeepCopyJSON(obj.UnstructuredContent())
	taken := takeRequestFilters(content)
	gateway, unknown, err := decode[gatewayv1.Gateway](&unstructured.Unstructured{Object: content})
	if err != nil {
		return nil, nil, nil, err
	}

	var filters map[gatewayv1.SectionName][]attach.ListenerFilter
	for at := range gateway.Spec.Listeners {
		held, set := taken[at]
		if !set {
			continue
		}
		path := fmt.Sprintf("spec.listeners[%d].filters", at)
		var read requestFilters
		found, isObject := held.(map[string]any)
		fields, err := convertStrictly(found, &read)
		if !isObject || err != nil {
			unknown = append(unknown, path)
			continue
		}
		for _, field := range fields {
			unknown = append(unknown, path+"."+field)
		}
		if filters == nil {
			filters = map[gatewayv1.SectionName][]attach.ListenerFilter{}
		}
		filters[gateway.Spec.Listeners[at].Name] = read.Requests
	}
	return gateway, filters, unknown, nil
}

// takeRequestFilters takes the filters field out of each listener of a raw
// gateway and returns what it held, by the listener's place. one set to null
// is not set.
func takeRequestFilters(content map[string]any) map[int]any {
	spec, _ := content["spec"].(map[string]any)
	listeners, _ := spec["listeners"].([]any)
	taken := map[int]any{}
	for at := range listeners {
		listener, isObject := listeners[at].(map[string]any)
		if !isObject {
			continue
		}
		held, set := listener["filters"]
		delete(listener, "filters")
		if set && held != nil {
			taken[at] = held
		}
	}
	return taken
}

// under reports whether a field path is the top-level field or within it.
func under(field, top string) bool {
	rest, found := strings.CutPrefix(field, top)
	return found && (rest == "" || rest[0] == '.' || rest[0] == '[')
}

// notUnderstood says why the controller does not act on an object of the
// kind that has fields its types do not know.
func notUnderstood(kind string, unknown []string) string {
	if len(unknown) == 1 {
		return fmt.Sprintf("%s is a field the controller does not understand, so it does not act on this %s",
			unknown[0], kind)
	}
	return fmt.Sprintf("%s and %s are fields the controller does not understand, so it does not act on this %s",
		strings.Join(unknown[:len(unknown)-1], ", "), unknown[len(unknown)-1], kind)
}

// decodeLoose reads a raw object as the layer's type, for what decides only
// which objects to look at: what it does not know is weighed when they are.
func decodeLoose[T any, PT interface {
	*T
	client.Object
}](obj client.Object) (PT, bool) {
	rawObj, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, false
	}
	decoded, _, err := decode[T, PT](rawObj)
	return decoded, err == nil
}

// rawIndexer indexes raw objects by what keys reads from them as the layer's
// type.
func rawIndexer[T any, PT interface {
	*T
	client.Object
}](keys func(PT) []string) client.IndexerFunc {
	return func(obj client.Object) []string {
		decoded, ok := decodeLoose[T, PT](obj)
		if !ok {
			return nil
		}
		return keys(decoded)
	}
}

// listLoose lists raw objects of the kind and reads each as the layer's type,
// for what decides only which objects to look at.
func listLoose[T any, PT interface {
	*T
	client.Object
}](ctx context.Context, reader client.Reader, kind schema.GroupVersionKind, opts ...client.ListOption) ([]PT, error) {
	list := rawList(kind)
	if err := reader.List(ctx, list, opts...); err != nil {
		return nil, err
	}
	decoded := make([]PT, 0, len(list.Items))
	for i := range list.Items {
		if typed, ok := decodeLoose[T, PT](&list.Items[i]); ok {
			decoded = append(decoded, typed)
		}
	}
	return decoded, nil
}
