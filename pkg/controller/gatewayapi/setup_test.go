package gatewayapi

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	return scheme
}

// a nil manager shows the options are checked before anything is registered.
func TestAddToManagerRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	if err := AddToManager(nil, Options{}); err == nil {
		t.Fatal("AddToManager accepted options without a proxy image")
	}
}

func TestAddToSchemeRegistersTheLayerKinds(t *testing.T) {
	t.Parallel()

	scheme := testScheme(t)

	groupVersion := schema.GroupVersion(gatewayv1.GroupVersion)
	for _, kind := range []string{"GatewayClass", "Gateway", "HTTPRoute", "ReferenceGrant"} {
		if gvk := groupVersion.WithKind(kind); !scheme.Recognizes(gvk) {
			t.Errorf("scheme does not recognise %s", gvk)
		}
	}
}
