package compile

import (
	"reflect"
	"slices"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func TestHostCovers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		wide, narrow string
		want         bool
	}{
		{wide: "", narrow: "", want: true},
		{wide: "", narrow: "a.example.com", want: true},
		{wide: "", narrow: "*.example.com", want: true},
		{wide: "a.example.com", narrow: "a.example.com", want: true},
		{wide: "a.example.com", narrow: "", want: false},
		{wide: "a.example.com", narrow: "b.example.com", want: false},
		{wide: "a.example.com", narrow: "*.example.com", want: false},
		{wide: "*.example.com", narrow: "*.example.com", want: true},
		{wide: "*.example.com", narrow: "a.example.com", want: true},
		{wide: "*.example.com", narrow: "b.a.example.com", want: true},
		{wide: "*.example.com", narrow: "*.a.example.com", want: true},
		{wide: "*.example.com", narrow: "example.com", want: false},
		{wide: "*.example.com", narrow: "badexample.com", want: false},
		{wide: "*.example.com", narrow: "*.com", want: false},
		{wide: "*.example.com", narrow: "", want: false},
		{wide: "*.a.example.com", narrow: "*.example.com", want: false},
		{wide: "*.com", narrow: "*.example.com", want: true},
	}

	for _, tt := range tests {
		if got := hostCovers(tt.wide, tt.narrow); got != tt.want {
			t.Errorf("hostCovers(%q, %q) = %v, want %v", tt.wide, tt.narrow, got, tt.want)
		}
	}
}

func TestHostAncestors(t *testing.T) {
	t.Parallel()

	tests := map[string][]string{
		"":                {""},
		"com":             {"com", ""},
		"a.b.example.com": {"a.b.example.com", "*.b.example.com", "*.example.com", "*.com", ""},
		"*.b.example.com": {"*.b.example.com", "*.example.com", "*.com", ""},
		"*.com":           {"*.com", ""},
	}

	for host, want := range tests {
		got := hostAncestors(host)
		if !slices.Equal(got, want) {
			t.Errorf("hostAncestors(%q) = %q, want %q", host, got, want)
		}
		// the list is exactly the hostnames that cover the host
		for _, other := range []string{"", "com", "*.com", "example.com", "*.example.com", "*.b.example.com", "a.b.example.com", "*.org"} {
			if covers := hostCovers(other, host); covers != slices.Contains(got, other) {
				t.Errorf("%q covers %q: %v, but the ancestors are %q", other, host, covers, got)
			}
		}
	}
}

func TestCompareHosts(t *testing.T) {
	t.Parallel()

	hosts := []string{"", "*.com", "a.example.com", "*.a.example.com", "*.example.com", "example.com", "long.a.example.com"}
	slices.SortStableFunc(hosts, compareHosts)

	want := []string{"long.a.example.com", "a.example.com", "example.com", "*.a.example.com", "*.example.com", "*.com", ""}
	if !slices.Equal(hosts, want) {
		t.Errorf("got %q, want %q", hosts, want)
	}
}

func TestPathKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path      ir.PathMatch
		want      pathKey
		wantWider []pathKey
	}{
		{path: ir.PathMatch{Type: ir.PathPrefix, Value: "/"}, want: pathKey{value: ""}},
		{path: ir.PathMatch{Type: ir.PathPrefix, Value: "/a"}, want: pathKey{value: "/a"}, wantWider: []pathKey{{value: ""}}},
		{path: ir.PathMatch{Type: ir.PathPrefix, Value: "/a/"}, want: pathKey{value: "/a"}, wantWider: []pathKey{{value: ""}}},
		{
			path: ir.PathMatch{Type: ir.PathPrefix, Value: "/a/bc/d"}, want: pathKey{value: "/a/bc/d"},
			wantWider: []pathKey{{value: "/a/bc"}, {value: "/a"}, {value: ""}},
		},
		{path: ir.PathMatch{Type: ir.PathExact, Value: "/"}, want: pathKey{exact: true, value: "/"}, wantWider: []pathKey{{value: "/"}, {value: ""}}},
		{
			path: ir.PathMatch{Type: ir.PathExact, Value: "/a/b"}, want: pathKey{exact: true, value: "/a/b"},
			wantWider: []pathKey{{value: "/a/b"}, {value: "/a"}, {value: ""}},
		},
		{
			// the trailing slash of an exact path is part of it
			path: ir.PathMatch{Type: ir.PathExact, Value: "/a/"}, want: pathKey{exact: true, value: "/a/"},
			wantWider: []pathKey{{value: "/a/"}, {value: "/a"}, {value: ""}},
		},
	}

	for _, tt := range tests {
		got, err := newPathKey(tt.path)
		if err != nil || got != tt.want {
			t.Errorf("newPathKey(%+v) = %+v, %v, want %+v", tt.path, got, err, tt.want)
		}
		if wider := got.wider(); !slices.Equal(wider, tt.wantWider) {
			t.Errorf("wider(%+v) = %+v, want %+v", got, wider, tt.wantWider)
		}
	}
}

func TestHeaderSet(t *testing.T) {
	t.Parallel()

	set := func(headers ...string) headerSet {
		built, err := newHeaderSet(headerMatches(headers))
		if err != nil {
			t.Fatalf("newHeaderSet(%q): %v", headers, err)
		}
		return built
	}

	if got, want := set("x-b=2", "x-a=1"), (headerSet{{Name: "x-a", Value: "1"}, {Name: "x-b", Value: "2"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("sorted %v, want %v", got, want)
	}

	tests := []struct {
		left, right    headerSet
		wantConsistent bool
		wantWithin     bool
		wantUnion      headerSet
	}{
		{left: set(), right: set(), wantConsistent: true, wantWithin: true, wantUnion: set()},
		{left: set(), right: set("x-a=1"), wantConsistent: true, wantWithin: true, wantUnion: set("x-a=1")},
		{left: set("x-a=1"), right: set(), wantConsistent: true, wantWithin: false, wantUnion: set("x-a=1")},
		{left: set("x-a=1"), right: set("x-a=1", "x-b=2"), wantConsistent: true, wantWithin: true, wantUnion: set("x-a=1", "x-b=2")},
		{left: set("x-a=1"), right: set("x-b=2"), wantConsistent: true, wantWithin: false, wantUnion: set("x-a=1", "x-b=2")},
		{left: set("x-a=1"), right: set("x-a=2"), wantConsistent: false, wantWithin: false},
		{left: set("x-a=1", "x-c=3"), right: set("x-b=2", "x-c=4"), wantConsistent: false, wantWithin: false},
	}

	for _, tt := range tests {
		if got := tt.left.consistent(tt.right); got != tt.wantConsistent || tt.right.consistent(tt.left) != got {
			t.Errorf("%v consistent with %v: %v, want %v both ways", tt.left, tt.right, got, tt.wantConsistent)
		}
		if got := tt.left.within(tt.right); got != tt.wantWithin {
			t.Errorf("%v within %v: %v, want %v", tt.left, tt.right, got, tt.wantWithin)
		}
		if !tt.wantConsistent {
			continue
		}
		if got := tt.left.union(tt.right); !slices.Equal(got, tt.wantUnion) {
			t.Errorf("union of %v and %v: %v, want %v", tt.left, tt.right, got, tt.wantUnion)
		}
	}

	if !set("x-a=1", "x-b=2").within(set("x-a=1"), set("x-b=2", "x-c=3")) {
		t.Errorf("a set is within two sets that hold it between them")
	}
	if set("x-a=1", "x-b=2").within(set("x-a=1"), set("x-b=9")) {
		t.Errorf("a set is not within sets that hold another value")
	}
}
