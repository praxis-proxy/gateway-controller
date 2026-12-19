package praxis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// nonProxyWorkload returns a workload owned by a ServiceAccount, which stands in for any owner kind other than Proxy.
func nonProxyWorkload() (*Workload, *corev1.ServiceAccount) {
	owner := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default", UID: "owner-uid"},
	}
	return &Workload{
		Owner:     owner,
		Name:      "edge",
		Namespace: owner.Namespace,
		Labels:    map[string]string{"app.kubernetes.io/instance": "edge"},
		Spec:      &guardTestProxy().Spec,
	}, owner
}

// TestWorkloadPublisher_NonProxyOwner runs every step for an owner that is not a Proxy.
func TestWorkloadPublisher_NonProxyOwner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}

	if problems := workload.Validate(); len(problems) > 0 {
		t.Fatalf("validate: %v", problems)
	}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	if unresolved := publisher.ResolveReferences(ctx, workload, rendered); len(unresolved) > 0 {
		t.Fatalf("resolve references: %v", unresolved)
	}
	if conflict, err := publisher.ServiceFamilyConflict(ctx, workload); conflict != nil || err != nil {
		t.Fatalf("service family conflict: %v, %v", conflict, err)
	}
	if readiness, err := publisher.Readiness(ctx, workload, rendered); err != nil || readiness != (WorkloadReadiness{}) {
		t.Fatalf("readiness before publishing = %+v, %v, want no Deployment found", readiness, err)
	}
	if published, err := publisher.Publish(ctx, workload, rendered); err != nil || published.PrunePending {
		t.Fatalf("publish = %+v, %v, want nothing left to prune", published, err)
	}

	key := types.NamespacedName{Namespace: "default", Name: "edge"}
	configMap := fetchConfigMap(t, cl, publishedConfigName(t, workload, rendered))
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	svc := &corev1.Service{}
	if err := cl.Get(ctx, key, svc); err != nil {
		t.Fatalf("get service: %v", err)
	}

	for _, obj := range []client.Object{configMap, deploy, svc} {
		ref := metav1.GetControllerOf(obj)
		if ref == nil || ref.Kind != "ServiceAccount" || ref.UID != owner.UID {
			t.Errorf("%T controller owner = %+v, want the workload's owner", obj, ref)
		}
	}
	if configMap.Data[configFileName] != rendered.config.Config {
		t.Errorf("published config = %q, want the rendered config", configMap.Data[configFileName])
	}
	if !reflect.DeepEqual(deploy.Spec.Selector.MatchLabels, workload.Labels) {
		t.Errorf("deployment selector = %v, want %v", deploy.Spec.Selector.MatchLabels, workload.Labels)
	}
	if !reflect.DeepEqual(deploy.Spec.Template.Labels, workload.Labels) {
		t.Errorf("pod labels = %v, want %v", deploy.Spec.Template.Labels, workload.Labels)
	}
	if !reflect.DeepEqual(svc.Spec.Selector, workload.Labels) {
		t.Errorf("service selector = %v, want %v", svc.Spec.Selector, workload.Labels)
	}

	readiness, err := publisher.Readiness(ctx, workload, rendered)
	if err != nil {
		t.Fatalf("readiness: %v", err)
	}
	if want := (WorkloadReadiness{DeploymentFound: true, DesiredReplicas: 1}); readiness != want {
		t.Errorf("readiness = %+v, want %+v", readiness, want)
	}
}

