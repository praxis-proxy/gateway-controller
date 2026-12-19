package attach

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// The names the conformance suite uses.
const (
	testController = "example.com/gateway-controller"

	infraNS = "gateway-conformance-infra"
	appNS   = "gateway-conformance-app-backend"
	webNS   = "gateway-conformance-web-backend"

	gatewayGeneration = 3
	routeGeneration   = 7

	// the suite's certificate Secrets
	infraCertificate = "tls-validity-checks-certificate"
	webCertificate   = "certificate"
)

var epoch = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// cluster is the objects a reconciler would find.
type cluster struct {
	gateways       []*gatewayv1.Gateway
	routes         []*gatewayv1.HTTPRoute
	namespaces     []*corev1.Namespace
	grants         []*gatewayv1.ReferenceGrant
	services       []*corev1.Service
	endpointSlices []*discoveryv1.EndpointSlice
	secrets        []*corev1.Secret
	policies       []*praxisv1alpha1.Policy
}

// add creates objects, or replaces those of the same kind and name. Routes
// are stamped a second apart in the order they are first added, as the
// suite applies manifests.
func (c *cluster) add(objects ...any) *cluster {
	for _, object := range objects {
		switch typed := object.(type) {
		case []any:
			c.add(typed...)
		case *gatewayv1.Gateway:
			c.gateways = replace(c.gateways, typed)
		case *gatewayv1.HTTPRoute:
			typed.CreationTimestamp = metav1.NewTime(epoch.Add(time.Duration(len(c.routes)) * time.Second))
			if at := position(c.routes, typed); at >= 0 {
				typed.CreationTimestamp = c.routes[at].CreationTimestamp
			}
			c.routes = replace(c.routes, typed)
		case *corev1.Namespace:
			c.namespaces = replace(c.namespaces, typed)
		case *gatewayv1.ReferenceGrant:
			c.grants = replace(c.grants, typed)
		case *corev1.Service:
			c.services = replace(c.services, typed)
		case *discoveryv1.EndpointSlice:
			c.endpointSlices = replace(c.endpointSlices, typed)
		case *corev1.Secret:
			c.secrets = replace(c.secrets, typed)
		case *praxisv1alpha1.Policy:
			c.policies = replace(c.policies, typed)
		default:
			panic(fmt.Sprintf("cluster cannot hold a %T", object))
		}
	}
	return c
}

func position[Object metav1.Object](objects []Object, object Object) int {
	for at, existing := range objects {
		if existing.GetNamespace() == object.GetNamespace() && existing.GetName() == object.GetName() {
			return at
		}
	}
	return -1
}

func replace[Object metav1.Object](objects []Object, object Object) []Object {
	if at := position(objects, object); at >= 0 {
		objects[at] = object
		return objects
	}
	return append(objects, object)
}

// input gathers what a reconciler hands over for one Gateway: the routes
// that name it, and everything else there is.
func (c *cluster) input(name string) *Input {
	in := &Input{
		ControllerName:  testController,
		Namespaces:      c.namespaces,
		ReferenceGrants: c.grants,
		Services:        c.services,
		EndpointSlices:  c.endpointSlices,
		Secrets:         c.secrets,
		Policies:        c.policies,
	}
	for _, gateway := range c.gateways {
		if gateway.Name == name {
			in.Gateway = gateway
		}
	}
	if in.Gateway == nil {
		panic("cluster has no Gateway " + name)
	}

	for _, route := range c.routes {
		for _, ref := range route.Spec.ParentRefs {
			namespace := route.Namespace
			if ref.Namespace != nil {
				namespace = string(*ref.Namespace)
			}
			if string(ref.Name) == name && namespace == in.Gateway.Namespace {
				in.Routes = append(in.Routes, route)
				break
			}
		}
	}
	return in
}

// source names a rule of a route in the cluster as the intermediate form
// does.
func (c *cluster) source(namespace, name string, idx int) ir.RuleSource {
	for _, route := range c.routes {
		if route.Namespace == namespace && route.Name == name {
			return ir.RuleSource{Namespace: namespace, Name: name, Created: route.CreationTimestamp.Time, Index: idx}
		}
	}
	panic(fmt.Sprintf("cluster has no HTTPRoute %s/%s", namespace, name))
}

