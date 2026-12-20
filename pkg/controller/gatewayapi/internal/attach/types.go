// Package attach decides what a Gateway serves: which listeners are valid,
// which routes attach to them and what each reference resolves to. It reads
// only what it is given and writes nothing.
package attach

import (
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// Input is one Gateway and everything its attachment reads.
type Input struct {
	// ControllerName is written to every route parent status.
	ControllerName string
	Gateway        *gatewayv1.Gateway
	// Routes are the HTTPRoutes with a parentRef that names the Gateway.
	Routes []*gatewayv1.HTTPRoute
	// Namespaces are the namespaces of the Gateway and of Routes.
	Namespaces []*corev1.Namespace
	// ReferenceGrants are the grants in every namespace a route or a
	// listener refers into.
	ReferenceGrants []*gatewayv1.ReferenceGrant
	// Services, EndpointSlices and Secrets are the referenced objects that
	// exist. A reference to one that is absent here does not resolve.
	Services       []*corev1.Service
	EndpointSlices []*discoveryv1.EndpointSlice
	Secrets        []*corev1.Secret
	// ListenerFilters are the request filters of the Gateway's listeners, by
	// listener name. Gateway API v1.7.0 defines the field and the Gateway
	// type here predates it, so the caller reads it.
	ListenerFilters map[gatewayv1.SectionName][]ListenerFilter
	// Policies are the Policies in the Gateway's namespace that exist.
	Policies []*praxisv1alpha1.Policy
	// PolicyProblems says, by name, why a Policy that exists cannot be run
	// for the Gateway: its document does not render, or a file it reads is
	// not there. A Policy without an entry can be.
	PolicyProblems map[string]string
}

// ListenerFilter is one request filter of a listener: every request the
// listener takes passes it before it is routed.
type ListenerFilter struct {
	Type string `json:"type"`
	// ExternalAuth is kept unread: no listener with one is served.
	ExternalAuth map[string]any                  `json:"externalAuth,omitempty"`
	ExtensionRef *gatewayv1.LocalObjectReference `json:"extensionRef,omitempty"`
}

// Output is what to serve and what to report.
type Output struct {
	// Gateway has no ports when no listener serves.
	Gateway *ir.Gateway
	// Conditions holds the Gateway's Accepted condition. Programmed is the
	// caller's, since it depends on publishing.
	Conditions []metav1.Condition
	// Listeners has one status per spec listener, in spec order, without a
	// Programmed condition.
	Listeners []gatewayv1.ListenerStatus
	// Routes has one entry per input route, in input order.
	Routes []RouteStatus

	// what the route statuses and attached route counts were derived from
	plan *plan
}

// RouteStatus is what one route reports about this Gateway.
type RouteStatus struct {
	Namespace string
	Name      string
	// Parents has one status per parentRef that names the Gateway.
	Parents []gatewayv1.RouteParentStatus
}
