package compile

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// a model of how praxis v0.8.0 (git c3d2ae3) runs the filters this package
// emits, after its source under crates/: the router in
// filter/src/builtins/http/traffic_management/router (mod.rs, matching.rs)
// and filter/src/path_match.rs; the headers, redirect, static_response and
// path_rewrite filters under filter/src/builtins/http; filter/src/pipeline/http.rs
// and filter/src/condition/request.rs for how a pipeline and its conditions
// run; and protocol/src/http/pingora/handler/request_filter/pipeline.rs for
// when request header changes apply. it reads only the emitted spec, so it
// shares nothing with the code under test

// request has header names in any case, one value each
type request struct {
	// host is the Host header as sent, and empty when there is none
	host string
	path string
	// query follows the path after a "?" when it is not empty
	query   string
	headers map[string]string
	// method is GET when empty
	method string
}

// outcome is what the client gets: a status answered by the proxy, or a
// forward to one of a cluster's endpoints
type outcome struct {
	status    int
	endpoints []string
}

func (o outcome) String() string {
	if o.status != 0 {
		return fmt.Sprintf("status %d", o.status)
	}
	return fmt.Sprintf("forward to %v", o.endpoints)
}

// modelFilter is one filter of a listener's pipeline, with its own config decoded
type modelFilter struct {
	name, kind string
	// tag is the selected_upstream application_protocol the filter is gated on
	tag string
	// methods gate the filter on the request's method, in any case
	methods []string

	headers  modelHeaders
	router   *modelRouter
	clusters []modelCluster
	status   int
	// answer is the headers of a static response
	answer []modelHeader
	// location is a redirect's template
	location string
	rewrite  *modelRewrite
	// policy names the Policy a policy filter runs
	policy string
}

// modelRewrite is a path_rewrite filter: exactly one operation
type modelRewrite struct {
	StripPrefix *string `json:"strip_prefix"`
	AddPrefix   *string `json:"add_prefix"`
	Replace     *struct {
		Pattern     string `json:"pattern"`
		Replacement string `json:"replacement"`
	} `json:"replace"`
	AllowRewriteOverride bool `json:"allow_rewrite_override"`
	pattern              *regexp.Regexp
}

// modelHeaders is a headers filter's config
type modelHeaders struct {
	RequestSet     []modelHeader `json:"request_set"`
	RequestAdd     []modelHeader `json:"request_add"`
	RequestRemove  []string      `json:"request_remove"`
	ResponseSet    []modelHeader `json:"response_set"`
	ResponseAdd    []modelHeader `json:"response_add"`
	ResponseRemove []string      `json:"response_remove"`
}

type modelHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type modelRoute struct {
	Host       *string           `json:"host"`
	Path       *string           `json:"path"`
	PathPrefix *string           `json:"path_prefix"`
	Headers    map[string]string `json:"headers"`
	Cluster    string            `json:"cluster"`
}

type modelRouter struct {
	MultiLevel bool         `json:"multi_level_subdomain_matching"`
	Routes     []modelRoute `json:"routes"`
	// sorted is the order the router walks its routes in
	sorted []modelRoute
}

type modelCluster struct {
	Name string `json:"name"`
	// each endpoint is a string, of weight one, or a map
	Endpoints []json.RawMessage `json:"endpoints"`
	HTTP      struct {
		ApplicationProtocol string `json:"application_protocol"`
	} `json:"http"`
	members []modelEndpoint
}

type modelEndpoint struct {
	Address string `json:"address"`
	Weight  int    `json:"weight"`
}

