// Package ir is the form a Gateway takes between Gateway API resources and
// Praxis configuration: what it serves once routes are attached and
// references resolved, with nothing specific to Praxis in it.
package ir

import "time"

// Gateway is what one Gateway serves.
type Gateway struct {
	// Ports are the serving ports in ascending order.
	Ports []Port
}

// Port merges the valid listeners that share a port number.
type Port struct {
	// Number is the listener port, which is also the Service port.
	Number int32
	// Protocol is shared by every listener on the port.
	Protocol Protocol
	// Policies name the Policies, in the Gateway's namespace, that every
	// request to the port passes in order before it is routed. Every
	// listener on the port asks for the same ones.
	Policies []string
	// Listeners are in Gateway spec order and never empty.
	Listeners []Listener
	// Withheld are the listeners of the port that ask for request filters
	// and are not served, in Gateway spec order.
	Withheld []Withheld
}

// Withheld is a listener that is not served although it asks for request
// filters. Requests for its hostname are answered 404 rather than taken by
// a less specific listener on the port, which would serve them without the
// filters.
type Withheld struct {
	Name string
	// Hostname is empty when the listener matches any host.
	Hostname string
}

// Protocol is the protocol a port serves.
type Protocol string

const (
	ProtocolHTTP  Protocol = "HTTP"
	ProtocolHTTPS Protocol = "HTTPS"
)

// Listener is one valid Gateway listener.
type Listener struct {
	Name string
	// Hostname is empty when the listener matches any host.
	Hostname string
	// Certificate is set on HTTPS listeners and nowhere else.
	Certificate *SecretRef
	// Rules belong to the routes attached to this listener.
	Rules []Rule
}

// SecretRef names a kubernetes.io/tls Secret the Gateway may use.
type SecretRef struct {
	Namespace string
	Name      string
}

// Rule is one HTTPRoute rule as attached to one listener.
type Rule struct {
	Source RuleSource
	// Hostnames are the effective hostnames on this listener and are never
	// empty. An empty string matches any host.
	Hostnames []string
	// Matches are ORed and never empty.
	Matches []Match
	// Filters keep the order the route gives them.
	Filters []Filter
	Backend Backend
}

// RuleSource identifies a rule and carries what precedence between rules needs.
type RuleSource struct {
	Namespace string
	Name      string
	// Created is the route's creation time.
	Created time.Time
	// Index is the rule's position in the route.
	Index int
}

// Match is one HTTPRouteMatch. Its parts are ANDed.
type Match struct {
	Path PathMatch
	// Method is upper case, or empty when any method matches.
	Method string
	// Headers are exact matches. Names are lower case and unique.
	Headers []HeaderMatch
}

// PathMatchType says how a path is compared.
type PathMatchType string

const (
	PathExact  PathMatchType = "Exact"
	PathPrefix PathMatchType = "PathPrefix"
)

// PathMatch compares the request path. A prefix matches whole segments.
type PathMatch struct {
	Type  PathMatchType
	Value string
}

// HeaderMatch requires a request header to have exactly this value.
type HeaderMatch struct {
	Name  string
	Value string
}

// Filter is one HTTPRoute filter. Exactly one field is set.
type Filter struct {
	RequestHeaders  *HeaderModifier
	ResponseHeaders *HeaderModifier
	Redirect        *Redirect
	Rewrite         *Rewrite
}

// HeaderModifier sets, adds and removes headers.
type HeaderModifier struct {
	Set    []Header
	Add    []Header
	Remove []string
}

// Header is a header name and value.
type Header struct {
	Name  string
	Value string
}

// Redirect answers with a redirect in place of forwarding.
type Redirect struct {
	// Scheme and Hostname are empty, and Port zero, where the request's own apply.
	Scheme   string
	Hostname string
	Port     int32
	Path     *PathModifier
	// StatusCode is the HTTP status of the redirect.
	StatusCode int
}

// Rewrite changes the request before it is forwarded.
type Rewrite struct {
	// Hostname is empty when the Host header is left alone.
	Hostname string
	Path     *PathModifier
}

// PathModifier replaces the whole path or the matched prefix. Exactly one field is set.
type PathModifier struct {
	ReplaceFullPath    *string
	ReplacePrefixMatch *string
}

// Backend is where a rule's requests go. A rule is answered in exactly one
// way: a Redirect filter redirects, else a non-zero Status is answered
// directly, else requests are forwarded to Groups.
type Backend struct {
	// Status is answered directly, with nothing forwarded, when not zero.
	Status int
	// Groups share requests in proportion to their weights.
	Groups []EndpointGroup
}

// EndpointGroup is the ready endpoints behind one backend reference.
type EndpointGroup struct {
	// Weight is positive. References with zero weight are left out.
	Weight int32
	// Endpoints are unique within the group and never empty.
	Endpoints []Endpoint
}

// Endpoint is one address a request can be forwarded to.
type Endpoint struct {
	// Address is an IPv4 or IPv6 literal.
	Address string
	Port    int32
}
