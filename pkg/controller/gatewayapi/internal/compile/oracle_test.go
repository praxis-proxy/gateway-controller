package compile

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// an oracle for the rule gateway api serves a request from, evaluated per
// request over the rules as written; it shares nothing with the code under
// test, and compares hostnames label by label and paths segment by segment

// oracleHit is a rule match that fits a request on one of the rule's hostnames
type oracleHit struct {
	rule *ir.Rule

	exactHost  bool
	hostLength int
	exactPath  bool
	pathLength int
	method     bool
	headers    int
	created    time.Time
	// route is "namespace/name", which gateway api orders alphabetically
	route      string
	ruleIndex  int
	matchIndex int
}

// before reports whether Gateway API prefers hit: the most specific hostname,
// then an exact path, then the longest prefix, then a method, then the most
// header matches, then the oldest route, then "namespace/name" in alphabetical
// order, then rule and match order
func (hit oracleHit) before(other oracleHit) bool {
	switch {
	case hit.exactHost != other.exactHost:
		return hit.exactHost
	case hit.hostLength != other.hostLength:
		return hit.hostLength > other.hostLength
	case hit.exactPath != other.exactPath:
		return hit.exactPath
	case hit.pathLength != other.pathLength:
		return hit.pathLength > other.pathLength
	case hit.method != other.method:
		return hit.method
	case hit.headers != other.headers:
		return hit.headers > other.headers
	case !hit.created.Equal(other.created):
		return hit.created.Before(other.created)
	case hit.route != other.route:
		return hit.route < other.route
	case hit.ruleIndex != other.ruleIndex:
		return hit.ruleIndex < other.ruleIndex
	default:
		return hit.matchIndex < other.matchIndex
	}
}

// oracle returns the rule a port serves a request from, nil when no rule
// fits. skip says which rules of which listeners are not served
func oracle(port *ir.Port, skip func(listener string, source ir.RuleSource) bool, req request) *ir.Rule {
	if best := oracleBest(port, skip, req); best != nil {
		return best.rule
	}
	return nil
}

// oracleBest is the rule match a port serves a request from, nil for none:
// gateway api gives the request to the most specific listener whose hostname
// fits it, and serves it from that listener's routes alone. a request that
// is a withheld listener's is served from none
func oracleBest(port *ir.Port, skip func(listener string, source ir.RuleSource) bool, req request) *oracleHit {
	at, found := oracleListener(port, req.host)
	if !found || oracleWithheld(port, req.host, port.Listeners[at].Hostname) {
		return nil
	}
	listener := &port.Listeners[at]
	var best *oracleHit
	for number := range listener.Rules {
		rule := &listener.Rules[number]
		if skip(listener.Name, rule.Source) {
			continue
		}
		for _, hit := range oracleHits(rule, req) {
			if best == nil || hit.before(*best) {
				best = &hit
			}
		}
	}
	return best
}

func oracleHits(rule *ir.Rule, req request) []oracleHit {
	var hits []oracleHit
	for _, hostname := range rule.Hostnames {
		if !oracleHostFits(hostname, req.host) {
			continue
		}
		for number, match := range rule.Matches {
			// methods are compared as they are written
			if !oraclePathFits(match.Path, req.path) || !oracleHeadersFit(match.Headers, req) ||
				match.Method != "" && match.Method != req.verb() {
				continue
			}
			hits = append(hits, oracleHit{
				rule:       rule,
				exactHost:  hostname != "" && !strings.HasPrefix(hostname, "*"),
				hostLength: len(hostname),
				exactPath:  match.Path.Type == ir.PathExact,
				pathLength: len(match.Path.Value),
				method:     match.Method != "",
				headers:    len(match.Headers),
				created:    rule.Source.Created,
				route:      rule.Source.Namespace + "/" + rule.Source.Name,
				ruleIndex:  rule.Source.Index,
				matchIndex: number,
			})
		}
	}
	return hits
}

