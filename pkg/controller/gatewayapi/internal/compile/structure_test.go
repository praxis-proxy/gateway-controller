package compile

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// what a spec must meet before praxis v0.8.0 (git c3d2ae3) loads the shared
// renderer's output, as far as it can be checked without the binary: the
// proxy api's patterns, what validateProxySpec refuses, and the load errors
// of its source under crates/: core/src/config/validate.rs and, in the
// validate directory beside it, rules.rs, filter_chain.rs, inline_clusters.rs,
// listener/rules.rs and cluster/endpoints.rs; core/src/config/route.rs;
// filter/src/builtins/http/traffic_management/router/mod.rs;
// filter/src/pipeline/checks.rs and build.rs; and tls/src/config/listener.rs

var (
	// the Proxy API's listener and chain name patterns
	listenerNamePattern = regexp.MustCompile(`^([a-z0-9]+-)*[a-z0-9]*[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	chainNamePattern    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// praxis's patterns for listener, chain and cluster names, and for tags
	praxisNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	tagPattern        = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`)
	headerNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

	// keys of a rendered filter the renderer owns, which an inline config may not set
	reservedConfigKeys = []string{"conditions", "config_path", "failure_mode", "filter", "name", "response_conditions"}
)

const (
	maxListenerName = 15
	maxChainName    = 63
	maxTag          = 64
	maxChains       = 1000
)

// structureProblems returns every rule the output breaks
func structureProblems(out *Output) []string {
	check := &structureCheck{}
	if out.Spec == nil {
		if len(out.Listeners) > 0 {
			check.fail("listeners without a spec")
		}
		return check.problems
	}
	check.spec(out)
	for at := range out.Spec.Listeners {
		listener := &out.Spec.Listeners[at]
		filters, err := decodePipeline(out.Spec, listener)
		if err != nil {
			check.fail("listener %q: %v", listener.Name, err)
			continue
		}
		check.pipeline(listener.Name, filters)
	}
	check.reservedKeys(out.Spec)
	for _, finding := range asWorkload(out).Validate() {
		check.fail("workload: %s", finding)
	}
	return check.problems
}

type structureCheck struct {
	problems []string
}