// strictDecode fails on keys the model does not know, as praxis fails on
// keys it does not know
func strictDecode(raw []byte, into any) error {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// decodePipeline returns the listener's pipeline: the filters of its chains in order
func decodePipeline(spec *praxisv1alpha1.ProxySpec, listener *praxisv1alpha1.Listener) ([]modelFilter, error) {
	var filters []modelFilter
	for _, name := range listener.FilterChains {
		at := slices.IndexFunc(spec.FilterChains, func(chain praxisv1alpha1.ProxyFilterChain) bool { return chain.Name == name })
		if at < 0 {
			return nil, fmt.Errorf("listener %q references unknown chain %q", listener.Name, name)
		}
		if len(spec.FilterChains[at].Conditions) > 0 {
			return nil, fmt.Errorf("chain %q has conditions, which the model does not know", name)
		}
		for _, entry := range spec.FilterChains[at].Filters {
			filter, err := decodeFilter(&entry)
			if err != nil {
				return nil, fmt.Errorf("chain %q: filter %q: %w", name, entry.Name, err)
			}
			filters = append(filters, filter)
		}
	}
	return filters, nil
}

func decodeFilter(entry *praxisv1alpha1.FilterEntry) (modelFilter, error) {
	if entry.Ref != nil {
		return decodePolicy(entry)
	}
	if entry.InlineFilter == nil || entry.InlineFilter.Config == nil ||
		len(entry.ResponseConditions) > 0 || entry.FailureMode != nil {
		return modelFilter{}, fmt.Errorf("not a plain inline filter")
	}
	filter := modelFilter{name: entry.Name, kind: entry.InlineFilter.Type}
	var err error
	if filter.tag, filter.methods, err = conditionGate(entry.Conditions); err != nil {
		return modelFilter{}, err
	}
	raw := entry.InlineFilter.Config.Raw
	switch filter.kind {
	case "headers":
		err = strictDecode(raw, &filter.headers)
	case "router":
		filter.router = &modelRouter{}
		if err = strictDecode(raw, filter.router); err == nil {
			filter.router.sort()
		}
	case "load_balancer":
		var config struct {
			Clusters []modelCluster `json:"clusters"`
		}
		if err = strictDecode(raw, &config); err == nil {
			filter.clusters, err = decodeClusters(config.Clusters)
		}
	case "path_rewrite":
		filter.rewrite = &modelRewrite{}
		if err = strictDecode(raw, filter.rewrite); err == nil {
			err = filter.rewrite.compile()
		}
	case "redirect":
		var config struct {
			Status   int    `json:"status"`
			Location string `json:"location"`
		}
		err = strictDecode(raw, &config)
		filter.status, filter.location = config.Status, config.Location
	case "static_response":
		var config struct {
			Status  int           `json:"status"`
			Headers []modelHeader `json:"headers"`
			Body    *string       `json:"body"`
		}
		err = strictDecode(raw, &config)
		filter.status, filter.answer = config.Status, config.Headers
	default:
		err = fmt.Errorf("type %q, which the model does not know", filter.kind)
	}
	return filter, err
}

// decodePolicy reads an entry that runs a Policy. praxis refuses a condition
// on a policy filter, which is a security filter, at
// filter/src/pipeline/checks.rs, and the publisher resolves the reference in
// the workload's namespace
func decodePolicy(entry *praxisv1alpha1.FilterEntry) (modelFilter, error) {
	ref := entry.Ref
	switch {
	case entry.InlineFilter != nil:
		return modelFilter{}, fmt.Errorf("a reference beside an inline filter")
	case ref.Group != praxisv1alpha1.Group || ref.Kind != praxisv1alpha1.PolicyKind || ref.Version != "":
		return modelFilter{}, fmt.Errorf("a reference to %s %s, which the model does not know", ref.Group, ref.Kind)
	case ref.Namespace != "" || ref.Name == "":
		return modelFilter{}, fmt.Errorf("a policy outside the workload's namespace, or unnamed")
	case len(entry.Conditions)+len(entry.ResponseConditions) > 0 || entry.FailureMode != nil:
		return modelFilter{}, fmt.Errorf("a policy with conditions or a failure mode")
	}
	return modelFilter{name: entry.Name, kind: "policy", policy: ref.Name}, nil
}

// conditionGate returns the tag or the methods a filter is gated on, none
// for no condition, and fails on any other condition
func conditionGate(conditions []praxisv1alpha1.RequestCondition) (string, []string, error) {
	if len(conditions) == 0 {
		return "", nil, nil
	}
	when := conditions[0].When
	if len(conditions) > 1 || conditions[0].Unless != nil || when == nil ||
		when.BoundUpstream != nil || when.GRPC != nil || when.Path != nil || when.PathPrefix != nil ||
		len(when.Headers)+len(when.HeadersPresent) > 0 || (when.SelectedUpstream == nil) == (len(when.Methods) == 0) {
		return "", nil, fmt.Errorf("a condition the model does not know")
	}
	if when.SelectedUpstream != nil {
		if when.SelectedUpstream.ApplicationProtocol == nil || when.SelectedUpstream.ApplicationProvider != nil {
			return "", nil, fmt.Errorf("a selected_upstream condition the model does not know")
		}
		return *when.SelectedUpstream.ApplicationProtocol, nil, nil
	}
	return "", when.Methods, nil
}

func decodeClusters(clusters []modelCluster) ([]modelCluster, error) {
	for at := range clusters {
		for _, raw := range clusters[at].Endpoints {
			member := modelEndpoint{Weight: 1}
			if err := json.Unmarshal(raw, &member.Address); err != nil {
				if err := strictDecode(raw, &member); err != nil {
					return nil, fmt.Errorf("cluster %q: endpoint %s: %w", clusters[at].Name, raw, err)
				}
			}
			clusters[at].members = append(clusters[at].members, member)
		}
	}
	return clusters, nil
}

// serve runs filters in order until one answers, skipping those whose
// condition is false
func serve(filters []modelFilter, req request) (outcome, error) {
	ran, err := run(filters, req)
	if err != nil {
		return outcome{}, err
	}
	return outcome{status: ran.status, endpoints: ran.endpoints}, nil
}

func (req request) verb() string {
	if req.method == "" {
		return "GET"
	}
	return req.method
}

// headerLine is one line of a header block, named in lower case
type headerLine struct {
	name, value string
}

type headerBlock []headerLine

func (block headerBlock) values(name string) []string {
	var values []string
	for _, line := range block {
		if line.name == name {
			values = append(values, line.value)
		}
	}
	return values
}

func (block headerBlock) without(names ...string) headerBlock {
	return slices.DeleteFunc(slices.Clone(block), func(line headerLine) bool { return slices.Contains(names, line.name) })
}

// replaced is http.HeaderMap's insert: the value in place of every line of the name
func (block headerBlock) replaced(name, value string) headerBlock {
	return append(block.without(name), headerLine{name: name, value: value})
}

// requestBlock is the header block a request arrives with
func (req request) block() headerBlock {
	var block headerBlock
	if req.host != "" {
		block = append(block, headerLine{name: "host", value: req.host})
	}
	for _, name := range slices.Sorted(maps.Keys(req.headers)) {
		block = append(block, headerLine{name: asciiLower(name), value: req.headers[name]})
	}
	return block
}

// exchange is what praxis does with a request: answer it, or send it to an
// upstream with a header block, and run some filters on the response
type exchange struct {
	// status is set when praxis answers, with the answer's headers
	status int
	answer headerBlock
	// cluster is where praxis forwards otherwise
	cluster   string
	endpoints []string
	upstream  headerBlock
	// rewritten is the path a rewrite left, which the upstream gets in the request's
	rewritten *string
	// responders are the filters whose request hook ran, which run on the
	// response last first
	responders []*modelFilter
}

// pendingRequest is the request header changes filters queue, which praxis
// applies after the pipeline: every remove, then every set, then the extras
type pendingRequest struct {
	remove []string
	set    []headerLine
	extras []headerLine
}

// queue is what a headers filter's request hook does; an add joins a queued
// set of its name, or the request's own lines, and is an extra otherwise
func (pending *pendingRequest) queue(config *modelHeaders, received headerBlock) {
	for _, name := range config.RequestRemove {
		pending.remove = append(pending.remove, asciiLower(name))
	}
	for _, header := range config.RequestSet {
		pending.set = append(pending.set, headerLine{name: asciiLower(header.Name), value: header.Value})
	}
	for _, header := range config.RequestAdd {
		name := asciiLower(header.Name)
		queued := lastLine(pending.set, name)
		existing := received.values(name)
		switch {
		case queued >= 0:
			if visibleASCII(pending.set[queued].value) {
				pending.set[queued].value += "," + header.Value
				continue
			}
		case slices.Contains(pending.remove, name):
		case len(existing) > 0 && !slices.ContainsFunc(existing, func(value string) bool { return !visibleASCII(value) }):
			pending.set = append(pending.set, headerLine{name: name, value: strings.Join(existing, ",") + "," + header.Value})
			continue
		}
		pending.extras = append(pending.extras, headerLine{name: name, value: header.Value})
	}
}

// value is what the router reads for a routed header: one pending value, a
// removal, or nothing pending; two different values fail the request
func (pending *pendingRequest) value(name string) (string, bool, bool, error) {
	var values []string
	if at := lastLine(pending.set, name); at >= 0 {
		values = append(values, pending.set[at].value)
	}
	for _, line := range pending.extras {
		if line.name == name {
			values = append(values, line.value)
		}
	}
	if len(values) == 0 {
		return "", slices.Contains(pending.remove, name), false, nil
	}
	if slices.ContainsFunc(values, func(value string) bool { return value != values[0] }) {
		return "", false, false, fmt.Errorf("header %q has two pending values", name)
	}
	return values[0], false, true, nil
}

func lastLine(lines []headerLine, name string) int {
	for at, line := range slices.Backward(lines) {
		if line.name == name {
			return at
		}
	}
	return -1
}

func (pending *pendingRequest) apply(block headerBlock) headerBlock {
	block = block.without(pending.remove...)
	for _, line := range slices.Concat(pending.set, pending.extras) {
		block = block.replaced(line.name, line.value)
	}
	return block
}

// run takes a request through the pipeline as praxis would
func run(filters []modelFilter, req request) (exchange, error) {
	received := req.block()
	pending := &pendingRequest{}
	var ran exchange
	tag, balanced := "", false
	for at := range filters {
		filter := &filters[at]
		// false until a load balancer has published the selected cluster's tag
		if filter.tag != "" && filter.tag != tag {
			continue
		}
		if len(filter.methods) > 0 && !slices.ContainsFunc(filter.methods, func(method string) bool { return asciiEqualFold(method, req.verb()) }) {
			continue
		}
		switch filter.kind {
		case "policy":
			// what its document decides is not the model's to know: it lets
			// every request through
		case "headers":
			pending.queue(&filter.headers, received)
			ran.responders = append(ran.responders, filter)
		case "router":
			picked, err := filter.router.pick(req, pending)
			if err != nil {
				return exchange{status: 500}, nil
			}
			if picked == nil {
				return exchange{status: 404}, nil
			}
			ran.cluster = picked.Cluster
		case "load_balancer":
			at := slices.IndexFunc(filter.clusters, func(candidate modelCluster) bool { return candidate.Name == ran.cluster })
			if at < 0 {
				return exchange{}, fmt.Errorf("load balancer has no cluster %q", ran.cluster)
			}
			tag, balanced = filter.clusters[at].HTTP.ApplicationProtocol, true
			for _, member := range filter.clusters[at].members {
				ran.endpoints = append(ran.endpoints, member.Address)
			}
		case "path_rewrite":
			// a later rewrite that changes the path overwrites an earlier one
			if rewritten, changed := filter.rewrite.apply(req.path); changed {
				ran.rewritten = &rewritten
			}
		case "redirect":
			return redirectAnswer(filter, req), nil
		case "static_response":
			answer := exchange{status: filter.status}
			for _, header := range filter.answer {
				answer.answer = append(answer.answer, headerLine{name: asciiLower(header.Name), value: header.Value})
			}
			return answer, nil
		}
	}
	if !balanced {
		return exchange{}, fmt.Errorf("pipeline ended without an answer or a cluster")
	}
	ran.upstream = stripForwarding(pending.apply(received), requestHopByHop)
	return ran, nil
}

func (rewrite *modelRewrite) compile() error {
	operations := 0
	for _, set := range []bool{rewrite.StripPrefix != nil, rewrite.AddPrefix != nil, rewrite.Replace != nil} {
		if set {
			operations++
		}
	}
	if operations != 1 {
		return fmt.Errorf("path_rewrite with %d operations", operations)
	}
	if rewrite.Replace != nil {
		var err error
		rewrite.pattern, err = regexp.Compile(rewrite.Replace.Pattern)
		return err
	}
	return nil
}

// apply rewrites the original path as path_rewrite does, normalising a path it
// changes; a regex replaces its first match only
func (rewrite *modelRewrite) apply(path string) (string, bool) {
	rewritten := path
	switch {
	case rewrite.StripPrefix != nil:
		rest, found := strings.CutPrefix(path, *rewrite.StripPrefix)
		switch {
		case !found:
		case rest == "":
			rewritten = "/"
		case strings.HasPrefix(rest, "/"):
			rewritten = rest
		}
	case rewrite.AddPrefix != nil:
		rewritten = strings.TrimRight(*rewrite.AddPrefix, "/") + path
	default:
		if at := rewrite.pattern.FindStringSubmatchIndex(path); at != nil {
			expanded := rewrite.pattern.ExpandString(nil, rewrite.Replace.Replacement, path, at)
			rewritten = path[:at[0]] + string(expanded) + path[at[1]:]
		}
	}
	if rewritten == path {
		return path, false
	}
	return normalisedPath(rewritten), true
}

// uri is the request target an upstream receives: the rewritten path, or the
// request's, with the request's query
func (ran exchange) uri(req request) string {
	path := req.path
	if ran.rewritten != nil {
		path = *ran.rewritten
	}
	if req.query != "" {
		return path + "?" + req.query
	}
	return path
}

// redirectAnswer fills a redirect's template: the path normalised, then the
// query, then the host without its port, which must be usable when the
// template asks for it
func redirectAnswer(filter *modelFilter, req request) exchange {
	host, _, _ := strings.Cut(req.host, ":")
	if strings.HasPrefix(req.host, "[") {
		host = req.host[:strings.Index(req.host, "]")+1]
	}
	usable := host != ""
	for at := range len(host) {
		usable = usable && (isAlphanumeric(host[at]) || strings.IndexByte("-._[]:%", host[at]) >= 0)
	}
	if strings.Contains(filter.location, "${host}") && !usable {
		return exchange{status: 400}
	}
	location := strings.ReplaceAll(filter.location, "${path}", strings.ReplaceAll(normalisedPath(req.path), "\\", "%5C"))
	query := ""
	if req.query != "" {
		query = "?" + req.query
	}
	location = strings.ReplaceAll(location, "${query}", query)
	if usable {
		location = strings.ReplaceAll(location, "${host}", host)
	}
	scheme := "http"
	if proto, found := req.header("x-forwarded-proto"); found && strings.EqualFold(proto, "https") {
		scheme = "https"
	}
	location = strings.ReplaceAll(location, "${scheme}", scheme)
	return exchange{status: filter.status, answer: headerBlock{{name: "location", value: location}}}
}

// normalisedPath is a path as praxis normalises one it puts in a redirect:
// only when it has empty or dot segments, which are then dropped
func normalisedPath(path string) string {
	if strings.HasPrefix(path, "/") && !strings.Contains(path, "//") && !strings.Contains(path, "/./") &&
		!strings.Contains(path, "/../") && !strings.HasSuffix(path, "/.") && !strings.HasSuffix(path, "/..") {
		return path
	}
	var segments []string
	for segment := range strings.SplitSeq(path, "/") {
		switch segment {
		case "", ".":
		case "..":
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
		default:
			segments = append(segments, segment)
		}
	}
	return "/" + strings.Join(segments, "/")
}

// stripForwarding drops what praxis never forwards: hop-by-hop headers and
// those under its reserved prefixes
func stripForwarding(block headerBlock, hopByHop []string) headerBlock {
	return slices.DeleteFunc(block, func(line headerLine) bool {
		return slices.Contains(hopByHop, line.name) || slices.ContainsFunc(reservedHeaderPrefixes, func(prefix string) bool {
			return strings.HasPrefix(line.name, prefix)
		})
	})
}

// respond is the header block a client gets for an upstream's response: each
// headers filter that ran removes, adds a line, then sets, last filter first
func (ran exchange) respond(backend headerBlock) headerBlock {
	block := stripForwarding(slices.Clone(backend), responseHopByHop)
	for _, filter := range slices.Backward(ran.responders) {
		block = block.without(lowered(filter.headers.ResponseRemove)...)
		for _, header := range filter.headers.ResponseAdd {
			block = append(block, headerLine{name: asciiLower(header.Name), value: header.Value})
		}
		for _, header := range filter.headers.ResponseSet {
			block = block.replaced(asciiLower(header.Name), header.Value)
		}
	}
	return stripForwarding(block, responseHopByHop)
}

func lowered(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, asciiLower(name))
	}
	return out
}

