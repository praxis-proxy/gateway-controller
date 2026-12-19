package gatewayapi

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestParentGateway(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  gatewayv1.ParentReference
		want string
	}{
		{
			name: "a bare name is a gateway in the route's namespace",
			ref:  gatewayv1.ParentReference{Name: "edge"},
			want: "routes/edge",
		},
		{
			name: "a namespace is taken over the route's",
			ref:  gatewayv1.ParentReference{Name: "edge", Namespace: new(gatewayv1.Namespace("infra"))},
			want: "infra/edge",
		},
		{
			name: "the group and kind spelt out",
			ref: gatewayv1.ParentReference{
				Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")), Name: "edge",
			},
			want: "routes/edge",
		},
		{
			name: "a section and a port still name the gateway",
			ref: gatewayv1.ParentReference{
				Name: "edge", SectionName: new(gatewayv1.SectionName("http")), Port: new(gatewayv1.PortNumber(80)),
			},
			want: "routes/edge",
		},
		{
			name: "a service parent is not a gateway",
			ref:  gatewayv1.ParentReference{Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("Service")), Name: "edge"},
		},
		{
			name: "a gateway of another group is not one",
			ref:  gatewayv1.ParentReference{Group: new(gatewayv1.Group("example.net")), Name: "edge"},
		},
		{
			name: "another kind of this group is not a gateway",
			ref:  gatewayv1.ParentReference{Kind: new(gatewayv1.Kind("ListenerSet")), Name: "edge"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := parentGateway("routes", tt.ref)
			if ok != (tt.want != "") {
				t.Fatalf("parentGateway() ok = %v, want %v", ok, tt.want != "")
			}
			if ok && got.String() != tt.want {
				t.Errorf("parentGateway() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestRouteIndexes(t *testing.T) {
	t.Parallel()

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "routes"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{
				{Name: "edge", SectionName: new(gatewayv1.SectionName("http"))},
				{Name: "edge", SectionName: new(gatewayv1.SectionName("https"))},
				{Name: "edge", Namespace: new(gatewayv1.Namespace("infra"))},
				{Name: "mesh", Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("Service"))},
			}},
			Rules: []gatewayv1.HTTPRouteRule{{
				BackendRefs: []gatewayv1.HTTPBackendRef{
					{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{Name: "web"}}},
					{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: "web", Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("Service")),
					}}},
					{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: "api", Namespace: new(gatewayv1.Namespace("backends")),
					}}},
					{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: "bucket", Group: new(gatewayv1.Group("example.net")), Kind: new(gatewayv1.Kind("Bucket")),
					}}},
				},
			}, {
				BackendRefs: []gatewayv1.HTTPBackendRef{
					{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{Name: "admin"}}},
				},
			}},
		},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{
			{ParentRef: gatewayv1.ParentReference{Name: "edge"}, ControllerName: ControllerName},
			{ParentRef: gatewayv1.ParentReference{Name: "gone"}, ControllerName: ControllerName},
			{ParentRef: gatewayv1.ParentReference{Name: "theirs"}, ControllerName: otherController},
		}}},
	}

	if got, want := routeParentKeys(asRaw(t, route)), []string{"routes/edge", "infra/edge"}; !slices.Equal(got, want) {
		t.Errorf("parents = %v, want %v", got, want)
	}
	// a parentRef that has gone from the spec is still found by its status
	if got, want := routeStatusKeys(asRaw(t, route)), []string{"routes/edge", "routes/gone"}; !slices.Equal(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	if got, want := routeBackendKeys(asRaw(t, route)), []string{"routes/web", "backends/api", "routes/admin"}; !slices.Equal(got, want) {
		t.Errorf("backends = %v, want %v", got, want)
	}
	if got, want := routeGrantNamespaces(route), []string{"backends"}; !slices.Equal(got, want) {
		t.Errorf("namespaces referred into = %v, want %v", got, want)
	}

	empty := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "routes"}}
	for name, extract := range map[string]client.IndexerFunc{
		"parents": routeParentKeys, "statuses": routeStatusKeys, "backends": routeBackendKeys,
	} {
		if got := extract(asRaw(t, empty)); len(got) != 0 {
			t.Errorf("%s of a route without any = %v", name, got)
		}
		if got := extract(&corev1.Service{}); len(got) != 0 {
			t.Errorf("%s of another kind = %v", name, got)
		}
		if got := extract(route); len(got) != 0 {
			t.Errorf("%s of a typed route = %v, want none: the cache holds routes raw", name, got)
		}
	}
}

func TestCertificateSecret(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: "http"},
			{Name: "https", TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{
				{Name: "local"},
				{Name: "shared", Namespace: new(gatewayv1.Namespace("certs"))},
				{Name: "local", Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("Secret"))},
				{Name: "bundle", Kind: new(gatewayv1.Kind("ConfigMap"))},
				{Name: "issued", Group: new(gatewayv1.Group("example.net")), Kind: new(gatewayv1.Kind("Certificate"))},
			}}},
		}},
	}

	want := []types.NamespacedName{
		{Namespace: "infra", Name: "local"},
		{Namespace: "certs", Name: "shared"},
		{Namespace: "infra", Name: "local"},
	}
	if got := gatewaySecrets(gateway); !slices.Equal(got, want) {
		t.Errorf("secrets = %v, want %v", got, want)
	}
	if got, want := gatewayGrantNamespaces(gateway), []string{"certs"}; !slices.Equal(got, want) {
		t.Errorf("namespaces referred into = %v, want %v", got, want)
	}
}

