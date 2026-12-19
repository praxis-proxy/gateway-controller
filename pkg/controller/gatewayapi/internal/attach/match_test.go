package attach

import (
	"net/http"
	"testing"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// sameNamespaceRules is the intermediate form of the same-namespace Gateway
// serving rules.
func sameNamespaceRules(rules ...ir.Rule) *ir.Gateway {
	return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil, rules...))}}
}

func headerIs(name, value string) ir.HeaderMatch {
	return ir.HeaderMatch{Name: name, Value: value}
}

func requestHeaderModifier(modifier gatewayv1.HTTPHeaderFilter) gatewayv1.HTTPRouteFilter {
	return gatewayv1.HTTPRouteFilter{
		Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier, RequestHeaderModifier: &modifier,
	}
}

func requestRedirect(redirect gatewayv1.HTTPRequestRedirectFilter) gatewayv1.HTTPRouteFilter {
	return gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterRequestRedirect, RequestRedirect: &redirect}
}

func setHeaders(pairs ...string) []gatewayv1.HTTPHeader {
	var headers []gatewayv1.HTTPHeader
	for idx := 0; idx+1 < len(pairs); idx += 2 {
		headers = append(headers, gatewayv1.HTTPHeader{Name: gatewayv1.HTTPHeaderName(pairs[idx]), Value: pairs[idx+1]})
	}
	return headers
}

func irHeaders(pairs ...string) []ir.Header {
	var headers []ir.Header
	for idx := 0; idx+1 < len(pairs); idx += 2 {
		headers = append(headers, ir.Header{Name: pairs[idx], Value: pairs[idx+1]})
	}
	return headers
}

