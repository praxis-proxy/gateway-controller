package attach

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// the redirect statuses the api defines
var redirectStatuses = []int{
	http.StatusMovedPermanently,
	http.StatusFound,
	http.StatusSeeOther,
	http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect,
}

// filterSet is what a rule's filters come to.
type filterSet struct {
	list     []ir.Filter
	redirect bool
	// guarded says a filter that decides whether requests may pass cannot
	// run.
	guarded bool
	// problem is why the filters cannot be served as written.
	problem *routeFinding
}

func translateFilters(field string, specs []gatewayv1.HTTPRouteFilter, refs *references) filterSet {
	var set filterSet
	for idx := range specs {
		spec := &specs[idx]
		if blocked := guard(spec); blocked != nil {
			set.guarded = true
			refs.fail(blocked.reason, "%s.filters[%d]: %s", field, idx, blocked.message)
			continue
		}
		filter, problem := translateFilter(spec)
		if problem != nil {
			problem.message = fmt.Sprintf("filters[%d]: %s", idx, problem.message)
			set.problem = cmp.Or(set.problem, problem)
			continue
		}
		set.list = append(set.list, filter)
		set.redirect = set.redirect || filter.Redirect != nil
	}
	return set
}

// guard returns why a filter that decides whether a request may pass cannot
// run. The api wants such requests failed rather than let through: an
// ExtensionRef that does not resolve must answer with an error, and
// ExternalAuth must fail closed.
func guard(spec *gatewayv1.HTTPRouteFilter) *routeFinding {
	switch spec.Type {
	case gatewayv1.HTTPRouteFilterExtensionRef:
		message := "ExtensionRef names nothing"
		if ref := spec.ExtensionRef; ref != nil {
			message = fmt.Sprintf("%s %s is not a filter this Gateway can run",
				describeKind(ref.Group, ref.Kind), ref.Name)
		}
		return &routeFinding{reason: gatewayv1.RouteReasonInvalidKind, message: message}
	case gatewayv1.HTTPRouteFilterExternalAuth:
		return &routeFinding{reason: gatewayv1.RouteReasonInvalidKind, message: "ExternalAuth filters are not supported"}
	case gatewayv1.HTTPRouteFilterRequestHeaderModifier, gatewayv1.HTTPRouteFilterResponseHeaderModifier,
		gatewayv1.HTTPRouteFilterRequestRedirect, gatewayv1.HTTPRouteFilterURLRewrite,
		gatewayv1.HTTPRouteFilterRequestMirror, gatewayv1.HTTPRouteFilterCORS:
		return nil
	default:
		return nil
	}
}

func translateFilter(spec *gatewayv1.HTTPRouteFilter) (ir.Filter, *routeFinding) {
	switch spec.Type {
	case gatewayv1.HTTPRouteFilterRequestHeaderModifier:
		modifier, problem := headerModifier(spec.RequestHeaderModifier)
		return ir.Filter{RequestHeaders: modifier}, problem
	case gatewayv1.HTTPRouteFilterResponseHeaderModifier:
		modifier, problem := headerModifier(spec.ResponseHeaderModifier)
		return ir.Filter{ResponseHeaders: modifier}, problem
	case gatewayv1.HTTPRouteFilterRequestRedirect:
		redirect, problem := redirectFilter(spec.RequestRedirect)
		return ir.Filter{Redirect: redirect}, problem
	case gatewayv1.HTTPRouteFilterURLRewrite:
		rewrite, problem := rewriteFilter(spec.URLRewrite)
		return ir.Filter{Rewrite: rewrite}, problem
	case gatewayv1.HTTPRouteFilterRequestMirror, gatewayv1.HTTPRouteFilterCORS,
		gatewayv1.HTTPRouteFilterExternalAuth, gatewayv1.HTTPRouteFilterExtensionRef:
		return ir.Filter{}, unsupported("%s filters are not supported", spec.Type)
	default:
		return ir.Filter{}, unsupported("filter type %s is not supported", spec.Type)
	}
}