// length is the path length the router sorts and ranks a route by: a prefix
// counts without one trailing slash, and the root counts one
func (r *modelRoute) length() int {
	if r.Path != nil {
		return len(*r.Path)
	}
	return max(len(strings.TrimSuffix(*r.PathPrefix, "/")), 1)
}

func (r *modelRoute) exact() bool {
	return r.Path != nil
}

// sort orders the routes as the router does when it is built: stably, by
// path length with the longest first, and exact before prefix at equal length
func (router *modelRouter) sort() {
	router.sorted = slices.Clone(router.Routes)
	slices.SortStableFunc(router.sorted, func(left, right modelRoute) int {
		if left.length() != right.length() {
			return right.length() - left.length()
		}
		return boolRank(right.exact()) - boolRank(left.exact())
	})
}

// pick replaces the best match only with a strictly greater (exact, length,
// constraints), and stops at a match shorter than the best
func (router *modelRouter) pick(req request, pending *pendingRequest) (*modelRoute, error) {
	// the router reads the pending state of every header a route names first
	states := map[string]pendingState{}
	for at := range router.Routes {
		for name := range router.Routes[at].Headers {
			value, removed, set, err := pending.value(asciiLower(name))
			if err != nil {
				return nil, err
			}
			states[asciiLower(name)] = pendingState{value: value, removed: removed, set: set}
		}
	}
	var best *modelRoute
	var bestRank [3]int
	for at := range router.sorted {
		candidate := &router.sorted[at]
		if !candidate.matches(req, states, router.MultiLevel) {
			continue
		}
		constraints := len(candidate.Headers)
		if candidate.Host != nil {
			constraints++
		}
		rank := [3]int{boolRank(candidate.exact()), candidate.length(), constraints}
		if best == nil || slices.Compare(rank[:], bestRank[:]) > 0 {
			best, bestRank = candidate, rank
		}
		if candidate.length() < bestRank[1] {
			break
		}
	}
	return best, nil
}

