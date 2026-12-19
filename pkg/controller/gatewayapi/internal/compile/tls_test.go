package compile

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// tlsListener serves a secret of namespace "certs" on a hostname, with one rule
// of its own named after the listener
func tlsListener(name, hostname, secret string) ir.Listener {
	rule := onHosts(testRule(name, prefix("/")), hostname)
	return ir.Listener{Name: name, Hostname: hostname, Certificate: &ir.SecretRef{Namespace: "certs", Name: secret}, Rules: []ir.Rule{rule}}
}

func httpsGateway(listeners ...ir.Listener) *ir.Gateway {
	return &ir.Gateway{Ports: []ir.Port{{Number: 443, Protocol: ir.ProtocolHTTPS, Listeners: listeners}}}
}

// certificate is a certificate of namespace "certs"
func certificate(secret string, isDefault bool, serverNames ...string) Certificate {
	return Certificate{Secret: ir.SecretRef{Namespace: "certs", Name: secret}, ServerNames: serverNames, Default: isDefault}
}

func TestCompileHTTPS(t *testing.T) {
	t.Parallel()

	const (
		badName     = `Praxis cannot choose the listener's certificate by SNI, as it refuses %q as a server name: %s`
		deeperWrong = `Praxis matches a wildcard server name to one label, so names more than one label under %q would get the hostless listener's certificate`
		deeperNone  = `Praxis matches a wildcard server name to one label, so names more than one label under %q get no certificate`
	)
	tests := []struct {
		name      string
		listeners []ir.Listener
		want      []Certificate
		// wantListeners are the listeners left out or narrowed, with why
		wantListeners []UnservedListener
		// wantUnserved are the listeners whose rule is left out
		wantUnserved []string
		wantRoutes   []string
	}{
		{
			// the conformance suite's same-namespace-with-https-listener
			name: "one secret on every listener is served for every handshake",
			listeners: []ir.Listener{
				tlsListener("https", "", "tls"), tlsListener("https-with-hostname", "second-example.org", "tls"),
				tlsListener("https-with-wildcard-hostname", "*.wildcard.org", "tls"),
				tlsListener("https-with-hostname-matching-wildcard", "fourth-example.wildcard.org", "tls"),
			},
			want: []Certificate{certificate("tls", false)},
			wantRoutes: []string{
				"fourth-example.wildcard.org prefix:/ -> ns-https-with-hostname-matching-wildcard-0",
				"second-example.org prefix:/ -> ns-https-with-hostname-0",
				"*.wildcard.org prefix:/ -> ns-https-with-wildcard-hostname-0",
				"any prefix:/ -> ns-https-0",
			},
		},
		{
			name: "several secrets answer their listeners' hostnames, the hostless one's by default",
			listeners: []ir.Listener{
				tlsListener("any", "", "a"), tlsListener("one", "one.example.com", "b"),
				tlsListener("wild", "*.example.com", "a"), tlsListener("other", "other.example.org", "c"),
			},
			want: []Certificate{
				certificate("a", true, "*.example.com"), certificate("b", false, "one.example.com"),
				certificate("c", false, "other.example.org"),
			},
			wantRoutes: []string{
				"other.example.org prefix:/ -> ns-other-0", "one.example.com prefix:/ -> ns-one-0",
				"*.example.com prefix:/ -> ns-wild-0", "any prefix:/ -> ns-any-0",
			},
		},
		{
			name:          "a wildcard beside another secret's default is left out",
			listeners:     []ir.Listener{tlsListener("any", "", "a"), tlsListener("wild", "*.example.com", "b")},
			want:          []Certificate{certificate("a", true)},
			wantListeners: []UnservedListener{{Name: "wild", Message: fmt.Sprintf(deeperWrong, "example.com")}},
			wantUnserved:  []string{"wild"},
			wantRoutes:    []string{"any prefix:/ -> ns-any-0"},
		},
		{
			name:          "a wildcard with no default is served for one label",
			listeners:     []ir.Listener{tlsListener("wild", "*.example.com", "b"), tlsListener("one", "one.example.org", "c")},
			want:          []Certificate{certificate("b", false, "*.example.com"), certificate("c", false, "one.example.org")},
			wantListeners: []UnservedListener{{Name: "wild", Message: fmt.Sprintf(deeperNone, "example.com")}},
			wantRoutes:    []string{"one.example.org prefix:/ -> ns-one-0", "*.example.com prefix:/ -> ns-wild-0"},
		},
		{
			name: "a hostname praxis takes for no server name is left to the default it shares",
			listeners: []ir.Listener{
				tlsListener("any", "", "a"), tlsListener("tld", "*.com", "a"), tlsListener("other", "other.example.org", "b"),
			},
			want:       []Certificate{certificate("a", true), certificate("b", false, "other.example.org")},
			wantRoutes: []string{"other.example.org prefix:/ -> ns-other-0", "*.com prefix:/ -> ns-tld-0", "any prefix:/ -> ns-any-0"},
		},
		{
			// the cluster's case: no wildcard of two labels is a server name
			name:      "a listener whose certificate praxis cannot choose is left out",
			listeners: []ir.Listener{tlsListener("wild", "*.example", "b"), tlsListener("fallback", "", "a")},
			want:      []Certificate{certificate("a", true)},
			wantListeners: []UnservedListener{
				{Name: "wild", Message: fmt.Sprintf(badName, "*.example", "a wildcard needs three labels")},
			},
			wantUnserved: []string{"wild"},
			wantRoutes:   []string{"any prefix:/ -> ns-fallback-0"},
		},
		{
			name: "an address is no server name either",
			listeners: []ir.Listener{
				tlsListener("any", "", "a"), tlsListener("address", "10.0.0.1", "c"), tlsListener("other", "other.example.org", "c"),
			},
			want:          []Certificate{certificate("a", true), certificate("c", false, "other.example.org")},
			wantListeners: []UnservedListener{{Name: "address", Message: fmt.Sprintf(badName, "10.0.0.1", "it is an address")}},
			wantUnserved:  []string{"address"},
			wantRoutes:    []string{"other.example.org prefix:/ -> ns-other-0", "any prefix:/ -> ns-any-0"},
		},
		{
			name:      "a port with no certificate praxis can choose has no listener",
			listeners: []ir.Listener{tlsListener("com", "*.com", "a"), tlsListener("net", "*.net", "b")},
			wantListeners: []UnservedListener{
				{Name: "com", Message: fmt.Sprintf(badName, "*.com", "a wildcard needs three labels")},
				{Name: "net", Message: fmt.Sprintf(badName, "*.net", "a wildcard needs three labels")},
			},
			wantUnserved: []string{"com", "net"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out := mustCompile(t, httpsGateway(tt.listeners...), maxMarkers)

			if !reflect.DeepEqual(out.UnservedListeners, tt.wantListeners) {
				t.Errorf("listeners %+v, want %+v", out.UnservedListeners, tt.wantListeners)
			}
			var unserved []string
			for _, left := range out.Unserved {
				unserved = append(unserved, left.Listener)
				at := slices.IndexFunc(out.UnservedListeners, func(listener UnservedListener) bool { return listener.Name == left.Listener })
				if at < 0 || out.UnservedListeners[at].Message != left.Message {
					t.Errorf("%s: rule message %q, want the listener's", left.Listener, left.Message)
				}
			}
			if !slices.Equal(unserved, tt.wantUnserved) {
				t.Errorf("unserved %v, want %v", unserved, tt.wantUnserved)
			}
			if tt.want == nil {
				if out.Spec != nil {
					t.Errorf("listeners %+v, want none", out.Spec.Listeners)
				}
				return
			}
			extras := out.Listeners["port-443"]
			if !reflect.DeepEqual(extras.Certificates, tt.want) || extras.ServicePort != 443 || out.Spec.Listeners[0].Port != 8443 {
				t.Errorf("extras %+v on %d, want %+v on 8443", extras, out.Spec.Listeners[0].Port, tt.want)
			}
			if out.Spec.Listeners[0].TLS != nil {
				t.Errorf("spec tls %+v, want the certificates in the extras alone", out.Spec.Listeners[0].TLS)
			}
			if got := describeRoutes(pipelineOf(t, out, 443)); !slices.Equal(got, tt.wantRoutes) {
				t.Errorf("routes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.wantRoutes, "\n"))
			}
		})
	}
}

// the case found on a cluster: a listener with no routes left out says so all the same
func TestCompileReportsListenersWithoutRules(t *testing.T) {
	t.Parallel()

	wild := tlsListener("wild", "*.example", "wild-cert")
	wild.Rules = nil
	out := mustCompile(t, httpsGateway(wild, tlsListener("fallback", "", "fallback-cert")), maxMarkers)

	want := []UnservedListener{{
		Name:    "wild",
		Message: `Praxis cannot choose the listener's certificate by SNI, as it refuses "*.example" as a server name: a wildcard needs three labels`,
	}}
	if len(out.Unserved) > 0 || !reflect.DeepEqual(out.UnservedListeners, want) {
		t.Errorf("unserved %+v, listeners %+v, want only %+v", out.Unserved, out.UnservedListeners, want)
	}
	if got := out.Listeners["port-443"].Certificates; !reflect.DeepEqual(got, []Certificate{certificate("fallback-cert", true)}) {
		t.Errorf("certificates %+v, want the fallback's alone", got)
	}
}

func TestCompileHTTPSErrors(t *testing.T) {
	t.Parallel()

	plain := tlsListener("plain", "", "a")
	plain.Certificate = nil
	tests := []struct {
		name string
		gw   *ir.Gateway
		want string
	}{
		{name: "an https listener without a certificate", gw: httpsGateway(plain), want: `port 443: https listener "plain" has no certificate`},
		{
			name: "an http listener with a certificate",
			gw:   &ir.Gateway{Ports: []ir.Port{{Number: 80, Protocol: ir.ProtocolHTTP, Listeners: []ir.Listener{tlsListener("web", "", "a")}}}},
			want: `port 80: http listener "web" has a certificate`,
		},
		{
			name: "two hostless listeners with different certificates",
			gw:   httpsGateway(tlsListener("one", "", "a"), tlsListener("two", "", "b")),
			want: `port 443: listeners with hostname "" serve different certificates`,
		},
		{
			name: "one hostname with two certificates",
			gw:   httpsGateway(tlsListener("one", "a.example.com", "a"), tlsListener("two", "A.example.com", "b")),
			want: `port 443: listeners with hostname "A.example.com" serve different certificates`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := Compile(tt.gw, Options{}); err == nil || err.Error() != tt.want {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}

var (
	poolListenerHostnames = []string{
		"", "example.com", "a.example.com", "*.example.com", "*.a.example.com", "*.com", "other.org", "*.other.org", "10.0.0.1",
	}
	poolSecrets = []string{"a", "b", "c"}
	poolSNIs    = []string{
		"", "example.com", "a.example.com", "x.example.com", "x.a.example.com", "y.x.a.example.com", "A.Example.COM",
		"foo.com", "other.org", "x.other.org", "x.y.other.org", "10.0.0.1", "unknown.net",
	}
)

// TestCertificatesChooseAsGatewayAPI compiles random https ports and requires
// each listener to be left out, narrowed or served as praxis's sni matching
// allows, and praxis to present, for every sni in the pool, the certificate of
// the listener gateway api picks among those served, and never another's: only
// a narrowed wildcard's deeper names get none, and a lone certificate answers
// every handshake
func TestCertificatesChooseAsGatewayAPI(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 5)) //nolint:gosec // a reproducible test needs a seeded generator
	// handshakes by outcome: the listener's certificate, none for a narrowed
	// wildcard's deeper name, a lone certificate for an sni no listener takes, none
	var counts [4]int
	defer func() {
		t.Logf("%d chosen as gateway api does, %d deeper than a narrowed wildcard, %d to a lone certificate, %d refused",
			counts[0], counts[1], counts[2], counts[3])
	}()
	for number := range 3000 {
		hostnames := randomSubset(rng, poolListenerHostnames, 1+rng.IntN(4))
		listeners := make([]ir.Listener, 0, len(hostnames))
		for at, hostname := range hostnames {
			listeners = append(listeners, tlsListener(fmt.Sprintf("listener-%d", at), hostname, poolSecrets[rng.IntN(len(poolSecrets))]))
		}
		gw := httpsGateway(listeners...)
		out := mustCompile(t, gw, maxMarkers)
		port := &gw.Ports[0]
		reported := map[string]bool{}
		for _, listener := range out.UnservedListeners {
			reported[listener.Name] = true
		}
		refused := map[string]bool{}
		for _, left := range out.Unserved {
			refused[left.Listener] = true
		}
		served := &ir.Port{Number: port.Number, Protocol: port.Protocol}
		for at := range listeners {
			listener := &listeners[at]
			wantRefused, wantNarrowed := praxisListener(port, listener)
			if refused[listener.Name] != wantRefused || reported[listener.Name] != (wantRefused || wantNarrowed) {
				t.Fatalf("gateway %d: %s on %q left out %v, reported %v, want left out %v, narrowed %v; listeners %+v",
					number, listener.Name, listener.Hostname, refused[listener.Name], reported[listener.Name], wantRefused, wantNarrowed, listeners)
			}
			if !refused[listener.Name] {
				served.Listeners = append(served.Listeners, *listener)
			}
		}
		var certificates []Certificate
		if out.Spec != nil {
			certificates = out.Listeners["port-443"].Certificates
		}
		for _, sni := range poolSNIs {
			got, presented := modelCertificate(certificates, sni)
			at, found := oracleListener(served, sni)
			switch {
			case found && presented && got == *served.Listeners[at].Certificate:
				counts[0]++
			case found && !presented && reported[served.Listeners[at].Name] && deeperThanWildcard(served.Listeners[at].Hostname, sni):
				counts[1]++
			case !found && presented && len(certificates) == 1:
				counts[2]++
			case !found && !presented:
				counts[3]++
			default:
				t.Fatalf("gateway %d: sni %q gets %v (%v), want the certificate of listener %d of %+v (%v)\ncertificates %+v",
					number, sni, got, presented, at, served.Listeners, found, certificates)
			}
		}
	}
}

// praxisListener is whether a listener is left out or narrowed, from the server
// names the workload takes: on a port of several secrets, one whose hostname is
// no server name is left out unless it shares the default's secret; a wildcard
// one is left out beside another secret's default, and narrowed with none
func praxisListener(port *ir.Port, listener *ir.Listener) (bool, bool) {
	secrets := map[ir.SecretRef]bool{}
	var defaultSecret *ir.SecretRef
	for at := range port.Listeners {
		secrets[*port.Listeners[at].Certificate] = true
		if port.Listeners[at].Hostname == "" {
			defaultSecret = port.Listeners[at].Certificate
		}
	}
	ownDefault := defaultSecret != nil && *defaultSecret == *listener.Certificate
	if len(secrets) == 1 || listener.Hostname == "" || ownDefault {
		return false, false
	}
	workload := &praxis.Workload{
		Name: "probe", Namespace: "ns", Spec: httpProbeSpec(),
		Certificates: map[string][]praxis.ListenerCertificate{"probe": {
			{SecretName: "named", ServerNames: []string{listener.Hostname}}, {SecretName: "default", Default: true},
		}},
	}
	if slices.ContainsFunc(workload.Validate(), func(finding string) bool { return strings.Contains(finding, "server name") }) {
		return true, false
	}
	if strings.HasPrefix(listener.Hostname, "*.") {
		return defaultSecret != nil, defaultSecret == nil
	}
	return false, false
}

func deeperThanWildcard(hostname, sni string) bool {
	suffix, wildcard := strings.CutPrefix(hostname, "*.")
	return wildcard && strings.Count(sni, ".") > strings.Count(suffix, ".")+1
}

// httpProbeSpec is the least spec a workload validates: a listener and chain named "probe"
func httpProbeSpec() *praxisv1alpha1.ProxySpec {
	return &praxisv1alpha1.ProxySpec{
		Image:     "praxis",
		Listeners: []praxisv1alpha1.Listener{{Name: "probe", Port: 8443, FilterChains: []string{"probe"}}},
		FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: "probe", Filters: []praxisv1alpha1.FilterEntry{
			{Name: "probe", InlineFilter: &praxisv1alpha1.InlineFilter{Type: filterStaticResponse}},
		}}},
	}
}
