package gatewayapi

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
)

// listenerFilters is a request filter of Gateway API v1.7.0 that the layer
// does not run: an auth server every request on the listener has to pass.
func listenerFilters(t *testing.T) func(obj map[string]any) {
	return func(obj map[string]any) {
		setField(t, obj, "spec.listeners[0].filters", map[string]any{"requests": []any{map[string]any{
			"type": "ExternalAuth",
			"externalAuth": map[string]any{
				"protocol":   "HTTP",
				"backendRef": map[string]any{"name": "auth", "port": int64(8080)},
			},
		}}})
	}
}

// policyFilters has every request to the gateway's first listener pass the
// named policies, as gateway api v1.7.0 writes it.
func policyFilters(t *testing.T, names ...string) func(obj map[string]any) {
	return func(obj map[string]any) {
		requests := make([]any, 0, len(names))
		for _, name := range names {
			requests = append(requests, map[string]any{
				"type":         "ExtensionRef",
				"extensionRef": map[string]any{"group": praxisv1alpha1.Group, "kind": praxisv1alpha1.PolicyKind, "name": name},
			})
		}
		setField(t, obj, "spec.listeners[0].filters", map[string]any{"requests": requests})
	}
}

// connectionFilters is a field no gateway api has yet, which the one that
// defines request filters says may come: what every connection to the
// listener has to pass.
func connectionFilters(t *testing.T) func(obj map[string]any) {
	return func(obj map[string]any) {
		setField(t, obj, "spec.listeners[0].filters", map[string]any{"connection": []any{map[string]any{
			"type":         "ExtensionRef",
			"extensionRef": map[string]any{"group": praxisv1alpha1.Group, "kind": praxisv1alpha1.PolicyKind, "name": "keys"},
		}}})
	}
}

func TestDecodeGateway(t *testing.T) {
	t.Parallel()

	t.Run("reads the listeners' request filters, by listener name", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		policyFilters(t, "keys", "limits")(obj.Object)
		before := obj.DeepCopy()

		gateway, filters, unknown, err := decodeGateway(obj)
		if err != nil || len(unknown) != 0 {
			t.Fatalf("decodeGateway() = %v, %v, want nothing unknown", unknown, err)
		}
		if len(gateway.Spec.Listeners) != 1 || gateway.Spec.Listeners[0].Name != "http" {
			t.Errorf("listeners = %+v, want the test gateway's", gateway.Spec.Listeners)
		}
		names := make([]string, 0, len(filters["http"]))
		for _, filter := range filters["http"] {
			if filter.Type != "ExtensionRef" || filter.ExtensionRef == nil || filter.ExternalAuth != nil ||
				filter.ExtensionRef.Group != praxisv1alpha1.Group || filter.ExtensionRef.Kind != praxisv1alpha1.PolicyKind {
				t.Fatalf("filter %+v, want a reference to a Policy", filter)
			}
			names = append(names, string(filter.ExtensionRef.Name))
		}
		if want := []string{"keys", "limits"}; len(filters) != 1 || !slices.Equal(names, want) {
			t.Errorf("filters = %v, want %v on listener http alone", filters, want)
		}
		// the object is the cache's
		if !reflect.DeepEqual(before.Object, obj.Object) {
			t.Error("decodeGateway() changed the object it read")
		}
	})

	t.Run("a gateway without them has none", func(t *testing.T) {
		t.Parallel()

		for name, extend := range map[string]func(obj map[string]any){
			"unset": func(map[string]any) {},
			"null":  func(obj map[string]any) { setField(t, obj, "spec.listeners[0].filters", nil) },
		} {
			obj := asRaw(t, testGateway())
			extend(obj.Object)
			if _, filters, unknown, err := decodeGateway(obj); err != nil || len(unknown) != 0 || len(filters) != 0 {
				t.Errorf("%s: decodeGateway() = %v, %v, %v, want no filters and nothing unknown", name, filters, unknown, err)
			}
		}
	})

	t.Run("an empty list is a listener that asks for none", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		policyFilters(t)(obj.Object)
		_, filters, unknown, err := decodeGateway(obj)
		if err != nil || len(unknown) != 0 {
			t.Fatalf("decodeGateway() = %v, %v, want nothing unknown", unknown, err)
		}
		if held, set := filters["http"]; !set || len(held) != 0 {
			t.Errorf("filters = %v, want listener http with none", filters)
		}
	})

}