// TestWorkloadPublisher_FindingsAndFailedReads pins which result reports a spec problem and which a failed read.
func TestWorkloadPublisher_FindingsAndFailedReads(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	readFailed := errors.New("read failed")
	// failing returns a publisher whose reads of the given kind fail
	failing := func(kind client.Object) *WorkloadPublisher {
		cl := proxyTestClientBuilder(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if reflect.TypeOf(obj) == reflect.TypeOf(kind) {
					return readFailed
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		return &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	}
	workload, _ := nonProxyWorkload()

	rendered, renderErr, err := failing(&corev1.Service{}).Render(ctx, workload)
	if rendered != nil || renderErr != nil || !errors.Is(err, readFailed) {
		t.Errorf("render with a failed read = %v, %v, %v, want only the error", rendered, renderErr, err)
	}
	conflict, err := failing(&corev1.Service{}).ServiceFamilyConflict(ctx, workload)
	if conflict != nil || !errors.Is(err, readFailed) {
		t.Errorf("service family conflict with a failed read = %v, %v, want only the error", conflict, err)
	}
	if rendered, renderErr, err = failing(&appsv1.Deployment{}).Render(ctx, workload); renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	if _, err := failing(&appsv1.Deployment{}).Readiness(ctx, workload, rendered); !errors.Is(err, readFailed) {
		t.Errorf("readiness with a failed read = %v, want the error", err)
	}

	// a reserved key in an inline filter's config does not render
	workload.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"filter":"other"}`)}
	working := &WorkloadPublisher{Client: proxyTestClientBuilder(scheme).Build(), Scheme: scheme}
	rendered, renderErr, err = working.Render(ctx, workload)
	if rendered != nil || renderErr == nil || err != nil {
		t.Errorf("render of a spec that does not render = %v, %v, %v, want only the render error", rendered, renderErr, err)
	}
}

// publishWorkload runs every step up to Publish for a workload that should have no finding.
func publishWorkload(t *testing.T, publisher *WorkloadPublisher, workload *Workload) *RenderedWorkload {
	t.Helper()
	ctx := context.Background()
	if problems := workload.Validate(); len(problems) > 0 {
		t.Fatalf("validate: %v", problems)
	}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	if unresolved := publisher.ResolveReferences(ctx, workload, rendered); len(unresolved) > 0 {
		t.Fatalf("resolve references: %v", unresolved)
	}
	if conflict, err := publisher.ServiceFamilyConflict(ctx, workload); conflict != nil || err != nil {
		t.Fatalf("service family conflict: %v, %v", conflict, err)
	}
	if _, err := publisher.Publish(ctx, workload, rendered); err != nil {
		t.Fatalf("publish: %v", err)
	}
	return rendered
}

// publishedConfigName returns the name Publish gives the rendered workload's config ConfigMap, which carries its mount layout.
func publishedConfigName(t *testing.T, workload *Workload, rendered *RenderedWorkload) string {
	t.Helper()
	layoutKey, err := mountLayoutKey(rendered.config.Projections, slices.Collect(maps.Keys(rendered.config.PolicyDocuments)),
		workload.Spec.ServiceAccountName, rendered.config.TokenProjections)
	if err != nil {
		t.Fatalf("mount layout key: %v", err)
	}
	return configMapName(workload, layoutKey)
}

// TestWorkload_ServicePorts publishes a Service port apart from the container port, and leaves the rest of the Service alone.
func TestWorkload_ServicePorts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	nodePort := praxisv1alpha1.ServiceType(corev1.ServiceTypeNodePort)
	workload.Spec.Service = &praxisv1alpha1.ProxyService{Type: &nodePort}
	workload.Spec.Listeners = []praxisv1alpha1.Listener{
		{Name: "http", Port: 8080, FilterChains: []string{"main"}},
		{Name: "https", Port: 8443, FilterChains: []string{"main"}},
		{Name: "plain", Port: 9000, FilterChains: []string{"main"}},
	}
	workload.ServicePorts = map[string]int32{"http": 80, "https": 443, "plain": 0}

	// the Service as an earlier publication left it, with a node port allocated
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: workload.Name, Namespace: workload.Namespace},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP, NodePort: 31234}},
		},
	}
	if err := controllerutil.SetControllerReference(owner, existing, scheme); err != nil {
		t.Fatalf("own the service: %v", err)
	}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner, existing).Build()
	publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)

	key := types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}
	svc := &corev1.Service{}
	if err := cl.Get(ctx, key, svc); err != nil {
		t.Fatalf("get service: %v", err)
	}
	wantPorts := []corev1.ServicePort{
		{Name: "http", Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP, NodePort: 31234},
		{Name: "https", Port: 443, TargetPort: intstr.FromString("https"), Protocol: corev1.ProtocolTCP},
		{Name: "plain", Port: 9000, TargetPort: intstr.FromString("plain"), Protocol: corev1.ProtocolTCP},
	}
	if !reflect.DeepEqual(svc.Spec.Ports, wantPorts) {
		t.Errorf("service ports = %+v, want %+v", svc.Spec.Ports, wantPorts)
	}
	if svc.Spec.Type != corev1.ServiceTypeNodePort || !reflect.DeepEqual(svc.Spec.IPFamilies, []corev1.IPFamily{corev1.IPv4Protocol}) {
		t.Errorf("service type and families = %s %v, want what the spec alone gives", svc.Spec.Type, svc.Spec.IPFamilies)
	}

	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	containerPorts := map[string]int32{}
	for _, port := range deploy.Spec.Template.Spec.Containers[0].Ports {
		containerPorts[port.Name] = port.ContainerPort
	}
	if want := map[string]int32{"http": 8080, "https": 8443, "plain": 9000, "readiness": 19902}; !reflect.DeepEqual(containerPorts, want) {
		t.Errorf("container ports = %v, want %v", containerPorts, want)
	}
}

// TestWorkload_ValidateWithoutSpec reports a workload without a spec, as the zero Workload is, rather than panicking.
func TestWorkload_ValidateWithoutSpec(t *testing.T) {
	t.Parallel()

	for _, workload := range []*Workload{
		{},
		{ServicePorts: map[string]int32{"http": 80}, Certificates: map[string][]ListenerCertificate{"http": {{SecretName: "a"}}}},
	} {
		if got, want := workload.Validate(), []string{"spec: required"}; !reflect.DeepEqual(got, want) {
			t.Errorf("Validate() = %q, want %q", got, want)
		}
	}
}

// TestWorkload_ServicePortFindings pins what Validate reports for Service ports, and that it reports nothing new without any.
func TestWorkload_ServicePortFindings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		sharedPort bool // a third listener on the second one's port
		ports      map[string]int32
		want       []string
	}{
		{name: "none set, though two listeners share a port", sharedPort: true},
		{name: "apart from the container ports", ports: map[string]int32{"http": 80, "https": 443}},
		{name: "zero keeps the listener's port", ports: map[string]int32{"http": 0}},
		{name: "unknown listener", ports: map[string]int32{"nope": 80, "also": 81}, want: []string{
			`service port for "also": no such listener`,
			`service port for "nope": no such listener`,
		}},
		{name: "out of range", ports: map[string]int32{"http": 65536, "https": -1}, want: []string{
			`listener "http": service port 65536 is out of range`,
			`listener "https": service port -1 is out of range`,
		}},
		{name: "taken by another listener's choice", ports: map[string]int32{"http": 443, "https": 443}, want: []string{
			`listener "https": service port 443 is already taken by listener "http"`,
		}},
		{name: "taken by another listener's own port", ports: map[string]int32{"http": 8443}, want: []string{
			`listener "https": service port 8443 is already taken by listener "http"`,
		}},
		{name: "set, and two listeners share a port", sharedPort: true, ports: map[string]int32{"http": 80}, want: []string{
			`listener "same": service port 8443 is already taken by listener "https"`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workload, _ := nonProxyWorkload()
			workload.Spec.Listeners = []praxisv1alpha1.Listener{
				{Name: "http", Port: 8080, FilterChains: []string{"main"}},
				{Name: "https", Port: 8443, FilterChains: []string{"main"}},
			}
			if tc.sharedPort {
				workload.Spec.Listeners = append(workload.Spec.Listeners, praxisv1alpha1.Listener{Name: "same", Port: 8443, FilterChains: []string{"main"}})
			}
			workload.ServicePorts = tc.ports
			if got := workload.Validate(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Validate() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWorkload_ExtraLabels labels the three published objects and the pods, under the pods' own labels, and never a selector.
func TestWorkload_ExtraLabels(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.ExtraLabels = map[string]string{
		"gateway.networking.k8s.io/gateway-name": "edge",
		managedByLabel:                           "someone-else",
	}
	rendered, renderErr, err := (&WorkloadPublisher{Client: proxyTestClientBuilder(scheme).Build(), Scheme: scheme}).Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	configName := publishedConfigName(t, workload, rendered)
	// the ConfigMap as an earlier publication left it, labelled by another actor since
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: configName, Namespace: workload.Namespace, Labels: map[string]string{"kept": "label"}},
	}
	if err := controllerutil.SetControllerReference(owner, existing, scheme); err != nil {
		t.Fatalf("own the configmap: %v", err)
	}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner, existing).Build()
	publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)

	key := types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	svc := &corev1.Service{}
	if err := cl.Get(ctx, key, svc); err != nil {
		t.Fatalf("get service: %v", err)
	}

	// the managed-by label scopes the child caches, so an extra label cannot displace it
	want := map[string]string{"gateway.networking.k8s.io/gateway-name": "edge", managedByLabel: managedByValue}
	for _, obj := range []client.Object{deploy, svc} {
		if !reflect.DeepEqual(obj.GetLabels(), want) {
			t.Errorf("%T labels = %v, want %v", obj, obj.GetLabels(), want)
		}
	}
	want["kept"] = "label"
	if got := fetchConfigMap(t, cl, configName).Labels; !reflect.DeepEqual(got, want) {
		t.Errorf("configmap labels = %v, want %v", got, want)
	}
	for what, got := range map[string]map[string]string{
		"deployment selector": deploy.Spec.Selector.MatchLabels,
		"service selector":    svc.Spec.Selector,
	} {
		if !reflect.DeepEqual(got, workload.Labels) {
			t.Errorf("%s = %v, want %v", what, got, workload.Labels)
		}
	}
	podLabels := maps.Clone(workload.ExtraLabels)
	maps.Copy(podLabels, workload.Labels)
	if !reflect.DeepEqual(deploy.Spec.Template.Labels, podLabels) {
		t.Errorf("pod labels = %v, want %v", deploy.Spec.Template.Labels, podLabels)
	}
}

// TestWorkload_ExtraLabelFindings reports the extra labels the API server would refuse, and nothing without any.
func TestWorkload_ExtraLabelFindings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		labels   map[string]string
		reported []string // the keys reported, in order
	}{
		{name: "none"},
		{name: "valid", labels: map[string]string{"gateway.networking.k8s.io/gateway-name": "edge", "tier": ""}},
		{name: "value too long", labels: map[string]string{"gateway.networking.k8s.io/gateway-name": strings.Repeat("g", 64)},
			reported: []string{"gateway.networking.k8s.io/gateway-name"}},
		{name: "invalid keys and values", labels: map[string]string{"bad key": "v", "fine": "ok", "ok": "bad value", "": "v"},
			reported: []string{"", "bad key", "ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workload, _ := nonProxyWorkload()
			workload.ExtraLabels = tc.labels
			got := workload.Validate()
			if len(got) != len(tc.reported) {
				t.Fatalf("Validate() = %q, want findings for %q", got, tc.reported)
			}
			for i, key := range tc.reported {
				if prefix := fmt.Sprintf("extra label %q: ", key); !strings.HasPrefix(got[i], prefix) {
					t.Errorf("finding %d = %q, want it to start %q", i, got[i], prefix)
				}
			}
		})
	}
}

// publishedObjects reads what Publish wrote for the workload: the config ConfigMap, the ServiceAccount where it publishes one, the
// Deployment and the Service.
func publishedObjects(t *testing.T, cl client.Client, workload *Workload, rendered *RenderedWorkload) []client.Object {
	t.Helper()
	named := []struct {
		obj  client.Object
		name string
	}{{&appsv1.Deployment{}, workload.Name}, {&corev1.Service{}, workload.Name}}
	if workload.PublishServiceAccount {
		named = append(named, struct {
			obj  client.Object
			name string
		}{&corev1.ServiceAccount{}, workload.Spec.ServiceAccountName})
	}
	objects := make([]client.Object, 0, 1+len(named))
	objects = append(objects, fetchConfigMap(t, cl, publishedConfigName(t, workload, rendered)))
	for _, published := range named {
		key := types.NamespacedName{Namespace: workload.Namespace, Name: published.name}
		if err := cl.Get(context.Background(), key, published.obj); err != nil {
			t.Fatalf("get %T %s: %v", published.obj, key, err)
		}
		objects = append(objects, published.obj)
	}
	return objects
}

// publishedDeployment reads the workload's Deployment.
func publishedDeployment(t *testing.T, cl client.Client, workload *Workload) *appsv1.Deployment {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	return deploy
}

// policyDocuments is what publishPolicyDocuments writes.
var policyDocuments = map[string]string{"/etc/praxis/policies/edge.yaml": "{}"}

// publishPolicyDocuments writes the policy documents ConfigMap for the workload, as Publish does when the spec references
// policies, and reads it back.
func publishPolicyDocuments(t *testing.T, publisher *WorkloadPublisher, workload *Workload) *corev1.ConfigMap {
	t.Helper()
	name := policiesConfigMapName(workload, "test")
	if err := publisher.reconcilePolicyDocuments(context.Background(), workload, name, policyDocuments); err != nil {
		t.Fatalf("publish policy documents: %v", err)
	}
	return fetchConfigMap(t, publisher.Client, name)
}

// TestWorkload_ExtraAnnotations annotates every published object and the pods, and records on each object, not on the pods, the
// keys of the extra labels and annotations it put there.
func TestWorkload_ExtraAnnotations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	workload.PublishServiceAccount = true
	workload.ExtraLabels = map[string]string{"example.com/team": "edge", "tier": "frontend"}
	workload.ExtraAnnotations = map[string]string{"example.com/owner": "edge-team", "note": ""}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered := publishWorkload(t, publisher, workload)

	want := map[string]string{
		"example.com/owner":        "edge-team",
		"note":                     "",
		extraLabelsAnnotation:      "example.com/team,tier",
		extraAnnotationsAnnotation: "example.com/owner,note",
	}
	for _, obj := range append(publishedObjects(t, cl, workload, rendered), publishPolicyDocuments(t, publisher, workload)) {
		if !reflect.DeepEqual(obj.GetAnnotations(), want) {
			t.Errorf("%T annotations = %v, want %v", obj, obj.GetAnnotations(), want)
		}
		if labels := obj.GetLabels(); labels["example.com/team"] != "edge" || labels["tier"] != "frontend" {
			t.Errorf("%T labels = %v, want the extra labels", obj, labels)
		}
	}
	startup, err := publisher.startupRevision(ctx, workload, rendered)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	want = map[string]string{"example.com/owner": "edge-team", "note": "", startupRevisionAnnotation: startup}
	if got := publishedDeployment(t, cl, workload).Spec.Template.Annotations; !reflect.DeepEqual(got, want) {
		t.Errorf("pod annotations = %v, want %v", got, want)
	}
}

// TestWorkload_ExtraMetadataGivesWay puts the extra labels and annotations under every key the publisher sets itself: the pod
// labels, which the selectors select on, the managed-by label, the startup revision, the stamp of a kept rollout restart and the
// record of the keys it put there.
func TestWorkload_ExtraMetadataGivesWay(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	// pod labels as a Proxy's and a Gateway's are, the managed-by label among them
	workload.Labels = map[string]string{"app.kubernetes.io/instance": "edge", managedByLabel: managedByValue}
	workload.KeepRolloutRestart = true
	workload.ExtraLabels = map[string]string{"app.kubernetes.io/instance": "other", managedByLabel: "someone-else"}
	workload.ExtraAnnotations = map[string]string{
		startupRevisionAnnotation:  "spoofed",
		restartedAtAnnotation:      "spoofed",
		extraLabelsAnnotation:      "spoofed",
		extraAnnotationsAnnotation: "spoofed",
	}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered := publishWorkload(t, publisher, workload)
	// what kubectl rollout restart writes
	deploy := publishedDeployment(t, cl, workload)
	deploy.Spec.Template.Annotations[restartedAtAnnotation] = "2026-12-04T12:00:00Z"
	if err := cl.Update(ctx, deploy); err != nil {
		t.Fatalf("update deployment: %v", err)
	}
	publishWorkload(t, publisher, workload)

	for _, obj := range append(publishedObjects(t, cl, workload, rendered), publishPolicyDocuments(t, publisher, workload)) {
		if got := obj.GetLabels()[managedByLabel]; got != managedByValue {
			t.Errorf("%T managed-by label = %q, want %q", obj, got, managedByValue)
		}
		annotations := obj.GetAnnotations()
		if got, want := annotations[extraLabelsAnnotation], "app.kubernetes.io/instance,app.kubernetes.io/managed-by"; got != want {
			t.Errorf("%T record of the extra labels = %q, want %q", obj, got, want)
		}
		want := "kubectl.kubernetes.io/restartedAt,praxis.io/extra-annotations,praxis.io/extra-labels,praxis.io/startup-revision"
		if got := annotations[extraAnnotationsAnnotation]; got != want {
			t.Errorf("%T record of the extra annotations = %q, want %q", obj, got, want)
		}
	}
	deploy = publishedDeployment(t, cl, workload)
	svc := &corev1.Service{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(deploy), svc); err != nil {
		t.Fatalf("get service: %v", err)
	}
	for what, got := range map[string]map[string]string{
		"deployment selector": deploy.Spec.Selector.MatchLabels,
		"service selector":    svc.Spec.Selector,
		"pod labels":          deploy.Spec.Template.Labels,
	} {
		if !reflect.DeepEqual(got, workload.Labels) {
			t.Errorf("%s = %v, want %v", what, got, workload.Labels)
		}
	}
	startup, err := publisher.startupRevision(ctx, workload, rendered)
	if err != nil {
		t.Fatalf("startup revision: %v", err)
	}
	annotations := deploy.Spec.Template.Annotations
	if annotations[startupRevisionAnnotation] != startup || annotations[restartedAtAnnotation] != "2026-12-04T12:00:00Z" {
		t.Errorf("pod annotations = %v, want startup revision %s and the restart kept", annotations, startup)
	}
}

// TestWorkload_ExtraMetadataTakenBack takes back from every published object and the pods the extra labels and annotations the
// workload no longer has, updates those whose value changed, and leaves what other actors put there.
func TestWorkload_ExtraMetadataTakenBack(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	workload.PublishServiceAccount = true
	workload.ExtraLabels = map[string]string{"example.com/team": "edge", "tier": "frontend"}
	workload.ExtraAnnotations = map[string]string{"example.com/owner": "edge-team", "example.com/note": "first"}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	publish := func() []client.Object {
		t.Helper()
		rendered := publishWorkload(t, publisher, workload)
		return append(publishedObjects(t, cl, workload, rendered), publishPolicyDocuments(t, publisher, workload))
	}

	// what other actors put on each object
	for _, obj := range publish() {
		labels, annotations := obj.GetLabels(), obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		labels["kept"] = "label"
		annotations["example.com/kept"] = "annotation"
		obj.SetLabels(labels)
		obj.SetAnnotations(annotations)
		if err := cl.Update(ctx, obj); err != nil {
			t.Fatalf("update %T: %v", obj, err)
		}
	}

	workload.ExtraLabels = map[string]string{"example.com/team": "core"}
	workload.ExtraAnnotations = map[string]string{"example.com/note": "second"}
	wantLabels := map[string]string{"example.com/team": "core", "kept": "label", managedByLabel: managedByValue}
	wantAnnotations := map[string]string{
		"example.com/note":         "second",
		"example.com/kept":         "annotation",
		extraLabelsAnnotation:      "example.com/team",
		extraAnnotationsAnnotation: "example.com/note",
	}
	for _, obj := range publish() {
		if !reflect.DeepEqual(obj.GetLabels(), wantLabels) || !reflect.DeepEqual(obj.GetAnnotations(), wantAnnotations) {
			t.Errorf("%T labels = %v, annotations = %v, want %v and %v", obj, obj.GetLabels(), obj.GetAnnotations(),
				wantLabels, wantAnnotations)
		}
	}
	template := publishedDeployment(t, cl, workload).Spec.Template
	if labels := template.Labels; labels["example.com/team"] != "core" || labels["tier"] != "" {
		t.Errorf("pod labels = %v, want the extra label updated and the one dropped gone", labels)
	}
	if annotations := template.Annotations; annotations["example.com/note"] != "second" || annotations["example.com/owner"] != "" {
		t.Errorf("pod annotations = %v, want the extra annotation updated and the one dropped gone", annotations)
	}

	// without any, nothing of them is left, the record included
	workload.ExtraLabels, workload.ExtraAnnotations = nil, nil
	wantLabels = map[string]string{"kept": "label", managedByLabel: managedByValue}
	wantAnnotations = map[string]string{"example.com/kept": "annotation"}
	for _, obj := range publish() {
		if !reflect.DeepEqual(obj.GetLabels(), wantLabels) || !reflect.DeepEqual(obj.GetAnnotations(), wantAnnotations) {
			t.Errorf("%T labels = %v, annotations = %v, want %v and %v", obj, obj.GetLabels(), obj.GetAnnotations(),
				wantLabels, wantAnnotations)
		}
	}
	template = publishedDeployment(t, cl, workload).Spec.Template
	if !reflect.DeepEqual(template.Labels, workload.Labels) || len(template.Annotations) != 1 {
		t.Errorf("pod labels = %v, annotations = %v, want the pod labels and the startup revision alone",
			template.Labels, template.Annotations)
	}
}

// TestWorkload_WithoutExtraMetadata records nothing on the objects of a workload without extra labels or annotations, as a Proxy's
// is: they carry only what they always did, and publishing again writes nothing.
func TestWorkload_WithoutExtraMetadata(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	workload := proxyWorkload(proxy)
	var updates atomic.Int32
	cl := proxyTestClientBuilder(scheme).WithObjects(proxy).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates.Add(1)
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered := publishWorkload(t, publisher, workload)

	want := map[string]string{managedByLabel: managedByValue}
	for _, obj := range append(publishedObjects(t, cl, workload, rendered), publishPolicyDocuments(t, publisher, workload)) {
		if len(obj.GetAnnotations()) > 0 || !reflect.DeepEqual(obj.GetLabels(), want) {
			t.Errorf("%T labels = %v, annotations = %v, want %v and none", obj, obj.GetLabels(), obj.GetAnnotations(), want)
		}
	}
	template := publishedDeployment(t, cl, workload).Spec.Template
	if !reflect.DeepEqual(template.Labels, workload.Labels) || len(template.Annotations) != 1 {
		t.Errorf("pod labels = %v, annotations = %v, want the pod labels and the startup revision alone",
			template.Labels, template.Annotations)
	}
	publishWorkload(t, publisher, workload)
	publishPolicyDocuments(t, publisher, workload)
	if got := updates.Load(); got != 0 {
		t.Errorf("publishing again sent %d updates, want none", got)
	}
}

// TestWorkload_ExtraAnnotationFindings reports the extra annotations the API server would refuse, and nothing without any.
func TestWorkload_ExtraAnnotationFindings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		annotations map[string]string
		reported    []string // how the findings start, in order
	}{
		{name: "none"},
		{name: "valid, the prefix in any case", annotations: map[string]string{
			"Example.COM/owner": "edge-team", "note": strings.Repeat("n", 4096), "empty": "",
		}},
		{name: "invalid keys", annotations: map[string]string{"bad key": "v", "fine": "ok", "": "v"},
			reported: []string{`extra annotation "": `, `extra annotation "bad key": `}},
		{name: "more than the API server holds", annotations: map[string]string{"large": strings.Repeat("a", 256<<10)},
			reported: []string{"extra annotations: "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workload, _ := nonProxyWorkload()
			workload.ExtraAnnotations = tc.annotations
			got := workload.Validate()
			if len(got) != len(tc.reported) {
				t.Fatalf("Validate() = %q, want findings starting %q", got, tc.reported)
			}
			for i, prefix := range tc.reported {
				if !strings.HasPrefix(got[i], prefix) {
					t.Errorf("finding %d = %q, want it to start %q", i, got[i], prefix)
				}
			}
		})
	}
}

// TestWorkload_PublishServiceAccount gives the pods an identity of their own, which mounts no API token.
func TestWorkload_PublishServiceAccount(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	workload.PublishServiceAccount = true
	workload.ExtraLabels = map[string]string{"gateway.networking.k8s.io/gateway-name": "edge"}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	// the account is not there to resolve: the publisher writes it
	publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)

	account := &corev1.ServiceAccount{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: "edge-identity"}, account); err != nil {
		t.Fatalf("get serviceaccount: %v", err)
	}
	if ref := metav1.GetControllerOf(account); ref == nil || ref.UID != owner.UID {
		t.Errorf("serviceaccount controller owner = %+v, want the workload's owner", ref)
	}
	want := map[string]string{"gateway.networking.k8s.io/gateway-name": "edge", managedByLabel: managedByValue}
	if !reflect.DeepEqual(account.Labels, want) {
		t.Errorf("serviceaccount labels = %v, want %v", account.Labels, want)
	}
	if account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Errorf("automountServiceAccountToken = %v, want false: Praxis never calls the API server", account.AutomountServiceAccountToken)
	}
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if got := deploy.Spec.Template.Spec.ServiceAccountName; got != "edge-identity" {
		t.Errorf("pods run as %q, want the published serviceaccount", got)
	}
}

// TestWorkload_PublishServiceAccountIsOptIn requires the account the spec names and writes none unless the workload asks, as for
// every Proxy.
func TestWorkload_PublishServiceAccountIsOptIn(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	want := []string{`serviceAccount "edge-identity" not found`}
	if got := publisher.ResolveReferences(ctx, workload, rendered); !slices.Equal(got, want) {
		t.Errorf("unresolved = %q, want %q", got, want)
	}
	if _, err := publisher.Publish(ctx, workload, rendered); err != nil {
		t.Fatalf("publish: %v", err)
	}
	err = cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: "edge-identity"}, &corev1.ServiceAccount{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("get serviceaccount = %v, want none written", err)
	}
}

// TestWorkload_PublishServiceAccountNeverAdopts stops at an account the owner does not control, before a pod could run as it.
func TestWorkload_PublishServiceAccountNeverAdopts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	workload.PublishServiceAccount = true
	// an account someone else made, which may hold rights the workload was never given
	theirs := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: "edge-identity", Namespace: workload.Namespace, CreationTimestamp: metav1.Now(),
		Annotations: map[string]string{"example.com/role": "admin"},
	}}
	cl := proxyTestClientBuilder(scheme).WithObjects(owner, theirs).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}

	_, err = publisher.Publish(ctx, workload, rendered)
	status, ok := errors.AsType[*apierrors.StatusError](err)
	if !ok || !apierrors.IsConflict(err) || status.ErrStatus.Details == nil ||
		status.ErrStatus.Details.Kind != "serviceaccounts" || status.ErrStatus.Details.Name != "edge-identity" {
		t.Fatalf("publish = %v, want a conflict that names the serviceaccount", err)
	}
	deploys := &appsv1.DeploymentList{}
	if err := cl.List(ctx, deploys); err != nil || len(deploys.Items) != 0 {
		t.Errorf("deployments = %d, %v, want none: its pods would run as the account", len(deploys.Items), err)
	}
	got := &corev1.ServiceAccount{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(theirs), got); err != nil {
		t.Fatalf("get serviceaccount: %v", err)
	}
	if len(got.OwnerReferences) != 0 || len(got.Labels) != 0 || got.AutomountServiceAccountToken != nil {
		t.Errorf("serviceaccount = %+v, want it left as it was", got)
	}
}

// TestWorkload_PublishServiceAccountKeepsWhatOthersSet restores what the publisher sets on its account and leaves the rest.
func TestWorkload_PublishServiceAccountKeepsWhatOthersSet(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.Spec.ServiceAccountName = "edge-identity"
	workload.PublishServiceAccount = true
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	publishWorkload(t, publisher, workload)

	key := types.NamespacedName{Namespace: workload.Namespace, Name: "edge-identity"}
	account := &corev1.ServiceAccount{}
	if err := cl.Get(ctx, key, account); err != nil {
		t.Fatalf("get serviceaccount: %v", err)
	}
	// what a cloud identity binding and a registry controller add, and what an edit undoes
	account.Annotations = map[string]string{"example.com/cloud-identity": "edge"}
	account.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry"}}
	account.Labels = map[string]string{"kept": "label"}
	account.AutomountServiceAccountToken = new(true)
	if err := cl.Update(ctx, account); err != nil {
		t.Fatalf("update serviceaccount: %v", err)
	}
	publishWorkload(t, publisher, workload)

	if err := cl.Get(ctx, key, account); err != nil {
		t.Fatalf("get serviceaccount: %v", err)
	}
	if want := map[string]string{"kept": "label", managedByLabel: managedByValue}; !reflect.DeepEqual(account.Labels, want) {
		t.Errorf("labels = %v, want %v", account.Labels, want)
	}
	if account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Errorf("automountServiceAccountToken = %v, want false again", account.AutomountServiceAccountToken)
	}
	if account.Annotations["example.com/cloud-identity"] != "edge" || len(account.ImagePullSecrets) != 1 {
		t.Errorf("annotations = %v, imagePullSecrets = %v, want both kept", account.Annotations, account.ImagePullSecrets)
	}
}

// TestWorkload_PublishServiceAccountNeedsItsName reports a workload that asks for an account and names none.
func TestWorkload_PublishServiceAccountNeedsItsName(t *testing.T) {
	t.Parallel()

	workload, _ := nonProxyWorkload()
	workload.PublishServiceAccount = true
	want := []string{"spec.serviceAccountName: required to publish the ServiceAccount"}
	if got := workload.Validate(); !slices.Equal(got, want) {
		t.Errorf("Validate() = %q, want %q", got, want)
	}
}

// tlsSecret returns a kubernetes.io/tls Secret whose certificate and key are told apart by content.
func tlsSecret(name, content string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			tlsCertificateKey: []byte(content + " certificate"),
			tlsPrivateKeyKey:  []byte(content + " key"),
		},
	}
}

// severalCertificatesWorkload returns a workload whose https listener serves three certificates and whose lone listener one, and
// which rolls only for startup settings, as several certificates need.
func severalCertificatesWorkload() (*Workload, []*corev1.Secret) {
	workload, _ := nonProxyWorkload()
	workload.RollOnlyForStartupSettings = true
	workload.Spec.Listeners = []praxisv1alpha1.Listener{
		{Name: "https", Port: 8443, FilterChains: []string{"main"}},
		{Name: "lone", Port: 9443, FilterChains: []string{"main"}},
	}
	workload.Certificates = map[string][]ListenerCertificate{
		"https": {
			{SecretName: "app-tls", ServerNames: []string{"app.example.com"}},
			{SecretName: "wild-tls", ServerNames: []string{"*.example.org", "api.example.net"}},
			{SecretName: "fallback-tls", Default: true},
		},
		"lone": {{SecretName: "lone-tls", ServerNames: []string{"lone.example.com"}}},
	}
	return workload, []*corev1.Secret{
		tlsSecret("app-tls", "app"), tlsSecret("wild-tls", "wild"), tlsSecret("fallback-tls", "fallback"), tlsSecret("lone-tls", "lone"),
	}
}

// withSecrets returns a client builder holding the owner and the secrets.
func withSecrets(scheme *runtime.Scheme, owner client.Object, secrets []*corev1.Secret) *fake.ClientBuilder {
	objects := make([]client.Object, 0, 1+len(secrets))
	objects = append(objects, owner)
	for _, secret := range secrets {
		objects = append(objects, secret)
	}
	return proxyTestClientBuilder(scheme).WithObjects(objects...)
}

// TestWorkload_CertificateSecretRollsThroughItsVolume moves a listener's certificate to another Secret on a workload that rolls
// only for startup settings: the startup revision stays, as the rendered certificate paths do, and the pod template's Secret
// volume names the new Secret, which rolls the pods.
func TestWorkload_CertificateSecretRollsThroughItsVolume(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	publish := func(secret string) (string, corev1.PodTemplateSpec) {
		t.Helper()
		workload, _ := nonProxyWorkload()
		workload.RollOnlyForStartupSettings = true
		workload.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: secret}}
		rendered, err := renderProxyConfig(ctx, newRenderReader(t), workload, corev1.IPv4Protocol)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		revision, err := (&WorkloadPublisher{}).startupRevision(ctx, workload, &RenderedWorkload{config: rendered, primary: corev1.IPv4Protocol})
		if err != nil {
			t.Fatalf("startup revision: %v", err)
		}
		return revision, buildPodTemplate(workload, revision, "edge-config", nil, "", corev1.IPv4Protocol, nil)
	}
	revision, template := publish("edge-tls")
	movedRevision, moved := publish("other-tls")
	if movedRevision != revision {
		t.Errorf("startup revision = %s, want %s: the rendered certificate paths are the same", movedRevision, revision)
	}
	if reflect.DeepEqual(moved, template) {
		t.Error("pod template unchanged, want its Secret volume to name the new Secret")
	}
}

// TestWorkload_LoneCertificateIsTheSpecTLSForm renders and mounts one certificate exactly as the spec TLS, whatever names it has.
func TestWorkload_LoneCertificateIsTheSpecTLSForm(t *testing.T) {
	t.Parallel()

	fromSpec, _ := nonProxyWorkload()
	fromSpec.RollOnlyForStartupSettings = true
	fromSpec.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "edge-tls"}}
	fromWorkload, _ := nonProxyWorkload()
	fromWorkload.RollOnlyForStartupSettings = true
	// praxis serves a lone certificate for every handshake, so its names and default are not rendered, nor checked
	fromWorkload.Certificates = map[string][]ListenerCertificate{"http": {{SecretName: "edge-tls", ServerNames: []string{"*.com"}, Default: true}}}
	if problems := fromWorkload.Validate(); len(problems) > 0 {
		t.Errorf("Validate() = %q, want nothing for names that are not rendered", problems)
	}

	// with the family unknown the readiness listener is rendered too, mirroring the listener's TLS
	for _, primary := range []corev1.IPFamily{"", corev1.IPv4Protocol} {
		want, err := renderProxyConfig(t.Context(), newRenderReader(t), fromSpec, primary)
		if err != nil {
			t.Fatalf("render the spec TLS: %v", err)
		}
		got, err := renderProxyConfig(t.Context(), newRenderReader(t), fromWorkload, primary)
		if err != nil {
			t.Fatalf("render the certificate: %v", err)
		}
		if got.Config != want.Config {
			t.Errorf("primary %q: rendered\n%s\nwant the spec TLS rendering\n%s", primary, got.Config, want.Config)
		}
		if got, want := buildPodTemplate(fromWorkload, "revision", "edge-config", nil, "", primary, nil),
			buildPodTemplate(fromSpec, "revision", "edge-config", nil, "", primary, nil); !reflect.DeepEqual(got, want) {
			t.Errorf("primary %q: pod template = %+v, want the spec TLS one %+v", primary, got, want)
		}
	}

	// the startup revision is the spec TLS one, read without a client
	revision := func(workload *Workload) string {
		t.Helper()
		rendered, err := renderProxyConfig(t.Context(), newRenderReader(t), workload, "")
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		got, err := (&WorkloadPublisher{}).startupRevision(t.Context(), workload, &RenderedWorkload{config: rendered})
		if err != nil {
			t.Fatalf("startup revision: %v", err)
		}
		return got
	}
	if got, want := revision(fromWorkload), revision(fromSpec); got != want {
		t.Errorf("startup revision = %s, want the spec TLS one %s", got, want)
	}
}

// TestWorkload_SeveralCertificates renders, mounts and resolves several certificates on one listener, in place of its spec TLS.
func TestWorkload_SeveralCertificates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, secrets := severalCertificatesWorkload()
	// replaced by the certificates, so neither resolved nor mounted, and absent from the cluster
	workload.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "replaced-tls"}}
	cl := withSecrets(scheme, workload.Owner, secrets).Build()
	rendered := publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)

	var config struct {
		Listeners []struct {
			Name string         `json:"name"`
			TLS  map[string]any `json:"tls"`
		} `json:"listeners"`
	}
	if err := yaml.Unmarshal([]byte(rendered.config.Config), &config); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	got := map[string]map[string]any{}
	for _, listener := range config.Listeners {
		got[listener.Name] = listener.TLS
	}
	several := map[string]any{"certificates": []any{
		map[string]any{"cert_path": "/etc/praxis/tls/https/0/tls.crt", "key_path": "/etc/praxis/tls/https/0/tls.key", "server_names": []any{"app.example.com"}},
		map[string]any{"cert_path": "/etc/praxis/tls/https/1/tls.crt", "key_path": "/etc/praxis/tls/https/1/tls.key", "server_names": []any{"*.example.org", "api.example.net"}},
		map[string]any{"cert_path": "/etc/praxis/tls/https/2/tls.crt", "key_path": "/etc/praxis/tls/https/2/tls.key", "default": true},
	}}
	want := map[string]map[string]any{
		"https": several,
		// a lone certificate keeps the spec TLS form, without the name it was given
		"lone": {"certificates": []any{
			map[string]any{"cert_path": "/etc/praxis/tls/lone/tls.crt", "key_path": "/etc/praxis/tls/lone/tls.key"},
		}},
		// the readiness listener mirrors the first listener's TLS, whose files are already mounted
		"readiness": several,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listener TLS = %v, want %v", got, want)
	}

	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	volumes := map[string]string{}
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.Secret != nil {
			volumes[volume.Name] = volume.Secret.SecretName
		}
	}
	if want := map[string]string{"cert-https-0": "app-tls", "cert-https-1": "wild-tls", "cert-https-2": "fallback-tls", "tls-lone": "lone-tls"}; !reflect.DeepEqual(volumes, want) {
		t.Errorf("secret volumes = %v, want %v", volumes, want)
	}
	mounts := map[string]string{}
	for _, mount := range deploy.Spec.Template.Spec.Containers[0].VolumeMounts {
		mounts[mount.MountPath] = mount.Name
	}
	wantMounts := map[string]string{
		configMountPath:           configVolumeName,
		"/etc/praxis/tls/https/0": "cert-https-0",
		"/etc/praxis/tls/https/1": "cert-https-1",
		"/etc/praxis/tls/https/2": "cert-https-2",
		"/etc/praxis/tls/lone":    "tls-lone",
	}
	if !reflect.DeepEqual(mounts, wantMounts) {
		t.Errorf("mounts = %v, want %v", mounts, wantMounts)
	}
}

// TestWorkload_CertificateReferences reports each Secret a listener's certificates name that does not resolve, once per listener.
func TestWorkload_CertificateReferences(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	workload, _ := nonProxyWorkload()
	workload.Spec.Listeners = []praxisv1alpha1.Listener{
		{Name: "https", Port: 8443, FilterChains: []string{"main"}},
		{Name: "other", Port: 9443, FilterChains: []string{"main"}},
	}
	workload.Certificates = map[string][]ListenerCertificate{
		"https": {
			{SecretName: "missing-tls", ServerNames: []string{"a.example.com"}},
			{SecretName: "missing-tls", ServerNames: []string{"b.example.com"}},
			{SecretName: "nokey-tls", Default: true},
			{SecretName: "good-tls", ServerNames: []string{"c.example.com"}},
		},
		"other": {{SecretName: "missing-tls"}},
	}
	noKey := tlsSecret("nokey-tls", "nokey")
	delete(noKey.Data, tlsPrivateKeyKey)
	cl := proxyTestClientBuilder(scheme).WithObjects(noKey, tlsSecret("good-tls", "good")).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered, renderErr, err := publisher.Render(context.Background(), workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}

	want := []string{
		`listener "https": TLS certificate secret "missing-tls" not found`,
		`listener "https": TLS certificate secret "nokey-tls" lacks key "tls.key"`,
		`listener "other": TLS certificate secret "missing-tls" not found`,
	}
	if got := publisher.ResolveReferences(context.Background(), workload, rendered); !reflect.DeepEqual(got, want) {
		t.Errorf("ResolveReferences() = %q, want %q", got, want)
	}
}

// TestWorkload_CertificateFindings pins what Validate reports for certificates, and that it reports nothing new without any.
func TestWorkload_CertificateFindings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		certificates map[string][]ListenerCertificate
		want         []string
	}{
		{name: "none set"},
		{name: "a lone certificate needs neither server names nor a default", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a"}},
		}},
		{name: "several, each told apart", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"a.example.com"}}, {SecretName: "b", ServerNames: []string{"*.example.org"}}, {SecretName: "c", Default: true}},
		}},
		{name: "no such listener", certificates: map[string][]ListenerCertificate{"nope": {{SecretName: "a"}}}, want: []string{
			`certificates for "nope": no such listener`,
		}},
		{name: "no secret", certificates: map[string][]ListenerCertificate{"http": {{ServerNames: []string{"a.example.com"}}}}, want: []string{
			`listener "http": certificate 0 names no secret`,
		}},
		{name: "several without server names", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a"}, {SecretName: "b", Default: true}, {SecretName: "c"}},
		}, want: []string{
			`listener "http": the certificate from secret "a" needs server names, as it is not the default`,
			`listener "http": the certificate from secret "c" needs server names, as it is not the default`,
		}},
		{name: "two defaults", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", Default: true}, {SecretName: "b", Default: true, ServerNames: []string{"b.example.com"}}},
		}, want: []string{
			`listener "http": 2 certificates are the default, and at most one may be`,
		}},
		{name: "a server name twice, in any case", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"a.example.com", "x.example.com"}}, {SecretName: "b", ServerNames: []string{"A.Example.com", "a.example.com"}}},
		}, want: []string{
			`listener "http": server name "A.Example.com" is listed more than once`,
		}},
		// the cases crates/tls/src/config/listener.rs, sni_match.rs and setup/sni.rs test several certificates with
		{name: "all named, none the default", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"a.example.com"}}, {SecretName: "b", ServerNames: []string{"b.example.com"}}},
		}},
		{name: "the default named too", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"a.example.com"}, Default: true}, {SecretName: "b", ServerNames: []string{"b.example.com"}}},
		}},
		{name: "one certificate for two names", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"api.example.com", "web.example.com"}}, {SecretName: "b", Default: true}},
		}},
		{name: "a wildcard twice", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"*.example.com"}}, {SecretName: "b", ServerNames: []string{"*.example.com"}}},
		}, want: []string{
			`listener "http": server name "*.example.com" is listed more than once`,
		}},
		{name: "a name and the wildcard over it", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"api.example.com"}}, {SecretName: "b", ServerNames: []string{"*.example.com"}}},
		}},
		{name: "names Praxis refuses, each once", certificates: map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"*.com", "192.168.1.1"}}, {SecretName: "b", ServerNames: []string{"*.com", "ok.example.com"}}},
		}, want: []string{
			`listener "http": server name "*.com": wildcard requires at least 3 labels (e.g. *.example.com)`,
			`listener "http": server name "192.168.1.1": must be a hostname, not an IP address`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workload, _ := nonProxyWorkload()
			workload.RollOnlyForStartupSettings = true
			workload.Certificates = tc.certificates
			if got := workload.Validate(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Validate() = %q, want %q", got, tc.want)
			}
		})
	}

	// praxis applies several certificates only when it starts, so the startup revision has to see them
	t.Run("several on a workload that does not roll only for startup settings", func(t *testing.T) {
		t.Parallel()
		workload, _ := nonProxyWorkload()
		workload.Certificates = map[string][]ListenerCertificate{
			"http": {{SecretName: "a", ServerNames: []string{"a.example.com"}}, {SecretName: "b", Default: true}},
		}
		want := []string{`listener "http": several certificates need RollOnlyForStartupSettings, as Praxis applies them only when it starts`}
		if got := workload.Validate(); !reflect.DeepEqual(got, want) {
			t.Errorf("Validate() = %q, want %q", got, want)
		}
		workload.Certificates["http"] = workload.Certificates["http"][:1]
		if got := workload.Validate(); len(got) > 0 {
			t.Errorf("Validate() = %q, want nothing for a lone certificate, whose volume rolls the pods", got)
		}
	})
}

// TestWorkload_CertificateStartupRevision pins which certificate changes restart Praxis: any to a list of several, and new content in one.
func TestWorkload_CertificateStartupRevision(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	revision := func(t *testing.T, workload *Workload, secrets []*corev1.Secret) string {
		t.Helper()
		cl := withSecrets(scheme, workload.Owner, secrets).Build()
		publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
		rendered, renderErr, err := publisher.Render(ctx, workload)
		if renderErr != nil || err != nil {
			t.Fatalf("render: %v, %v", renderErr, err)
		}
		got, err := publisher.startupRevision(ctx, workload, rendered)
		if err != nil {
			t.Fatalf("startup revision: %v", err)
		}
		return got
	}

	t.Run("none set reads no secret", func(t *testing.T) {
		t.Parallel()
		workload, _ := nonProxyWorkload()
		workload.RollOnlyForStartupSettings = true
		rendered, err := renderProxyConfig(ctx, newRenderReader(t), workload, "")
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if _, err := (&WorkloadPublisher{}).startupRevision(ctx, workload, &RenderedWorkload{config: rendered}); err != nil {
			t.Errorf("startup revision without a client = %v, want no read", err)
		}
	})

	before := func() string {
		workload, secrets := severalCertificatesWorkload()
		return revision(t, workload, secrets)
	}()
	for _, tc := range []struct {
		name    string
		change  func(*Workload, map[string]*corev1.Secret)
		restart bool
	}{
		{name: "nothing", change: func(*Workload, map[string]*corev1.Secret) {}},
		{name: "a server name", restart: true, change: func(workload *Workload, _ map[string]*corev1.Secret) {
			workload.Certificates["https"][0].ServerNames = []string{"app2.example.com"}
		}},
		{name: "the default", restart: true, change: func(workload *Workload, _ map[string]*corev1.Secret) {
			workload.Certificates["https"][2].Default = false
			workload.Certificates["https"][2].ServerNames = []string{"fallback.example.com"}
			workload.Certificates["https"][0].Default = true
		}},
		{name: "the order", restart: true, change: func(workload *Workload, _ map[string]*corev1.Secret) {
			certificates := workload.Certificates["https"]
			certificates[0], certificates[1] = certificates[1], certificates[0]
		}},
		{name: "a lone certificate's server name, which is not rendered", change: func(workload *Workload, _ map[string]*corev1.Secret) {
			workload.Certificates["lone"][0].ServerNames = nil
		}},
		{name: "a lone certificate's default, which is not rendered", change: func(workload *Workload, _ map[string]*corev1.Secret) {
			workload.Certificates["lone"][0].Default = true
		}},
		{name: "a certificate among several", restart: true, change: func(_ *Workload, secrets map[string]*corev1.Secret) {
			secrets["wild-tls"].Data[tlsCertificateKey] = []byte("renewed certificate")
		}},
		{name: "a key among several", restart: true, change: func(_ *Workload, secrets map[string]*corev1.Secret) {
			secrets["app-tls"].Data[tlsPrivateKeyKey] = []byte("rotated key")
		}},
		{name: "a Secret key Praxis does not read", change: func(_ *Workload, secrets map[string]*corev1.Secret) {
			secrets["app-tls"].Data["ca.crt"] = []byte("issuer")
		}},
		{name: "a lone certificate, which Praxis reloads itself", change: func(_ *Workload, secrets map[string]*corev1.Secret) {
			secrets["lone-tls"].Data[tlsCertificateKey] = []byte("renewed certificate")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workload, secrets := severalCertificatesWorkload()
			byName := map[string]*corev1.Secret{}
			for _, secret := range secrets {
				byName[secret.Name] = secret
			}
			tc.change(workload, byName)
			if restarts := revision(t, workload, secrets) != before; restarts != tc.restart {
				t.Errorf("startup revision changed = %t, want %t", restarts, tc.restart)
			}
		})
	}
}

// TestWorkload_StartupRevisionBoundary changes the startup revision of a workload that rolls only for startup settings for what
// Praxis v0.8.0 applies only when it starts, and for nothing a reload applies: server/reload.rs and
// server/reload_diagnostics.rs draw the line, and the pinned binary agrees. A workload that does not, as a Proxy does not, changes
// it for what computeStartupRevision hashes.
func TestWorkload_StartupRevisionBoundary(t *testing.T) {
	t.Parallel()

	base := func(startupOnly bool) *Workload {
		workload, _ := nonProxyWorkload()
		workload.RollOnlyForStartupSettings = startupOnly
		workload.Spec.FilterChains = append(workload.Spec.FilterChains,
			praxisv1alpha1.ProxyFilterChain{Name: "extra", Filters: []praxisv1alpha1.FilterEntry{{
				Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"},
			}}},
			praxisv1alpha1.ProxyFilterChain{Name: "gzip", Filters: []praxisv1alpha1.FilterEntry{{
				Name: "gz", InlineFilter: &praxisv1alpha1.InlineFilter{Type: compressionFilterType},
			}}},
		)
		return workload
	}
	revision := func(t *testing.T, workload *Workload, primary corev1.IPFamily) string {
		t.Helper()
		rendered, err := renderProxyConfig(t.Context(), newRenderReader(t), workload, primary)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		got, err := (&WorkloadPublisher{}).startupRevision(t.Context(), workload, &RenderedWorkload{config: rendered})
		if err != nil {
			t.Fatalf("startup revision: %v", err)
		}
		return got
	}
	loopback := "127.0.0.1"

	for _, tc := range []struct {
		name    string
		start   func(*Workload) // on both sides, before the change
		change  func(*Workload)
		primary corev1.IPFamily
		restart bool // rolling only for startup settings
		proxy   bool // rolling as a Proxy does
	}{
		{name: "nothing", change: func(*Workload) {}},
		{name: "a listener's chains replaced", proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].FilterChains = []string{"extra"}
		}},
		{name: "a chain added to a listener", proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].FilterChains = []string{"extra", "main"}
		}},
		{name: "a new chain for a listener", proxy: true, change: func(workload *Workload) {
			workload.Spec.FilterChains = append(workload.Spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
				Name: "fresh", Filters: []praxisv1alpha1.FilterEntry{{Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"}}},
			})
			workload.Spec.Listeners[0].FilterChains = []string{"fresh"}
		}},
		{name: "a filter's config", change: func(workload *Workload) {
			workload.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"requests_per_second":25}`)}
		}},
		{name: "insecure options, which each new pipeline takes", proxy: true, change: func(workload *Workload) {
			workload.Spec.InsecureOptions = &praxisv1alpha1.InsecureOptions{
				AllowPrivateEndpoints: new(true), AllowPrivateUpstreams: new(true), AllowUnboundedBody: new(true), AllowPublicAdmin: new(true),
			}
		}},
		{name: "the replica count, service and labels", change: func(workload *Workload) {
			workload.Spec.Replicas = new(int32(3))
			workload.ServicePorts = map[string]int32{"http": 80}
			workload.ExtraLabels = map[string]string{"example.com/extra": "yes"}
			workload.PromptConfigDelivery = true
		}},
		{name: "compression added to a listener", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].FilterChains = []string{"main", "gzip"}
		}},
		{name: "a listener's filter turned into compression", restart: true, change: func(workload *Workload) {
			workload.Spec.FilterChains[0].Filters[0].InlineFilter.Type = compressionFilterType
		}},
		{name: "the admin interface", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Admin = &praxisv1alpha1.Admin{Address: "127.0.0.1:9901"}
		}},
		{name: "the metrics endpoint", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Admin = &praxisv1alpha1.Admin{MetricsAddress: "0.0.0.0:19902"}
		}},
		// reload_diagnostics.rs asks for a restart on runtime.logging, and core/src/logging.rs builds the log subscriber, trace
		// export included, once for the process; a reload applies module log levels and filter timing
		{name: "the log stream", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{Logging: &praxisv1alpha1.RuntimeLogging{Output: new("stderr")}}
		}},
		{name: "how log writes are buffered", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{Logging: &praxisv1alpha1.RuntimeLogging{NonBlocking: new(false)}}
		}},
		{name: "trace export", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Telemetry = &praxisv1alpha1.Telemetry{OTLPEndpoint: "http://collector.observability:4317"}
		}},
		{name: "a module's log level and filter timing", change: func(workload *Workload) {
			workload.Spec.Runtime = &praxisv1alpha1.ProxyRuntime{
				LogOverrides: []praxisv1alpha1.LogOverride{{Module: "praxis_filter", Level: "debug"}},
			}
			workload.Spec.Metrics = &praxisv1alpha1.ProxyMetrics{FilterDuration: new(true)}
		}},
		{name: "a listener added", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners = append(workload.Spec.Listeners, praxisv1alpha1.Listener{Name: "alt", Port: 8081, FilterChains: []string{"main"}})
		}},
		{name: "a listener renamed", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].Name = "web"
		}},
		{name: "a listener's port", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].Port = 9090
		}},
		{name: "a listener's bind, which also adds the readiness listener", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].BindAddress = &loopback
		}},
		{name: "TLS on a listener", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "edge-tls"}}
		}},
		// the pod template's Secret volume rolls the pods either way
		{name: "a listener's certificate from another Secret", proxy: true,
			start: func(workload *Workload) {
				workload.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "edge-tls"}}
			},
			change: func(workload *Workload) { workload.Spec.Listeners[0].TLS.CertificateRef.Name = "other-tls" }},
		{name: "the image", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.Image = "ghcr.io/praxis-proxy/praxis:next"
		}},
		{name: "the environment", restart: true, proxy: true, change: func(workload *Workload) {
			workload.Spec.SecretEnv = []praxisv1alpha1.SecretEnv{{Name: "KEY", SecretRef: praxisv1alpha1.SecretKeyRef{Name: "creds", Key: "key"}}}
		}},
		{name: "the family the readiness listener binds", primary: corev1.IPv6Protocol, restart: true, change: func(workload *Workload) {
			workload.Spec.Listeners[0].BindAddress = &loopback
		}},
	} {
		for _, startupOnly := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, startup settings only %t", tc.name, startupOnly), func(t *testing.T) {
				t.Parallel()
				want := tc.proxy
				if startupOnly {
					want = tc.restart
				}
				before, to := base(startupOnly), base(startupOnly)
				if tc.start != nil {
					tc.start(before)
					tc.start(to)
				}
				from := revision(t, before, corev1.IPv4Protocol)
				tc.change(to)
				if tc.primary != "" {
					// against the same spec on the cluster's own family, so only the readiness listener's address differs
					from = revision(t, to, corev1.IPv4Protocol)
					if restarts := revision(t, to, tc.primary) != from; restarts != want {
						t.Errorf("startup revision changed = %t, want %t", restarts, want)
					}
					return
				}
				if restarts := revision(t, to, corev1.IPv4Protocol) != from; restarts != want {
					t.Errorf("startup revision changed = %t, want %t", restarts, want)
				}
			})
		}
	}

	// removing compression reloads, but a stateless revision cannot tell the listener started with it, so it restarts too
	withCompression := base(true)
	withCompression.Spec.Listeners[0].FilterChains = []string{"main", "gzip"}
	if revision(t, withCompression, corev1.IPv4Protocol) == revision(t, base(true), corev1.IPv4Protocol) {
		t.Error("startup revision unchanged with compression removed, want the conservative restart")
	}

	// praxis pairs listeners by name, so their order is no startup setting; computeStartupRevision hashes them in order
	for _, startupOnly := range []bool{true, false} {
		alt := praxisv1alpha1.Listener{Name: "alt", Port: 8081, FilterChains: []string{"main"}}
		altLast, altFirst := base(startupOnly), base(startupOnly)
		altLast.Spec.Listeners = append(altLast.Spec.Listeners, alt)
		altFirst.Spec.Listeners = append([]praxisv1alpha1.Listener{alt}, altFirst.Spec.Listeners...)
		if reordered := revision(t, altLast, corev1.IPv4Protocol) != revision(t, altFirst, corev1.IPv4Protocol); reordered == startupOnly {
			t.Errorf("startup settings only %t: startup revision changed with the listener order = %t, want %t",
				startupOnly, reordered, !startupOnly)
		}
	}
}

