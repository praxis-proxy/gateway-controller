// Package compile turns the intermediate form of a Gateway into the
// ProxySpec the shared renderer takes, plus the few things a ProxySpec
// cannot say.
package compile

import (
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// Options are the settings a Gateway's workload takes from outside the Gateway.
type Options struct {
	// Image is the Praxis image the Gateway runs.
	Image string
}

// Output is what a Gateway's workload is published from.
type Output struct {
	// Spec is nil when the Gateway has no port to serve.
	Spec *praxisv1alpha1.ProxySpec
	// Listeners holds, by Praxis listener name, what Spec cannot express.
	Listeners map[string]ListenerExtras
	// Unserved lists the rules left out of Spec because Praxis cannot serve
	// them as Gateway API defines them.
	Unserved []Unserved
	// UnservedListeners lists the Gateway listeners that Spec leaves out, or
	// serves for fewer hostnames than Gateway API defines.
	UnservedListeners []UnservedListener
}

// ListenerExtras is what a Praxis listener needs beyond its entry in Spec.
type ListenerExtras struct {
	// ServicePort is the Gateway listener port. The listener in Spec carries
	// the container port, which differs when the Gateway port is privileged.
	ServicePort int32
	// Certificates are served on the listener, chosen by SNI when there is
	// more than one. Empty on a listener without TLS.
	Certificates []Certificate
}

// Certificate is one serving certificate and the SNI names it answers.
type Certificate struct {
	Secret ir.SecretRef
	// ServerNames is empty for a default certificate and for a lone one.
	ServerNames []string
	// Default marks the certificate served when SNI matches no name.
	Default bool
}

// Unserved is a rule that was left out, and why.
type Unserved struct {
	// Listener is the Gateway listener the rule was attached to.
	Listener string
	Source   ir.RuleSource
	// Message says what Praxis cannot do, for the route's status.
	Message string
}

// UnservedListener is a Gateway listener left out or narrowed, and why.
type UnservedListener struct {
	// Name is the Gateway listener's name.
	Name string
	// Message says what Praxis cannot do, for the listener's status.
	Message string
}