// pendingState is a routed header as earlier filters left it
type pendingState struct {
	value        string
	removed, set bool
}

func (r *modelRoute) matches(req request, states map[string]pendingState, multiLevel bool) bool {
	if r.Path != nil {
		if req.path != *r.Path {
			return false
		}
	} else {
		// one trailing slash of the prefix is dropped, and the rest must end on a segment
		prefix := strings.TrimSuffix(*r.PathPrefix, "/")
		if prefix != "" && req.path != prefix && !strings.HasPrefix(req.path, prefix+"/") {
			return false
		}
	}
	if r.Host != nil && (req.host == "" || !modelHostMatches(*r.Host, req.host, multiLevel)) {
		return false
	}
	for name, want := range r.Headers {
		// the router sees what earlier filters queued before it sees the request
		state := states[asciiLower(name)]
		got, found := state.value, state.set
		if !state.set && !state.removed {
			got, found = req.header(name)
		}
		if !found || got != want {
			return false
		}
	}
	return true
}

// header looks a name up as http.HeaderMap does, in any ascii case; a value
// the router cannot read as visible ascii never matches
func (req request) header(name string) (string, bool) {
	for sent, value := range req.headers {
		if asciiEqualFold(sent, name) {
			return value, visibleASCII(value)
		}
	}
	return "", false
}