// TestWorkload_RolloutTriggers publishes a change to a workload that rolls only for startup settings, as a Gateway's does, and
// pins whether the pod template changes with it; TestWorkload_StartupRevisionBoundary holds the rest of the matrix.
func TestWorkload_RolloutTriggers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*Workload)
		rolls  bool
	}{
		{name: "compression added to a chain a listener runs", rolls: true, change: func(workload *Workload) {
			workload.Spec.FilterChains[0].Filters = append(workload.Spec.FilterChains[0].Filters,
				praxisv1alpha1.FilterEntry{Name: "gz", InlineFilter: &praxisv1alpha1.InlineFilter{Type: compressionFilterType}})
		}},
		{name: "the chains a listener runs", change: func(workload *Workload) {
			workload.Spec.FilterChains = append(workload.Spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
				Name: "extra", Filters: []praxisv1alpha1.FilterEntry{{Name: "id", InlineFilter: &praxisv1alpha1.InlineFilter{Type: "request_id"}}},
			})
			workload.Spec.Listeners[0].FilterChains = []string{"extra", "main"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			workload, owner := nonProxyWorkload()
			workload.RollOnlyForStartupSettings = true
			cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
			publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
			published := func() (corev1.PodTemplateSpec, string) {
				t.Helper()
				rendered := publishWorkload(t, publisher, workload)
				deploy := &appsv1.Deployment{}
				if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
					t.Fatalf("get deployment: %v", err)
				}
				return deploy.Spec.Template, fetchConfigMap(t, cl, publishedConfigName(t, workload, rendered)).Data[configFileName]
			}

			before, beforeConfig := published()
			tc.change(workload)
			after, afterConfig := published()
			if rolled := !reflect.DeepEqual(before, after); rolled != tc.rolls {
				t.Errorf("pod template changed = %t, want %t", rolled, tc.rolls)
			}
			if afterConfig == beforeConfig {
				t.Error("the published config did not change")
			}
		})
	}
}

