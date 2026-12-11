package compile

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// headers praxis strips before they reach an upstream, or a client, or both
var (
	requestHopByHop  = []string{"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade"}
	responseHopByHop = []string{"connection", "keep-alive", "proxy-authenticate", "te", "trailer", "transfer-encoding", "upgrade"}
)

const (
	headerContentLength = "content-length"
	headerHost          = "host"
)

// modifier is a header filter with names in lower case, keeping the first of
// equivalent names in a list as gateway api does
type modifier struct {
	set, add []ir.Header
	remove   []string
}

func newModifier(from *ir.HeaderModifier) modifier {
	first := func(headers []ir.Header) []ir.Header {
		var kept []ir.Header
		for _, header := range headers {
			name := strings.ToLower(header.Name)
			if !slices.ContainsFunc(kept, func(other ir.Header) bool { return other.Name == name }) {
				kept = append(kept, ir.Header{Name: name, Value: header.Value})
			}
		}
		return kept
	}
	var remove []string
	for _, name := range from.Remove {
		if name = strings.ToLower(name); !slices.Contains(remove, name) {
			remove = append(remove, name)
		}
	}
	return modifier{set: first(from.Set), add: first(from.Add), remove: remove}
}

// admitModifier refuses what praxis cannot do as gateway api asks: one name
// in two operations, whose order gateway api leaves open, a header praxis
// strips on the way, a framing header, a value praxis will not load
func admitModifier(from *ir.HeaderModifier, response bool) error {
	kind, hopByHop := "request", requestHopByHop
	if response {
		kind, hopByHop = "response", responseHopByHop
	}
	mod := newModifier(from)
	names := map[string]int{}
	for _, header := range slices.Concat(mod.set, mod.add) {
		names[header.Name]++
	}
	for _, name := range mod.remove {
		names[name]++
	}
	for _, header := range slices.Concat(mod.set, mod.add) {
		if err := admitModifiedHeader(kind, header, hopByHop, names[header.Name] > 1); err != nil {
			return err
		}
		if !response && header.Name == headerHost && slices.Contains(mod.add, header) {
			return unserved("the %s header filter adds a second Host, which no request may carry", kind)
		}
	}
	for _, name := range mod.remove {
		switch {
		case names[name] > 1:
			return unserved("the %s header filter names %q in more than one of set, add and remove, which Gateway API leaves unordered", kind, name)
		case name == headerContentLength || !response && name == headerHost:
			return unserved("the %s header filter removes %q, which Praxis needs to frame the %s", kind, name, kind)
		}
	}
	return nil
}

func admitModifiedHeader(kind string, header ir.Header, hopByHop []string, twice bool) error {
	switch {
	case twice:
		return unserved("the %s header filter names %q in more than one of set, add and remove, which Gateway API leaves unordered", kind, header.Name)
	case reservedHeader(header.Name):
		return unserved("the %s header filter sets %q, which Praxis strips before it is sent", kind, header.Name)
	case slices.Contains(hopByHop, header.Name):
		return unserved("the %s header filter sets the hop-by-hop header %q, which Praxis does not forward", kind, header.Name)
	case header.Name == headerContentLength:
		return unserved("the %s header filter sets %q, which would contradict the framing Praxis sends", kind, header.Name)
	case !validHeaderValue(header.Value):
		return unserved("the %s header filter gives %q a value with a control character, which Praxis refuses", kind, header.Name)
	}
	return nil
}

func reservedHeader(name string) bool {
	return slices.ContainsFunc(reservedHeaderPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// validHeaderValue is what praxis loads as a header value: no control
// character but tab
func validHeaderValue(value string) bool {
	for at := range len(value) {
		if value[at] < ' ' && value[at] != '\t' || value[at] == 0x7f {
			return false
		}
	}
	return true
}

// admitFilters refuses the filters praxis cannot apply as written
func admitFilters(rule *ir.Rule) error {
	filters := rule.Filters
	redirects, rewrites := 0, 0
	for at := range filters {
		filter := &filters[at]
		set := 0
		for _, field := range []bool{filter.RequestHeaders != nil, filter.ResponseHeaders != nil, filter.Redirect != nil, filter.Rewrite != nil} {
			if field {
				set++
			}
		}
		if set != 1 {
			return errors.New("a filter sets other than exactly one field")
		}
		var err error
		switch {
		case filter.RequestHeaders != nil:
			err = admitModifier(filter.RequestHeaders, false)
		case filter.ResponseHeaders != nil:
			err = admitModifier(filter.ResponseHeaders, true)
		case filter.Redirect != nil:
			redirects++
			err = admitRedirect(rule, filter.Redirect)
		default:
			rewrites++
			err = admitRewrite(rule, filter.Rewrite)
		}
		if err != nil {
			return err
		}
	}
	if redirects > 1 || rewrites > 1 || redirects+rewrites > 1 {
		return errors.New("a rule has more than one redirect or rewrite")
	}
	return nil
}

// headersConfig is the praxis headers filter
type headersConfig struct {
	RequestSet     []headerValue `json:"request_set,omitempty"`
	RequestAdd     []headerValue `json:"request_add,omitempty"`
	RequestRemove  []string      `json:"request_remove,omitempty"`
	ResponseSet    []headerValue `json:"response_set,omitempty"`
	ResponseAdd    []headerValue `json:"response_add,omitempty"`
	ResponseRemove []string      `json:"response_remove,omitempty"`
}

type headerValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func headerValues(headers []ir.Header) []headerValue {
	values := make([]headerValue, 0, len(headers))
	for _, header := range headers {
		values = append(values, headerValue{Name: header.Name, Value: header.Value})
	}
	return values
}

// removable drops the names a remove cannot change: praxis strips them anyway
func removable(names []string, hopByHop []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return reservedHeader(name) || slices.Contains(hopByHop, name)
	})
}

