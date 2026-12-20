package compile

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	// maxMarkers caps the marker headers one route may require
	maxMarkers = 16
	// praxis allows this many filters in a chain
	maxChainFilters = 100

	// a privileged port moves up by the offset, then a band at a time while taken
	firstUnprivilegedPort = 1024
	privilegedPortOffset  = 8000

	filterHeaders        = "headers"
	filterRouter         = "router"
	filterLoadBalancer   = "load_balancer"
	filterStaticResponse = "static_response"
	filterRedirect       = "redirect"
	filterPathRewrite    = "path_rewrite"

	notFoundStatus = 404

	// clients cannot send headers under x-praxis-, and praxis strips them
	// before the upstream
	markerHeaderPrefix = "x-praxis-gw-pad-"
	markerHeaderValue  = "1"
	// a filter before the router sets this to the request's method, in lower case
	methodHeader = "x-praxis-gw-method"
)

// Compile turns what a Gateway serves into the configuration of its Praxis workload.
func Compile(gw *ir.Gateway, opts Options) (*Output, error) {
	return compile(gw, opts, maxMarkers)
}

func compile(gw *ir.Gateway, opts Options, markerLimit int) (*Output, error) {
	if gw == nil {
		return nil, errors.New("gateway is nil")
	}
	containerPorts, err := mapPorts(gw.Ports)
	if err != nil {
		return nil, err
	}
	out := &Output{}
	spec := &praxisv1alpha1.ProxySpec{Image: opts.Image}
	for at := range gw.Ports {
		port := &gw.Ports[at]
		listener := praxisv1alpha1.Listener{Name: "port-" + strconv.Itoa(int(port.Number)), Port: containerPorts[port.Number]}
		compiled, err := compilePort(port, listener.Name, markerLimit)
		if err != nil {
			return nil, fmt.Errorf("port %d: %w", port.Number, err)
		}
		out.Unserved = append(out.Unserved, compiled.unserved...)
		out.UnservedListeners = append(out.UnservedListeners, compiled.listeners...)
		if len(compiled.chains) == 0 {
			continue
		}
		for _, chain := range compiled.chains {
			listener.FilterChains = append(listener.FilterChains, chain.Name)
		}
		spec.Listeners = append(spec.Listeners, listener)
		spec.FilterChains = append(spec.FilterChains, compiled.chains...)
		if out.Listeners == nil {
			out.Listeners = map[string]ListenerExtras{}
		}
		out.Listeners[listener.Name] = ListenerExtras{ServicePort: port.Number, Certificates: compiled.certificates}
	}
	if len(spec.Listeners) > 0 {
		out.Spec = spec
	}
	return out, nil
}

// mapPorts keeps each privileged port in its own residue mod 1024, so two
// never collide and each one's place depends only on the unprivileged ports
func mapPorts(ports []ir.Port) (map[int32]int32, error) {
	taken := map[int32]bool{}
	for at, port := range ports {
		if port.Number < 1 || port.Number > maxPort {
			return nil, fmt.Errorf("port %d is out of range", port.Number)
		}
		if at > 0 && port.Number <= ports[at-1].Number {
			return nil, fmt.Errorf("port %d is out of order or repeated", port.Number)
		}
		taken[port.Number] = true
	}
	mapped := make(map[int32]int32, len(ports))
	for _, port := range ports {
		container := port.Number
		if container < firstUnprivilegedPort {
			container += privilegedPortOffset
			for taken[container] {
				container += firstUnprivilegedPort
			}
		}
		if container > maxPort {
			return nil, fmt.Errorf("port %d has no free container port", port.Number)
		}
		mapped[port.Number] = container
	}
	return mapped, nil
}

// compilePort returns no chains for a port it cannot serve
// compiledPort has no chains when the port cannot be served
type compiledPort struct {
	chains       []praxisv1alpha1.ProxyFilterChain
	certificates []Certificate
	unserved     []Unserved
	// listeners are those left out or narrowed
	listeners []UnservedListener
}

