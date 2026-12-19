package gatewayapi

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

var hashedName = regexp.MustCompile(`-[0-9a-f]{10}$`)

func TestWorkloadName(t *testing.T) {
	t.Parallel()

	// a gateway name may be 253 characters, the longest the api allows
	longest := strings.Repeat("a", validation.DNS1123SubdomainMaxLength)

	tests := []struct {
		name           string
		gateway, class string
		// want is the exact name, or the start of a hashed one
		want   string
		hashed bool
	}{
		{name: "gateway and class when that is a label", gateway: "edge", class: "praxis", want: "edge-praxis"},
		{
			name: "up to the longest label", gateway: strings.Repeat("g", 56), class: "praxis",
			want: strings.Repeat("g", 56) + "-praxis",
		},
		{
			name: "one past the longest label", gateway: strings.Repeat("g", 57), class: "praxis",
			want: strings.Repeat("g", 52), hashed: true,
		},
		{name: "the longest gateway name", gateway: longest, class: "praxis", want: strings.Repeat("a", 52), hashed: true},
		{name: "dots, which a label cannot hold", gateway: "edge.example.com", class: "praxis", want: "edge-example-com-praxis", hashed: true},
		{name: "a leading digit, which a label cannot start with", gateway: "1edge", class: "praxis", want: "gw-1edge-praxis", hashed: true},
		{name: "a shortened name does not end on a hyphen", gateway: strings.Repeat("g", 51) + ".edge", class: "praxis", want: strings.Repeat("g", 51), hashed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := workloadName(tt.gateway, tt.class)
			if problems := validation.IsDNS1035Label(got); len(problems) > 0 {
				t.Fatalf("workloadName() = %q, not a service name: %v", got, problems)
			}
			if !tt.hashed {
				if got != tt.want {
					t.Errorf("workloadName() = %q, want %q", got, tt.want)
				}
				return
			}
			if !hashedName.MatchString(got) || strings.TrimSuffix(got, got[len(got)-11:]) != tt.want {
				t.Errorf("workloadName() = %q, want %q and a hash", got, tt.want)
			}
			if again := workloadName(tt.gateway, tt.class); again != got {
				t.Errorf("workloadName() = %q, then %q", got, again)
			}
		})
	}
}

// names that shorten to the same text stay apart by their hash.
func TestWorkloadNameKeepsShortenedNamesApart(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("g", 60)
	pairs := [][2]string{
		{"edge.a", "praxis"}, {"edge-a", "praxis"},
		{long + "x", "praxis"}, {long + "y", "praxis"},
		{"edge", "a.praxis"}, {"edge.a", "praxis"},
	}
	seen := map[string][2]string{}
	for _, pair := range pairs {
		name := workloadName(pair[0], pair[1])
		if other, taken := seen[name]; taken && other != pair {
			t.Errorf("%v and %v are both named %q", other, pair, name)
		}
		seen[name] = pair
	}
}

func TestWorkloadLabels(t *testing.T) {
	t.Parallel()

	labels := workloadLabels(testWorkload)

	// every proxy workload's selector names "praxis"
	if labels[appNameLabel] != gatewayAppName || gatewayAppName == "praxis" {
		t.Errorf("name label = %q, want one no proxy selects on", labels[appNameLabel])
	}
	if labels[appInstanceLabel] != testWorkload {
		t.Errorf("instance label = %q, want the workload name", labels[appInstanceLabel])
	}
	if labels[managedByLabel] != managedByValue {
		t.Errorf("managed-by label = %q, want %q", labels[managedByLabel], managedByValue)
	}
}

func TestGatewayWorkload(t *testing.T) {
	t.Parallel()

	gateway := testGateway()
	compiled := compiledListener(testImage)
	before := compiled.Spec.DeepCopy()

	workload, unsupported := gatewayWorkload(gateway, compiled)

	if len(unsupported) != 0 {
		t.Errorf("unsupported = %v", unsupported)
	}
	if workload.Owner != gateway || workload.Name != testWorkload || workload.Namespace != testNamespace {
		t.Errorf("workload = %s/%s owned by %v, want %s owned by the gateway",
			workload.Namespace, workload.Name, workload.Owner, testWorkloadKey)
	}
	if !equality.Semantic.DeepEqual(workload.Labels, workloadLabels(testWorkload)) {
		t.Errorf("labels = %v, want %v", workload.Labels, workloadLabels(testWorkload))
	}
	if service := workload.Spec.Service; service == nil || service.Type == nil ||
		*service.Type != praxisv1alpha1.ServiceTypeLoadBalancer {
		t.Errorf("service = %+v, want a load balancer", service)
	}
	want := map[string]string{gatewayv1.GatewayNameLabelKey: testGatewayKey.Name, gatewayv1.GatewayClassNameLabelKey: "praxis"}
	if !maps.Equal(workload.ExtraLabels, want) || len(workload.ExtraAnnotations) != 0 {
		t.Errorf("extra labels = %v, annotations = %v, want %v and none", workload.ExtraLabels, workload.ExtraAnnotations, want)
	}
	if !workload.PublishServiceAccount || workload.Spec.ServiceAccountName != testWorkload {
		t.Errorf("publish serviceaccount = %v as %q, want one of the workload's name",
			workload.PublishServiceAccount, workload.Spec.ServiceAccountName)
	}
	if !workload.PromptConfigDelivery || !workload.ServeConfigRevision || !workload.DrainOnStop ||
		!workload.RollOnlyForStartupSettings || !workload.KeepRolloutRestart || !workload.LeaveReplicas {
		t.Errorf("prompt config delivery = %v, serve config revision = %v, drain on stop = %v, roll only for startup settings = %v, "+
			"keep rollout restart = %v, leave replicas = %v, want all on", workload.PromptConfigDelivery,
			workload.ServeConfigRevision, workload.DrainOnStop, workload.RollOnlyForStartupSettings,
			workload.KeepRolloutRestart, workload.LeaveReplicas)
	}
	if problems := workload.Validate(); len(problems) > 0 {
		t.Errorf("Validate() = %v", problems)
	}
	if !equality.Semantic.DeepEqual(compiled.Spec, before) {
		t.Error("gatewayWorkload changed what compile returned")
	}
}