func (c *structureCheck) fail(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// spec checks names, references and ports
func (c *structureCheck) spec(out *Output) {
	spec := out.Spec
	if len(spec.Listeners) == 0 || len(spec.Listeners) != len(out.Listeners) {
		c.fail("%d listeners in the spec, %d in the extras", len(spec.Listeners), len(out.Listeners))
	}
	if len(spec.FilterChains) > maxChains {
		c.fail("%d chains", len(spec.FilterChains))
	}
	chains := map[string]*praxisv1alpha1.ProxyFilterChain{}
	for at := range spec.FilterChains {
		chain := &spec.FilterChains[at]
		if !chainNamePattern.MatchString(chain.Name) || !praxisNamePattern.MatchString(chain.Name) || len(chain.Name) > maxChainName {
			c.fail("chain name %q", chain.Name)
		}
		if chains[chain.Name] != nil {
			c.fail("chain %q is defined twice", chain.Name)
		}
		chains[chain.Name] = chain
		if len(chain.Filters) == 0 || len(chain.Filters) > maxChainFilters {
			c.fail("chain %q has %d filters", chain.Name, len(chain.Filters))
		}
	}
	names, containerPorts, servicePorts := map[string]bool{}, map[int32]bool{}, map[int32]bool{}
	used := map[string]bool{}
	for _, listener := range spec.Listeners {
		if !listenerNamePattern.MatchString(listener.Name) || !praxisNamePattern.MatchString(listener.Name) ||
			len(listener.Name) > maxListenerName || names[listener.Name] {
			c.fail("listener name %q", listener.Name)
		}
		names[listener.Name] = true
		extras, found := out.Listeners[listener.Name]
		if !found || servicePorts[extras.ServicePort] || listener.Name != "port-"+strconv.Itoa(int(extras.ServicePort)) {
			c.fail("listener %q has service port %d", listener.Name, extras.ServicePort)
		}
		servicePorts[extras.ServicePort] = true
		if listener.Port < firstUnprivilegedPort || listener.Port > maxPort || containerPorts[listener.Port] {
			c.fail("listener %q has container port %d", listener.Name, listener.Port)
		}
		if extras.ServicePort >= firstUnprivilegedPort && listener.Port != extras.ServicePort {
			c.fail("listener %q moves port %d to %d", listener.Name, extras.ServicePort, listener.Port)
		}
		containerPorts[listener.Port] = true
		c.references(&listener, chains, used)
	}
	for name := range chains {
		if !used[name] {
			c.fail("chain %q is not referenced", name)
		}
	}
}

// references checks the chains a listener runs, which validateProxySpec
// wants defined and free of filters that share a name
func (c *structureCheck) references(listener *praxisv1alpha1.Listener, chains map[string]*praxisv1alpha1.ProxyFilterChain, used map[string]bool) {
	if len(listener.FilterChains) == 0 {
		c.fail("listener %q has no chain", listener.Name)
	}
	entries := map[string]bool{}
	for _, name := range listener.FilterChains {
		chain := chains[name]
		if chain == nil || used[name] {
			c.fail("listener %q references chain %q, which is undefined or already used", listener.Name, name)
			continue
		}
		used[name] = true
		for _, entry := range chain.Filters {
			if entry.Name == "" || entries[entry.Name] {
				c.fail("listener %q runs two filters named %q", listener.Name, entry.Name)
			}
			entries[entry.Name] = true
		}
	}
}

// pipeline checks one listener's filters in the order they run
func (c *structureCheck) pipeline(listener string, filters []modelFilter) {
	routers, balancers := 0, 0
	tags := map[string]bool{}
	var router *modelRouter
	for at := range filters {
		filter := &filters[at]
		// a tagged filter runs only once a load balancer is certain to have run
		if filter.tag != "" && (balancers == 0 || !tags[filter.tag]) {
			c.fail("%s: filter %q is gated on tag %q before a load balancer declares it", listener, filter.name, filter.tag)
		}
		switch filter.kind {
		case "policy":
			// a policy is for every request to the listener, so nothing may
			// run ahead of one but another
			if at > 0 && filters[at-1].kind != "policy" {
				c.fail("%s: policy %q runs after %q", listener, filter.name, filters[at-1].name)
			}
		case "headers":
			if filter.tag == "" && routers > 0 {
				c.fail("%s: unconditional headers filter %q after the router", listener, filter.name)
			}
			c.headers(listener, filter)
		case "router":
			routers++
			router = filter.router
			if filter.tag != "" || balancers > 0 {
				c.fail("%s: the router is conditional or after the load balancer", listener)
			}
			c.router(listener, filter.router)
		case "load_balancer":
			balancers++
			if filter.tag != "" || routers != 1 {
				c.fail("%s: the load balancer is conditional or not after one router", listener)
			}
			c.balancer(listener, filter.clusters, router, tags)
		case "static_response":
			if filter.status < minStatus || filter.status > maxStatus {
				c.fail("%s: filter %q answers %d", listener, filter.name, filter.status)
			}
			// an unconditional one answers everything, so nothing may follow it
			if filter.tag == "" && (at != len(filters)-1 || routers+balancers > 0) {
				c.fail("%s: unconditional static response %q is not alone", listener, filter.name)
			}
		}
	}
	// what runs once the policies have let a request through
	served := filters[len(policiesOf(filters)):]
	if alone := len(served) == 1 && served[0].kind == "static_response"; !alone && (routers != 1 || balancers != 1) {
		c.fail("%s: %d routers and %d load balancers", listener, routers, balancers)
	}
}

// policiesOf returns the policies a pipeline starts with
func policiesOf(filters []modelFilter) []modelFilter {
	end := slices.IndexFunc(filters, func(filter modelFilter) bool { return filter.kind != "policy" })
	if end < 0 {
		end = len(filters)
	}
	return filters[:end]
}

// headers checks what the headers filter refuses at load: a name that is
// not a token, a value with a control character, a hop-by-hop response header
// set or added
func (c *structureCheck) headers(listener string, filter *modelFilter) {
	config := &filter.headers
	for _, header := range slices.Concat(config.RequestSet, config.RequestAdd, config.ResponseSet, config.ResponseAdd) {
		if !headerNamePattern.MatchString(header.Name) || !validHeaderValue(header.Value) {
			c.fail("%s: filter %q sets header %q to %q", listener, filter.name, header.Name, header.Value)
		}
	}
	for _, header := range slices.Concat(config.ResponseSet, config.ResponseAdd) {
		if slices.Contains(responseHopByHop, strings.ToLower(header.Name)) {
			c.fail("%s: filter %q sets the hop-by-hop response header %q", listener, filter.name, header.Name)
		}
	}
	for _, name := range slices.Concat(config.RequestRemove, config.ResponseRemove) {
		if !headerNamePattern.MatchString(name) {
			c.fail("%s: filter %q removes header %q", listener, filter.name, name)
		}
	}
}

func (c *structureCheck) router(listener string, router *modelRouter) {
	if len(router.Routes) == 0 {
		c.fail("%s: the router has no routes", listener)
	}
	if !router.MultiLevel {
		c.fail("%s: wildcard hostnames match one label only", listener)
	}
	for _, emitted := range router.Routes {
		switch {
		case (emitted.Path == nil) == (emitted.PathPrefix == nil):
			c.fail("%s: a route needs exactly one of path and path_prefix", listener)
		case emitted.Path != nil && !strings.HasPrefix(*emitted.Path, "/"):
			c.fail("%s: route path %q", listener, *emitted.Path)
		case emitted.PathPrefix != nil && !strings.HasPrefix(*emitted.PathPrefix, "/"):
			c.fail("%s: route prefix %q", listener, *emitted.PathPrefix)
		}
		if host := emitted.Host; host != nil &&
			(*host == "" || strings.ContainsAny(strings.TrimPrefix(*host, "*."), "*:") || *host != strings.ToLower(*host)) {
			c.fail("%s: route host %q", listener, *host)
		}
		if emitted.Headers != nil && len(emitted.Headers) == 0 {
			c.fail("%s: a route has an empty header map", listener)
		}
		for name := range emitted.Headers {
			if !headerNamePattern.MatchString(name) || name != strings.ToLower(name) {
				c.fail("%s: route header %q", listener, name)
			}
		}
	}
}

// balancer checks the clusters, and records the tags they declare
func (c *structureCheck) balancer(listener string, clusters []modelCluster, router *modelRouter, tags map[string]bool) {
	if len(clusters) == 0 {
		c.fail("%s: the load balancer has no clusters", listener)
	}
	names := map[string]bool{}
	for _, cluster := range clusters {
		tag := cluster.HTTP.ApplicationProtocol
		if !praxisNamePattern.MatchString(cluster.Name) || names[cluster.Name] {
			c.fail("%s: cluster name %q", listener, cluster.Name)
		}
		if !tagPattern.MatchString(tag) || len(tag) > maxTag || tags[tag] {
			c.fail("%s: cluster %q has tag %q", listener, cluster.Name, tag)
		}
		names[cluster.Name], tags[tag] = true, true
		if len(cluster.members) == 0 || len(cluster.members) > maxClusterEndpoints {
			c.fail("%s: cluster %q has %d endpoints", listener, cluster.Name, len(cluster.members))
		}
		addresses := map[string]bool{}
		for _, member := range cluster.members {
			address, err := netip.ParseAddrPort(member.Address)
			if err != nil || addresses[member.Address] || address.Port() == 0 || refused(address.Addr()) ||
				address.String() != member.Address {
				c.fail("%s: cluster %q has endpoint %q", listener, cluster.Name, member.Address)
			}
			addresses[member.Address] = true
			if member.Weight < 1 || member.Weight > maxEndpointWeight {
				c.fail("%s: cluster %q gives %s weight %d", listener, cluster.Name, member.Address, member.Weight)
			}
		}
	}
	routed := map[string]bool{}
	for _, emitted := range router.Routes {
		routed[emitted.Cluster] = true
		if !names[emitted.Cluster] {
			c.fail("%s: a route points at cluster %q, which is undefined", listener, emitted.Cluster)
		}
	}
	// praxis only warns about these, but nothing should emit them
	for name := range names {
		if !routed[name] {
			c.fail("%s: no route points at cluster %q", listener, name)
		}
	}
}

// reservedKeys checks no inline config sets a key the renderer owns
func (c *structureCheck) reservedKeys(spec *praxisv1alpha1.ProxySpec) {
	for _, chain := range spec.FilterChains {
		for _, entry := range chain.Filters {
			// a policy has no inline config, and decodePipeline has read it
			if entry.InlineFilter == nil || entry.InlineFilter.Config == nil {
				continue
			}
			var settings map[string]any
			if err := json.Unmarshal(entry.InlineFilter.Config.Raw, &settings); err != nil {
				c.fail("filter %q: %v", entry.Name, err)
				continue
			}
			for _, key := range reservedConfigKeys {
				if _, set := settings[key]; set {
					c.fail("filter %q sets the reserved key %q", entry.Name, key)
				}
			}
		}
	}
}

// asWorkload wraps an output the way a caller publishes it, rolling only for
// startup settings as a gateway does, with each certificate's secret copied
// beside the workload under its own name
func asWorkload(out *Output) *praxis.Workload {
	workload := &praxis.Workload{
		Name: "gateway", Namespace: "gateway-ns", Spec: out.Spec.DeepCopy(),
		ServicePorts: map[string]int32{}, Certificates: map[string][]praxis.ListenerCertificate{},
		RollOnlyForStartupSettings: true,
	}
	for name, extras := range out.Listeners {
		workload.ServicePorts[name] = extras.ServicePort
		for _, certificate := range extras.Certificates {
			workload.Certificates[name] = append(workload.Certificates[name], praxis.ListenerCertificate{
				SecretName: certificate.Secret.Name, ServerNames: certificate.ServerNames, Default: certificate.Default,
			})
		}
	}
	return workload
}