func compilePort(port *ir.Port, name string, markerLimit int) (*compiledPort, error) {
	if port.Protocol != ir.ProtocolHTTP && port.Protocol != ir.ProtocolHTTPS {
		return nil, fmt.Errorf("unknown protocol %q", port.Protocol)
	}
	hostnames := make([]string, 0, len(port.Listeners)+len(port.Withheld))
	for at := range port.Listeners {
		listener := &port.Listeners[at]
		if port.Protocol == ir.ProtocolHTTP && listener.Certificate != nil {
			return nil, fmt.Errorf("http listener %q has a certificate", listener.Name)
		}
		hostnames = append(hostnames, strings.ToLower(listener.Hostname))
	}
	// a withheld listener is ranked with them, after their indices
	for at := range port.Withheld {
		hostnames = append(hostnames, strings.ToLower(port.Withheld[at].Hostname))
	}
	return compileListeners(port, name, listenerRanks(hostnames), markerLimit)
}

// compileListeners compiles the listeners of a port
func compileListeners(port *ir.Port, name string, ranks []int, markerLimit int) (*compiledPort, error) {
	compiled := &compiledPort{}
	// listeners praxis cannot serve, and those it serves for fewer names, with why
	var refused, narrowed map[int]string
	if port.Protocol == ir.ProtocolHTTPS {
		certificates, tls, err := portCertificates(port)
		if err != nil {
			return nil, err
		}
		compiled.certificates, refused, narrowed = certificates, tls.refused, tls.narrowed
	}
	for at := range port.Listeners {
		message, found := refused[at]
		if !found {
			message, found = narrowed[at]
		}
		if found {
			compiled.listeners = append(compiled.listeners, UnservedListener{Name: port.Listeners[at].Name, Message: message})
		}
	}
	units, err := collectUnits(port, refused)
	if err != nil {
		return nil, err
	}
	if port.Protocol == ir.ProtocolHTTP || len(compiled.certificates) > 0 {
		blockers, err := listenerBlockers(port, units, refused, ranks)
		if err != nil {
			return nil, err
		}
		pipeline, err := buildPipeline(port, slices.Concat(units, blockers), ranks, markerLimit)
		if err != nil {
			return nil, err
		}
		if compiled.chains, err = pipeline.chains(name); err != nil {
			return nil, err
		}
	}
	compiled.unserved = unservedRules(port, units, refused)
	return compiled, nil
}

// listenerBlockers are the catch-alls of the listeners that a less specific
// listener with routes overlaps: each answers 404 to what its listener's own
// rules do not take, which gateway api never gives a less specific listener.
// a withheld listener has one too, and no rules, so that all of what is its
// is answered 404
func listenerBlockers(port *ir.Port, units []*unit, refused map[int]string, ranks []int) ([]*unit, error) {
	// overlapped reports whether a served listener with routes is less
	// specific than the one ranked at the index and takes its host too
	overlapped := func(at int, host string) bool {
		for other := range port.Listeners {
			if _, left := refused[other]; !left && ranks[other] > ranks[at] &&
				hostCovers(strings.ToLower(port.Listeners[other].Hostname), host) &&
				slices.ContainsFunc(units, func(attached *unit) bool { return attached.attachedTo(other) }) {
				return true
			}
		}
		return false
	}
	var blockers []*unit
	block := func(at int, listener *ir.Listener) error {
		host := strings.ToLower(listener.Hostname)
		if host == "" || !overlapped(at, host) {
			return nil
		}
		catchAll := ir.Match{Path: ir.PathMatch{Type: ir.PathPrefix, Value: "/"}}
		compiled, err := compileMatch(&catchAll)
		if err != nil {
			return err
		}
		blockers = append(blockers, &unit{
			name:        blockerName(listener.Name),
			rule:        &ir.Rule{Matches: []ir.Match{catchAll}, Backend: ir.Backend{Status: notFoundStatus}},
			attachments: []attachment{{listener: at, hosts: []string{host}}},
			matches:     []match{compiled},
			blocker:     listener,
		})
		return nil
	}

	for at := range port.Listeners {
		if _, left := refused[at]; left {
			continue
		}
		if err := block(at, &port.Listeners[at]); err != nil {
			return nil, err
		}
	}
	for at := range port.Withheld {
		withheld := &port.Withheld[at]
		// a hostname a served listener has is that listener's
		if slices.ContainsFunc(port.Listeners, func(served ir.Listener) bool {
			return strings.EqualFold(served.Hostname, withheld.Hostname)
		}) {
			continue
		}
		if err := block(len(port.Listeners)+at, &ir.Listener{Name: withheld.Name, Hostname: withheld.Hostname}); err != nil {
			return nil, err
		}
	}
	return blockers, nil
}