func visibleASCII(value string) bool {
	for at := range len(value) {
		if (value[at] < ' ' || value[at] > '~') && value[at] != '\t' {
			return false
		}
	}
	return true
}

// modelHostMatches compares a route host with a request Host header, which
// first loses its port and one trailing dot
func modelHostMatches(pattern, host string, multiLevel bool) bool {
	if strings.HasPrefix(host, "[") {
		if end := strings.Index(host, "]"); end >= 0 {
			host = host[:end+1]
		}
	} else {
		host, _, _ = strings.Cut(host, ":")
	}
	host = strings.TrimSuffix(host, ".")
	suffix, wildcard := strings.CutPrefix(pattern, "*.")
	if !wildcard {
		return asciiEqualFold(host, strings.TrimSuffix(pattern, "."))
	}
	suffix = "." + asciiLower(strings.TrimSuffix(suffix, "."))
	if len(host) <= len(suffix) || !asciiEqualFold(host[len(host)-len(suffix):], suffix) {
		return false
	}
	return multiLevel || !strings.Contains(host[:len(host)-len(suffix)], ".")
}

// asciiLower and asciiEqualFold fold case as the router does: bytewise, in
// ascii only
func asciiLower(text string) string {
	lowered := []byte(text)
	for at := range lowered {
		lowered[at] = lowerByte(lowered[at])
	}
	return string(lowered)
}