func TestMatchingConformance(t *testing.T) {
	v1, v2, v3 := forwardTo(group(1, infraV1...)), forwardTo(group(1, infraV2...)), forwardTo(group(1, infraV3...))

	run(t, []scenario{
		{
			name: "HTTPRouteExactPathMatching",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "exact-matching", parent("same-namespace"),
				rule(match(exact("/one")), backend("infra-backend-v1", 8080)),
				rule(match(exact("/two")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "exact-matching")},
			served: func(c *cluster) *ir.Gateway {
				return sameNamespaceRules(
					servedRule(c.source(infraNS, "exact-matching", 0), anyHost, []ir.Match{matchExact("/one")}, v1),
					servedRule(c.source(infraNS, "exact-matching", 1), anyHost, []ir.Match{matchExact("/two")}, v2))
			},
		},
		{
			name: "HTTPRouteHeaderMatching",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "header-matching", parent("same-namespace"),
				rule(match(header("version", "one")), backend("infra-backend-v1", 8080)),
				rule(match(header("version", "two")), backend("infra-backend-v2", 8080)),
				rule(match(header("version", "two"), header("color", "orange")), backend("infra-backend-v1", 8080)),
				rule(match(header("color", "blue")), match(header("color", "green")), backend("infra-backend-v1", 8080)),
				rule(match(header("color", "red")), match(header("color", "yellow")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "header-matching")},
			served: func(c *cluster) *ir.Gateway {
				source := func(idx int) ir.RuleSource { return c.source(infraNS, "header-matching", idx) }
				return sameNamespaceRules(
					servedRule(source(0), anyHost, []ir.Match{matchPrefix("/", headerIs("version", "one"))}, v1),
					servedRule(source(1), anyHost, []ir.Match{matchPrefix("/", headerIs("version", "two"))}, v2),
					servedRule(source(2), anyHost, []ir.Match{
						matchPrefix("/", headerIs("version", "two"), headerIs("color", "orange")),
					}, v1),
					servedRule(source(3), anyHost, []ir.Match{
						matchPrefix("/", headerIs("color", "blue")), matchPrefix("/", headerIs("color", "green")),
					}, v1),
					servedRule(source(4), anyHost, []ir.Match{
						matchPrefix("/", headerIs("color", "red")), matchPrefix("/", headerIs("color", "yellow")),
					}, v2))
			},
		},
		{
			name: "HTTPRouteMatching",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "matching", parent("same-namespace"),
				rule(match(prefix("/")), match(header("version", "one")), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/v2")), match(header("version", "two")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "matching")},
			served: func(c *cluster) *ir.Gateway {
				return sameNamespaceRules(
					servedRule(c.source(infraNS, "matching", 0), anyHost, []ir.Match{
						matchPrefix("/"), matchPrefix("/", headerIs("version", "one")),
					}, v1),
					servedRule(c.source(infraNS, "matching", 1), anyHost, []ir.Match{
						matchPrefix("/v2"), matchPrefix("/", headerIs("version", "two")),
					}, v2))
			},
		},
		{
			name: "HTTPRouteMatchingAcrossRoutes",
			cluster: conformanceBase().add(suiteSecrets(),
				route(infraNS, "matching-part1", parent("same-namespace"),
					gatewayv1.Hostname("example.com"), gatewayv1.Hostname("example.net"),
					rule(match(prefix("/")), match(header("version", "one")), backend("infra-backend-v1", 8080))),
				route(infraNS, "matching-part2", gatewayv1.Hostname("example.com"), parent("same-namespace"),
					rule(match(prefix("/v2")), match(header("version", "two")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 2)},
			routes:    []routeWant{accepted(infraNS, "matching-part1"), accepted(infraNS, "matching-part2")},
			served: func(c *cluster) *ir.Gateway {
				return sameNamespaceRules(
					servedRule(c.source(infraNS, "matching-part1", 0), []string{"example.com", "example.net"}, []ir.Match{
						matchPrefix("/"), matchPrefix("/", headerIs("version", "one")),
					}, v1),
					servedRule(c.source(infraNS, "matching-part2", 0), []string{"example.com"}, []ir.Match{
						matchPrefix("/v2"), matchPrefix("/", headerIs("version", "two")),
					}, v2))
			},
		},
		{
			name: "HTTPRoutePathMatchOrder",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "path-matching-order", parent("same-namespace"),
				rule(match(exact("/match")), backend("infra-backend-v1", 8080)),
				rule(match(exact("/match/exact")), backend("infra-backend-v2", 8080)),
				rule(match(exact("/match/exact/one")), backend("infra-backend-v3", 8080)),
				rule(match(prefix("/match/")), backend("infra-backend-v3", 8080)),
				rule(match(prefix("/match/prefix/")), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/match/prefix/one")), backend("infra-backend-v2", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "path-matching-order")},
			served: func(c *cluster) *ir.Gateway {
				source := func(idx int) ir.RuleSource { return c.source(infraNS, "path-matching-order", idx) }
				return sameNamespaceRules(
					servedRule(source(0), anyHost, []ir.Match{matchExact("/match")}, v1),
					servedRule(source(1), anyHost, []ir.Match{matchExact("/match/exact")}, v2),
					servedRule(source(2), anyHost, []ir.Match{matchExact("/match/exact/one")}, v3),
					// as written: a prefix matches whole segments, which the
					// compile step knows
					servedRule(source(3), anyHost, []ir.Match{matchPrefix("/match/")}, v3),
					servedRule(source(4), anyHost, []ir.Match{matchPrefix("/match/prefix/")}, v1),
					servedRule(source(5), anyHost, []ir.Match{matchPrefix("/match/prefix/one")}, v2))
			},
		},
		{
			name: "HTTPRouteRedirectHostAndStatus",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "redirect-host-and-status", parent("same-namespace"),
				rule(match(prefix("/hostname-redirect")), requestRedirect(gatewayv1.HTTPRequestRedirectFilter{
					Hostname: new(gatewayv1.PreciseHostname("example.org")),
				})),
				rule(match(prefix("/host-and-status")), requestRedirect(gatewayv1.HTTPRequestRedirectFilter{
					StatusCode: new(http.StatusMovedPermanently), Hostname: new(gatewayv1.PreciseHostname("example.org")),
				})))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "redirect-host-and-status")},
			served: func(c *cluster) *ir.Gateway {
				return sameNamespaceRules(
					servedRule(c.source(infraNS, "redirect-host-and-status", 0), anyHost,
						[]ir.Match{matchPrefix("/hostname-redirect")}, ir.Backend{},
						ir.Filter{Redirect: &ir.Redirect{Hostname: "example.org", StatusCode: http.StatusFound}}),
					servedRule(c.source(infraNS, "redirect-host-and-status", 1), anyHost,
						[]ir.Match{matchPrefix("/host-and-status")}, ir.Backend{},
						ir.Filter{Redirect: &ir.Redirect{Hostname: "example.org", StatusCode: http.StatusMovedPermanently}}))
			},
		},
		{
			name: "HTTPRouteRequestHeaderModifier",
			cluster: conformanceBase().add(suiteSecrets(), route(infraNS, "request-header-modifier", parent("same-namespace"),
				rule(match(prefix("/set")), requestHeaderModifier(gatewayv1.HTTPHeaderFilter{
					Set: setHeaders("X-Header-Set", "set-overwrites-values"),
				}), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/add")), requestHeaderModifier(gatewayv1.HTTPHeaderFilter{
					Add: setHeaders("X-Header-Add", "add-appends-values"),
				}), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/remove")), requestHeaderModifier(gatewayv1.HTTPHeaderFilter{
					Remove: []string{"X-Header-Remove"},
				}), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/multiple")), requestHeaderModifier(gatewayv1.HTTPHeaderFilter{
					Set:    setHeaders("X-Header-Set-1", "header-set-1", "X-Header-Set-2", "header-set-2"),
					Add:    setHeaders("X-Header-Add-1", "header-add-1", "X-Header-Add-2", "header-add-2", "X-Header-Add-3", "header-add-3"),
					Remove: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
				}), backend("infra-backend-v1", 8080)),
				rule(match(prefix("/case-insensitivity")), requestHeaderModifier(gatewayv1.HTTPHeaderFilter{
					Set:    setHeaders("X-Header-Set", "header-set"),
					Add:    setHeaders("X-Header-Add", "header-add"),
					Remove: []string{"X-Header-Remove"},
				}), backend("infra-backend-v1", 8080)))),
			gateway:   "same-namespace",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "request-header-modifier")},
			served: func(c *cluster) *ir.Gateway {
				source := func(idx int) ir.RuleSource { return c.source(infraNS, "request-header-modifier", idx) }
				modifies := func(modifier ir.HeaderModifier) ir.Filter { return ir.Filter{RequestHeaders: &modifier} }
				return sameNamespaceRules(
					servedRule(source(0), anyHost, []ir.Match{matchPrefix("/set")}, v1,
						modifies(ir.HeaderModifier{Set: irHeaders("X-Header-Set", "set-overwrites-values")})),
					servedRule(source(1), anyHost, []ir.Match{matchPrefix("/add")}, v1,
						modifies(ir.HeaderModifier{Add: irHeaders("X-Header-Add", "add-appends-values")})),
					servedRule(source(2), anyHost, []ir.Match{matchPrefix("/remove")}, v1,
						modifies(ir.HeaderModifier{Remove: []string{"X-Header-Remove"}})),
					servedRule(source(3), anyHost, []ir.Match{matchPrefix("/multiple")}, v1,
						modifies(ir.HeaderModifier{
							Set: irHeaders("X-Header-Set-1", "header-set-1", "X-Header-Set-2", "header-set-2"),
							Add: irHeaders("X-Header-Add-1", "header-add-1", "X-Header-Add-2", "header-add-2",
								"X-Header-Add-3", "header-add-3"),
							Remove: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
						})),
					servedRule(source(4), anyHost, []ir.Match{matchPrefix("/case-insensitivity")}, v1,
						modifies(ir.HeaderModifier{
							Set:    irHeaders("X-Header-Set", "header-set"),
							Add:    irHeaders("X-Header-Add", "header-add"),
							Remove: []string{"X-Header-Remove"},
						})))
			},
		},
	})
}