// unservedRules reports, listener by listener, the rules of a listener praxis
// cannot serve and each refused unit attached to it
func unservedRules(port *ir.Port, units []*unit, refused map[int]string) []Unserved {
	var unserved []Unserved
	for at := range port.Listeners {
		listener := &port.Listeners[at]
		if message, found := refused[at]; found {
			sources := make([]ir.RuleSource, 0, len(listener.Rules))
			for number := range listener.Rules {
				sources = append(sources, listener.Rules[number].Source)
			}
			slices.SortFunc(sources, compareRuleSources)
			for _, source := range sources {
				unserved = append(unserved, Unserved{Listener: listener.Name, Source: source, Message: message})
			}
			continue
		}
		for _, left := range units {
			if left.refusal != "" && left.attachedTo(at) {
				unserved = append(unserved, Unserved{Listener: listener.Name, Source: left.source, Message: left.refusal})
			}
		}
	}
	return unserved
}

type pipeline struct {
	port  *ir.Port
	table []route
	// served are the units the table routes to, in source order
	served    []*unit
	endpoints map[*unit][]endpoint
}

func buildPipeline(port *ir.Port, units []*unit, ranks []int, markerLimit int) (*pipeline, error) {
	built := &pipeline{port: port, endpoints: map[*unit][]endpoint{}}
	var admitted []*unit
	for _, candidate := range units {
		err := candidate.admit()
		if err == nil {
			built.endpoints[candidate], err = candidate.endpoints()
		}
		var refusal *unservedError
		switch {
		case errors.As(err, &refusal):
			candidate.refusal = refusal.message
		case err != nil:
			return nil, fmt.Errorf("rule %d of %s/%s: %w",
				candidate.source.Index, candidate.source.Namespace, candidate.source.Name, err)
		default:
			admitted = append(admitted, candidate)
		}
	}
	built.table = plan(admitted, ranks, markerLimit)
	// a rule that never comes first has no route, and gets no cluster
	routed := map[*unit]bool{}
	for at := range built.table {
		routed[built.table[at].unit] = true
	}
	for _, candidate := range admitted {
		if routed[candidate] {
			built.served = append(built.served, candidate)
		}
	}
	return built, nil
}

type routerConfig struct {
	// a gateway api wildcard hostname matches any number of labels
	MultiLevelSubdomainMatching bool          `json:"multi_level_subdomain_matching"`
	Routes                      []routerRoute `json:"routes"`
}

