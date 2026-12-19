package compile

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

var (
	poolModifiedNames = []string{"x-a", "X-A", "x-b", "x-c", "host"}
	// names praxis cannot modify as asked, drawn now and then
	poolRefusedNames  = []string{"x-praxis-mark", "connection", "content-length"}
	poolSentNames     = []string{"x-a", "X-A", "x-b", "x-c"}
	poolHeaderValues2 = []string{"1", "2", "v w", "a,b", "bad\x01"}
)

// TestHeaderFiltersAsGatewayAPI compiles a rule with random header filters
// and requires the request its upstream receives, and the response its client
// receives, to carry what gateway api says, or the rule to be left out for one
// of the reasons praxis cannot do it
func TestHeaderFiltersAsGatewayAPI(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(17, 19)) //nolint:gosec // a reproducible test needs a seeded generator
	served, refused := 0, 0
	for number := range 20000 {
		onRequest, response := randomModifier(rng), randomModifier(rng)
		rule := testRule("web", prefix("/"))
		if onRequest != nil {
			rule.Filters = append(rule.Filters, ir.Filter{RequestHeaders: onRequest})
		}
		if response != nil {
			rule.Filters = append(rule.Filters, ir.Filter{ResponseHeaders: response})
		}
		rng.Shuffle(len(rule.Filters), func(left, right int) {
			rule.Filters[left], rule.Filters[right] = rule.Filters[right], rule.Filters[left]
		})
		answered := rng.IntN(4) == 0
		if answered {
			rule = answering(rule, 503)
		}
		out := mustCompile(t, httpGateway(rule), maxMarkers)
		want := praxisRefuses(onRequest, false) || praxisRefuses(response, true)
		if got := len(out.Unserved) > 0; got != want {
			t.Fatalf("case %d: left out %v (%+v), want %v; request %+v, response %+v", number, got, out.Unserved, want, onRequest, response)
		}
		if want {
			refused++
			continue
		}
		served++
		req := request{host: "app.example", path: "/", headers: map[string]string{}}
		for _, name := range randomSubset(rng, poolSentNames, rng.IntN(len(poolSentNames)+1)) {
			req.headers[name] = poolHeaderValues2[rng.IntN(len(poolHeaderValues2)-1)]
		}
		sent := randomSubset(rng, []string{"x-a", "x-b", "x-c", "content-type"}, rng.IntN(5))
		backend := make(headerBlock, 0, len(sent))
		for _, name := range sent {
			backend = append(backend, headerLine{name: name, value: poolHeaderValues2[rng.IntN(len(poolHeaderValues2)-1)]})
		}
		ran, err := run(pipelineOf(t, out, 80), req)
		if err != nil {
			t.Fatalf("case %d: %v", number, err)
		}
		if answered {
			if got, want := byName(ran.answer), oracleModify(nil, response); ran.status != 503 || !maps.EqualFunc(got, want, slices.Equal) {
				t.Fatalf("case %d: answer %d %v, want 503 %v; response filter %+v", number, ran.status, got, want, response)
			}
			continue
		}
		if got, want := joinedWithout(byName(ran.upstream)), joinedWithout(oracleModify(req.block(), onRequest)); !maps.Equal(got, want) {
			t.Fatalf("case %d: upstream gets %v, want %v; request %+v, filter %+v", number, got, want, req.headers, onRequest)
		}
		if got, want := joinedWithout(byName(ran.respond(backend))), joinedWithout(oracleModify(backend, response)); !maps.Equal(got, want) {
			t.Fatalf("case %d: client gets %v, want %v; backend %v, filter %+v", number, got, want, backend, response)
		}
	}
	t.Logf("%d rules served, %d left out", served, refused)
}

