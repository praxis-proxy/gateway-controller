package attach

import (
	"cmp"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

var (
	// the schema's header name grammar, which remove lists escape
	headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
	// printable ascii with single tabs or spaces between: what the api says
	// a header value is, which only the experimental schema enforces
	headerValue = regexp.MustCompile(`^[!-~]+([\t ]?[!-~]+)*$`)
)

// ruleState is one rule, apart from the listeners it lands on.
type ruleState struct {
	// drop is why the rule is left out, when it is.
	drop    *routeFinding
	matches []ir.Match
	filters []ir.Filter
	backend ir.Backend
}

// references collects what a route's references come to.
type references struct {
	// problems are the references that do not resolve, in the route's order.
	problems []routeFinding
	// notes say how rules that cannot forward as written are answered.
	notes []string
}

func (r *references) fail(reason gatewayv1.RouteConditionReason, format string, args ...any) {
	r.problems = append(r.problems, routeFinding{reason: reason, message: fmt.Sprintf(format, args...)})
}

func (r *references) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

func (r *references) condition(generation int64) metav1.Condition {
	if len(r.problems) == 0 {
		return newCondition(gatewayv1.RouteConditionResolvedRefs, true, gatewayv1.RouteReasonResolvedRefs,
			generation, strings.Join(append([]string{"All references are resolved"}, r.notes...), "; "))
	}

	messages := make([]string, 0, len(r.problems)+len(r.notes))
	for _, problem := range r.problems {
		messages = append(messages, problem.message)
	}
	return newCondition(gatewayv1.RouteConditionResolvedRefs, false, r.problems[0].reason,
		generation, strings.Join(append(messages, r.notes...), "; "))
}

func unsupported(format string, args ...any) *routeFinding {
	return &routeFinding{reason: gatewayv1.RouteReasonUnsupportedValue, message: fmt.Sprintf(format, args...)}
}

// rule decides how one rule is answered. A rule whose matches or filters
// cannot be served as written is dropped rather than served more widely. A
// rule behind a filter that decides whether requests may pass, and that
// cannot run here, answers 500 instead: dropping it would hand its requests
// to whichever rule matches next. It answers on its matches without what the
// proxy cannot express, which take in every request written for and maybe
// more.
func (w *world) rule(route *gatewayv1.HTTPRoute, idx int, refs *references) ruleState {
	spec := &route.Spec.Rules[idx]
	field := fmt.Sprintf("rules[%d]", idx)

	matches, leftOut := translateMatches(spec.Matches)
	filters := translateFilters(field, spec.Filters, refs)
	forward := w.forward(route.Namespace, field, spec.BackendRefs, refs)

	switch {
	case filters.guarded || forward.guarded:
		wider := ""
		if len(leftOut) > 0 {
			why := make([]string, 0, len(leftOut))
			for _, condition := range leftOut {
				why = append(why, condition.message)
			}
			wider = ", on a wider match than written: " + strings.Join(why, ", ")
		}
		refs.note("%s answers 500 rather than serve without its filter%s", field, wider)
		return ruleState{matches: matches, backend: ir.Backend{Status: http.StatusInternalServerError}}
	case len(leftOut) > 0:
		return ruleState{drop: &leftOut[0]}
	}
	if problem := cmp.Or(filters.problem, forward.problem, unsupportedSettings(spec)); problem != nil {
		return ruleState{drop: problem}
	}
	if filters.redirect {
		return ruleState{matches: matches, filters: filters.list}
	}

	if forward.note != "" {
		refs.note("%s %s", field, forward.note)
	}
	if forward.backend.Status != 0 {
		// nothing is forwarded, and a filter the proxy cannot express must
		// not take the answer away with it
		return ruleState{matches: matches, backend: forward.backend}
	}
	return ruleState{matches: matches, filters: filters.list, backend: forward.backend}
}

func unsupportedSettings(spec *gatewayv1.HTTPRouteRule) *routeFinding {
	// a timeout of zero asks for no limit
	limits := func(timeout *gatewayv1.Duration) bool {
		if timeout == nil {
			return false
		}
		limit, err := time.ParseDuration(string(*timeout))
		return err != nil || limit != 0
	}

	switch {
	case spec.Timeouts != nil && (limits(spec.Timeouts.Request) || limits(spec.Timeouts.BackendRequest)):
		return unsupported("timeouts other than 0s are not supported")
	case spec.Retry != nil:
		return unsupported("retry is not supported")
	case spec.SessionPersistence != nil:
		return unsupported("sessionPersistence is not supported")
	}
	return nil
}

// translateMatches returns a rule's matches without the conditions the proxy
// cannot express, which take in every request written for and maybe more,
// and why each was left out, in order. A rule served on them would be served
// on more requests than written, so only one that must fail closed is.
func translateMatches(specs []gatewayv1.HTTPRouteMatch) ([]ir.Match, []routeFinding) {
	if len(specs) == 0 {
		return []ir.Match{{Path: ir.PathMatch{Type: ir.PathPrefix, Value: "/"}}}, nil
	}

	matches := make([]ir.Match, 0, len(specs))
	var leftOut []routeFinding
	for idx := range specs {
		match, problems := translateMatch(&specs[idx])
		for _, problem := range problems {
			problem.message = fmt.Sprintf("matches[%d]: %s", idx, problem.message)
			leftOut = append(leftOut, problem)
		}
		matches = append(matches, match)
	}
	return matches, leftOut
}

func translateMatch(spec *gatewayv1.HTTPRouteMatch) (ir.Match, []routeFinding) {
	var leftOut []routeFinding
	path, badPath := pathMatch(spec.Path)
	if badPath != nil {
		leftOut = append(leftOut, *badPath)
		path = ir.PathMatch{Type: ir.PathPrefix, Value: "/"}
	}
	headers, badHeaders := headerMatches(spec.Headers)
	leftOut = append(leftOut, badHeaders...)
	method, badMethod := methodMatch(spec.Method)
	if badMethod != nil {
		leftOut = append(leftOut, *badMethod)
	}
	if len(spec.QueryParams) > 0 {
		leftOut = append(leftOut, *unsupported("query parameter matches are not supported"))
	}
	return ir.Match{Path: path, Method: method, Headers: headers}, leftOut
}

func pathMatch(spec *gatewayv1.HTTPPathMatch) (ir.PathMatch, *routeFinding) {
	kind, value := gatewayv1.PathMatchPathPrefix, "/"
	if spec != nil {
		kind, value = deref(spec.Type, kind), deref(spec.Value, value)
	}

	switch kind {
	case gatewayv1.PathMatchExact:
		return ir.PathMatch{Type: ir.PathExact, Value: value}, nil
	case gatewayv1.PathMatchPathPrefix:
		return ir.PathMatch{Type: ir.PathPrefix, Value: value}, nil
	case gatewayv1.PathMatchRegularExpression:
		return ir.PathMatch{}, unsupported("regular expression path matches are not supported")
	default:
		return ir.PathMatch{}, unsupported("path match type %s is not supported", kind)
	}
}

// headerMatches keeps the first match on each header name, as the api says,
// and ignores the others whatever they ask. One the proxy cannot express is
// left out, with why.
func headerMatches(specs []gatewayv1.HTTPHeaderMatch) ([]ir.HeaderMatch, []routeFinding) {
	var matches []ir.HeaderMatch
	var seen []string
	var leftOut []routeFinding
	for _, spec := range specs {
		name := strings.ToLower(string(spec.Name))
		if slices.Contains(seen, name) {
			continue
		}
		seen = append(seen, name)

		switch kind := deref(spec.Type, gatewayv1.HeaderMatchExact); {
		case kind == gatewayv1.HeaderMatchRegularExpression:
			leftOut = append(leftOut, *unsupported("regular expression header matches are not supported"))
		case kind != gatewayv1.HeaderMatchExact:
			leftOut = append(leftOut, *unsupported("header match type %s is not supported", kind))
		case !headerValue.MatchString(spec.Value):
			leftOut = append(leftOut, *unsupported("the value matched on header %s is not a header value", spec.Name))
		default:
			matches = append(matches, ir.HeaderMatch{Name: name, Value: spec.Value})
		}
	}
	return matches, leftOut
}

func methodMatch(spec *gatewayv1.HTTPMethod) (string, *routeFinding) {
	if spec == nil {
		return "", nil
	}

	switch *spec {
	case gatewayv1.HTTPMethodGet, gatewayv1.HTTPMethodHead, gatewayv1.HTTPMethodPost,
		gatewayv1.HTTPMethodPut, gatewayv1.HTTPMethodDelete, gatewayv1.HTTPMethodConnect,
		gatewayv1.HTTPMethodOptions, gatewayv1.HTTPMethodTrace, gatewayv1.HTTPMethodPatch:
		return string(*spec), nil
	default:
		return "", unsupported("method %s is not supported", *spec)
	}
}