func TestDecodeGatewayUnknownFilters(t *testing.T) {
	t.Parallel()

	t.Run("lists what it does not know of them with the gateway's other fields", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		policyFilters(t, "keys")(obj.Object)
		setField(t, obj.Object, "spec.extension", "on")
		setField(t, obj.Object, "spec.listeners[0].filters.connection", []any{})
		setField(t, obj.Object, "spec.listeners[0].filters.requests[0].extensionRef.namespace", "elsewhere")

		_, _, unknown, err := decodeGateway(obj)
		if err != nil {
			t.Fatalf("decodeGateway() error = %v", err)
		}
		want := []string{
			"spec.extension",
			"spec.listeners[0].filters.connection",
			"spec.listeners[0].filters.requests[0].extensionRef.namespace",
		}
		slices.Sort(unknown)
		if !slices.Equal(unknown, want) {
			t.Errorf("unknown = %v, want %v", unknown, want)
		}
	})

	t.Run("does not read what an ExternalAuth filter holds", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		listenerFilters(t)(obj.Object)
		setField(t, obj.Object, "spec.listeners[0].filters.requests[0].externalAuth.later", "on")

		_, filters, unknown, err := decodeGateway(obj)
		if err != nil || len(unknown) != 0 {
			t.Fatalf("decodeGateway() = %v, %v, want nothing unknown", unknown, err)
		}
		if held := filters["http"]; len(held) != 1 || held[0].Type != "ExternalAuth" || held[0].ExtensionRef != nil {
			t.Errorf("filters = %+v, want one ExternalAuth filter", held)
		}
	})

	// the gateway is then refused, which a read that failed would not do
	t.Run("lists filters its type cannot hold as a field it does not know", func(t *testing.T) {
		t.Parallel()

		for _, value := range []any{"on", []any{"keys"}, map[string]any{"requests": "keys"}} {
			obj := asRaw(t, testGateway())
			setField(t, obj.Object, "spec.listeners[0].filters", value)
			_, filters, unknown, err := decodeGateway(obj)
			if err != nil || len(filters) != 0 || !slices.Equal(unknown, []string{"spec.listeners[0].filters"}) {
				t.Errorf("decodeGateway() of filters %v = %v, %v, %v, want the field unknown and no filters",
					value, filters, unknown, err)
			}
		}
	})
}

func TestDecode(t *testing.T) {
	t.Parallel()

	t.Run("knows every field of an object its types cover", func(t *testing.T) {
		t.Parallel()

		gateway, unknown, err := decode[gatewayv1.Gateway](asRaw(t, testGateway()))
		if err != nil || len(unknown) != 0 {
			t.Fatalf("decode() = %v, %v, want no unknown fields", unknown, err)
		}
		if gateway.Name != testGatewayKey.Name || len(gateway.Spec.Listeners) != 1 {
			t.Errorf("decoded %+v, want the test gateway", gateway)
		}
	})

	t.Run("lists the fields its types do not know, by path", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		listenerFilters(t)(obj.Object)
		setField(t, obj.Object, "spec.extension", "on")

		gateway, unknown, err := decode[gatewayv1.Gateway](obj)
		if err != nil {
			t.Fatalf("decode() error = %v", err)
		}
		if want := []string{"spec.extension", "spec.listeners[0].filters"}; !slices.Equal(unknown, want) {
			t.Errorf("unknown = %v, want %v", unknown, want)
		}
		// the rest is still read, for the status that refuses it
		if len(gateway.Spec.Listeners) != 1 || gateway.Spec.Listeners[0].Name != "http" {
			t.Errorf("listeners = %+v, want the test gateway's", gateway.Spec.Listeners)
		}
	})

	t.Run("leaves out what status and metadata carry", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		setField(t, obj.Object, "status.extension", "on")
		setField(t, obj.Object, "status.conditions[0].extension", "on")
		setField(t, obj.Object, "metadata.extension", "on")

		if _, unknown, err := decode[gatewayv1.Gateway](obj); err != nil || len(unknown) != 0 {
			t.Errorf("decode() = %v, %v, want nothing unknown counted", unknown, err)
		}
	})

	t.Run("fails on a value its type cannot hold", func(t *testing.T) {
		t.Parallel()

		obj := asRaw(t, testGateway())
		setField(t, obj.Object, "spec.listeners", "http")

		if _, _, err := decode[gatewayv1.Gateway](obj); err == nil {
			t.Error("decode() of listeners that are not a list succeeded")
		}
	})
}

func TestUnder(t *testing.T) {
	t.Parallel()

	for field, want := range map[string]bool{
		"status": true, "status.parents": true, "status[0]": true,
		"statuses": false, "spec.status": false, "spec": false,
	} {
		if got := under(field, "status"); got != want {
			t.Errorf("under(%q, status) = %t, want %t", field, got, want)
		}
	}
}