// a gateway or class name may be longer than a label value, and then its
// label is left off rather than published cut short
func TestGatewayWorkloadLeavesOffANameNoLabelCanHold(t *testing.T) {
	t.Parallel()

	tooLong := strings.Repeat("g", validation.LabelValueMaxLength+1)
	for _, tt := range []struct {
		name   string
		change func(*gatewayv1.Gateway)
		want   map[string]string
	}{
		{
			name:   "gateway",
			change: func(gateway *gatewayv1.Gateway) { gateway.Name = tooLong },
			want:   map[string]string{gatewayv1.GatewayClassNameLabelKey: "praxis"},
		},
		{
			name:   "class",
			change: func(gateway *gatewayv1.Gateway) { gateway.Spec.GatewayClassName = gatewayv1.ObjectName(tooLong) },
			want:   map[string]string{gatewayv1.GatewayNameLabelKey: testGatewayKey.Name},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workload, _ := gatewayWorkload(testGateway(tt.change), compiledListener(testImage))
			if !maps.Equal(workload.ExtraLabels, tt.want) {
				t.Errorf("extra labels = %v, want %v", workload.ExtraLabels, tt.want)
			}
			if problems := workload.Validate(); len(problems) > 0 {
				t.Errorf("Validate() = %v", problems)
			}
		})
	}
}

// a gateway's infrastructure labels and annotations go on what it runs, but
// none can stand in for those gateway api or the layer sets
func TestGatewayWorkloadTakesTheInfrastructureMetadata(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
			Labels: map[gatewayv1.LabelKey]gatewayv1.LabelValue{
				"example.com/team":                     "edge",
				"tier":                                 "frontend",
				gatewayv1.GatewayNameLabelKey:          "spoofed",
				"gateway.networking.k8s.io/other":      "spoofed",
				"praxis.io/certificate-copy":           "true",
				"sub.gateway.networking.k8s.io/kept":   "yes",
				"gateway.networking.k8s.io.other/kept": "yes",
			},
			Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{
				"example.com/owner":                      "edge-team",
				"praxis.io/startup-revision":             "spoofed",
				"gateway.networking.k8s.io/anything":     "spoofed",
				"service.beta.kubernetes.io/aws-lb-type": "nlb",
				// the deployment controller writes this one back
				"deployment.kubernetes.io/revision": "99",
			},
		}
	})
	workload, unsupported := gatewayWorkload(gateway, compiledListener(testImage))

	if len(unsupported) != 0 {
		t.Errorf("unsupported = %v", unsupported)
	}
	wantLabels := map[string]string{
		"example.com/team":                     "edge",
		"tier":                                 "frontend",
		"sub.gateway.networking.k8s.io/kept":   "yes",
		"gateway.networking.k8s.io.other/kept": "yes",
		gatewayv1.GatewayNameLabelKey:          testGatewayKey.Name,
		gatewayv1.GatewayClassNameLabelKey:     "praxis",
	}
	if !maps.Equal(workload.ExtraLabels, wantLabels) {
		t.Errorf("extra labels = %v, want %v", workload.ExtraLabels, wantLabels)
	}
	wantAnnotations := map[string]string{"example.com/owner": "edge-team", "service.beta.kubernetes.io/aws-lb-type": "nlb"}
	if !maps.Equal(workload.ExtraAnnotations, wantAnnotations) {
		t.Errorf("extra annotations = %v, want %v", workload.ExtraAnnotations, wantAnnotations)
	}
	if problems := workload.Validate(); len(problems) > 0 {
		t.Errorf("Validate() = %v", problems)
	}
}

