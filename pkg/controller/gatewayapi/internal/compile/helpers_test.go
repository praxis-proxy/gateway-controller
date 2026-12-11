package compile

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

var testEpoch = time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)

// testRule is rule 0 of route name in namespace "ns", created at testEpoch,
// matching any host and forwarding to an address of its own
func testRule(name string, matches ...ir.Match) ir.Rule {
	return ir.Rule{
		Source:    ir.RuleSource{Namespace: "ns", Name: name, Created: testEpoch},
		Hostnames: []string{""},
		Matches:   matches,
		Backend:   forwardTo("10.0.0.1"),
	}
}

func onHosts(rule ir.Rule, hostnames ...string) ir.Rule {
	rule.Hostnames = hostnames
	return rule
}

func inNamespace(rule ir.Rule, namespace string) ir.Rule {
	rule.Source.Namespace = namespace
	return rule
}

func createdAfter(rule ir.Rule, hours int) ir.Rule {
	rule.Source.Created = testEpoch.Add(time.Duration(hours) * time.Hour)
	return rule
}

func ruleIndex(rule ir.Rule, index int) ir.Rule {
	rule.Source.Index = index
	return rule
}

func answering(rule ir.Rule, status int) ir.Rule {
	rule.Backend = ir.Backend{Status: status}
	return rule
}

func withBackend(rule ir.Rule, backend ir.Backend) ir.Rule {
	rule.Backend = backend
	return rule
}

// prefix and exact take headers as "name=value"
func prefix(value string, headers ...string) ir.Match {
	return ir.Match{Path: ir.PathMatch{Type: ir.PathPrefix, Value: value}, Headers: headerMatches(headers)}
}

func exact(value string, headers ...string) ir.Match {
	return ir.Match{Path: ir.PathMatch{Type: ir.PathExact, Value: value}, Headers: headerMatches(headers)}
}

func headerMatches(headers []string) []ir.HeaderMatch {
	if len(headers) == 0 {
		return nil
	}
	matches := make([]ir.HeaderMatch, 0, len(headers))
	for _, header := range headers {
		name, value, _ := strings.Cut(header, "=")
		matches = append(matches, ir.HeaderMatch{Name: name, Value: value})
	}
	return matches
}

// forwardTo is one group of weight one with an endpoint on port 8080 at each address
func forwardTo(addresses ...string) ir.Backend {
	return ir.Backend{Groups: []ir.EndpointGroup{group(1, addresses...)}}
}

func group(weight int32, addresses ...string) ir.EndpointGroup {
	endpoints := ir.EndpointGroup{Weight: weight}
	for _, address := range addresses {
		endpoints.Endpoints = append(endpoints.Endpoints, ir.Endpoint{Address: address, Port: 8080})
	}
	return endpoints
}

// httpGateway serves the rules on port 80 through one listener named "http"
func httpGateway(rules ...ir.Rule) *ir.Gateway {
	return &ir.Gateway{Ports: []ir.Port{httpPort(80, rules...)}}
}

func httpPort(number int32, rules ...ir.Rule) ir.Port {
	return ir.Port{Number: number, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{{Name: "http", Rules: rules}}}
}

// mustCompile compiles with the given marker limit and fails the test when
// the output breaks a structural rule
func mustCompile(t *testing.T, gw *ir.Gateway, markerLimit int) *Output {
	t.Helper()
	out, err := compile(gw, Options{Image: "praxis:test"}, markerLimit)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if problems := structureProblems(out); len(problems) > 0 {
		t.Fatalf("structure:\n%s", strings.Join(problems, "\n"))
	}
	return out
}

// pipelineOf decodes the pipeline of the listener for a gateway port
func pipelineOf(t *testing.T, out *Output, port int32) []modelFilter {
	t.Helper()
	filters, err := portPipeline(out, port)
	if err != nil {
		t.Fatal(err)
	}
	return filters
}

func portPipeline(out *Output, port int32) ([]modelFilter, error) {
	if out.Spec == nil {
		return nil, fmt.Errorf("no spec")
	}
	name := fmt.Sprintf("port-%d", port)
	at := slices.IndexFunc(out.Spec.Listeners, func(listener praxisv1alpha1.Listener) bool { return listener.Name == name })
	if at < 0 {
		return nil, fmt.Errorf("no listener %q", name)
	}
	return decodePipeline(out.Spec, &out.Spec.Listeners[at])
}

// describeRoutes writes the table in config order, one route a line, as
// "host kind:path headers +markers -> cluster", with "any" for no host and
// the cluster without its hash
func describeRoutes(filters []modelFilter) []string {
	routes := routerOf(filters).Routes
	lines := make([]string, 0, len(routes))
	for _, emitted := range routes {
		parts := []string{"any"}
		if emitted.Host != nil {
			parts[0] = *emitted.Host
		}
		if emitted.Path != nil {
			parts = append(parts, "exact:"+*emitted.Path)
		} else {
			parts = append(parts, "prefix:"+*emitted.PathPrefix)
		}
		var headers []string
		markers := 0
		for name, value := range emitted.Headers {
			if strings.HasPrefix(name, markerHeaderPrefix) {
				markers++
			} else {
				headers = append(headers, name+"="+value)
			}
		}
		slices.Sort(headers)
		if len(headers) > 0 {
			parts = append(parts, strings.Join(headers, ","))
		}
		if markers > 0 {
			parts = append(parts, fmt.Sprintf("+%d", markers))
		}
		lines = append(lines, strings.Join(append(parts, "->", unhashed(emitted.Cluster)), " "))
	}
	return lines
}

// unhashed drops the hash a cluster name ends with
func unhashed(cluster string) string {
	return cluster[:strings.LastIndex(cluster, "-")]
}

// markersSet returns the headers the pipeline sets before routing
func markersSet(filters []modelFilter) []string {
	var names []string
	for _, filter := range filters {
		for _, set := range filter.headers.RequestSet {
			names = append(names, set.Name+"="+set.Value)
		}
	}
	return names
}

func routerOf(filters []modelFilter) *modelRouter {
	for at := range filters {
		if filters[at].router != nil {
			return filters[at].router
		}
	}
	return &modelRouter{}
}

func compiledJSON(t *testing.T, gw *ir.Gateway, limit int) string {
	t.Helper()
	out, err := compile(gw, Options{Image: "praxis"}, limit)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}