func TestNotUnderstood(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		unknown []string
		want    string
	}{
		{[]string{"spec.a"}, "spec.a is a field the controller does not understand, so it does not act on this Gateway"},
		{[]string{"spec.a", "spec.b"}, "spec.a and spec.b are fields the controller does not understand, so it does not act on this Gateway"},
		{[]string{"spec.a", "spec.b", "spec.c"}, "spec.a, spec.b and spec.c are fields the controller does not understand, " +
			"so it does not act on this Gateway"},
	} {
		if got := notUnderstood(kindGateway, tt.unknown); got != tt.want {
			t.Errorf("notUnderstood(%v) = %q, want %q", tt.unknown, got, tt.want)
		}
	}
}

// a gateway served by a newer CRD, with a field that guards every request, is
// not served at all rather than served without the guard
func TestReconcileRefusesAGatewayWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	newer := false
	c := workloadClient(t, servedNewer(gatewayKind, testGatewayKey, func(obj map[string]any) {
		if newer {
			connectionFilters(t)(obj)
		}
	}), testGateway(), testRoute(testRouteName, parentRef("edge")))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)
	if got := published(t, c); len(got) != 4 {
		t.Fatalf("published %d objects, want the gateway served first", len(got))
	}

	newer = true
	tr.input = nil
	mustReconcileGateway(t, c, tr)

	if tr.input != nil {
		t.Error("attached a gateway with a field the controller does not know")
	}
	if got := published(t, c); len(got) != 0 {
		t.Errorf("%d published objects outlived the field", len(got))
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v for a gateway that is not served", parents)
	}
	gateway := storedGateway(t, c)
	accepted := requireCondition(t, gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionFalse, string(gatewayv1.GatewayReasonInvalid), 1)
	if want := "spec.listeners[0].filters.connection is a field the controller does not understand, " +
		"so it does not act on this Gateway"; accepted.Message != want {
		t.Errorf("message = %q, want %q", accepted.Message, want)
	}
	requireProgrammed(t, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid, gatewayv1.ListenerReasonInvalid)

	// without the field it is served again
	newer = false
	mustReconcileGateway(t, c, tr)
	if got := published(t, c); len(got) != 4 {
		t.Errorf("published %d objects once the field is gone, want 4", len(got))
	}
	requireCondition(t, storedGateway(t, c).Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.GatewayReasonAccepted), 1)
}

func TestReconcileRefusesTheGatewaysOfAClassWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, servedNewer(gatewayClassKind, types.NamespacedName{Name: "praxis"}, func(obj map[string]any) {
		setField(t, obj, "spec.extension", "on")
	}), testGateway())
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	if tr.input != nil {
		t.Error("attached a gateway of a class with a field the controller does not know")
	}
	if got := published(t, c); len(got) != 0 {
		t.Errorf("published %d objects for a gateway of a refused class", len(got))
	}
	accepted := requireCondition(t, storedGateway(t, c).Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionFalse, string(gatewayv1.GatewayReasonInvalid), 1)
	if want := `GatewayClass "praxis" is not accepted: spec.extension is a field the controller does not understand`; !strings.Contains(accepted.Message, want) {
		t.Errorf("message = %q, want %s", accepted.Message, want)
	}
}

// a route with a field the controller does not know is not attached, and says
// so on its parent, while the gateway goes on serving the others
func TestReconcileRefusesARouteWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	sticky := testRoute("sticky", parentRef("edge"), parentRef("elsewhere"))
	sticky.Generation = 3
	sticky.Spec.Rules = []gatewayv1.HTTPRouteRule{{}}
	newer := true
	c := workloadClient(t, servedNewer(httpRouteKind, routeKey("sticky"), func(obj map[string]any) {
		if newer {
			setField(t, obj, "spec.rules[0].sessionPersistence", map[string]any{
				"cookie": map[string]any{"lifetimeType": "Session"},
			})
		}
	}), testGateway(), testRoute(testRouteName, parentRef("edge")), sticky)
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	if got := attachedRoutes(tr.input); !slices.Equal(got, []string{testRouteName}) {
		t.Errorf("attached %v, want only %s", got, testRouteName)
	}
	requireCondition(t, storedGateway(t, c).Status.Conditions, string(gatewayv1.GatewayConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.GatewayReasonAccepted), 1)
	requireCondition(t, storedRoute(t, c).Status.Parents[0].Conditions, string(gatewayv1.RouteConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted), 1)

	// one entry, for the parentRef that names this gateway
	parents := stored(t, c, &gatewayv1.HTTPRoute{}, routeKey("sticky")).Status.Parents
	if len(parents) != 1 || parents[0].ParentRef.Name != "edge" || parents[0].ControllerName != ControllerName {
		t.Fatalf("parents = %+v, want this controller's for edge alone", parents)
	}
	accepted := requireCondition(t, parents[0].Conditions, string(gatewayv1.RouteConditionAccepted),
		metav1.ConditionFalse, string(gatewayv1.RouteReasonUnsupportedValue), 3)
	if want := "spec.rules[0].sessionPersistence.cookie is a field the controller does not understand, " +
		"so it does not act on this HTTPRoute"; accepted.Message != want {
		t.Errorf("message = %q, want %q", accepted.Message, want)
	}

	// without the field it is attached
	newer = false
	mustReconcileGateway(t, c, tr)
	if got := attachedRoutes(tr.input); !slices.Equal(got, []string{testRouteName, "sticky"}) {
		t.Errorf("attached %v once the field is gone, want both routes", got)
	}
	parents = stored(t, c, &gatewayv1.HTTPRoute{}, routeKey("sticky")).Status.Parents
	requireCondition(t, parents[0].Conditions, string(gatewayv1.RouteConditionAccepted),
		metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted), 3)
}