// conformanceBase transcribes what the suite's base/manifests.yaml leaves
// in the cluster, with the ready endpoints of its Deployments. The suite
// creates its certificate Secrets after the Gateways; suiteSecrets has them.
func conformanceBase() *cluster {
	infraHTTPS := certificateRef(infraCertificate, infraNS)
	return new(cluster).add(
		namespace(infraNS, "gateway-conformance", "infra"),
		namespace(appNS, "gateway-conformance", "backend"),
		namespace(webNS, "gateway-conformance", "backend"),

		gateway("same-namespace",
			listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromSame)),
		gateway("same-namespace-with-https-listener",
			listener("https", gatewayv1.HTTPSProtocolType, 443, gatewayv1.NamespacesFromSame, infraHTTPS),
			listener("https-with-hostname", gatewayv1.HTTPSProtocolType, 443,
				gatewayv1.Hostname("second-example.org"), gatewayv1.NamespacesFromSame, infraHTTPS),
			listener("https-with-wildcard-hostname", gatewayv1.HTTPSProtocolType, 443,
				gatewayv1.Hostname("*.wildcard.org"), gatewayv1.NamespacesFromSame, infraHTTPS),
			listener("https-with-hostname-matching-wildcard", gatewayv1.HTTPSProtocolType, 443,
				gatewayv1.Hostname("fourth-example.wildcard.org"), gatewayv1.NamespacesFromSame, infraHTTPS)),
		gateway("all-namespaces",
			listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromAll)),
		gateway("backend-namespaces",
			listener("http", gatewayv1.HTTPProtocolType, 80,
				&metav1.LabelSelector{MatchLabels: map[string]string{"gateway-conformance": "backend"}})),

		service(infraNS, "infra-backend-v1",
			corev1.ServicePort{Name: "first-port", Protocol: corev1.ProtocolTCP, Port: 8080},
			corev1.ServicePort{Name: "second-port", Protocol: corev1.ProtocolTCP, Port: 8081, AppProtocol: new("kubernetes.io/h2c")},
			corev1.ServicePort{Name: "third-port", Protocol: corev1.ProtocolTCP, Port: 8082, AppProtocol: new("kubernetes.io/ws")}),
		endpointSlice(infraNS, "infra-backend-v1", discoveryv1.AddressTypeIPv4, []discoveryv1.EndpointPort{
			endpointPort("first-port", 3000), endpointPort("second-port", 3001), endpointPort("third-port", 3000),
		}, infraV1...),
		simpleBackend(infraNS, "infra-backend-v2", infraV2...),
		simpleBackend(infraNS, "infra-backend-v3", infraV3...),
		simpleBackend(appNS, "app-backend-v1", appV1...),
		simpleBackend(appNS, "app-backend-v2", appV2...),
		simpleBackend(webNS, "web-backend", web...),
	)
}

// The pod addresses behind the base Services.
var (
	infraV1 = []string{"10.1.1.1", "10.1.1.2"}
	infraV2 = []string{"10.1.2.1", "10.1.2.2"}
	infraV3 = []string{"10.1.3.1"}
	appV1   = []string{"10.2.1.1"}
	appV2   = []string{"10.2.2.1"}
	web     = []string{"10.3.1.1"}
)

// suiteSecrets are the certificate Secrets the suite creates once the base
// manifests are applied.
func suiteSecrets() []any {
	return []any{tlsSecret(infraNS, infraCertificate), tlsSecret(webNS, webCertificate)}
}

// simpleBackend is a Service with one unnamed port 8080 onto 3000, and the
// slice the EndpointSlice controller writes for its ready pods.
func simpleBackend(namespace, name string, addresses ...string) []any {
	return []any{
		service(namespace, name, corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: 8080}),
		endpointSlice(namespace, name, discoveryv1.AddressTypeIPv4,
			[]discoveryv1.EndpointPort{endpointPort("", 3000)}, addresses...),
	}
}

func namespace(name string, labels ...string) *corev1.Namespace {
	// the apiserver labels every namespace with its name
	all := map[string]string{corev1.LabelMetadataName: name}
	for idx := 0; idx+1 < len(labels); idx += 2 {
		all[labels[idx]] = labels[idx+1]
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: all}}
}

func gateway(name string, listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: infraNS, Name: name, Generation: gatewayGeneration},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "praxis", Listeners: listeners},
	}
}