// TestWorkload_KeepRolloutRestart keeps the stamp kubectl rollout restart puts on the pod template on a workload that asks, so
// the restart rolls the pods while the rest of the template stays the publisher's; on one that does not, as on a Proxy, the next
// publish rewrites the template without it.
func TestWorkload_KeepRolloutRestart(t *testing.T) {
	t.Parallel()

	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("kept %t", keep), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			workload, owner := nonProxyWorkload()
			workload.KeepRolloutRestart = keep
			var deploymentUpdates atomic.Int32
			cl := proxyTestClientBuilder(scheme).WithObjects(owner).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deploymentUpdates.Add(1)
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
			key := types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}
			publish := func() *appsv1.Deployment {
				t.Helper()
				publishWorkload(t, publisher, workload)
				deploy := &appsv1.Deployment{}
				if err := cl.Get(ctx, key, deploy); err != nil {
					t.Fatalf("get deployment: %v", err)
				}
				return deploy
			}
			edit := func(deploy *appsv1.Deployment, change func(*corev1.PodTemplateSpec)) {
				t.Helper()
				change(&deploy.Spec.Template)
				if err := cl.Update(ctx, deploy); err != nil {
					t.Fatalf("update deployment: %v", err)
				}
				deploymentUpdates.Store(0)
			}

			published := publish()
			publishedTemplate := published.Spec.Template.DeepCopy()
			want := published.Spec.Template.DeepCopy()
			want.Annotations[restartedAtAnnotation] = "2026-12-04T12:00:00Z"

			// what kubectl rollout restart writes
			edit(published, func(template *corev1.PodTemplateSpec) {
				template.Annotations[restartedAtAnnotation] = "2026-12-04T12:00:00Z"
			})
			if !keep {
				if after := publish(); !reflect.DeepEqual(after.Spec.Template, *publishedTemplate) || deploymentUpdates.Load() != 1 {
					t.Errorf("after a restart, %d Deployment updates left template %+v, want the published one without the stamp",
						deploymentUpdates.Load(), after.Spec.Template)
				}
				return
			}
			if after := publish(); !reflect.DeepEqual(after.Spec.Template, *want) || deploymentUpdates.Load() != 0 {
				t.Errorf("after a restart, %d Deployment updates left template %+v, want %+v untouched",
					deploymentUpdates.Load(), after.Spec.Template, *want)
			}

			// the rest of the template is still the publisher's: an image set by hand goes, the stamp stays
			edit(publish(), func(template *corev1.PodTemplateSpec) {
				template.Spec.Containers[0].Image = "example.com/other:latest"
			})
			if after := publish(); !reflect.DeepEqual(after.Spec.Template, *want) {
				t.Errorf("template = %+v, want the published one with the restart kept, %+v", after.Spec.Template, *want)
			}
		})
	}
}

