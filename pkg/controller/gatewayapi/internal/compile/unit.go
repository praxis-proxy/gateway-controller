package compile

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	// a cluster name doubles as the cluster's tag, which praxis limits
	clusterNameLimit = 64
	clusterHashChars = 12
)

// praxis answers 400 to a client that sends a header under one of these
var reservedHeaderPrefixes = []string{"x-praxis-", "x-ext-protocol-", "x-ext-agent-"}

// unservedError says why praxis cannot serve a rule as gateway api defines it
type unservedError struct {
	message string
}

func (e *unservedError) Error() string {
	return e.message
}

func unserved(format string, args ...any) error {
	return &unservedError{message: fmt.Sprintf(format, args...)}
}

// unit is a rule on one port, merged across its listeners, and one cluster
type unit struct {
	source ir.RuleSource
	// route is "namespace/name", the order gateway api settles ties between
	// routes of one age by
	route string
	// name is the cluster's name and its tag
	name string
	rule *ir.Rule
	// attachments are the rule's hostnames on each listener it is attached to
	attachments []attachment
	matches     []match
	// refusal is set when the rule is left out, and says why
	refusal string
	// blocker is set on a listener's catch-all, which answers 404 to what
	// the listener's own rules do not take
	blocker *ir.Listener
}

// attachment is a listener a rule is attached to, by index into the port's
// listeners, and the rule's hostnames on it in lower case
type attachment struct {
	listener int
	hosts    []string
}

// listeners are the indices of the listeners a unit is attached to
func (u *unit) attachedTo(listener int) bool {
	return slices.ContainsFunc(u.attachments, func(on attachment) bool { return on.listener == listener })
}

func compareSources(left, right *unit) int {
	return cmp.Or(cmp.Compare(left.route, right.route), cmp.Compare(left.source.Index, right.source.Index))
}

func compareRuleSources(left, right ir.RuleSource) int {
	return cmp.Or(
		cmp.Compare(left.Namespace+"/"+left.Name, right.Namespace+"/"+right.Name),
		cmp.Compare(left.Index, right.Index),
	)
}

// collectUnits leaves out the rules of the skipped listeners
func collectUnits(port *ir.Port, skipped map[int]string) ([]*unit, error) {
	type key struct {
		namespace, name string
		index           int
	}
	var units []*unit
	bySource := map[key]*unit{}
	byName := map[string]bool{}
	for at := range port.Listeners {
		if _, skip := skipped[at]; skip {
			continue
		}
		for number := range port.Listeners[at].Rules {
			rule := &port.Listeners[at].Rules[number]
			source := key{namespace: rule.Source.Namespace, name: rule.Source.Name, index: rule.Source.Index}
			merged, err := mergeRule(bySource[source], rule)
			if err == nil && bySource[source] == nil && byName[merged.name] {
				err = fmt.Errorf("cluster name %q is taken by another rule", merged.name)
			}
			if err == nil {
				err = merged.attach(at, rule.Hostnames)
			}
			if err != nil {
				return nil, fmt.Errorf("listener %q: rule %d of %s/%s: %w",
					port.Listeners[at].Name, rule.Source.Index, rule.Source.Namespace, rule.Source.Name, err)
			}
			if bySource[source] == nil {
				bySource[source], byName[merged.name] = merged, true
				units = append(units, merged)
			}
		}
	}
	slices.SortFunc(units, compareSources)
	return units, nil
}

// mergeRule checks a rule against the unit an earlier listener gave it
func mergeRule(known *unit, rule *ir.Rule) (*unit, error) {
	if len(rule.Hostnames) == 0 || len(rule.Matches) == 0 {
		return nil, errors.New("a rule needs a hostname and a match")
	}
	if known != nil {
		if !known.source.Created.Equal(rule.Source.Created) ||
			!equality.Semantic.DeepEqual(known.rule.Matches, rule.Matches) ||
			!equality.Semantic.DeepEqual(known.rule.Filters, rule.Filters) ||
			!equality.Semantic.DeepEqual(known.rule.Backend, rule.Backend) {
			return nil, errors.New("differs between listeners of one port in more than its hostnames")
		}
		return known, nil
	}
	matches := make([]match, 0, len(rule.Matches))
	for number := range rule.Matches {
		compiled, err := compileMatch(&rule.Matches[number])
		if err != nil {
			return nil, fmt.Errorf("match %d: %w", number, err)
		}
		matches = append(matches, compiled)
	}
	return &unit{
		source: rule.Source, route: rule.Source.Namespace + "/" + rule.Source.Name,
		name: clusterName(rule.Source), rule: rule, matches: matches,
	}, nil
}