func asciiEqualFold(left, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for at := range len(left) {
		if lowerByte(left[at]) != lowerByte(right[at]) {
			return false
		}
	}
	return true
}

func lowerByte(char byte) byte {
	if char >= 'A' && char <= 'Z' {
		return char + 'a' - 'A'
	}
	return char
}

// modelCertificate is the secret praxis presents for an sni, none when the sni
// is empty: a lone certificate for every handshake, else an exact server
// name, then a wildcard for the sni's first label alone, then the default
func modelCertificate(certificates []Certificate, sni string) (ir.SecretRef, bool) {
	if len(certificates) == 1 {
		return certificates[0].Secret, true
	}
	name := asciiLower(strings.TrimSuffix(sni, "."))
	label, rest, split := strings.Cut(name, ".")
	for _, wildcard := range []bool{false, true} {
		for _, certificate := range certificates {
			for _, serverName := range certificate.ServerNames {
				suffix, isWildcard := strings.CutPrefix(asciiLower(serverName), "*.")
				switch {
				case name == "" || isWildcard != wildcard:
				case !wildcard && suffix == name, wildcard && split && label != "" && suffix == rest:
					return certificate.Secret, true
				}
			}
		}
	}
	for _, certificate := range certificates {
		if certificate.Default {
			return certificate.Secret, true
		}
	}
	return ir.SecretRef{}, false
}