// TestReconcileProxy_DropsARolloutRestart rewrites a Proxy's pod template without the stamp kubectl rollout restart puts on it,
// as a Proxy's workload does not keep a rollout restart.
func TestReconcileProxy_DropsARolloutRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() *appsv1.Deployment {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		return deploy
	}

	published := reconcile()
	want := published.Spec.Template.DeepCopy()
	// what kubectl rollout restart writes
	published.Spec.Template.Annotations[restartedAtAnnotation] = "2026-12-04T12:00:00Z"
	if err := cl.Update(ctx, published); err != nil {
		t.Fatalf("update deployment: %v", err)
	}
	if after := reconcile(); !reflect.DeepEqual(after.Spec.Template, *want) {
		t.Errorf("after a restart, template = %+v, want the published one without the stamp, %+v", after.Spec.Template, *want)
	}
}

// TestWorkload_LeaveReplicas sets the replica count only when it creates the Deployment, and keeps the count kubectl scale or a
// HorizontalPodAutoscaler sets after that through every later publish, one that rewrites the pod template included.
func TestWorkload_LeaveReplicas(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		spec    *int32
		created int32
	}{
		{name: "none in the spec", created: 1},
		{name: "two in the spec", spec: new(int32(2)), created: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			workload, owner := nonProxyWorkload()
			workload.LeaveReplicas = true
			workload.Spec.Replicas = tc.spec
			cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
			publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
			publishWorkload(t, publisher, workload)
			deploy := publishedDeployment(t, cl, workload)
			if got := *deploy.Spec.Replicas; got != tc.created {
				t.Fatalf("replicas on create = %d, want %d", got, tc.created)
			}

			// what kubectl scale writes
			deploy.Spec.Replicas = new(int32(3))
			if err := cl.Update(ctx, deploy); err != nil {
				t.Fatalf("scale the deployment: %v", err)
			}
			publishWorkload(t, publisher, workload)
			if got := *publishedDeployment(t, cl, workload).Spec.Replicas; got != 3 {
				t.Errorf("replicas after a publish = %d, want the 3 scaled to", got)
			}
			workload.Spec.Image = "ghcr.io/praxis-proxy/praxis:next"
			publishWorkload(t, publisher, workload)
			deploy = publishedDeployment(t, cl, workload)
			if got := *deploy.Spec.Replicas; got != 3 || deploy.Spec.Template.Spec.Containers[0].Image != workload.Spec.Image {
				t.Errorf("replicas = %d, image = %s after a new pod template, want 3 and %s", got,
					deploy.Spec.Template.Spec.Containers[0].Image, workload.Spec.Image)
			}
		})
	}
}

