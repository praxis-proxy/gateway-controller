package praxis

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// TestAliasScanRejects runs the port against the cases the Praxis source tests its scan with, and more whose verdict comes from `praxis -t` v0.8.0.
func TestAliasScanRejects(t *testing.T) {
	t.Parallel()

	rejected := []string{
		"a: &a x\nb: &b [*a,*a,*a]\nlisteners: []\n",
		"a: &a x\nb: *a\nlisteners: []\n",
		"a: &-x 1\nb: *-x\nlisteners: []\n",
		"a: &a x\nb: [don't, *a]\n",
		"x: &x 1\nk: ['a\n', *x]\n",
		"a: &a x\nb: [a#b, *a]\n",
		"listeners: []\nfoo: bar\nbomb: *a\n",
		"bomb: *anchor\nlisteners: []\n",
		"listeners: []\nfoo: bar\nlast: *ref",
		"a: &a x\nb: [*a, *a, *a]\n",
		"a: &a x\nb: [foo, *a]\n",
		"a: &a x\nb: [*a]\n",
		"a: &a x\nb: {key: *a}\n",
		"a: &a x\nlist:\n  - *a\n",
		"a: &my_anchor x\nb: *my_anchor\n",
		"a: &anchor123 x\nb: *anchor123\n",
		"a: &a x\n*a\n",
		"\t*anchor",
		"# c\rb: &b [1,2]\ra: *b\r",
		"# c\u0085b: &b [1,2]\u0085a: *b",
		"# c\u2028b: &b [1,2]\u2028a: *b",
		"# c\u2029b: &b [1,2]\u2029a: *b",
		"b: &b [1,2]\na: [\"x\n #\", *b]\n",
		"b: &b [1,2]\na: [\"x\n 'y\", *b]\n",
		"a: &x [1]\nb: {?*x : 1}\n",
		"note: |\n  'unbalanced\nb: &b [1]\na: *b\n",
		"listeners: []\r\nfoo: bar\r\nbomb: *a\r\n",
		"url: http://h/?*x\n",
		"k: a-*b\n", "k: a:*b\n", "k: a{*b\n", "k: a[*b\n", "k: a,*b\n", "k: a?*b\n", "k: a *b\n",
		"k: a **b\n", "k: a-**b\n", "k: it's *x\n", "k: |-\n  line\n  *two\n", "k: |-\n  *one\n  two\n",
	}
	accepted := []string{
		"a: &a x\nlisteners: []\n",
		"pattern: \"a*b\"\nglob: '*.txt'\nnote: ok # *not an alias\n",
		"wildcard: /*\n",
		"k: \"a\\\" *not-an-alias b\"\n",
		"{{{{invalid yaml",
		"url: http://*\n",
		"patterns: [*.txt, *.md]\n",
		"pattern: '*'\n",
		"pattern: \"*\"\n",
		"glob: * .txt\n",
		"math: 2 * 3\n",
		"glob: *.\n",
		"pattern: '**/*.txt'\n",
		"path: \"C:\\\\*\"\n",
		"a: \"x\" b: 'y' c: \"*\"\n",
		"key: value  # *not an alias\n",
		"key: value\t# *not an alias\n",
		"key:\t*.txt",
		"a: \"one *x\n  two\"\nb: ok\n",
		"a: &anchor value\nb: &another value\nlisteners: []\n",
		"k: a/*b\n", "k: a.*b\n", "k: a_*b\n", "k: a)*b\n", "k: a]*b\n", "k: a}*b\n", "k: \"a\\t*b\"\n",
		"k: '**b'\n", "k: '*b'\n",
	}
	for _, text := range rejected {
		if !aliasScanRejects(text) {
			t.Errorf("accepted %q, which the scan refuses", text)
		}
	}
	for _, text := range accepted {
		if aliasScanRejects(text) {
			t.Errorf("refused %q, which the scan accepts", text)
		}
	}
}

// TestAliasLike pins which strings are escaped once a rendering is refused.
func TestAliasLike(t *testing.T) {
	t.Parallel()

	for _, s := range []string{
		"a *b", "a\t*b", "a[*b", "a{*b", "a,*b", "a:*b", "a-*b", "a?*b", "a\n*b", "a\r*b", "a\u0085*b", "a\u2028*b", "a\u2029*b",
		"a **b", "a *-", "a *_", "a *0", "*a\nb", "**a\rb",
	} {
		if !aliasLike(s) {
			t.Errorf("%q is not taken as alias-like", s)
		}
	}
	for _, s := range []string{
		"", "*", "a*b", "*a", "**a", "a/*b", "a.*b", "a_*b", "a)*b", "a]*b", "a}*b", "a'*b", "a\"*b", "a * b", "a *.b", "a *", "a\nb*c",
		"\u00e9*b",
	} {
		if aliasLike(s) {
			t.Errorf("%q is taken as alias-like", s)
		}
	}
}

