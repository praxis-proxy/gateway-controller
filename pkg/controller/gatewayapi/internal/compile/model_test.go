package compile

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

var (
	modelSeed  = flag.Uint64("compile.seed", 1, "seed for the gateways and requests of the model test")
	modelCases = flag.Int("compile.cases", 400, "number of gateways the model test generates")
)

// requests sampled per port
const modelSample = 150

// small pools, so that unrelated rules overlap all the time: nested exact and
// wildcard names, nested exact and prefix paths, trailing slashes
var (
	poolHostnames = []string{
		"", "example.com", "a.example.com", "b.example.com", "x.a.example.com",
		"*.example.com", "*.a.example.com", "*.com", "other.org", "*.org",
	}
	poolPaths = []ir.PathMatch{
		{Type: ir.PathPrefix, Value: "/"}, {Type: ir.PathPrefix, Value: "/a"}, {Type: ir.PathPrefix, Value: "/a/"},
		{Type: ir.PathPrefix, Value: "/a/b"}, {Type: ir.PathPrefix, Value: "/a/b/c"}, {Type: ir.PathPrefix, Value: "/ab"},
		{Type: ir.PathPrefix, Value: "/b"}, {Type: ir.PathExact, Value: "/"}, {Type: ir.PathExact, Value: "/a"},
		{Type: ir.PathExact, Value: "/a/"}, {Type: ir.PathExact, Value: "/a/b"}, {Type: ir.PathExact, Value: "/a/b/c"},
		{Type: ir.PathExact, Value: "/b"},
	}
	poolHeaderNames  = []string{"x-a", "x-b", "x-c"}
	poolHeaderValues = []string{"1", "2"}
	poolMethods      = []string{"GET", "POST", "PUT"}
	// requests also come with a method no match names
	poolRequestMethods = []string{"GET", "POST", "PUT", "DELETE"}

	poolRequestHosts = []string{
		"", "example.com", "a.example.com", "b.example.com", "x.a.example.com", "y.a.example.com",
		"z.y.a.example.com", "c.example.com", "foo.com", "other.org", "w.other.org", "unknown.net",
	}
	poolRequestPaths = []string{
		"/", "/a", "/a/", "/a/b", "/a/b/", "/a/b/c", "/a/b/c/d", "/a/x", "/ab", "/abc", "/b", "/b/x", "/c",
	}
	// marker limits low enough that rules are left out for want of markers
	poolMarkerLimits = []int{0, 1, 2, maxMarkers}
)

// TestModel is the acceptance test for precedence: requests through the praxis
// model of a compiled random gateway must end where the oracle says, at the
// rule gateway api serves them from or at 404
func TestModel(t *testing.T) {
	t.Parallel()
	var gateways, requests, shadowed, padded atomic.Int64
	workers := runtime.GOMAXPROCS(0)
	t.Run("gateways", func(t *testing.T) {
		for worker := range workers {
			t.Run(fmt.Sprintf("worker-%d", worker), func(t *testing.T) {
				t.Parallel()
				for number := worker; number < *modelCases; number += workers {
					stats := modelCase(t, *modelSeed, number)
					gateways.Add(1)
					requests.Add(stats.requests)
					shadowed.Add(stats.shadows)
					padded.Add(stats.padded)
				}
			})
		}
	})
	t.Logf("seed %d: %d gateways, %d requests, %d shadow routes, %d padded routes",
		*modelSeed, gateways.Load(), requests.Load(), shadowed.Load(), padded.Load())
}

type modelStats struct {
	requests, shadows, padded int64
}

// modelCase generates gateway number of a seed and checks it
func modelCase(t *testing.T, seed uint64, number int) modelStats {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, uint64(number))) //nolint:gosec // a reproducible test needs a seeded generator
	gw := randomGateway(rng)
	limit := poolMarkerLimits[rng.IntN(len(poolMarkerLimits))]
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("seed %d gateway %d, marker limit %d: %s\n%s", seed, number, limit, fmt.Sprintf(format, args...), dump(gw))
	}
	out, err := compile(gw, Options{Image: "praxis"}, limit)
	if err != nil {
		fail("compile: %v", err)
	}
	if problems := structureProblems(out); len(problems) > 0 {
		fail("structure: %s", strings.Join(problems, "; "))
	}
	if again := compiledJSON(t, shuffled(rng, gw), limit); again != compiledJSON(t, gw, limit) {
		fail("the order of rules within a listener changed the output")
	}
	// praxis can serve each generated rule and listener on its own, so none
	// may be left out, least of all for the sake of another rule
	if len(out.Unserved) > 0 || len(out.UnservedListeners) > 0 {
		fail("left out %+v and listeners %+v", out.Unserved, out.UnservedListeners)
	}
	var stats modelStats
	for at := range gw.Ports {
		port := &gw.Ports[at]
		filters, err := portPipeline(out, port.Number)
		if err != nil {
			fail("port %d: %v", port.Number, err)
		}
		shadows, padded, markers := countRoutes(port, filters)
		if markers > limit {
			fail("port %d: a route requires %d markers", port.Number, markers)
		}
		stats.shadows += int64(shadows)
		stats.padded += int64(padded)
		for _, req := range modelRequests(rng) {
			want := outcome{status: 404}
			if rule := oracle(port, serveAll, req); rule != nil {
				want = ruleOutcome(rule)
			}
			got, err := serve(filters, req)
			if err != nil {
				fail("port %d: %+v: %v", port.Number, req, err)
			}
			// which endpoints, not in which order
			slices.Sort(got.endpoints)
			if got.status != want.status || !slices.Equal(got.endpoints, want.endpoints) {
				fail("port %d: %+v: got %v, want %v\nroutes: %s", port.Number, req, got, want, dump(routerOf(filters).Routes))
			}
			stats.requests++
		}
	}
	return stats
}

