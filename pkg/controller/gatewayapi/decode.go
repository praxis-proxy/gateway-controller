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
	err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(obj.UnstructuredContent(), typed, true)
	strict, isStrict := runtime.AsStrictDecodingError(err)
	if err != nil && !isStrict {
		return nil, nil, fmt.Errorf("read %s %s: %w", obj.GetKind(), client.ObjectKeyFromObject(obj), err)
	}

	var unknown []string
	if isStrict {
		for _, found := range strict.Errors() {
			field := strings.TrimSuffix(strings.TrimPrefix(found.Error(), `unknown field "`), `"`)
			if !under(field, "status") && !under(field, "metadata") {
				unknown = append(unknown, field)
			}
		}
	}
	return typed, unknown, nil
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