// requestHeaders is the scoped headers filter for a request header modifier
func requestHeaders(from *ir.HeaderModifier) headersConfig {
	mod := newModifier(from)
	return headersConfig{
		RequestSet: headerValues(mod.set), RequestAdd: headerValues(mod.add), RequestRemove: removable(mod.remove, requestHopByHop),
	}
}

func responseHeaders(from *ir.HeaderModifier) headersConfig {
	mod := newModifier(from)
	return headersConfig{
		ResponseSet: headerValues(mod.set), ResponseAdd: headerValues(mod.add), ResponseRemove: removable(mod.remove, responseHopByHop),
	}
}

func (config headersConfig) empty() bool {
	return len(config.RequestSet)+len(config.RequestAdd)+len(config.RequestRemove)+
		len(config.ResponseSet)+len(config.ResponseAdd)+len(config.ResponseRemove) == 0
}

const (
	defaultRedirectStatus = 302
	schemeHTTP            = "http"
	schemeHTTPS           = "https"
	defaultHTTPPort       = 80
	defaultHTTPSPort      = 443
	placeholderHost       = "${host}"
	placeholderPath       = "${path}"
	placeholderQuery      = "${query}"
)

// the statuses praxis redirects with
var redirectStatuses = []int{301, 302, 307, 308}

// redirectConfig is the praxis redirect filter
type redirectConfig struct {
	Status   int    `json:"status"`
	Location string `json:"location"`
}

func redirectStatus(redirect *ir.Redirect) int {
	if redirect.StatusCode == 0 {
		return defaultRedirectStatus
	}
	return redirect.StatusCode
}

// admitRedirect refuses a redirect praxis cannot answer as gateway api asks:
// a status it does not redirect with, a path whose matched prefix it would
// have to cut from the request's, and a redirect gateway api would give
// response headers that praxis adds to no answer it makes
func admitRedirect(rule *ir.Rule, redirect *ir.Redirect) error {
	if status := redirectStatus(redirect); !slices.Contains(redirectStatuses, status) {
		return unserved("Praxis redirects with 301, 302, 307 or 308, not %d", status)
	}
	if redirect.Scheme != "" && redirect.Scheme != schemeHTTP && redirect.Scheme != schemeHTTPS {
		return unserved("Praxis cannot redirect to scheme %q", redirect.Scheme)
	}
	if _, err := redirectPath(rule, redirect.Path); err != nil {
		return err
	}
	for at := range rule.Filters {
		from := rule.Filters[at].ResponseHeaders
		if from == nil {
			continue
		}
		mod := newModifier(from)
		if len(mod.set)+len(mod.add) > 0 || slices.Contains(mod.remove, "location") {
			return unserved("Praxis cannot change the headers of a redirect it answers")
		}
	}
	return nil
}

// redirectPath is the path part of a redirect's location: the request's,
// a full path, or a replacement before the request's when the matched prefix
// is the root; praxis has no placeholder for what follows another prefix
func redirectPath(rule *ir.Rule, modifier *ir.PathModifier) (string, error) {
	switch {
	case modifier == nil:
		return placeholderPath, nil
	case modifier.ReplaceFullPath != nil:
		return *modifier.ReplaceFullPath, admitPathValue(*modifier.ReplaceFullPath)
	case modifier.ReplacePrefixMatch == nil:
		return "", errors.New("a path modifier sets neither field")
	}
	if err := admitPathValue(*modifier.ReplacePrefixMatch); err != nil {
		return "", err
	}
	replacement := strings.TrimSuffix(*modifier.ReplacePrefixMatch, "/")
	var paths []string
	for _, match := range rule.Matches {
		if match.Path.Type != ir.PathPrefix {
			return "", unserved("a redirect replaces the prefix of a match that is not a PathPrefix")
		}
		switch matched := strings.TrimSuffix(match.Path.Value, "/"); matched {
		case "":
			paths = append(paths, replacement+placeholderPath)
		case replacement:
			paths = append(paths, placeholderPath)
		default:
			return "", unserved("Praxis cannot redirect to the path with the matched prefix %q replaced: its redirect has no placeholder for the rest of the path", match.Path.Value)
		}
	}
	if slices.ContainsFunc(paths, func(path string) bool { return path != paths[0] }) {
		return "", unserved("Praxis cannot redirect matches of different prefixes to one replaced prefix")
	}
	return paths[0], nil
}