// TestReconcileProxy_PutsItsReplicaCountBack holds a Proxy's Deployment to the spec's replica count, whoever scaled it since.
func TestReconcileProxy_PutsItsReplicaCountBack(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	proxy := guardTestProxy()
	proxy.Spec.Replicas = new(int32(2))
	cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&praxisv1alpha1.Proxy{}).WithObjects(proxy).Build()
	r := &ProxyReconciler{Client: cl, APIReader: cl, Scheme: scheme}
	key := client.ObjectKeyFromObject(proxy)
	reconcile := func() *appsv1.Deployment {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("reconcile proxy: %v", err)
		}
		deploy := &appsv1.Deployment{}
		if err := cl.Get(ctx, key, deploy); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		return deploy
	}

	deploy := reconcile()
	deploy.Spec.Replicas = new(int32(5))
	if err := cl.Update(ctx, deploy); err != nil {
		t.Fatalf("scale the deployment: %v", err)
	}
	if got := *reconcile().Spec.Replicas; got != 2 {
		t.Errorf("replicas = %d, want the spec's 2 back", got)
	}
}

// TestWorkload_ReadinessFollowsTheDeploymentsReplicas is ready, with LeaveReplicas, once every pod the Deployment has runs the
// current startup settings and one of them is ready, however many it asks for, and never with none: a scale changes how many
// pods serve, not what they serve. Without it every replica the spec asks for has to be ready. Neither takes a ready pod of the
// settings before for one of the current ones.
func TestWorkload_ReadinessFollowsTheDeploymentsReplicas(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                 string
		leave                bool
		scaled               int32 // what the Deployment asks for
		pods, updated, ready int32 // the pods it has, those of the current template, and those ready
		want                 WorkloadReadiness
	}{
		{name: "several, all ready", leave: true, scaled: 3, pods: 3, updated: 3, ready: 3, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, Ready: true,
		}},
		{name: "scaling up, one ready", leave: true, scaled: 3, pods: 3, updated: 3, ready: 1, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 1, Ready: true,
		}},
		{name: "several, none ready", leave: true, scaled: 3, pods: 3, updated: 3, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 3, UpdatedReplicas: 3,
		}},
		// the ready pod is the one of the settings before, which the new one has yet to replace
		{name: "rolling out", leave: true, scaled: 1, pods: 2, updated: 1, ready: 1, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1,
		}},
		{name: "scaled to zero", leave: true, want: WorkloadReadiness{DeploymentFound: true}},
		{name: "scaling down to zero", leave: true, pods: 2, updated: 2, ready: 2, want: WorkloadReadiness{
			DeploymentFound: true, UpdatedReplicas: 2, ReadyReplicas: 2,
		}},
		{name: "scaled without the option", scaled: 3, pods: 3, updated: 3, ready: 3, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 1, UpdatedReplicas: 3, ReadyReplicas: 3,
		}},
		{name: "the spec's count, ready", scaled: 1, pods: 1, updated: 1, ready: 1, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, Ready: true,
		}},
		{name: "the spec's count, rolling out", scaled: 1, pods: 2, updated: 1, ready: 1, want: WorkloadReadiness{
			DeploymentFound: true, DesiredReplicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			workload, owner := nonProxyWorkload()
			workload.LeaveReplicas = tc.leave
			cl := proxyTestClientBuilder(scheme).WithStatusSubresource(&appsv1.Deployment{}).WithObjects(owner).Build()
			publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
			rendered := publishWorkload(t, publisher, workload)

			deploy := publishedDeployment(t, cl, workload)
			deploy.Spec.Replicas = new(tc.scaled)
			if err := cl.Update(ctx, deploy); err != nil {
				t.Fatalf("scale the deployment: %v", err)
			}
			deploy.Status = appsv1.DeploymentStatus{
				ObservedGeneration: deploy.Generation, Replicas: tc.pods, UpdatedReplicas: tc.updated,
				ReadyReplicas: tc.ready, AvailableReplicas: tc.ready, UnavailableReplicas: max(0, tc.scaled-tc.ready),
			}
			if err := cl.Status().Update(ctx, deploy); err != nil {
				t.Fatalf("roll the deployment out: %v", err)
			}
			want := tc.want
			want.Replicas = tc.pods
			if got, err := publisher.Readiness(ctx, workload, rendered); err != nil || got != want {
				t.Errorf("readiness = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestWorkload_RenewedCertificatesRollThePods holds readiness back from pods that hold a renewed certificate's old content, and rolls them.
func TestWorkload_RenewedCertificatesRollThePods(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, secrets := severalCertificatesWorkload()
	cl := withSecrets(scheme, workload.Owner, secrets).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered := publishWorkload(t, publisher, workload)

	key := types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	published := deploy.Spec.Template.Annotations[startupRevisionAnnotation]
	deploy.Status = appsv1.DeploymentStatus{ObservedGeneration: deploy.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := cl.Status().Update(ctx, deploy); err != nil {
		t.Fatalf("roll the deployment out: %v", err)
	}
	if readiness, err := publisher.Readiness(ctx, workload, rendered); err != nil || !readiness.Ready {
		t.Fatalf("readiness after the rollout = %+v, %v, want ready", readiness, err)
	}

	renewed := secrets[1]
	renewed.Data[tlsCertificateKey] = []byte("renewed certificate")
	if err := cl.Update(ctx, renewed); err != nil {
		t.Fatalf("renew %s: %v", renewed.Name, err)
	}
	if readiness, err := publisher.Readiness(ctx, workload, rendered); err != nil || readiness.Ready {
		t.Errorf("readiness after the renewal = %+v, %v, want not ready while the pods hold the old certificate", readiness, err)
	}
	publishWorkload(t, publisher, workload)
	if err := cl.Get(ctx, key, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if deploy.Spec.Template.Annotations[startupRevisionAnnotation] == published {
		t.Error("the renewal left the pod template as it was, so the pods keep the old certificate")
	}
}

// TestWorkload_UnreadableCertificatePublishesNothing reads the certificates the startup revision covers before anything is written.
func TestWorkload_UnreadableCertificatePublishesNothing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, secrets := severalCertificatesWorkload()
	readFailed := errors.New("read failed")
	cl := withSecrets(scheme, workload.Owner, secrets).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return readFailed
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	if _, err := publisher.Publish(ctx, workload, rendered); !errors.Is(err, readFailed) {
		t.Fatalf("publish = %v, want the failed read", err)
	}
	var configMaps corev1.ConfigMapList
	if err := cl.List(ctx, &configMaps); err != nil || len(configMaps.Items) > 0 {
		t.Errorf("config maps after a failed read = %d, %v, want none", len(configMaps.Items), err)
	}
}

// replicaSetPod returns a running pod as the workload's Deployment creates it, through a ReplicaSet named after it and the template hash.
func replicaSetPod(workload *Workload, name string, annotations map[string]string) *corev1.Pod {
	const hash = "5d8f7c9b6"
	labels := maps.Clone(workload.Labels)
	labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: workload.Namespace, Labels: labels, Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: workload.Name + "-" + hash, UID: "replicaset-uid", Controller: new(true),
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// podPatches returns a client builder over the objects that counts pod patches by pod name.
func podPatches(scheme *runtime.Scheme, objects ...client.Object) (*fake.ClientBuilder, *sync.Map) {
	var patched sync.Map
	return proxyTestClientBuilder(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				count, _ := patched.LoadOrStore(obj.GetName(), new(atomic.Int32))
				count.(*atomic.Int32).Add(1)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}), &patched
}

// patchedPods returns the names of the pods patched so far, and forgets them.
func patchedPods(patched *sync.Map) []string {
	var names []string
	patched.Range(func(name, _ any) bool {
		names = append(names, name.(string))
		patched.Delete(name)
		return true
	})
	slices.Sort(names)
	return names
}

// TestWorkload_PromptConfigDelivery records the config revision on each live pod of the Deployment that lacks it, and on no other.
func TestWorkload_PromptConfigDelivery(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.PromptConfigDelivery = true
	working := &WorkloadPublisher{Client: proxyTestClientBuilder(scheme).Build(), Scheme: scheme}
	rendered, renderErr, err := working.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	current, err := computeRevision(rendered.config.Config)
	if err != nil {
		t.Fatal(err)
	}

	foreign := replicaSetPod(workload, "foreign", nil)
	foreign.OwnerReferences[0].Name = "someone-else-5d8f7c9b6"
	terminating := replicaSetPod(workload, "terminating", nil)
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	terminating.Finalizers = []string{"example.com/hold"}
	evicted := replicaSetPod(workload, "evicted", nil)
	evicted.Status.Phase = corev1.PodFailed
	builder, patched := podPatches(scheme, owner, foreign, terminating, evicted,
		replicaSetPod(workload, "current", map[string]string{configRevisionAnnotation: current}),
		replicaSetPod(workload, "stale", map[string]string{configRevisionAnnotation: "previous"}),
		replicaSetPod(workload, "fresh", nil),
	)
	cl := builder.Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}

	publishWorkload(t, publisher, workload)
	if got, want := patchedPods(patched), []string{"fresh", "stale"}; !reflect.DeepEqual(got, want) {
		t.Errorf("patched pods = %v, want %v", got, want)
	}
	for _, name := range []string{"current", "stale", "fresh"} {
		pod := &corev1.Pod{}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: name}, pod); err != nil {
			t.Fatalf("get pod %s: %v", name, err)
		}
		if got := pod.Annotations[configRevisionAnnotation]; got != current {
			t.Errorf("pod %s config revision = %q, want %q", name, got, current)
		}
	}

	publishWorkload(t, publisher, workload)
	if got := patchedPods(patched); len(got) > 0 {
		t.Errorf("an unchanged publish patched %v, want no pod", got)
	}

	workload.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"requests_per_second":25}`)}
	publishWorkload(t, publisher, workload)
	if got, want := patchedPods(patched), []string{"current", "fresh", "stale"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a config change patched %v, want %v", got, want)
	}
}

// TestWorkload_PromptConfigDeliveryIsOptIn leaves pods unread and untouched unless the workload asks, as for every Proxy.
func TestWorkload_PromptConfigDeliveryIsOptIn(t *testing.T) {
	t.Parallel()

	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	var podCalls atomic.Int32
	cl := proxyTestClientBuilder(scheme).WithObjects(owner, replicaSetPod(workload, "fresh", nil)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				podCalls.Add(1)
			}
			return c.List(ctx, list, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				podCalls.Add(1)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)
	if podCalls.Load() != 0 {
		t.Errorf("pod lists and patches = %d, want none", podCalls.Load())
	}
}

// TestWorkload_PromptConfigDeliveryFailure reports a failed patch as a publish error, after patching the other pods.
func TestWorkload_PromptConfigDeliveryFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.PromptConfigDelivery = true
	patchFailed := errors.New("patch failed")
	var patched atomic.Int32
	cl := proxyTestClientBuilder(scheme).
		WithObjects(owner, replicaSetPod(workload, "a-refuses", nil), replicaSetPod(workload, "b-gone", nil), replicaSetPod(workload, "c-accepts", nil)).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				// the list is in name order, so the failure comes before the pod that accepts
				switch obj.GetName() {
				case "a-refuses":
					return patchFailed
				case "b-gone":
					return apierrors.NewNotFound(corev1.Resource("pods"), "b-gone")
				}
				patched.Add(1)
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}

	_, err = publisher.Publish(ctx, workload, rendered)
	if !errors.Is(err, patchFailed) {
		t.Fatalf("publish = %v, want the failed patch", err)
	}
	if strings.Contains(err.Error(), "b-gone") {
		t.Errorf("publish = %v, want a pod deleted since the list left out", err)
	}
	if patched.Load() != 1 {
		t.Errorf("pods patched = %d, want the one that accepts despite the failure", patched.Load())
	}
}

// TestWorkload_DrainOnStop gives a stopping pod a preStop sleep, and a grace period that keeps Praxis's own after it, only when
// the workload asks, as no Proxy does.
func TestWorkload_DrainOnStop(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	template := buildPodTemplate(workload, "revision", "edge-config", nil, "", "", nil)
	if lifecycle := template.Spec.Containers[0].Lifecycle; lifecycle != nil {
		t.Errorf("lifecycle without DrainOnStop = %+v, want none", lifecycle)
	}
	if grace := *template.Spec.TerminationGracePeriodSeconds; grace != defaultTerminationGracePeriod {
		t.Errorf("grace period without DrainOnStop = %d, want %d", grace, defaultTerminationGracePeriod)
	}

	workload.DrainOnStop = true
	cl := proxyTestClientBuilder(scheme).WithObjects(owner).Build()
	publishWorkload(t, &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme}, workload)
	deploy := &appsv1.Deployment{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: workload.Name}, deploy); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	want := &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: preStopWaitSeconds}}}
	if lifecycle := deploy.Spec.Template.Spec.Containers[0].Lifecycle; !reflect.DeepEqual(lifecycle, want) {
		t.Errorf("lifecycle = %+v, want a preStop sleep of %d s", lifecycle, preStopWaitSeconds)
	}
	// praxis keeps the 30 s it has today after SIGTERM, for its 5 s drain and its runtimes' shutdown
	if grace := *deploy.Spec.Template.Spec.TerminationGracePeriodSeconds; grace != preStopWaitSeconds+defaultTerminationGracePeriod {
		t.Errorf("grace period = %d, want the sleep and %d s after it", grace, defaultTerminationGracePeriod)
	}
}

// TestWorkload_ServeConfigRevision renders the readiness listener in every config and in plaintext, answering revisionPath with
// the config revision ahead of its health answer, a revision serving it leaves as it is.
func TestWorkload_ServeConfigRevision(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, workload *Workload) (*renderedConfig, nativeConfig) {
		t.Helper()
		rendered, err := renderProxyConfig(t.Context(), newRenderReader(t), workload, corev1.IPv4Protocol)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		var parsed nativeConfig
		if err := yaml.Unmarshal([]byte(rendered.Config), &parsed); err != nil {
			t.Fatalf("invalid YAML: %v", err)
		}
		return rendered, parsed
	}
	startup := func(t *testing.T, workload *Workload, rendered *renderedConfig) string {
		t.Helper()
		revision, err := (&WorkloadPublisher{}).startupRevision(t.Context(), workload, &RenderedWorkload{config: rendered})
		if err != nil {
			t.Fatalf("startup revision: %v", err)
		}
		return revision
	}

	// off, as for every Proxy: the spec listener answers the probe on the IPv4 wildcard, and nothing serves a revision. the
	// workload rolls only for startup settings, as a gateway's does, so its startup revision sees the listener serving it adds
	workload, _ := nonProxyWorkload()
	workload.RollOnlyForStartupSettings = true
	workload.Spec.Listeners[0].TLS = &praxisv1alpha1.ListenerTLS{CertificateRef: praxisv1alpha1.LocalReference{Name: "edge-tls"}}
	off, parsed := render(t, workload)
	if len(parsed.Listeners) != 1 || strings.Contains(off.Config, revisionPath) {
		t.Errorf("rendered without serving the revision:\n%s\nwant the spec listener alone", off.Config)
	}
	if want, err := computeRevision(off.Config); err != nil || off.Revision != want {
		t.Errorf("revision = %s, want the config's own %s (%v)", off.Revision, want, err)
	}
	offStartup := startup(t, workload, off)

	workload.ServeConfigRevision = true
	on, parsed := render(t, workload)
	if len(parsed.Listeners) != 2 {
		t.Fatalf("listeners = %+v, want the spec listener and the readiness listener", parsed.Listeners)
	}
	if readiness := parsed.Listeners[1]; readiness.Name != "readiness" || readiness.Address != "0.0.0.0:19902" || readiness.TLS != nil {
		t.Errorf("readiness listener = %+v, want it on the primary family's wildcard, in plaintext despite the first listener's TLS", readiness)
	}
	wantChain := nativeChain{Name: "readiness", Filters: []map[string]any{
		{"filter": "static_response", "status": float64(200), "body": on.Revision, "conditions": []any{
			map[string]any{"when": map[string]any{"path": revisionPath}},
		}},
		{"filter": "static_response", "status": float64(200)},
	}}
	if chain := parsed.FilterChains[len(parsed.FilterChains)-1]; !reflect.DeepEqual(chain, wantChain) {
		t.Errorf("readiness chain = %+v, want %+v", chain, wantChain)
	}
	served := regexp.MustCompile(`body: ['"]?` + on.Revision + `['"]?\n`)
	if matches := len(served.FindAllString(on.Config, -1)); matches != 1 {
		t.Fatalf("the revision is served %d times in\n%s\nwant once", matches, on.Config)
	}
	if got, err := computeRevision(served.ReplaceAllString(on.Config, "body: \"\"\n")); err != nil || got != on.Revision {
		t.Errorf("revision of the config serving it empty = %s, want the served %s (%v)", got, on.Revision, err)
	}
	if on.Revision == off.Revision {
		t.Error("serving the revision left the config's revision as it was")
	}
	if startup(t, workload, on) == offStartup {
		t.Error("serving the revision left the startup revision as it was, though it adds a listener")
	}
	ports := buildContainerPorts(workload, corev1.IPv4Protocol)
	if len(ports) != 2 || ports[1].Name != "readiness" || ports[1].ContainerPort != 19902 {
		t.Errorf("container ports = %+v, want the readiness listener's declared too", ports)
	}
	if probe := buildReadinessProbe(workload, corev1.IPv4Protocol); probe.TCPSocket.Port.StrVal != "http" {
		t.Errorf("readiness probe = %+v, want it on the spec listener the kubelet reaches", probe)
	}

	// a config change is a new revision, and the same config the same one
	workload.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{Raw: []byte(`{"requests_per_second":25}`)}
	changed, _ := render(t, workload)
	again, _ := render(t, workload)
	if changed.Revision == on.Revision || again.Revision != changed.Revision || again.Config != changed.Config {
		t.Errorf("revisions %s, %s, %s: want a new one for the change, then the same", on.Revision, changed.Revision, again.Revision)
	}
}

// TestWorkloadPublisher_ServedRevisions reads, in parallel, what each live pod's readiness listener answers on revisionPath, and
// reports "" for a pod that serves no revision, answers in error, does not answer in time or has no address yet.
func TestWorkloadPublisher_ServedRevisions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.ServeConfigRevision = true
	rendered, renderErr, err := (&WorkloadPublisher{Client: proxyTestClientBuilder(scheme).Build(), Scheme: scheme}).Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}

	// each stands in for a pod's readiness listener
	answer := func(status int, body string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != revisionPath {
				writer.WriteHeader(http.StatusTeapot)
				return
			}
			writer.WriteHeader(status)
			if _, err := io.WriteString(writer, body); err != nil {
				t.Errorf("answer %s: %v", r.Host, err)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hanging.Close)
	listeners := map[string]*httptest.Server{
		"10.0.0.1": answer(http.StatusOK, rendered.Revision()),
		"10.0.0.2": answer(http.StatusOK, "older-revision"),
		"10.0.0.3": answer(http.StatusOK, ""),
		"10.0.0.5": answer(http.StatusServiceUnavailable, rendered.Revision()),
		"10.0.0.6": hanging,
		"10.0.0.7": hanging,
		"fd00::8":  answer(http.StatusOK, rendered.Revision()),
	}
	var dialled sync.Map
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		dialled.Store(host, port)
		listener, ok := listeners[host]
		if !ok {
			return nil, fmt.Errorf("dial %s: connection refused", address)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, listener.Listener.Addr().String())
	}

	pod := func(name, ip string) *corev1.Pod {
		pod := replicaSetPod(workload, name, nil)
		pod.Status.PodIP = ip
		return pod
	}
	terminating := pod("terminating", "10.0.0.1")
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	terminating.Finalizers = []string{"example.com/hold"}
	foreign := pod("foreign", "10.0.0.1")
	foreign.OwnerReferences[0].Name = "someone-else-5d8f7c9b6"
	cl := proxyTestClientBuilder(scheme).WithObjects(owner, terminating, foreign,
		pod("current", "10.0.0.1"), pod("older", "10.0.0.2"), pod("unrevised", "10.0.0.3"), pod("refusing", "10.0.0.4"),
		pod("failing", "10.0.0.5"), pod("hanging", "10.0.0.6"), pod("also-hanging", "10.0.0.7"), pod("ipv6", "fd00::8"), pod("pending", ""),
	).Build()
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme, dialPod: dial}

	started := time.Now()
	got, err := publisher.ServedRevisions(ctx, workload)
	if err != nil {
		t.Fatalf("served revisions: %v", err)
	}
	want := map[string]string{
		"current": rendered.Revision(), "ipv6": rendered.Revision(), "older": "older-revision",
		"unrevised": "", "refusing": "", "failing": "", "hanging": "", "also-hanging": "", "pending": "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("served revisions = %v, want %v", got, want)
	}
	// two pods that never answer cost one timeout, not two
	if elapsed := time.Since(started); elapsed >= 2*revisionTimeout {
		t.Errorf("served revisions took %s, want the pods read in parallel within %s each", elapsed, revisionTimeout)
	}
	port := strconv.Itoa(int(readinessPort(workload.Spec)))
	dialled.Range(func(host, got any) bool {
		if got != port {
			t.Errorf("dialled %s on port %s, want the readiness listener's %s", host, got, port)
		}
		return true
	})
	if _, ok := dialled.Load(""); ok {
		t.Error("dialled the pod without an address")
	}

	// a workload that does not serve its revision is the caller's mistake, found before any pod is listed
	unserved, _ := nonProxyWorkload()
	if revisions, err := (&WorkloadPublisher{}).ServedRevisions(ctx, unserved); err == nil {
		t.Errorf("served revisions without ServeConfigRevision = %v, want an error", revisions)
	}
	listFailed := errors.New("list failed")
	failing := &WorkloadPublisher{Client: proxyTestClientBuilder(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return listFailed
		},
	}).Build(), Scheme: scheme}
	if revisions, err := failing.ServedRevisions(ctx, workload); !errors.Is(err, listFailed) {
		t.Errorf("served revisions with a failed list = %v, %v, want the error", revisions, err)
	}
}