type routerRoute struct {
	Host       string            `json:"host,omitempty"`
	Path       string            `json:"path,omitempty"`
	PathPrefix string            `json:"path_prefix,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Cluster    string            `json:"cluster"`
}

type loadBalancerConfig struct {
	Clusters []clusterConfig `json:"clusters"`
}

type clusterConfig struct {
	Name      string      `json:"name"`
	Endpoints []endpoint  `json:"endpoints"`
	HTTP      clusterHTTP `json:"http"`
}

type clusterHTTP struct {
	// the tag a filter is scoped to a route by
	ApplicationProtocol string `json:"application_protocol"`
}

type staticResponseConfig struct {
	Status  int           `json:"status"`
	Headers []headerValue `json:"headers,omitempty"`
}

// filter with a tag runs only for requests the load balancer sent to the
// cluster with that tag: the one sound way to scope a filter to a route
type filter struct {
	name, kind string
	config     any
	tag        string
	// method gates a filter before the router on the request's method
	method string
	// policy names the Policy the entry runs, in place of a filter of its own
	policy string
}

func (p *pipeline) chains(prefix string) ([]praxisv1alpha1.ProxyFilterChain, error) {
	routing, scoped, err := p.filters()
	if err != nil {
		return nil, err
	}
	first, err := newChain(prefix+"-routing", routing)
	if err != nil {
		return nil, err
	}
	chains := []praxisv1alpha1.ProxyFilterChain{first}
	for part := range slices.Chunk(scoped, maxChainFilters) {
		chain, err := newChain(prefix+"-route-filters-"+strconv.Itoa(len(chains)-1), part)
		if err != nil {
			return nil, err
		}
		chains = append(chains, chain)
	}
	policies, err := p.policies()
	if err != nil || len(policies) == 0 {
		return chains, err
	}
	guard, err := newChain(prefix+"-policies", policies)
	if err != nil {
		return nil, err
	}
	return slices.Insert(chains, 0, guard), nil
}

// policies are the port's, in order. praxis takes no condition on one, so
// they run ahead of the router, on every request
func (p *pipeline) policies() ([]filter, error) {
	names := p.port.Policies
	if len(names) > maxChainFilters {
		return nil, fmt.Errorf("%d policies, and a chain holds %d filters", len(names), maxChainFilters)
	}
	entries := make([]filter, 0, len(names))
	for at, name := range names {
		if name == "" {
			return nil, fmt.Errorf("policy %d has no name", at+1)
		}
		// a policy's name can hold what an entry's may not
		entries = append(entries, filter{name: "policy-" + strconv.Itoa(at+1), policy: name})
	}
	return entries, nil
}

// filters returns the routing filters, then the scoped ones
func (p *pipeline) filters() ([]filter, []filter, error) {
	if len(p.table) == 0 {
		// praxis takes no empty router, and no route means no match
		return []filter{{name: "not-found", kind: filterStaticResponse, config: staticResponseConfig{Status: notFoundStatus}}}, nil, nil
	}
	router := routerConfig{MultiLevelSubdomainMatching: true, Routes: make([]routerRoute, 0, len(p.table))}
	markers := headersConfig{}
	for at := range p.table {
		router.Routes = append(router.Routes, p.table[at].native())
		for number := len(markers.RequestSet) + 1; number <= p.table[at].pad; number++ {
			markers.RequestSet = append(markers.RequestSet, headerValue{Name: markerName(number), Value: markerHeaderValue})
		}
	}
	balancer := loadBalancerConfig{Clusters: make([]clusterConfig, 0, len(p.served))}
	var scoped []filter
	for _, served := range p.served {
		balancer.Clusters = append(balancer.Clusters, clusterConfig{
			Name: served.name, Endpoints: p.endpoints[served], HTTP: clusterHTTP{ApplicationProtocol: served.name},
		})
		filters, err := ruleFilters(served, p.port)
		if err != nil {
			return nil, nil, fmt.Errorf("rule %d of %s: %w", served.source.Index, served.route, err)
		}
		scoped = append(scoped, filters...)
	}
	var routing []filter
	if len(markers.RequestSet) > 0 {
		routing = append(routing, filter{name: "precedence-markers", kind: filterHeaders, config: markers})
	}
	routing = append(routing, p.methodCarriers()...)
	routing = append(routing,
		filter{name: "router", kind: filterRouter, config: router},
		filter{name: "load-balancer", kind: filterLoadBalancer, config: balancer},
	)
	return routing, scoped, nil
}

// methodCarriers set the method header the routes ask for, each only for
// requests of its method, so no two give the header different values
func (p *pipeline) methodCarriers() []filter {
	var methods []string
	for at := range p.table {
		if method, found := p.table[at].headers.value(methodHeader); found && !slices.Contains(methods, method) {
			methods = append(methods, method)
		}
	}
	slices.Sort(methods)
	carriers := make([]filter, 0, len(methods))
	for _, method := range methods {
		carriers = append(carriers, filter{
			name: "method-" + method, kind: filterHeaders, method: strings.ToUpper(method),
			config: headersConfig{RequestSet: []headerValue{{Name: methodHeader, Value: method}}},
		})
	}
	return carriers
}

func newChain(name string, filters []filter) (praxisv1alpha1.ProxyFilterChain, error) {
	chain := praxisv1alpha1.ProxyFilterChain{Name: name, Filters: make([]praxisv1alpha1.FilterEntry, 0, len(filters))}
	for _, from := range filters {
		if from.policy != "" {
			// in the workload's namespace, which is the gateway's
			chain.Filters = append(chain.Filters, praxisv1alpha1.FilterEntry{
				Name: from.name,
				Ref:  &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: from.policy},
			})
			continue
		}
		raw, err := json.Marshal(from.config)
		if err != nil {
			return chain, fmt.Errorf("filter %q: %w", from.name, err)
		}
		entry := praxisv1alpha1.FilterEntry{
			Name:         from.name,
			InlineFilter: &praxisv1alpha1.InlineFilter{Type: from.kind, Config: &runtime.RawExtension{Raw: raw}},
		}
		if from.tag != "" {
			entry.Conditions = []praxisv1alpha1.RequestCondition{{When: &praxisv1alpha1.RequestMatch{
				SelectedUpstream: &praxisv1alpha1.SelectedUpstreamMatch{ApplicationProtocol: &from.tag},
			}}}
		}
		if from.method != "" {
			entry.Conditions = []praxisv1alpha1.RequestCondition{{When: &praxisv1alpha1.RequestMatch{Methods: []string{from.method}}}}
		}
		chain.Filters = append(chain.Filters, entry)
	}
	return chain, nil
}

func markerName(number int) string {
	return markerHeaderPrefix + strconv.Itoa(number)
}

func (r *route) native() routerRoute {
	native := routerRoute{Host: r.host, Cluster: r.unit.name}
	switch {
	case r.path.exact:
		native.Path = r.path.value
	case r.path.value == "":
		native.PathPrefix = "/"
	default:
		native.PathPrefix = r.path.value
	}
	if len(r.headers)+r.pad > 0 {
		native.Headers = make(map[string]string, len(r.headers)+r.pad)
	}
	for _, header := range r.headers {
		native.Headers[header.Name] = header.Value
	}
	for number := 1; number <= r.pad; number++ {
		native.Headers[markerName(number)] = markerHeaderValue
	}
	return native
}

// ruleFilters are the filters scoped to a rule, in the rule's order: a
// redirect answers alone, and a direct answer carries the response header
// changes itself, as praxis runs no response filter on an answer it makes
func ruleFilters(scoped *unit, port *ir.Port) ([]filter, error) {
	if redirect := scoped.redirect(); redirect != nil {
		location, err := redirectLocation(scoped.rule, redirect, port)
		if err != nil {
			return nil, err
		}
		return []filter{{
			name: scoped.name + "-redirect", kind: filterRedirect, tag: scoped.name,
			config: redirectConfig{Status: redirectStatus(redirect), Location: location},
		}}, nil
	}
	if status := scoped.rule.Backend.Status; status != 0 {
		answer := staticResponseConfig{Status: status}
		for at := range scoped.rule.Filters {
			if from := scoped.rule.Filters[at].ResponseHeaders; from != nil {
				mod := newModifier(from)
				answer.Headers = append(answer.Headers, headerValues(slices.Concat(mod.set, mod.add))...)
			}
		}
		return []filter{{name: scoped.name + "-status", kind: filterStaticResponse, config: answer, tag: scoped.name}}, nil
	}
	var filters []filter
	for at := range scoped.rule.Filters {
		from := &scoped.rule.Filters[at]
		var config headersConfig
		suffix := "-request-headers"
		switch {
		case from.RequestHeaders != nil:
			config = requestHeaders(from.RequestHeaders)
		case from.ResponseHeaders != nil:
			config, suffix = responseHeaders(from.ResponseHeaders), "-response-headers"
		case from.Rewrite != nil:
			if rewrite := pathRewrite(scoped.rule, from.Rewrite.Path); rewrite != nil {
				filters = append(filters, filter{name: scoped.name + "-path", kind: filterPathRewrite, config: rewrite, tag: scoped.name})
			}
			// a filter's own order with a header modifier's host decides which host is sent
			if from.Rewrite.Hostname != "" {
				config, suffix = headersConfig{RequestSet: []headerValue{{Name: headerHost, Value: from.Rewrite.Hostname}}}, "-host"
			}
		}
		if !config.empty() {
			filters = append(filters, filter{name: scoped.name + suffix, kind: filterHeaders, config: config, tag: scoped.name})
		}
	}
	return filters, nil
}