// TestAliasScanSafe_AcceptedTextIsUntouched proves a rendering the scan accepts comes back byte for byte.
func TestAliasScanSafe_AcceptedTextIsUntouched(t *testing.T) {
	t.Parallel()

	for _, value := range []string{
		"", "plain", "*", "**", "/*", "/a/*b", "a*b", "*.example.org", "*leading", "**/*.txt", "2 * 3", "* x",
		"a: *b", "say \"hi\" there", "rock 'n roll", "it's", "line one\nline two", "#*x", "x #*y", "http://*",
		"*lead and 'quoted' tail", "tab\t*x", "trailing ",
	} {
		document := map[string]any{"filters": []any{map[string]any{"value": value, value: "key"}}}
		plain, err := yaml.Marshal(document)
		if err != nil {
			t.Fatalf("marshal %q: %v", value, err)
		}
		if aliasScanRejects(string(plain)) {
			t.Fatalf("%q renders as text the scan refuses, so it does not belong in this table:\n%s", value, plain)
		}
		got, err := aliasScanSafe(plain, document)
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if string(got) != string(plain) {
			t.Errorf("%q was rendered again:\n%s\nwant the plain rendering:\n%s", value, got, plain)
		}
	}
}

// TestAliasScanSafe_EscapesWhatTheScanRefuses pins the escaped form and that nothing else moves.
func TestAliasScanSafe_EscapesWhatTheScanRefuses(t *testing.T) {
	t.Parallel()

	document := map[string]any{
		"filters": []any{map[string]any{
			"comma":    "/a,*b",
			"space":    "foo *bar",
			"hyphens":  "app-*-prod",
			"lines":    "first\n*second",
			"safe":     "*.example.org",
			"key *bar": "value",
		}},
	}
	plain, err := yaml.Marshal(document)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !aliasScanRejects(string(plain)) {
		t.Fatalf("the scan accepts the plain rendering, so the test proves nothing:\n%s", plain)
	}
	got, err := aliasScanSafe(plain, document)
	if err != nil {
		t.Fatalf("aliasScanSafe: %v", err)
	}
	want := `filters:
- comma: "/a,\x2Ab"
  hyphens: "app-\x2A-prod"
  "key \x2Abar": value
  lines: "first\n\x2Asecond"
  safe: '*.example.org'
  space: "foo \x2Abar"
`
	if string(got) != want {
		t.Errorf("escaped rendering:\n%s\nwant:\n%s", got, want)
	}
}

// TestAliasScanSafe_EveryShortString renders every short string over what the scan reacts to, as value and key, alone and after scalars that leave the scan inside a quote.
func TestAliasScanSafe_EveryShortString(t *testing.T) {
	t.Parallel()

	upTo := func(length int, alphabet ...string) []string {
		all := []string{""}
		for from := 0; length > 0; length-- {
			longest := all[from:]
			from = len(all)
			for _, prefix := range longest {
				for _, c := range alphabet {
					all = append(all, prefix+c)
				}
			}
		}
		return all
	}
	values := append(upTo(3, "*", "a", "-", " ", "'", "\"", "\n", ":", "#"), upTo(4, "*", "a", " ", "'", "\n")...)
	escaped := 0
	for _, value := range values {
		for _, document := range []map[string]any{
			{"value": value},
			{value: "key"},
			{"a": "say \"hi", "b": value, "c": "tail *x"},
			{"a": "rock 'n roll", "b": []any{value, "it's *x"}},
			{"a": "block\n'open \"too", "b": map[string]any{value: value}},
		} {
			plain, err := yaml.Marshal(document)
			if err != nil {
				t.Fatalf("marshal %q: %v", value, err)
			}
			got, err := aliasScanSafe(plain, document)
			if err != nil {
				t.Fatalf("%q in %v: %v", value, document, err)
			}
			if aliasScanRejects(string(got)) {
				t.Fatalf("%q in %v renders as text the scan refuses:\n%s", value, document, got)
			}
			var back map[string]any
			if err := yaml.Unmarshal(got, &back); err != nil || !reflect.DeepEqual(back, document) {
				t.Fatalf("%q in %v reads back as %v (%v):\n%s", value, document, back, err, got)
			}
			if string(got) != string(plain) {
				escaped++
			}
		}
	}
	if escaped == 0 {
		t.Error("no rendering was escaped, so the test proves nothing")
	}
}

// TestRenderProxyConfig_AliasLikeStrings renders a spec whose inline filter config holds strings the scan refuses.
func TestRenderProxyConfig_AliasLikeStrings(t *testing.T) {
	t.Parallel()

	spec := &praxisv1alpha1.ProxySpec{
		Image: "ghcr.io/praxis-proxy/praxis:latest",
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{
			Name: "main",
			Filters: []praxisv1alpha1.FilterEntry{{
				Name: "respond",
				InlineFilter: &praxisv1alpha1.InlineFilter{
					Type:   "static_response",
					Config: &runtime.RawExtension{Raw: []byte(`{"status":200,"body":"foo *bar","headers":[{"name":"x-glob","value":"/a,*b"}]}`)},
				},
			}},
		}},
		Listeners: []praxisv1alpha1.Listener{{Name: "http", Port: 8080, FilterChains: []string{"main"}}},
	}
	got, err := renderProxyConfig(t.Context(), newRenderReader(t), &Workload{Namespace: "default", Spec: spec}, "")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if aliasScanRejects(got.Config) {
		t.Errorf("the scan refuses the rendered config:\n%s", got.Config)
	}
	for _, want := range []string{`body: "foo \x2Abar"`, `value: "/a,\x2Ab"`} {
		if !strings.Contains(got.Config, want) {
			t.Errorf("rendered config lacks %s:\n%s", want, got.Config)
		}
	}
	var parsed nativeConfig
	if err := yaml.Unmarshal([]byte(got.Config), &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	if body := parsed.FilterChains[0].Filters[0]["body"]; body != "foo *bar" {
		t.Errorf("body reads back as %q", body)
	}
}