// oracleHostFits takes the host without its port, one trailing dot or case,
// and a wildcard for one or more labels
func oracleHostFits(hostname, sent string) bool {
	if hostname == "" {
		return true
	}
	if sent == "" {
		return false
	}
	name, _, _ := strings.Cut(asciiLower(sent), ":")
	got := strings.Split(strings.TrimSuffix(name, "."), ".")
	want := strings.Split(hostname, ".")
	if want[0] != "*" {
		return slices.Equal(got, want)
	}
	want = want[1:]
	return len(got) > len(want) && slices.Equal(got[len(got)-len(want):], want)
}

// oraclePathFits fits a prefix whose segments, less a trailing slash, start
// the path's
func oraclePathFits(match ir.PathMatch, path string) bool {
	if match.Type == ir.PathExact {
		return match.Value == path
	}
	want := strings.Split(strings.TrimSuffix(match.Value, "/"), "/")[1:]
	got := strings.Split(path, "/")[1:]
	return len(got) >= len(want) && slices.Equal(got[:len(want)], want)
}

func oracleHeadersFit(headers []ir.HeaderMatch, req request) bool {
	for _, header := range headers {
		fits := false
		for name, value := range req.headers {
			fits = fits || asciiLower(name) == header.Name && value == header.Value
		}
		if !fits {
			return false
		}
	}
	return true
}

// oracleListener is the listener gateway api gives a tls handshake or a
// request: the most specific whose hostname fits the sni or host, a wildcard
// standing for any number of labels, and the hostless one for none at all
func oracleListener(port *ir.Port, sni string) (int, bool) {
	best, found := 0, false
	for at := range port.Listeners {
		hostname := port.Listeners[at].Hostname
		if hostname != "" && (sni == "" || !oracleHostFits(hostname, sni)) {
			continue
		}
		if !found || oracleMoreSpecific(hostname, port.Listeners[best].Hostname) {
			best, found = at, true
		}
	}
	return best, found
}

// oracleWithheld reports whether a request is a withheld listener's rather
// than the served listener's whose hostname is given: one whose hostname
// fits the request too and is the more specific of the two
func oracleWithheld(port *ir.Port, host, served string) bool {
	for _, withheld := range port.Withheld {
		if withheld.Hostname != "" && host != "" && oracleHostFits(withheld.Hostname, host) &&
			oracleMoreSpecific(withheld.Hostname, served) {
			return true
		}
	}
	return false
}

// oracleMoreSpecific orders listener hostnames: exact, then the wildcard with
// more labels, then none
func oracleMoreSpecific(hostname, other string) bool {
	rank := func(name string) (bool, int) {
		if name == "" {
			return false, -1
		}
		return !strings.HasPrefix(name, "*."), strings.Count(name, ".")
	}
	exact, labels := rank(hostname)
	otherExact, otherLabels := rank(other)
	if exact != otherExact {
		return exact
	}
	return labels > otherLabels
}

// oracleModify is what gateway api makes of a header block under a header
// filter, as header names to their values in order: equivalent names in one
// list count once, the first; a remove drops every value, a set replaces
// them, an add appends one
func oracleModify(block headerBlock, from *ir.HeaderModifier) map[string][]string {
	values := map[string][]string{}
	for _, line := range block {
		values[line.name] = append(values[line.name], line.value)
	}
	return oracleModifyValues(values, from)
}

func oracleModifyValues(values map[string][]string, from *ir.HeaderModifier) map[string][]string {
	if from == nil {
		return values
	}
	firsts := func(headers []ir.Header) []ir.Header {
		var kept []ir.Header
		for _, header := range headers {
			if !slices.ContainsFunc(kept, func(other ir.Header) bool { return strings.EqualFold(other.Name, header.Name) }) {
				kept = append(kept, header)
			}
		}
		return kept
	}
	for _, name := range from.Remove {
		delete(values, strings.ToLower(name))
	}
	for _, header := range firsts(from.Set) {
		values[strings.ToLower(header.Name)] = []string{header.Value}
	}
	for _, header := range firsts(from.Add) {
		name := strings.ToLower(header.Name)
		values[name] = append(values[name], header.Value)
	}
	return values
}