// compileMatch carries a method as a header that a filter before the router
// sets for requests of that method alone
func compileMatch(from *ir.Match) (match, error) {
	key, err := newPathKey(from.Path)
	if err != nil {
		return match{}, err
	}
	headers := from.Headers
	if from.Method != "" {
		if !isToken(strings.ToLower(from.Method)) {
			return match{}, fmt.Errorf("method %q is not a token", from.Method)
		}
		headers = append(slices.Clone(headers), ir.HeaderMatch{Name: methodHeader, Value: strings.ToLower(from.Method)})
	}
	set, err := newHeaderSet(headers)
	if err != nil {
		return match{}, err
	}
	return match{path: key, length: len(from.Path.Value), headers: set, method: from.Method != ""}, nil
}

func (u *unit) attach(listener int, hostnames []string) error {
	on := attachment{listener: listener}
	for _, hostname := range hostnames {
		host := strings.ToLower(hostname)
		// what the praxis router takes: a name, or one under a leading "*."
		if name := strings.TrimPrefix(host, wildcardPrefix); host != "" && (name == "" || strings.ContainsAny(name, "*:")) {
			return fmt.Errorf("hostname %q is neither a name nor a wildcard", hostname)
		}
		if !slices.Contains(on.hosts, host) {
			on.hosts = append(on.hosts, host)
		}
	}
	if u.attachedTo(listener) {
		return errors.New("is attached to one listener twice")
	}
	u.attachments = append(u.attachments, on)
	return nil
}

// redirect is the rule's redirect, which answers in place of its backend
func (u *unit) redirect() *ir.Redirect {
	for at := range u.rule.Filters {
		if u.rule.Filters[at].Redirect != nil {
			return u.rule.Filters[at].Redirect
		}
	}
	return nil
}

func (u *unit) admit() error {
	if err := admitFilters(u.rule); err != nil {
		return err
	}
	for number := range u.rule.Matches {
		if err := admitMatch(&u.rule.Matches[number]); err != nil {
			return err
		}
	}
	return nil
}

func admitMatch(from *ir.Match) error {
	for _, header := range from.Headers {
		for _, prefix := range reservedHeaderPrefixes {
			if strings.HasPrefix(header.Name, prefix) {
				return unserved("header match on %q: Praxis rejects requests that carry a header under %s", header.Name, prefix)
			}
		}
		if !readableValue(header.Value) {
			return unserved("header match on %q: Praxis cannot match a value outside visible ASCII", header.Name)
		}
	}
	return nil
}

// readableValue reports whether the router could read a request header with
// this value: it reads visible ascii, spaces and tabs only
func readableValue(value string) bool {
	for at := range len(value) {
		if (value[at] < ' ' || value[at] > '~') && value[at] != '\t' {
			return false
		}
	}
	return true
}

func isAlphanumeric(char byte) bool {
	return char >= '0' && char <= '9' || char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}

// clusterName is what can be read of the source, then a hash of all of it
func clusterName(source ir.RuleSource) string {
	index := strconv.Itoa(source.Index)
	return hashedName(source.Namespace+"-"+source.Name+"-"+index, source.Namespace+"/"+source.Name+"/"+index)
}

// blockerName is a listener's catch-all's, whose hash input no rule's can be
func blockerName(listener string) string {
	return hashedName("listener-"+listener+"-404", "listener:"+listener)
}

// hashedName is what can be read of readable, then a hash of source
func hashedName(readable, source string) string {
	sum := sha256.Sum256([]byte(source))
	suffix := hex.EncodeToString(sum[:])[:clusterHashChars]
	readable = strings.Map(func(char rune) rune {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' {
			return char
		}
		return '-'
	}, readable)
	if limit := clusterNameLimit - clusterHashChars - 1; len(readable) > limit {
		readable = readable[:limit]
	}
	if readable = strings.Trim(readable, "-"); readable == "" {
		return suffix
	}
	return readable + "-" + suffix
}