func TestGatewayClassIndex(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{Spec: gatewayv1.GatewaySpec{GatewayClassName: "praxis"}}
	if got, want := gatewayClassKeys(asRaw(t, gateway)), []string{"praxis"}; !slices.Equal(got, want) {
		t.Errorf("class = %v, want %v", got, want)
	}
	if got := gatewayClassKeys(&corev1.Service{}); got != nil {
		t.Errorf("class of another kind = %v", got)
	}
}

func TestGatewayPolicyIndex(t *testing.T) {
	t.Parallel()

	gateway := asRaw(t, testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Listeners = append(gateway.Spec.Listeners,
			gatewayv1.Listener{Name: "other", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
			gatewayv1.Listener{Name: "open", Port: 8082, Protocol: gatewayv1.HTTPProtocolType})
	}))
	policyFilters(t, "limits", "keys", "limits")(gateway.Object)
	setField(t, gateway.Object, "spec.listeners[1].filters", map[string]any{"requests": []any{
		map[string]any{"type": "ExtensionRef", "extensionRef": map[string]any{"group": "example.com", "kind": "Policy", "name": "theirs"}},
		map[string]any{"type": "ExtensionRef", "extensionRef": map[string]any{"group": praxisv1alpha1.Group, "kind": "Proxy", "name": "edge"}},
		map[string]any{"type": "ExtensionRef", "extensionRef": map[string]any{"group": praxisv1alpha1.Group, "kind": praxisv1alpha1.PolicyKind, "name": "audit"}},
		map[string]any{"type": "ExternalAuth", "externalAuth": map[string]any{"protocol": "HTTP"}},
	}})

	if got, want := gatewayPolicyKeys(gateway), []string{"audit", "keys", "limits"}; !slices.Equal(got, want) {
		t.Errorf("policies = %v, want %v", got, want)
	}
	if got := gatewayPolicyKeys(asRaw(t, testGateway())); len(got) != 0 {
		t.Errorf("policies of a gateway without request filters = %v", got)
	}
	// one that cannot be read names none, and is refused when it is reconciled
	unreadable := asRaw(t, testGateway())
	setField(t, unreadable.Object, "spec.listeners[0].filters", "on")
	if got := gatewayPolicyKeys(unreadable); got != nil {
		t.Errorf("policies of a gateway that cannot be read = %v", got)
	}
	if got := gatewayPolicyKeys(testGateway()); got != nil {
		t.Errorf("policies of a gateway that is not raw = %v", got)
	}
}

func TestOwnerGatewayIndex(t *testing.T) {
	t.Parallel()

	owned := func(owner metav1.OwnerReference) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: "edge-praxis", Namespace: "infra", OwnerReferences: []metav1.OwnerReference{owner},
		}}
	}
	controller := true

	tests := []struct {
		name  string
		owner metav1.OwnerReference
		want  []string
	}{
		{
			name:  "controlled by a gateway",
			owner: metav1.OwnerReference{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Name: "edge", Controller: &controller},
			want:  []string{"edge"},
		},
		{
			name:  "controlled by a gateway of an older version",
			owner: metav1.OwnerReference{APIVersion: "gateway.networking.k8s.io/v1beta1", Kind: "Gateway", Name: "edge", Controller: &controller},
			want:  []string{"edge"},
		},
		{
			name:  "owned by a gateway that does not control it",
			owner: metav1.OwnerReference{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Name: "edge"},
		},
		{
			name:  "controlled by a proxy",
			owner: metav1.OwnerReference{APIVersion: "praxis.io/v1alpha1", Kind: "Proxy", Name: "edge", Controller: &controller},
		},
		{
			name:  "controlled by a gateway of another group",
			owner: metav1.OwnerReference{APIVersion: "example.net/v1", Kind: "Gateway", Name: "edge", Controller: &controller},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := ownerGatewayKeys(owned(tt.owner)); !slices.Equal(got, tt.want) {
				t.Errorf("ownerGatewayKeys() = %v, want %v", got, tt.want)
			}
		})
	}

	if got := ownerGatewayKeys(&appsv1.Deployment{}); got != nil {
		t.Errorf("owner of an object without one = %v", got)
	}
}

func TestSliceServiceIndex(t *testing.T) {
	t.Parallel()

	endpoints := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name: "web-abcde", Labels: map[string]string{discoveryv1.LabelServiceName: "web"},
	}}
	if got, want := sliceServiceKeys(endpoints), []string{"web"}; !slices.Equal(got, want) {
		t.Errorf("service = %v, want %v", got, want)
	}
	if got := sliceServiceKeys(&discoveryv1.EndpointSlice{}); got != nil {
		t.Errorf("service of a slice without the label = %v", got)
	}
}