// headerModifier refuses a filter that acts twice on one header, which the
// api calls invalid, and names or values no request could carry.
func headerModifier(spec *gatewayv1.HTTPHeaderFilter) (*ir.HeaderModifier, *routeFinding) {
	if spec == nil {
		return nil, unsupported("the filter has no configuration")
	}

	var taken []string
	claim := func(name string) *routeFinding {
		key := strings.ToLower(name)
		if slices.Contains(taken, key) {
			return unsupported("more than one action on header %s", name)
		}
		taken = append(taken, key)
		return nil
	}
	set := func(headers []gatewayv1.HTTPHeader) ([]ir.Header, *routeFinding) {
		var converted []ir.Header
		for _, header := range headers {
			if problem := claim(string(header.Name)); problem != nil {
				return nil, problem
			}
			if !headerValue.MatchString(header.Value) {
				return nil, unsupported("the value given for header %s is not a header value", header.Name)
			}
			converted = append(converted, ir.Header{Name: string(header.Name), Value: header.Value})
		}
		return converted, nil
	}

	modifier := &ir.HeaderModifier{}
	var problem *routeFinding
	if modifier.Set, problem = set(spec.Set); problem != nil {
		return nil, problem
	}
	if modifier.Add, problem = set(spec.Add); problem != nil {
		return nil, problem
	}
	for _, name := range spec.Remove {
		if problem := claim(name); problem != nil {
			return nil, problem
		}
		if !headerName.MatchString(name) {
			return nil, unsupported("%q is not a header name", name)
		}
		modifier.Remove = append(modifier.Remove, name)
	}
	return modifier, nil
}

func redirectFilter(spec *gatewayv1.HTTPRequestRedirectFilter) (*ir.Redirect, *routeFinding) {
	if spec == nil {
		return nil, unsupported("the filter has no configuration")
	}

	redirect := &ir.Redirect{
		Scheme:     deref(spec.Scheme, ""),
		Hostname:   string(deref(spec.Hostname, "")),
		Port:       deref(spec.Port, 0),
		StatusCode: deref(spec.StatusCode, http.StatusFound),
	}
	if redirect.Scheme != "" && redirect.Scheme != schemeHTTP && redirect.Scheme != schemeHTTPS {
		return nil, unsupported("redirect scheme %s is not supported", redirect.Scheme)
	}
	if !slices.Contains(redirectStatuses, redirect.StatusCode) {
		return nil, unsupported("redirect status %d is not supported", redirect.StatusCode)
	}

	var problem *routeFinding
	if redirect.Path, problem = pathModifier(spec.Path); problem != nil {
		return nil, problem
	}
	return redirect, nil
}

func rewriteFilter(spec *gatewayv1.HTTPURLRewriteFilter) (*ir.Rewrite, *routeFinding) {
	if spec == nil {
		return nil, unsupported("the filter has no configuration")
	}

	path, problem := pathModifier(spec.Path)
	if problem != nil {
		return nil, problem
	}
	return &ir.Rewrite{Hostname: string(deref(spec.Hostname, "")), Path: path}, nil
}

func pathModifier(spec *gatewayv1.HTTPPathModifier) (*ir.PathModifier, *routeFinding) {
	if spec == nil {
		return nil, nil
	}

	switch spec.Type {
	case gatewayv1.FullPathHTTPPathModifier:
		if spec.ReplaceFullPath == nil {
			return nil, unsupported("path modifier %s carries no path", spec.Type)
		}
		return &ir.PathModifier{ReplaceFullPath: new(*spec.ReplaceFullPath)}, nil
	case gatewayv1.PrefixMatchHTTPPathModifier:
		if spec.ReplacePrefixMatch == nil {
			return nil, unsupported("path modifier %s carries no prefix", spec.Type)
		}
		return &ir.PathModifier{ReplacePrefixMatch: new(*spec.ReplacePrefixMatch)}, nil
	default:
		return nil, unsupported("path modifier type %s is not supported", spec.Type)
	}
}