// dump writes a value out for a failure message
func dump(value any) string {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err.Error()
	}
	return string(raw)
}

// countRoutes returns how many of the emitted routes are shadows, which no
// rule match on one of its rule's hostnames spells out, how many require
// markers, and the most markers one requires
func countRoutes(port *ir.Port, filters []modelFilter) (int, int, int) {
	written := map[string]bool{}
	for _, listener := range port.Listeners {
		for _, rule := range listener.Rules {
			for _, match := range rule.Matches {
				headers := map[string]string{}
				for _, header := range match.Headers {
					headers[header.Name] = header.Value
				}
				for _, hostname := range rule.Hostnames {
					written[routeKey(hostname, match.Path.Type == ir.PathExact, match.Path.Value, headers)] = true
				}
			}
		}
	}
	shadows, padded, markers := 0, 0, 0
	for _, emitted := range routerOf(filters).Routes {
		headers := map[string]string{}
		for name, value := range emitted.Headers {
			if !strings.HasPrefix(name, markerHeaderPrefix) {
				headers[name] = value
			}
		}
		if len(headers) < len(emitted.Headers) {
			padded++
		}
		markers = max(markers, len(emitted.Headers)-len(headers))
		host, path := "", ""
		if emitted.Host != nil {
			host = *emitted.Host
		}
		if emitted.Path != nil {
			path = *emitted.Path
		} else {
			path = *emitted.PathPrefix
		}
		if !written[routeKey(host, emitted.Path != nil, path, headers)] {
			shadows++
		}
	}
	return shadows, padded, markers
}

func routeKey(host string, exact bool, path string, headers map[string]string) string {
	if !exact {
		path = strings.TrimSuffix(path, "/")
	}
	return fmt.Sprint(host, exact, path, headers)
}

// ruleOutcome is where a request the rule serves must end
func ruleOutcome(rule *ir.Rule) outcome {
	if rule.Backend.Status != 0 {
		return outcome{status: rule.Backend.Status}
	}
	var endpoints []string
	for _, group := range rule.Backend.Groups {
		for _, member := range group.Endpoints {
			endpoints = append(endpoints, fmt.Sprintf("%s:%d", member.Address, member.Port))
		}
	}
	slices.Sort(endpoints)
	return outcome{endpoints: slices.Compact(endpoints)}
}

// shuffled returns a copy of gw with the rules of each listener in another order
func shuffled(rng *rand.Rand, gw *ir.Gateway) *ir.Gateway {
	mixed := &ir.Gateway{Ports: slices.Clone(gw.Ports)}
	for at := range mixed.Ports {
		mixed.Ports[at].Listeners = slices.Clone(mixed.Ports[at].Listeners)
		for listener := range mixed.Ports[at].Listeners {
			rules := slices.Clone(mixed.Ports[at].Listeners[listener].Rules)
			rng.Shuffle(len(rules), func(left, right int) { rules[left], rules[right] = rules[right], rules[left] })
			mixed.Ports[at].Listeners[listener].Rules = rules
		}
	}
	return mixed
}

// randomGateway makes one or two ports of up to three listeners each, and up
// to six routes attached to some of them, with the hostnames gateway api gives
// a route on each listener
func randomGateway(rng *rand.Rand) *ir.Gateway {
	gw := &ir.Gateway{}
	for _, number := range []int32{80, 8080}[:1+rng.IntN(2)] {
		port := ir.Port{Number: number, Protocol: ir.ProtocolHTTP}
		hostnames := randomSubset(rng, poolListenerHostnames, 1+rng.IntN(3))
		// one port in three with listeners to spare withholds its last
		served := len(hostnames)
		if served > 1 && rng.IntN(3) == 0 {
			served--
		}
		for at, hostname := range hostnames[:served] {
			port.Listeners = append(port.Listeners, ir.Listener{Name: fmt.Sprintf("listener-%d-%d", number, at), Hostname: hostname})
		}
		for at, hostname := range hostnames[served:] {
			port.Withheld = append(port.Withheld, ir.Withheld{Name: fmt.Sprintf("withheld-%d-%d", number, at), Hostname: hostname})
		}
		gw.Ports = append(gw.Ports, port)
	}
	epoch := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for route := range 1 + rng.IntN(6) {
		source := ir.RuleSource{
			// "ns-a/..." sorts before "ns/...", though "ns" sorts before "ns-a"
			Namespace: []string{"ns", "ns-a", "other"}[rng.IntN(3)],
			Name:      fmt.Sprintf("route-%d", route),
			// few distinct times, so that ties fall through to the names
			Created: epoch.Add(time.Duration(rng.IntN(3)) * time.Hour),
		}
		rules := make([]ir.Rule, 0, 3)
		for index := range 1 + rng.IntN(3) {
			source.Index = index
			rules = append(rules, ir.Rule{Source: source, Matches: randomMatches(rng), Backend: randomBackend(rng, route, index)})
		}
		hostnames := randomSubset(rng, poolHostnames[1:], rng.IntN(4))
		for at := range gw.Ports {
			for listener := range gw.Ports[at].Listeners {
				effective := oracleIntersect(gw.Ports[at].Listeners[listener].Hostname, hostnames)
				if rng.IntN(3) == 0 || len(effective) == 0 {
					continue
				}
				for _, rule := range rules {
					rule.Hostnames = effective
					gw.Ports[at].Listeners[listener].Rules = append(gw.Ports[at].Listeners[listener].Rules, rule)
				}
			}
		}
	}
	return gw
}