// oracleRedirect is gateway api's redirect for a request a rule took through
// one of its matches, on a listener of a port: the status, 302 unless given;
// the scheme given or the listener's; the hostname given or the request's; the
// port given, else the given scheme's, else the listener's, written only where
// it is not the scheme's own; the path as given, or the request's with the
// matched prefix replaced as the api's table has it, or as it is; the query
func oracleRedirect(redirect *ir.Redirect, matched ir.PathMatch, port *ir.Port, req request) (int, string) {
	status := redirect.StatusCode
	if status == 0 {
		status = 302
	}
	scheme := redirect.Scheme
	if scheme == "" {
		scheme = map[ir.Protocol]string{ir.ProtocolHTTP: "http", ir.ProtocolHTTPS: "https"}[port.Protocol]
	}
	host := redirect.Hostname
	if host == "" {
		host = req.host
		if at := strings.LastIndex(host, ":"); at >= 0 && !strings.HasSuffix(host, "]") {
			host = host[:at]
		}
	}
	number := redirect.Port
	if number == 0 {
		number = map[string]int32{"http": 80, "https": 443, "": port.Number}[redirect.Scheme]
	}
	if (scheme != "http" || number != 80) && (scheme != "https" || number != 443) {
		host += fmt.Sprintf(":%d", number)
	}
	path := req.path
	switch {
	case redirect.Path == nil:
	case redirect.Path.ReplaceFullPath != nil:
		path = *redirect.Path.ReplaceFullPath
	default:
		prefix := strings.TrimSuffix(matched.Value, "/")
		path = strings.TrimSuffix(*redirect.Path.ReplacePrefixMatch, "/") + path[len(prefix):]
		if path == "" {
			path = "/"
		}
	}
	location := scheme + "://" + host + path
	if req.query != "" {
		location += "?" + req.query
	}
	return status, location
}

// oracleForward is what gateway api forwards a request with under a rule's
// filters, in their order: the request's headers changed by a header filter,
// its host replaced by a rewrite, its path replaced whole or past the matched
// prefix as the api's table has it; the query kept
func oracleForward(rule *ir.Rule, matched ir.PathMatch, req request) (string, map[string][]string) {
	values := oracleModify(req.block(), nil)
	path := req.path
	for _, filter := range rule.Filters {
		switch {
		case filter.RequestHeaders != nil:
			values = oracleModifyValues(values, filter.RequestHeaders)
		case filter.Rewrite != nil:
			if filter.Rewrite.Hostname != "" {
				values["host"] = []string{filter.Rewrite.Hostname}
			}
			switch modifier := filter.Rewrite.Path; {
			case modifier == nil:
			case modifier.ReplaceFullPath != nil:
				path = *modifier.ReplaceFullPath
			default:
				prefix := strings.TrimSuffix(matched.Value, "/")
				path = strings.TrimSuffix(*modifier.ReplacePrefixMatch, "/") + req.path[len(prefix):]
				if path == "" {
					path = "/"
				}
			}
		}
	}
	if req.query != "" {
		path += "?" + req.query
	}
	return path, values
}

// oracleIntersect is a route's hostnames on a listener as gateway api has
// them: a route hostname within the listener's, or the listener's within a
// route wildcard, or the other's when either is empty; none when they share
// no name
func oracleIntersect(listener string, route []string) []string {
	if len(route) == 0 {
		return []string{listener}
	}
	if listener == "" {
		return route
	}
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	within := func(narrow, wide string) bool {
		suffix, wildcard := strings.CutPrefix(wide, "*.")
		if !wildcard {
			return narrow == wide
		}
		name := strings.TrimPrefix(narrow, "*")
		return strings.HasSuffix(name, "."+suffix) && len(name) > len(suffix)+1 || narrow == wide
	}
	for _, name := range route {
		switch {
		case within(name, listener):
			add(name)
		case within(listener, name):
			add(listener)
		}
	}
	return out
}
