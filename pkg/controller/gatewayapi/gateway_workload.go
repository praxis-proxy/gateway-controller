package gatewayapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

const (
	appNameLabel     = "app.kubernetes.io/name"
	appInstanceLabel = "app.kubernetes.io/instance"
	// the label the manager's child caches select on, which the publisher
	// also puts on everything it writes
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "gateway-controller"
	// every proxy workload selects on the name "praxis", so a gateway's
	// selector and a proxy's can never match the same pods
	gatewayAppName = "praxis-gateway"

	// hex digits of the hash that ends a shortened name
	nameHashLength = 10
	// starts a shortened name whose own start is not a letter
	namePrefix = "gw-"
)

// reservedPrefixes start the label and annotation keys a gateway's
// infrastructure cannot set: gateway api's own, the layer's and the
// publisher's, and the deployment controller's, which writes its own back,
// so that the two would rewrite the deployment without end
var reservedPrefixes = []string{gatewayv1.GroupName + "/", "praxis.io/", "deployment.kubernetes.io/"}

// workloadName names what a gateway publishes: <gateway>-<class> when that
// is a dns-1035 label, as a service name has to be, and otherwise as much of
// it as fits, sanitised, with a hash of both names so that it stays unique.
func workloadName(gateway, class string) string {
	plain := gateway + "-" + class
	if len(validation.IsDNS1035Label(plain)) == 0 {
		return plain
	}

	// neither name can hold a slash, so no two pairs hash the same input
	sum := sha256.Sum256([]byte(gateway + "/" + class))
	suffix := "-" + hex.EncodeToString(sum[:])[:nameHashLength]

	prefix := strings.Map(func(char rune) rune {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			return char
		}
		return '-'
	}, plain)
	if prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = namePrefix + prefix
	}
	prefix = prefix[:min(len(prefix), validation.DNS1035LabelMaxLength-len(suffix))]
	return strings.TrimRight(prefix, "-") + suffix
}

// gatewayWorkloadName names what the gateway publishes under its current class.
func gatewayWorkloadName(gateway *gatewayv1.Gateway) string {
	return workloadName(gateway.Name, string(gateway.Spec.GatewayClassName))
}

// workloadLabels are the pod labels the deployment and the service select
// on. a selector cannot change once published, so neither can these.
func workloadLabels(name string) map[string]string {
	return map[string]string{
		appNameLabel:     gatewayAppName,
		appInstanceLabel: name,
		managedByLabel:   managedByValue,
	}
}

// gatewayWorkload describes what the publisher writes for a gateway, and
// lists what compile asked for that the workload cannot carry.
func gatewayWorkload(gateway *gatewayv1.Gateway, compiled *compile.Output) (*praxis.Workload, []string) {
	name := gatewayWorkloadName(gateway)
	spec := compiled.Spec.DeepCopy()
	spec.Service = &praxisv1alpha1.ProxyService{Type: new(praxisv1alpha1.ServiceTypeLoadBalancer)}

	workload := &praxis.Workload{
		Owner:     gateway,
		Name:      name,
		Namespace: gateway.Namespace,
		Labels:    workloadLabels(name),
		Spec:      spec,
	}
	return workload, setExtras(workload, gateway, compiled.Listeners)
}

// setExtras puts on the workload what a gateway's has beyond a proxy's: per
// listener the Service port and the certificates compile chose, the gateway's
// infrastructure labels and annotations, with the gateway-name and
// gateway-class-name labels where the names fit a label value, prompt config
// delivery, the config revision each pod serves, which status waits for, pods
// that go on accepting while they stop, so a rollout refuses no connection,
// pods that roll only for what praxis cannot reload, a kubectl rollout restart
// kept, a replica count left to whoever scales the deployment after its
// creation, and a serviceaccount of the workload's name, so the pods of no two
// gateways share an identity.
// it returns what the workload cannot carry: a certificate from another
// namespace, which has no way into the pod yet.
func setExtras(workload *praxis.Workload, gateway *gatewayv1.Gateway, extras map[string]compile.ListenerExtras) []string {
	workload.PromptConfigDelivery = true
	workload.ServeConfigRevision = true
	workload.DrainOnStop = true
	workload.RollOnlyForStartupSettings = true
	workload.KeepRolloutRestart = true
	workload.LeaveReplicas = true
	workload.PublishServiceAccount = true
	workload.Spec.ServiceAccountName = workload.Name
	infrastructure := gateway.Spec.Infrastructure
	if infrastructure == nil {
		infrastructure = &gatewayv1.GatewayInfrastructure{}
	}
	workload.ExtraLabels = unreserved(infrastructure.Labels)
	workload.ExtraAnnotations = unreserved(infrastructure.Annotations)
	for key, name := range map[string]string{
		gatewayv1.GatewayNameLabelKey:      gateway.Name,
		gatewayv1.GatewayClassNameLabelKey: string(gateway.Spec.GatewayClassName),
	} {
		if len(validation.IsValidLabelValue(name)) == 0 {
			workload.ExtraLabels[key] = name
		}
	}

	elsewhere := sets.New[string]()
	for i := range workload.Spec.Listeners {
		listener := &workload.Spec.Listeners[i]
		extra, ok := extras[listener.Name]
		if !ok {
			continue
		}

		if extra.ServicePort != 0 && extra.ServicePort != listener.Port {
			if workload.ServicePorts == nil {
				workload.ServicePorts = map[string]int32{}
			}
			workload.ServicePorts[listener.Name] = extra.ServicePort
		}

		certificates := make([]praxis.ListenerCertificate, 0, len(extra.Certificates))
		for _, certificate := range extra.Certificates {
			if certificate.Secret.Namespace != workload.Namespace {
				elsewhere.Insert(certificate.Secret.Namespace + "/" + certificate.Secret.Name)
				continue
			}
			certificates = append(certificates, praxis.ListenerCertificate{
				SecretName:  certificate.Secret.Name,
				ServerNames: slices.Clone(certificate.ServerNames),
				Default:     certificate.Default,
			})
		}
		if len(certificates) > 0 {
			if workload.Certificates == nil {
				workload.Certificates = map[string][]praxis.ListenerCertificate{}
			}
			workload.Certificates[listener.Name] = certificates
		}
	}

	unsupported := make([]string, 0, elsewhere.Len())
	for _, secret := range sets.List(elsewhere) {
		unsupported = append(unsupported, certificateElsewhere(secret))
	}
	return unsupported
}

// unreserved returns the labels or annotations whose keys are under no reserved
// prefix.
func unreserved[K, V ~string](metadata map[K]V) map[string]string {
	kept := make(map[string]string, len(metadata))
	for key, value := range metadata {
		reserved := slices.ContainsFunc(reservedPrefixes, func(prefix string) bool {
			return strings.HasPrefix(string(key), prefix)
		})
		if !reserved {
			kept[string(key)] = string(value)
		}
	}
	return kept
}

// certificateElsewhere says why the workload cannot carry a certificate
// Secret from another namespace, named namespace/name, which is why such a
// certificate is served from a copy.
func certificateElsewhere(secret string) string {
	return fmt.Sprintf("certificate Secret %s is not in the Gateway's namespace, "+
		"and a pod mounts only its own namespace's Secrets", secret)
}

// certificatesReadAtStartup reports a listener with several certificates,
// whose files praxis reads only when it starts: a change to one of their
// Secrets has to roll the pods, and no watch tells of it.
func certificatesReadAtStartup(workload *praxis.Workload) bool {
	for _, certificates := range workload.Certificates {
		if len(certificates) > 1 {
			return true
		}
	}
	return false
}
