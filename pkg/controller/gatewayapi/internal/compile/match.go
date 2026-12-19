package compile

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const wildcardPrefix = "*."

// hostname classes, most specific first
const (
	hostExact = iota
	hostWildcard
	hostAny
)

func hostClass(host string) int {
	switch {
	case host == "":
		return hostAny
	case strings.HasPrefix(host, wildcardPrefix):
		return hostWildcard
	default:
		return hostExact
	}
}

// compareHosts puts first the hostname gateway api prefers: exact, then the
// longer wildcard, then none
func compareHosts(left, right string) int {
	return cmp.Or(
		cmp.Compare(hostClass(left), hostClass(right)),
		cmp.Compare(len(right), len(left)),
	)
}

// hostCovers reports whether wide matches every request host narrow matches
func hostCovers(wide, narrow string) bool {
	switch {
	case wide == "" || wide == narrow:
		return true
	case narrow == "" || !strings.HasPrefix(wide, wildcardPrefix):
		return false
	}
	suffix := wide[1:]
	name := strings.TrimPrefix(narrow, "*")
	return len(name) > len(suffix) && strings.HasSuffix(name, suffix)
}

// hostAncestors lists host and every hostname that covers it, narrowest first
func hostAncestors(host string) []string {
	if host == "" {
		return []string{""}
	}
	ancestors := []string{host}
	rest := strings.TrimPrefix(host, wildcardPrefix)
	for {
		_, parent, found := strings.Cut(rest, ".")
		if !found {
			return append(ancestors, "")
		}
		ancestors = append(ancestors, wildcardPrefix+parent)
		rest = parent
	}
}

// pathKey is a path match as the praxis router tells paths apart
type pathKey struct {
	exact bool
	// a prefix is kept without its trailing slash, so the root is empty
	value string
}

func newPathKey(path ir.PathMatch) (pathKey, error) {
	if !strings.HasPrefix(path.Value, "/") {
		return pathKey{}, fmt.Errorf("path %q does not start with a slash", path.Value)
	}
	switch path.Type {
	case ir.PathExact:
		return pathKey{exact: true, value: path.Value}, nil
	case ir.PathPrefix:
		return pathKey{value: strings.TrimSuffix(path.Value, "/")}, nil
	default:
		return pathKey{}, fmt.Errorf("unknown path match type %q", path.Type)
	}
}

// wider lists the prefixes that match every path key matches, and more;
// praxis prefers key to each of them
func (key pathKey) wider() []pathKey {
	var prefixes []pathKey
	if key.exact {
		prefixes = append(prefixes, pathKey{value: key.value})
	}
	for end := len(key.value) - 1; end >= 0; end-- {
		if key.value[end] == '/' {
			prefixes = append(prefixes, pathKey{value: key.value[:end]})
		}
	}
	return prefixes
}

// headerSet is sorted by name
type headerSet []ir.HeaderMatch

func compareHeaderNames(left, right ir.HeaderMatch) int {
	return cmp.Compare(left.Name, right.Name)
}

func newHeaderSet(headers []ir.HeaderMatch) (headerSet, error) {
	set := slices.Clone(headers)
	slices.SortFunc(set, compareHeaderNames)
	for i := 1; i < len(set); i++ {
		if set[i].Name == set[i-1].Name {
			return nil, fmt.Errorf("header %q is matched twice", set[i].Name)
		}
	}
	for _, header := range set {
		if !isToken(header.Name) {
			return nil, fmt.Errorf("header name %q is not a lower case field name", header.Name)
		}
	}
	return set, nil
}

// isToken reports whether name is an http field name in lower case, which the
// reserved prefix check relies on
func isToken(name string) bool {
	for at := range len(name) {
		if !isAlphanumeric(name[at]) && strings.IndexByte("!#$%&'*+-.^_`|~", name[at]) < 0 ||
			name[at] >= 'A' && name[at] <= 'Z' {
			return false
		}
	}
	return name != ""
}

func (set headerSet) value(name string) (string, bool) {
	at, found := slices.BinarySearchFunc(set, ir.HeaderMatch{Name: name}, compareHeaderNames)
	if !found {
		return "", false
	}
	return set[at].Value, true
}

// consistent reports whether one request can satisfy both sets
func (set headerSet) consistent(other headerSet) bool {
	for _, header := range set {
		if value, found := other.value(header.Name); found && value != header.Value {
			return false
		}
	}
	return true
}

// within reports whether a request that satisfies all of others satisfies set
func (set headerSet) within(others ...headerSet) bool {
	for _, header := range set {
		required := slices.ContainsFunc(others, func(other headerSet) bool {
			value, found := other.value(header.Name)
			return found && value == header.Value
		})
		if !required {
			return false
		}
	}
	return true
}

// union needs consistent sets
func (set headerSet) union(other headerSet) headerSet {
	merged := slices.Clone(set)
	for _, header := range other {
		if _, found := set.value(header.Name); !found {
			merged = append(merged, header)
		}
	}
	slices.SortFunc(merged, compareHeaderNames)
	return merged
}