// listener takes a hostname, where routes may come from, the route kinds
// it names and its certificate references, each by its type.
func listener(name string, protocol gatewayv1.ProtocolType, port int32, parts ...any) gatewayv1.Listener {
	built := gatewayv1.Listener{Name: gatewayv1.SectionName(name), Protocol: protocol, Port: port}
	allowed := func() *gatewayv1.AllowedRoutes {
		if built.AllowedRoutes == nil {
			built.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{}}
		}
		return built.AllowedRoutes
	}

	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.Hostname:
			built.Hostname = &typed
		case gatewayv1.FromNamespaces:
			allowed().Namespaces.From = &typed
		case *metav1.LabelSelector:
			allowed().Namespaces.From = new(gatewayv1.NamespacesFromSelector)
			allowed().Namespaces.Selector = typed
		case gatewayv1.RouteGroupKind:
			allowed().Kinds = append(allowed().Kinds, typed)
		case gatewayv1.SecretObjectReference:
			if built.TLS == nil {
				// as the apiserver defaults it
				built.TLS = &gatewayv1.ListenerTLSConfig{Mode: new(gatewayv1.TLSModeTerminate)}
			}
			built.TLS.CertificateRefs = append(built.TLS.CertificateRefs, typed)
		default:
			panic(fmt.Sprintf("listener cannot take a %T", part))
		}
	}
	return built
}

// routeKind is a kind in allowedRoutes, without a group as the manifests
// give it.
func routeKind(kind string) gatewayv1.RouteGroupKind {
	return gatewayv1.RouteGroupKind{Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: gatewayv1.Kind(kind)}
}

// certificateRef is a reference as the manifests write it: group and kind
// given, namespace given when not empty.
func certificateRef(name, namespace string) gatewayv1.SecretObjectReference {
	ref := gatewayv1.SecretObjectReference{
		Group: new(gatewayv1.Group("")),
		Kind:  new(gatewayv1.Kind("Secret")),
		Name:  gatewayv1.ObjectName(name),
	}
	if namespace != "" {
		ref.Namespace = new(gatewayv1.Namespace(namespace))
	}
	return ref
}

// route takes its parentRefs, hostnames and rules, each by its type.
func route(namespace, name string, parts ...any) *gatewayv1.HTTPRoute {
	built := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Generation: routeGeneration},
	}
	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.ParentReference:
			built.Spec.ParentRefs = append(built.Spec.ParentRefs, typed)
		case gatewayv1.Hostname:
			built.Spec.Hostnames = append(built.Spec.Hostnames, typed)
		case gatewayv1.HTTPRouteRule:
			built.Spec.Rules = append(built.Spec.Rules, typed)
		default:
			panic(fmt.Sprintf("route cannot take a %T", part))
		}
	}
	return built
}

// parent is a parentRef as the apiserver stores it, with the defaults for
// group and kind, and takes a namespace, a section name and a port by
// type.
func parent(name string, parts ...any) gatewayv1.ParentReference {
	ref := gatewayv1.ParentReference{
		Group: new(gatewayv1.Group(gatewayv1.GroupName)),
		Kind:  new(gatewayv1.Kind("Gateway")),
		Name:  gatewayv1.ObjectName(name),
	}
	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.Namespace:
			ref.Namespace = &typed
		case gatewayv1.SectionName:
			ref.SectionName = &typed
		case int32:
			ref.Port = &typed
		default:
			panic(fmt.Sprintf("parent cannot take a %T", part))
		}
	}
	return ref
}

// rule takes its matches, filters and backendRefs, each by its type.
func rule(parts ...any) gatewayv1.HTTPRouteRule {
	var built gatewayv1.HTTPRouteRule
	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.HTTPRouteMatch:
			built.Matches = append(built.Matches, typed)
		case gatewayv1.HTTPRouteFilter:
			built.Filters = append(built.Filters, typed)
		case gatewayv1.HTTPBackendRef:
			built.BackendRefs = append(built.BackendRefs, typed)
		case *gatewayv1.HTTPRouteTimeouts:
			built.Timeouts = typed
		default:
			panic(fmt.Sprintf("rule cannot take a %T", part))
		}
	}
	return built
}

// match takes a path match, header matches, query parameter matches and a
// method, each by its type.
func match(parts ...any) gatewayv1.HTTPRouteMatch {
	var built gatewayv1.HTTPRouteMatch
	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.HTTPPathMatch:
			built.Path = &typed
		case gatewayv1.HTTPHeaderMatch:
			built.Headers = append(built.Headers, typed)
		case gatewayv1.HTTPQueryParamMatch:
			built.QueryParams = append(built.QueryParams, typed)
		case gatewayv1.HTTPMethod:
			built.Method = &typed
		default:
			panic(fmt.Sprintf("match cannot take a %T", part))
		}
	}
	return built
}

func exact(path string) gatewayv1.HTTPPathMatch {
	return gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchExact), Value: &path}
}

func prefix(path string) gatewayv1.HTTPPathMatch {
	return gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchPathPrefix), Value: &path}
}