// TestWorkload_PromptAgain prompts again, repromptAfter its last prompt and up to maxConfigPrompts times, a pod that carries
// the current revision's prompt but serves another revision, when the workload serves its revision; and records when and how
// often each pod was prompted.
func TestWorkload_PromptAgain(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.PromptConfigDelivery, workload.ServeConfigRevision = true, true
	rendered, renderErr, err := (&WorkloadPublisher{Client: proxyTestClientBuilder(scheme).Build(), Scheme: scheme}).Render(ctx, workload)
	if renderErr != nil || err != nil {
		t.Fatalf("render: %v, %v", renderErr, err)
	}
	current := rendered.Revision()

	answering := func(revision string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
			if _, err := io.WriteString(writer, revision); err != nil {
				t.Errorf("answer %s: %v", r.Host, err)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}
	older, served := answering("older-revision"), answering(current)
	listeners := map[string]*httptest.Server{"10.0.0.1": older, "10.0.0.2": served, "10.0.0.3": older, "10.0.0.4": older, "10.0.0.5": older}
	var dialled sync.Map
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		dialled.Store(host, true)
		listener, ok := listeners[host]
		if !ok {
			return nil, fmt.Errorf("dial %s: connection refused", address)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, listener.Listener.Addr().String())
	}
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	prompted := func(ago time.Duration, prompts int) map[string]string {
		return map[string]string{
			configRevisionAnnotation: current,
			configPromptedAnnotation: start.Add(-ago).Format(time.RFC3339Nano),
			configPromptsAnnotation:  strconv.Itoa(prompts),
		}
	}
	pod := func(name, ip string, annotations map[string]string) *corev1.Pod {
		pod := replicaSetPod(workload, name, annotations)
		pod.Status.PodIP = ip
		return pod
	}
	builder, patched := podPatches(scheme, owner,
		pod("behind", "10.0.0.1", prompted(3*time.Second, 1)),
		pod("caught-up", "10.0.0.2", prompted(3*time.Second, 1)),
		pod("too-soon", "10.0.0.3", prompted(time.Second, 1)),
		pod("given-up", "10.0.0.4", prompted(3*time.Second, maxConfigPrompts)),
		pod("long-ago", "10.0.0.5", prompted(promptWindow, 1)),
		pod("silent", "10.0.0.6", prompted(3*time.Second, 1)),
		pod("unprompted", "10.0.0.7", nil),
		pod("stale", "10.0.0.8", map[string]string{configRevisionAnnotation: "previous"}),
	)
	cl := builder.Build()
	now := start
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme, dialPod: dial, now: func() time.Time { return now }}
	annotations := func(name string) map[string]string {
		t.Helper()
		pod := &corev1.Pod{}
		if err := cl.Get(ctx, types.NamespacedName{Namespace: workload.Namespace, Name: name}, pod); err != nil {
			t.Fatalf("get pod %s: %v", name, err)
		}
		return pod.Annotations
	}

	publishWorkload(t, publisher, workload)
	if got, want := patchedPods(patched), []string{"behind", "stale", "unprompted"}; !reflect.DeepEqual(got, want) {
		t.Errorf("prompted %v, want %v", got, want)
	}
	for _, name := range []string{"behind", "stale", "unprompted"} {
		wantPrompts := "1"
		if name == "behind" {
			wantPrompts = "2"
		}
		if got := annotations(name); got[configRevisionAnnotation] != current || got[configPromptsAnnotation] != wantPrompts ||
			got[configPromptedAnnotation] != start.Format(time.RFC3339Nano) {
			t.Errorf("pod %s annotations = %v, want revision %s prompted at %s, %s times", name, got, current, start, wantPrompts)
		}
	}
	// only the pods due for another prompt are asked what they serve
	var asked []string
	dialled.Range(func(host, _ any) bool {
		asked = append(asked, host.(string))
		return true
	})
	slices.Sort(asked)
	if want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.6"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}

	// the pod that stays behind is prompted at most every repromptAfter, and maxConfigPrompts times in all
	for _, step := range []struct {
		after  time.Duration
		prompt bool
	}{{time.Second, false}, {time.Second, true}, {repromptAfter, true}, {repromptAfter, false}, {time.Minute, false}} {
		now = now.Add(step.after)
		publishWorkload(t, publisher, workload)
		if got := patchedPods(patched); slices.Contains(got, "behind") != step.prompt {
			t.Errorf("%s on: prompted %v, want behind prompted %t", now.Sub(start), got, step.prompt)
		}
	}
	if got := annotations("behind")[configPromptsAnnotation]; got != strconv.Itoa(maxConfigPrompts) {
		t.Errorf("behind prompted %s times, want %d", got, maxConfigPrompts)
	}
}