func attachedRoutes(input *attach.Input) []string {
	names := make([]string, 0, len(input.Routes))
	for _, route := range input.Routes {
		names = append(names, route.Name)
	}
	return names
}

// a grant with a field the controller does not know grants nothing
func TestReconcileGrantsNothingByAGrantWithFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()

	grant := func(name string) *gatewayv1.ReferenceGrant {
		return &gatewayv1.ReferenceGrant{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "backends"},
			Spec: gatewayv1.ReferenceGrantSpec{
				From: []gatewayv1.ReferenceGrantFrom{{
					Group: gatewayv1.GroupName, Kind: kindHTTPRoute, Namespace: testNamespace,
				}},
				To: []gatewayv1.ReferenceGrantTo{{Kind: kindService}},
			},
		}
	}
	route := testRoute(testRouteName, parentRef("edge"))
	route.Spec.Rules = []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{
		BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
			Name: "api", Namespace: new(gatewayv1.Namespace("backends")),
		}},
	}}}}
	c := workloadClient(t, servedNewer(referenceGrantKind, types.NamespacedName{Namespace: "backends", Name: "newer"},
		func(obj map[string]any) {
			setField(t, obj, "spec.to[0].extension", "on")
		}), testGateway(), route, grant("plain"), grant("newer"))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	names := make([]string, 0, len(tr.input.ReferenceGrants))
	for _, granted := range tr.input.ReferenceGrants {
		names = append(names, granted.Name)
	}
	if !slices.Equal(names, []string{"plain"}) {
		t.Errorf("grants attach was given = %v, want only plain", names)
	}
}

// the request filters come off the raw gateway, and of the policies they
// name attach is given those beside the gateway that exist
func TestReconcileReadsRequestFiltersAndTheirPolicies(t *testing.T) {
	t.Parallel()

	policy := func(namespace, name string) *praxisv1alpha1.Policy {
		return &praxisv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       praxisv1alpha1.PolicySpec{Document: "version: \"1\"\n"},
		}
	}
	c := workloadClient(t, servedNewer(gatewayKind, testGatewayKey, policyFilters(t, "limits", "keys", "gone")),
		testGateway(), testRoute(testRouteName, parentRef("edge")),
		policy(testNamespace, "keys"), policy(testNamespace, "limits"), policy(testNamespace, "unnamed"),
		policy("apps", "gone"))
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	asked := make([]string, 0, len(tr.input.ListenerFilters["http"]))
	for _, filter := range tr.input.ListenerFilters["http"] {
		asked = append(asked, string(filter.ExtensionRef.Name))
	}
	if want := []string{"limits", "keys", "gone"}; len(tr.input.ListenerFilters) != 1 || !slices.Equal(asked, want) {
		t.Errorf("request filters = %v, want %v on listener http", tr.input.ListenerFilters, want)
	}
	found := make([]string, 0, len(tr.input.Policies))
	for _, given := range tr.input.Policies {
		found = append(found, given.Namespace+"/"+given.Name)
	}
	if want := []string{testNamespace + "/keys", testNamespace + "/limits"}; !slices.Equal(found, want) {
		t.Errorf("policies = %v, want %v", found, want)
	}
}

// a gateway that asks for no request filters is read as before
func TestReconcileReadsNoPoliciesWithoutRequestFilters(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")),
		&praxisv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "keys"}})
	tr := &translation{}
	mustReconcileGateway(t, c, tr)

	if len(tr.input.ListenerFilters) != 0 || len(tr.input.Policies) != 0 {
		t.Errorf("request filters %v and policies %v, want none", tr.input.ListenerFilters, tr.input.Policies)
	}
}