// redirectLocation is the location template of a redirect on a port: the
// scheme of the listener unless one is given, praxis's own following the
// client's x-forwarded-proto; the request's host unless one is given; the
// given port, else the scheme's well-known one when a scheme is given, else
// the listener's, left out where it is the scheme's default
func redirectLocation(rule *ir.Rule, redirect *ir.Redirect, port *ir.Port) (string, error) {
	scheme := redirect.Scheme
	if scheme == "" {
		scheme = schemeHTTP
		if port.Protocol == ir.ProtocolHTTPS {
			scheme = schemeHTTPS
		}
	}
	host := redirect.Hostname
	if host == "" {
		host = placeholderHost
	}
	number := redirect.Port
	switch {
	case number != 0:
	case redirect.Scheme == schemeHTTP:
		number = defaultHTTPPort
	case redirect.Scheme == schemeHTTPS:
		number = defaultHTTPSPort
	default:
		number = port.Number
	}
	authority := host
	if scheme == schemeHTTP && number != defaultHTTPPort || scheme == schemeHTTPS && number != defaultHTTPSPort {
		authority += ":" + strconv.Itoa(int(number))
	}
	path, err := redirectPath(rule, redirect.Path)
	if err != nil {
		return "", err
	}
	return scheme + "://" + authority + path + placeholderQuery, nil
}

// pathText is what a path may hold: the characters of a uri path, and escapes
var pathText = regexp.MustCompile(`^(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9A-Fa-f]{2})*$`)

// admitPathValue refuses a path to write that is no uri path, or that praxis
// would normalise where gateway api writes it as it is
func admitPathValue(path string) error {
	switch {
	case !pathText.MatchString(path):
		return unserved("%q holds characters a URI path cannot", path)
	case path != "" && (!strings.HasPrefix(path, "/") || strings.Contains(path, "//") || strings.Contains(path, "/./") ||
		strings.Contains(path, "/../") || strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..")):
		return unserved("Praxis would normalise the path %q, which Gateway API writes as it is", path)
	}
	return nil
}

// admitRewrite refuses a rewrite praxis cannot make as gateway api asks
func admitRewrite(rule *ir.Rule, rewrite *ir.Rewrite) error {
	modifier := rewrite.Path
	switch {
	case modifier == nil:
		return nil
	case modifier.ReplaceFullPath != nil:
		return admitPathValue(*modifier.ReplaceFullPath)
	case modifier.ReplacePrefixMatch == nil:
		return errors.New("a path modifier sets neither field")
	case len(rule.Matches) != 1 || rule.Matches[0].Path.Type != ir.PathPrefix:
		return unserved("a rewrite replaces the prefix of other than one PathPrefix match")
	}
	return admitPathValue(*modifier.ReplacePrefixMatch)
}

// pathRewriteConfig is the praxis path_rewrite filter; every one may override
// another, as only the one scoped to the selected cluster runs
type pathRewriteConfig struct {
	Replace              pathReplace `json:"replace"`
	AllowRewriteOverride bool        `json:"allow_rewrite_override"`
}

type pathReplace struct {
	Pattern     string `json:"pattern"`
	Replacement string `json:"replacement"`
}

// pathRewrite is the replacement of a path praxis makes for a rewrite, nil when
// the path stays as it is: a full path for all of it, or the replacement for
// the matched prefix and the rest kept, the empty path praxis writes as "/"
func pathRewrite(rule *ir.Rule, modifier *ir.PathModifier) *pathRewriteConfig {
	literal := func(text string) string { return strings.ReplaceAll(text, "$", "$$") }
	switch {
	case modifier == nil:
		return nil
	case modifier.ReplaceFullPath != nil:
		return &pathRewriteConfig{Replace: pathReplace{Pattern: "^.*$", Replacement: literal(*modifier.ReplaceFullPath)}, AllowRewriteOverride: true}
	}
	matched := strings.TrimSuffix(rule.Matches[0].Path.Value, "/")
	replacement := strings.TrimSuffix(*modifier.ReplacePrefixMatch, "/")
	if matched == replacement {
		return nil
	}
	return &pathRewriteConfig{
		Replace:              pathReplace{Pattern: "^" + regexp.QuoteMeta(matched) + "(/.*)?$", Replacement: literal(replacement) + "${1}"},
		AllowRewriteOverride: true,
	}
}