// TestWorkload_PromptAgainNeedsTheRevision leaves prompt delivery as it was without ServeConfigRevision: one prompt a revision,
// the revision alone recorded, and no pod asked what it serves.
func TestWorkload_PromptAgainNeedsTheRevision(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := proxyTestScheme(t)
	workload, owner := nonProxyWorkload()
	workload.PromptConfigDelivery = true
	behind := replicaSetPod(workload, "behind", nil)
	behind.Status.PodIP = "10.0.0.1"
	fresh := replicaSetPod(workload, "fresh", nil)
	builder, patched := podPatches(scheme, owner, behind, fresh)
	cl := builder.Build()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	publisher := &WorkloadPublisher{Client: cl, APIReader: cl, Scheme: scheme, now: func() time.Time { return now },
		dialPod: func(context.Context, string, string) (net.Conn, error) {
			t.Error("asked a pod what it serves")
			return nil, errors.New("not asked")
		}}

	rendered := publishWorkload(t, publisher, workload)
	if got, want := patchedPods(patched), []string{"behind", "fresh"}; !reflect.DeepEqual(got, want) {
		t.Errorf("prompted %v, want %v", got, want)
	}
	pod := &corev1.Pod{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(behind), pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if want := map[string]string{configRevisionAnnotation: rendered.Revision()}; !reflect.DeepEqual(pod.Annotations, want) {
		t.Errorf("annotations = %v, want %v", pod.Annotations, want)
	}
	now = now.Add(repromptAfter)
	publishWorkload(t, publisher, workload)
	if got := patchedPods(patched); len(got) > 0 {
		t.Errorf("prompted %v again, want none", got)
	}
}

// TestServerNameProblem runs the cases the Praxis v0.8.0 source tests its server name rules with, file by file.
func TestServerNameProblem(t *testing.T) {
	t.Parallel()

	const (
		empty, tooLong, ipAddress = "must not be empty", "exceeds 253 characters", "must be a hostname, not an IP address"
		bare, misplaced, shallow  = "wildcard requires a domain suffix", "wildcard is only permitted as the complete leftmost label", "wildcard requires at least 3 labels (e.g. *.example.com)"
		emptyLabel, longLabel     = "label is empty", "label exceeds 63 characters"
		character, hyphen         = "contains invalid characters", "label must not start or end with a hyphen"
	)
	for _, tc := range []struct {
		name string
		want string // praxis's reason, empty when it accepts the name
	}{
		// crates/tls/src/sni_name.rs
		{name: "example.com"},
		{name: "*.example.com"},
		{name: "*.sub.example.com"},
		{name: "localhost"},
		{name: "", want: empty},
		{name: "192.168.1.1", want: ipAddress},
		{name: "::1", want: ipAddress},
		{name: "*", want: bare},
		{name: "a*.example.com", want: misplaced},
		{name: "foo.*.com", want: misplaced},
		{name: "*.*.com", want: misplaced},
		{name: "*.192.168.1.1", want: ipAddress},
		{name: "-example.com", want: hyphen},
		{name: "has_underscore.com", want: character},
		{name: strings.Repeat("a", 64) + ".example.com", want: longLabel},
		{name: strings.Repeat("a", 250) + ".example.com", want: tooLong},
		{name: "*." + strings.Repeat("a", 240) + ".example.com", want: tooLong},
		{name: "head*.tail.example", want: misplaced},
		{name: "first_second.example.com", want: character},
		// crates/tls/src/dns.rs, its labels inside names
		{name: "example.abc123.my-host.a"},
		{name: "api.us-east.example.com"},
		{name: strings.Repeat("a", 63) + ".example.com"},
		{name: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)},
		{name: "api..example.com", want: emptyLabel},
		{name: "example.com.", want: emptyLabel},
		{name: ".example.com", want: emptyLabel},
		{name: "-start.example.com", want: hyphen},
		{name: "example.end-", want: hyphen},
		{name: "has space.example.com", want: character},
		// crates/tls/src/config/certs.rs
		{name: "*.com", want: shallow},
		{name: "example-.com", want: hyphen},
		// crates/tls/src/sni_match.rs
		{name: "API.Example.COM"},
		// beyond the source's cases, as praxis -t v0.8.0 answers them: what parses as an address, and bytes outside ascii
		{name: "01.1.1.1"},
		{name: "256.1.1.1"},
		{name: "::ffff:1.2.3.4", want: ipAddress},
		{name: "fe80::1%eth0", want: character},
		{name: "ex\u00e4mple.com", want: character},
		{name: "*.a", want: shallow},
	} {
		if got := serverNameProblem(tc.name); got != tc.want {
			t.Errorf("serverNameProblem(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}