func TestSetExtras(t *testing.T) {
	t.Parallel()

	certificate := func(namespace, name string, serverNames ...string) compile.Certificate {
		return compile.Certificate{Secret: ir.SecretRef{Namespace: namespace, Name: name}, ServerNames: serverNames}
	}
	listening := func(port int32) *praxis.Workload {
		return &praxis.Workload{Namespace: testNamespace, Spec: &praxisv1alpha1.ProxySpec{
			Listeners: []praxisv1alpha1.Listener{{Name: "port-443", Port: port}},
		}}
	}

	tests := []struct {
		name             string
		extras           compile.ListenerExtras
		wantPorts        map[string]int32
		wantCertificates map[string][]praxis.ListenerCertificate
		unsupported      []string
	}{
		{name: "a service port that is the container port", extras: compile.ListenerExtras{ServicePort: 8443}},
		{name: "no service port", extras: compile.ListenerExtras{}},
		{
			name:      "a privileged port served from an unprivileged container port",
			extras:    compile.ListenerExtras{ServicePort: 443},
			wantPorts: map[string]int32{"port-443": 443},
		},
		{
			name:      "one certificate from the gateway's namespace",
			extras:    compile.ListenerExtras{ServicePort: 443, Certificates: []compile.Certificate{certificate(testNamespace, "cert")}},
			wantPorts: map[string]int32{"port-443": 443},
			wantCertificates: map[string][]praxis.ListenerCertificate{
				"port-443": {{SecretName: "cert"}},
			},
		},
		{
			name: "several certificates, in the order compile chose",
			extras: compile.ListenerExtras{ServicePort: 443, Certificates: []compile.Certificate{
				certificate(testNamespace, "b", "b.example.com"),
				{Secret: ir.SecretRef{Namespace: testNamespace, Name: "fallback"}, Default: true},
				certificate(testNamespace, "a", "a.example.com", "*.a.example.com"),
			}},
			wantPorts: map[string]int32{"port-443": 443},
			wantCertificates: map[string][]praxis.ListenerCertificate{"port-443": {
				{SecretName: "b", ServerNames: []string{"b.example.com"}},
				{SecretName: "fallback", Default: true},
				{SecretName: "a", ServerNames: []string{"a.example.com", "*.a.example.com"}},
			}},
		},
		{
			name: "a certificate from another namespace",
			extras: compile.ListenerExtras{ServicePort: 443, Certificates: []compile.Certificate{
				certificate(testNamespace, "local", "local.example.com"), certificate("certs", "shared", "shared.example.com"),
			}},
			wantPorts: map[string]int32{"port-443": 443},
			wantCertificates: map[string][]praxis.ListenerCertificate{
				"port-443": {{SecretName: "local", ServerNames: []string{"local.example.com"}}},
			},
			unsupported: []string{"certificate Secret certs/shared is not in the Gateway's namespace, " +
				"and a pod mounts only its own namespace's Secrets"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workload := listening(8443)
			unsupported := setExtras(workload, testGateway(), map[string]compile.ListenerExtras{"port-443": tt.extras})

			if !slices.Equal(unsupported, tt.unsupported) {
				t.Errorf("unsupported = %q, want %q", unsupported, tt.unsupported)
			}
			if !maps.Equal(workload.ServicePorts, tt.wantPorts) {
				t.Errorf("service ports = %v, want %v", workload.ServicePorts, tt.wantPorts)
			}
			if !equality.Semantic.DeepEqual(workload.Certificates, tt.wantCertificates) {
				t.Errorf("certificates = %+v, want %+v", workload.Certificates, tt.wantCertificates)
			}
			if got, want := certificatesReadAtStartup(workload), len(tt.wantCertificates["port-443"]) > 1; got != want {
				t.Errorf("certificatesReadAtStartup() = %v, want %v", got, want)
			}
		})
	}
}

// the workload must not share compile's slices, which a later pass reuses
func TestSetExtrasCopiesServerNames(t *testing.T) {
	t.Parallel()

	names := []string{"a.example.com"}
	workload := &praxis.Workload{Namespace: testNamespace, Spec: &praxisv1alpha1.ProxySpec{
		Listeners: []praxisv1alpha1.Listener{{Name: "port-443", Port: 8443}},
	}}
	setExtras(workload, testGateway(), map[string]compile.ListenerExtras{"port-443": {Certificates: []compile.Certificate{
		{Secret: ir.SecretRef{Namespace: testNamespace, Name: "a"}, ServerNames: names},
	}}})

	workload.Certificates["port-443"][0].ServerNames[0] = "changed.example.com"
	if names[0] != "a.example.com" {
		t.Error("the workload's server names are compile's")
	}
}

func TestGatewayWorkloadNameFollowsTheClass(t *testing.T) {
	t.Parallel()

	gateway := testGateway(func(gateway *gatewayv1.Gateway) { gateway.Spec.GatewayClassName = "other" })
	if got := gatewayWorkloadName(gateway); got != "edge-other" {
		t.Errorf("gatewayWorkloadName() = %q, want edge-other", got)
	}
}