func header(name, value string) gatewayv1.HTTPHeaderMatch {
	return gatewayv1.HTTPHeaderMatch{Name: gatewayv1.HTTPHeaderName(name), Value: value}
}

// weight is a backendRef's weight.
type weight int32

// backend takes a namespace, a weight, and a group and kind, each by its
// type.
func backend(name string, port int32, parts ...any) gatewayv1.HTTPBackendRef {
	var built gatewayv1.HTTPBackendRef
	built.Name = gatewayv1.ObjectName(name)
	built.Port = &port
	for _, part := range parts {
		switch typed := part.(type) {
		case gatewayv1.Namespace:
			built.Namespace = &typed
		case weight:
			built.Weight = new(int32(typed))
		case gatewayv1.Group:
			built.Group = &typed
		case gatewayv1.Kind:
			built.Kind = &typed
		case gatewayv1.HTTPRouteFilter:
			built.Filters = append(built.Filters, typed)
		default:
			panic(fmt.Sprintf("backend cannot take a %T", part))
		}
	}
	return built
}

// grant lets one kind in one namespace refer to objects in another.
func grant(namespace, name string, from gatewayv1.ReferenceGrantFrom, to gatewayv1.ReferenceGrantTo) *gatewayv1.ReferenceGrant {
	return &gatewayv1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayv1.ReferenceGrantSpec{
			From: []gatewayv1.ReferenceGrantFrom{from},
			To:   []gatewayv1.ReferenceGrantTo{to},
		},
	}
}

func grantFrom(group, kind, namespace string) gatewayv1.ReferenceGrantFrom {
	return gatewayv1.ReferenceGrantFrom{
		Group: gatewayv1.Group(group), Kind: gatewayv1.Kind(kind), Namespace: gatewayv1.Namespace(namespace),
	}
}

// grantTo names one object, or every object of the kind when name is empty.
func grantTo(group, kind, name string) gatewayv1.ReferenceGrantTo {
	to := gatewayv1.ReferenceGrantTo{Group: gatewayv1.Group(group), Kind: gatewayv1.Kind(kind)}
	if name != "" {
		to.Name = new(gatewayv1.ObjectName(name))
	}
	return to
}

func service(namespace, name string, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app": name},
			Ports:    ports,
		},
	}
}

func endpointPort(name string, port int32) discoveryv1.EndpointPort {
	return discoveryv1.EndpointPort{Name: &name, Port: &port, Protocol: new(corev1.ProtocolTCP)}
}

// endpointSlice is a slice as the EndpointSlice controller writes one for
// ready pods.
func endpointSlice(
	namespace, service string, family discoveryv1.AddressType, ports []discoveryv1.EndpointPort, addresses ...string,
) *discoveryv1.EndpointSlice {
	built := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      fmt.Sprintf("%s-%s", service, strings.ToLower(string(family))),
			Labels:    map[string]string{discoveryv1.LabelServiceName: service},
		},
		AddressType: family,
		Ports:       ports,
	}
	for _, address := range addresses {
		built.Endpoints = append(built.Endpoints, discoveryv1.Endpoint{
			Addresses: []string{address},
			Conditions: discoveryv1.EndpointConditions{
				Ready: new(true), Serving: new(true), Terminating: new(false),
			},
		})
	}
	return built
}

// pemPair is a certificate and its key, in PEM.
type pemPair struct {
	certificate []byte
	key         []byte
}

// suiteCertificate makes a certificate as the suite's
// MustCreateSelfSignedCertSecret does, once, since an RSA key is slow to
// make.
var suiteCertificate = sync.OnceValue(func() pemPair {
	const rsaBits = 2048
	key, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "default", Organization: []string{"Acme Co"}},
		DNSNames:              []string{"*", "*.org", "*.wildcard.org"},
		NotBefore:             epoch,
		NotAfter:              epoch.AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	var encoded, encodedKey bytes.Buffer
	if err := pem.Encode(&encoded, &pem.Block{Type: "CERTIFICATE", Bytes: certificate}); err != nil {
		panic(err)
	}
	if err := pem.Encode(&encodedKey, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}); err != nil {
		panic(err)
	}
	return pemPair{certificate: encoded.Bytes(), key: encodedKey.Bytes()}
})

// tlsSecret is a certificate Secret as the suite creates them.
func tlsSecret(namespace, name string) *corev1.Secret {
	pair := suiteCertificate()
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: pair.certificate, corev1.TLSPrivateKeyKey: pair.key},
	}
}
