package compile

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	// praxis's limits on a server name
	maxServerName      = 253
	maxServerNameLabel = 63
	minWildcardLabels  = 3
)

// listenerTLS is what an https port's certificates leave its listeners: the
// listeners praxis cannot serve, and those it serves for fewer names, by
// index into the port's listeners with why
type listenerTLS struct {
	refused, narrowed map[int]string
}

// portCertificates returns the certificates an https port serves. One secret
// is served for every handshake. With several, each answers its listeners'
// hostnames and the hostless listener's is the default. A listener must never
// be answered with another listener's certificate, which gateway api has
// terminate only its own hostnames: one whose hostname praxis takes for no
// server name is left out unless it shares the default's secret, and so is a
// wildcard one whose deeper names, which a praxis wildcard does not cover, would
// get another secret's default; with no default those get no certificate, and
// the listener is served for one label alone.
func portCertificates(port *ir.Port) ([]Certificate, listenerTLS, error) {
	tls := listenerTLS{refused: map[int]string{}, narrowed: map[int]string{}}
	var refs []ir.SecretRef
	bySecret := map[ir.SecretRef]*Certificate{}
	secretOf := map[string]ir.SecretRef{}
	var defaultSecret *ir.SecretRef
	for at := range port.Listeners {
		listener := &port.Listeners[at]
		if listener.Certificate == nil {
			return nil, tls, fmt.Errorf("https listener %q has no certificate", listener.Name)
		}
		ref := *listener.Certificate
		if bySecret[ref] == nil {
			bySecret[ref] = &Certificate{Secret: ref}
			refs = append(refs, ref)
		}
		name := strings.ToLower(listener.Hostname)
		if other, taken := secretOf[name]; taken && other != ref {
			return nil, tls, fmt.Errorf("listeners with hostname %q serve different certificates", listener.Hostname)
		}
		secretOf[name] = ref
		if name == "" {
			bySecret[ref].Default = true
			defaultSecret = &ref
		}
	}
	slices.SortFunc(refs, func(left, right ir.SecretRef) int {
		return cmp.Or(cmp.Compare(left.Namespace, right.Namespace), cmp.Compare(left.Name, right.Name))
	})
	if len(refs) == 1 {
		return []Certificate{{Secret: refs[0]}}, tls, nil
	}
	for at := range port.Listeners {
		listener := &port.Listeners[at]
		name := strings.ToLower(listener.Hostname)
		ref := *listener.Certificate
		ownDefault := defaultSecret != nil && *defaultSecret == ref
		suffix, wildcard := strings.CutPrefix(name, wildcardPrefix)
		problem := serverNameProblem(name)
		switch {
		case name == "":
			continue
		case problem != "" && ownDefault:
			// the default answers it with its own certificate
			continue
		case problem != "":
			tls.refused[at] = fmt.Sprintf("Praxis cannot choose the listener's certificate by SNI, as it refuses %q as a server name: %s", name, problem)
			continue
		case wildcard && defaultSecret != nil && !ownDefault:
			tls.refused[at] = fmt.Sprintf("Praxis matches a wildcard server name to one label, so names more than one label under %q "+
				"would get the hostless listener's certificate", suffix)
			continue
		case wildcard && defaultSecret == nil:
			tls.narrowed[at] = fmt.Sprintf("Praxis matches a wildcard server name to one label, so names more than one label under %q "+
				"get no certificate", suffix)
		}
		if certificate := bySecret[ref]; !slices.Contains(certificate.ServerNames, name) {
			certificate.ServerNames = append(certificate.ServerNames, name)
		}
	}
	certificates := make([]Certificate, 0, len(refs))
	for _, ref := range refs {
		certificate := bySecret[ref]
		slices.Sort(certificate.ServerNames)
		if len(certificate.ServerNames) > 0 || certificate.Default {
			certificates = append(certificates, *certificate)
		}
	}
	if len(certificates) == 0 {
		for at := range port.Listeners {
			if _, found := tls.refused[at]; !found {
				tls.refused[at] = "Praxis can choose none of the port's certificates by SNI"
			}
		}
		clear(tls.narrowed)
	}
	return certificates, tls, nil
}

// serverNameProblem says why praxis refuses a server name, or nothing: a
// hostname of valid labels, not an address, with a wildcard only as the
// whole first label of three or more
func serverNameProblem(name string) string {
	host, wildcard := strings.CutPrefix(name, "*.")
	labels := strings.Split(host, ".")
	switch {
	case len(name) > maxServerName:
		return "it is longer than 253 characters"
	case net.ParseIP(host) != nil:
		return "it is an address"
	case wildcard && len(labels)+1 < minWildcardLabels:
		return "a wildcard needs three labels"
	}
	for _, label := range labels {
		if !dnsLabel(label) {
			return fmt.Sprintf("label %q is not a DNS label", label)
		}
	}
	return ""
}

func dnsLabel(label string) bool {
	if label == "" || len(label) > maxServerNameLabel || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for at := range len(label) {
		if !isAlphanumeric(label[at]) && label[at] != '-' {
			return false
		}
	}
	return true
}