func randomMatches(rng *rand.Rand) []ir.Match {
	matches := make([]ir.Match, 0, 3)
	for range 1 + rng.IntN(3) {
		match := ir.Match{Path: poolPaths[rng.IntN(len(poolPaths))]}
		if rng.IntN(3) == 0 {
			match.Method = poolMethods[rng.IntN(len(poolMethods))]
		}
		// none or one header most of the time, and sometimes all three
		for _, name := range randomSubset(rng, poolHeaderNames, []int{0, 0, 1, 1, 2, 3}[rng.IntN(6)]) {
			match.Headers = append(match.Headers, ir.HeaderMatch{Name: name, Value: poolHeaderValues[rng.IntN(len(poolHeaderValues))]})
		}
		matches = append(matches, match)
	}
	return matches
}

// randomBackend gives every rule a backend no other rule has, so that where
// a request ended says which rule served it
func randomBackend(rng *rand.Rand, route, rule int) ir.Backend {
	if rng.IntN(6) == 0 {
		return ir.Backend{Status: 500 + route*10 + rule}
	}
	var backend ir.Backend
	for group := range 1 + rng.IntN(2) {
		endpoints := ir.EndpointGroup{Weight: 1 + rng.Int32N(5)}
		for member := range 1 + rng.IntN(3) {
			endpoints.Endpoints = append(endpoints.Endpoints, ir.Endpoint{
				Address: fmt.Sprintf("10.%d.%d.%d", route, rule, group*10+member), Port: 8080,
			})
		}
		// now and then two groups share an endpoint
		if group > 0 && rng.IntN(4) == 0 {
			endpoints.Endpoints = append(endpoints.Endpoints, backend.Groups[0].Endpoints[0])
		}
		backend.Groups = append(backend.Groups, endpoints)
	}
	return backend
}

func randomSubset[T any](rng *rand.Rand, pool []T, size int) []T {
	picked := make([]T, 0, size)
	for _, at := range rng.Perm(len(pool))[:size] {
		picked = append(picked, pool[at])
	}
	return picked
}

// modelRequests returns a sample of the combinations of host, path, method and
// headers in the pools, each written the way some client might write it
func modelRequests(rng *rand.Rand) []request {
	var requests []request
	values := append([]string{""}, poolHeaderValues...)
	for _, host := range poolRequestHosts {
		for _, path := range poolRequestPaths {
			for _, method := range poolRequestMethods {
				for combination := range len(values) * len(values) * len(values) {
					headers := map[string]string{}
					for _, name := range poolHeaderNames {
						if value := values[combination%len(values)]; value != "" {
							headers[name] = value
						}
						combination /= len(values)
					}
					requests = append(requests, request{host: host, path: path, headers: headers, method: method})
				}
			}
		}
	}
	rng.Shuffle(len(requests), func(left, right int) { requests[left], requests[right] = requests[right], requests[left] })
	requests = requests[:modelSample]
	for at := range requests {
		requests[at] = respell(rng, requests[at])
	}
	return requests
}

// respell changes how a request is written without changing what it asks
// for: the case of the host and of header names, a port or a trailing dot on
// the host, and a header no rule matches
func respell(rng *rand.Rand, req request) request {
	if req.host != "" {
		switch rng.IntN(5) {
		case 0:
			req.host = strings.ToUpper(req.host)
		case 1:
			req.host += ":8080"
		case 2:
			req.host += "."
		case 3:
			req.host = strings.ToUpper(req.host[:1]) + req.host[1:] + ".:443"
		}
	}
	headers := map[string]string{}
	for name, value := range req.headers {
		if rng.IntN(3) == 0 {
			name = strings.ToUpper(name)
		}
		headers[name] = value
	}
	if rng.IntN(4) == 0 {
		headers["x-unrelated"] = "1"
	}
	req.headers = headers
	return req
}