func randomModifier(rng *rand.Rand) *ir.HeaderModifier {
	if rng.IntN(4) == 0 {
		return nil
	}
	mod := &ir.HeaderModifier{}
	used := map[string]bool{}
	pick := func() []ir.Header {
		var headers []ir.Header
		names := randomSubset(rng, poolModifiedNames, []int{0, 0, 1, 2}[rng.IntN(4)])
		if rng.IntN(10) == 0 {
			names = append(names, poolRefusedNames[rng.IntN(len(poolRefusedNames))])
		}
		for _, name := range names {
			// a name in two operations now and then
			if used[strings.ToLower(name)] && rng.IntN(10) > 0 {
				continue
			}
			used[strings.ToLower(name)] = true
			// mostly values praxis takes
			value := poolHeaderValues2[rng.IntN(len(poolHeaderValues2)-1)]
			if rng.IntN(20) == 0 {
				value = poolHeaderValues2[len(poolHeaderValues2)-1]
			}
			headers = append(headers, ir.Header{Name: name, Value: value})
		}
		return headers
	}
	mod.Set, mod.Add = pick(), pick()
	for _, header := range pick() {
		mod.Remove = append(mod.Remove, header.Name)
	}
	return mod
}

// praxisRefuses is when a header filter cannot be served exactly: a name in
// two operations, a header praxis strips or needs for framing, a second
// host, a value praxis will not load; gateway api ignores a list's later
// entries of an equivalent name
func praxisRefuses(from *ir.HeaderModifier, response bool) bool {
	if from == nil {
		return false
	}
	hopByHop := requestHopByHop
	if response {
		hopByHop = responseHopByHop
	}
	firsts := func(headers []ir.Header) []ir.Header {
		var kept []ir.Header
		for _, header := range headers {
			if !slices.ContainsFunc(kept, func(other ir.Header) bool { return strings.EqualFold(other.Name, header.Name) }) {
				kept = append(kept, ir.Header{Name: strings.ToLower(header.Name), Value: header.Value})
			}
		}
		return kept
	}
	set, add := firsts(from.Set), firsts(from.Add)
	operations := map[string]int{}
	for _, header := range slices.Concat(set, add) {
		operations[header.Name]++
	}
	removed := map[string]bool{}
	for _, name := range from.Remove {
		removed[strings.ToLower(name)] = true
	}
	for name := range removed {
		operations[name]++
	}
	for _, times := range operations {
		if times > 1 {
			return true
		}
	}
	for _, header := range slices.Concat(set, add) {
		if strings.HasPrefix(header.Name, "x-praxis-") || slices.Contains(hopByHop, header.Name) || header.Name == "content-length" ||
			strings.ContainsAny(header.Value, "\x00\x01\x7f") {
			return true
		}
	}
	return !response && (slices.ContainsFunc(add, func(header ir.Header) bool { return header.Name == "host" }) || removed["host"]) ||
		removed["content-length"]
}

func byName(block headerBlock) map[string][]string {
	values := map[string][]string{}
	for _, line := range block {
		values[line.name] = append(values[line.name], line.value)
	}
	return values
}

// joinedWithout joins each name's values as a client reads them, leaving out
// via, which praxis appends to after the filters as every proxy does
func joinedWithout(values map[string][]string) map[string]string {
	out := map[string]string{}
	for name, list := range values {
		if name != "via" {
			out[name] = strings.Join(list, ",")
		}
	}
	return out
}

// a remove of a header praxis strips on the way could not change it, so the filter leaves it out
func TestHeaderRemovesLeaveOutHopByHop(t *testing.T) {
	t.Parallel()

	mod := &ir.HeaderModifier{Remove: []string{"Connection", "Proxy-Authorization", "X-Keep"}}
	if got := requestHeaders(mod).RequestRemove; !slices.Equal(got, []string{"x-keep"}) {
		t.Errorf("request removes = %q, want [x-keep]", got)
	}
	// proxy-authorization is hop-by-hop on a request only
	if got := responseHeaders(mod).ResponseRemove; !slices.Equal(got, []string{"proxy-authorization", "x-keep"}) {
		t.Errorf("response removes = %q, want [proxy-authorization x-keep]", got)
	}
}
