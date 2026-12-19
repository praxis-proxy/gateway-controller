package compile

import (
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// listeners serves each rule through a listener of its own on port 80, named
// after the rule, with the listener hostname given in turn
func listeners(hostnames []string, rules ...ir.Rule) *ir.Gateway {
	port := ir.Port{Number: 80, Protocol: ir.ProtocolHTTP}
	for at, rule := range rules {
		port.Listeners = append(port.Listeners, ir.Listener{Name: rule.Source.Name, Hostname: hostnames[at], Rules: []ir.Rule{rule}})
	}
	return &ir.Gateway{Ports: []ir.Port{port}}
}

func TestListenerIsolation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// hostnames are the listeners', one for each rule
		hostnames []string
		rules     []ir.Rule
		// limit is the marker limit, maxMarkers when nil
		limit *int
		want  []string
	}{
		{
			name:      "a wider listener's longer path is shadowed for the narrower listener",
			hostnames: []string{"*.example.com", ""},
			rules: []ir.Rule{
				onHosts(testRule("wild", prefix("/")), "*.example.com"),
				testRule("any", prefix("/api")),
			},
			want: []string{
				"*.example.com prefix:/ -> ns-wild-0",
				"*.example.com prefix:/api -> ns-wild-0",
				"any prefix:/api -> ns-any-0",
			},
		},
		{
			name:      "what the narrower listener does not take is answered 404",
			hostnames: []string{"*.example.com", ""},
			rules: []ir.Rule{
				onHosts(testRule("wild", prefix("/a")), "*.example.com"),
				testRule("any", prefix("/")),
			},
			want: []string{
				"*.example.com prefix:/a -> ns-wild-0",
				"*.example.com prefix:/ -> listener-wild-404",
				"any prefix:/ -> ns-any-0",
			},
		},
		{
			name:      "a route hostname of the wider listener is cut off by the narrower one",
			hostnames: []string{"*.example.com", ""},
			rules: []ir.Rule{
				onHosts(testRule("wild", exact("/only")), "*.example.com"),
				onHosts(testRule("any", prefix("/", "x-a=1")), "a.example.com", "other.org"),
			},
			// a.example.com is the wildcard listener's, so the other's route there never answers
			want: []string{
				"*.example.com exact:/only -> ns-wild-0",
				"*.example.com prefix:/ -> listener-wild-404",
				"other.org prefix:/ x-a=1 -> ns-any-0",
			},
		},
		{
			name:      "a catch-all that needs more markers than the limit is shadowed, and its listener served",
			hostnames: []string{"*.example.com", ""},
			rules: []ir.Rule{
				onHosts(testRule("wild", prefix("/a")), "*.example.com"),
				testRule("any", prefix("/", "x-a=1", "x-b=1")),
			},
			limit: new(0),
			want: []string{
				"*.example.com prefix:/a -> ns-wild-0",
				"*.example.com prefix:/ x-a=1,x-b=1 -> listener-wild-404",
				"*.example.com prefix:/ -> listener-wild-404",
				"any prefix:/ x-a=1,x-b=1 -> ns-any-0",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			limit := maxMarkers
			if tt.limit != nil {
				limit = *tt.limit
			}
			out := mustCompile(t, listeners(tt.hostnames, tt.rules...), limit)

			if got := describeRoutes(pipelineOf(t, out, 80)); !slices.Equal(got, tt.want) {
				t.Errorf("routes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			if len(out.UnservedListeners) > 0 || len(out.Unserved) > 0 {
				t.Errorf("left out %+v and listeners %+v", out.Unserved, out.UnservedListeners)
			}
		})
	}
}
