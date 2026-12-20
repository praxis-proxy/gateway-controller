package llmd

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"text/template"
	"time"

	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/k8s"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/support/vind"
	"github.com/praxis-proxy/e2e-framework/third_party/kustomize"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var (
	clusterName = envconf.RandomName("llmd-e2e", 28)
	vindCluster = vind.NewCluster(clusterName)
)

const (
	fixtureNamespace = "llmd-e2e"
	stableProxyName  = "llmd-stable-proxy"
	managerNamespace = "gateway-controller-system"
	managerName      = "gateway-controller-controller-manager"
	managerImage     = "gateway-controller:dev"
	managerTimeout   = 2 * time.Minute
)

type gatewayURLKey struct{}

//go:embed fixtures/*.yaml.tmpl
var fixtureTemplates embed.FS

var manifests = template.Must(template.New("fixtures").Option("missingkey=error").
	ParseFS(fixtureTemplates, "fixtures/*.yaml.tmpl"))

//go:embed fixtures/prefix-picker.yaml
var prefixPicker string

//go:embed fixtures/request_log.py
var workerLogger string

func renderFixture(name string, values map[string]string) ([]byte, error) {
	var rendered bytes.Buffer
	if err := manifests.ExecuteTemplate(&rendered, name, values); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return rendered.Bytes(), nil
}

func installManager(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	manifest, err := kustomize.Build("../../config/default")
	if err != nil {
		return ctx, err
	}
	r := cfg.Client().Resources()
	apply := decoder.ApplyHandler(r, func(options *metav1.PatchOptions) {
		options.FieldManager = "llmd-e2e"
	})
	setManagerImage := decoder.MutateOption(func(obj k8s.Object) error {
		if deployment, ok := obj.(*appsv1.Deployment); ok && deployment.Name == managerName {
			for i := range deployment.Spec.Template.Spec.Containers {
				container := &deployment.Spec.Template.Spec.Containers[i]
				if container.Name == "manager" {
					container.Image = managerImage
					container.ImagePullPolicy = corev1.PullIfNotPresent
					return nil
				}
			}
			return fmt.Errorf("manager container not found in rendered deployment %s", managerName)
		}
		return nil
	})
	if err := decoder.DecodeEach(ctx, bytes.NewReader(manifest), apply, setManagerImage); err != nil {
		return ctx, fmt.Errorf("apply gateway controller manifests: %w", err)
	}
	return ctx, wait.For(conditions.New(r).DeploymentAvailable(managerName, managerNamespace),
		wait.WithContext(ctx), wait.WithTimeout(managerTimeout), wait.WithInterval(time.Second), wait.WithImmediate())
}

func installRoutingFixture(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	r := cfg.Client().Resources(fixtureNamespace)
	apply := decoder.ApplyHandler(r, func(options *metav1.PatchOptions) { options.FieldManager = "llmd-e2e" })
	ready := conditions.New(r)
	if err := installModel(ctx, r, apply); err != nil {
		return ctx, err
	}
	if err := installPickerProxy(ctx, apply, stableProxyName, modelService, "LoadBalancer"); err != nil {
		return ctx, err
	}

	for _, name := range []string{pickerDeployment, stableProxyName, workerDeployment} {
		if err := wait.For(ready.DeploymentAvailable(name, fixtureNamespace),
			wait.WithContext(ctx), wait.WithTimeout(12*time.Minute), wait.WithInterval(time.Second), wait.WithImmediate()); err != nil {
			return ctx, fmt.Errorf("wait for %s Deployment to be available: %w", name, err)
		}
	}

	if err := waitForProxyReady(ctx, ready, stableProxyName); err != nil {
		return ctx, err
	}
	return ctx, wait.For(ready.ResourceListMatchN(&discoveryv1.EndpointSliceList{}, 1, func(obj k8s.Object) bool {
		for _, endpoint := range obj.(*discoveryv1.EndpointSlice).Endpoints {
			if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready && len(endpoint.Addresses) != 0 {
				return true
			}
		}
		return false
	}, resources.WithLabelSelector(discoveryv1.LabelServiceName+"="+stableProxyName)),
		wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
}

func waitForProxyReady(ctx context.Context, ready *conditions.Condition, name string) error {
	proxy := &unstructured.Unstructured{}
	proxy.SetAPIVersion("praxis.io/v1alpha1")
	proxy.SetKind("Proxy")
	proxy.SetName(name)
	proxy.SetNamespace(fixtureNamespace)
	if err := wait.For(ready.ResourceMatch(proxy, func(k8s.Object) bool {
		return hasTrueCondition(proxy, "Ready", "DeploymentReady")
	}), wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate()); err != nil {
		return fmt.Errorf("wait for Proxy %s Ready with reason DeploymentReady: %w", name, err)
	}
	return nil
}

func praxisImage() string {
	if image := os.Getenv("LLMD_PRAXIS_IMAGE"); image != "" {
		return image
	}
	return "praxis-ai:llmd-e2e"
}

func installPickerProxy(ctx context.Context, apply decoder.HandlerFunc, name, model, serviceType string) error {
	proxyYAML, err := renderFixture("proxy.yaml.tmpl", map[string]string{
		"Image": praxisImage(), "Name": name, "ServiceType": serviceType,
		"PickerURL": fmt.Sprintf("http://%s-epp.%s.svc.cluster.local:9002", model, fixtureNamespace),
	})
	if err != nil {
		return err
	}
	if err := decoder.DecodeEach(ctx, bytes.NewReader(proxyYAML), apply); err != nil {
		return fmt.Errorf("apply %s Proxy: %w", name, err)
	}
	return nil
}

func waitForGatewayLoadBalancer(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	url, err := waitForPraxisListener(ctx, cfg, stableProxyName, "inference")
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, gatewayURLKey{}, url), nil
}

func waitForPraxisListener(ctx context.Context, cfg *envconf.Config, name, listener string) (string, error) {
	r := cfg.Client().Resources()
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fixtureNamespace}}
	var address string
	err := wait.For(conditions.New(r).ResourceMatch(service, func(k8s.Object) bool {
		if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
			return false
		}
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			ip, err := netip.ParseAddr(ingress.IP)
			if err != nil {
				continue
			}
			for _, port := range service.Spec.Ports {
				if port.Name == listener {
					address = net.JoinHostPort(ip.String(), strconv.Itoa(int(port.Port)))
					return true
				}
			}
		}
		return false
	}), wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil {
		return "", fmt.Errorf("wait for Praxis LoadBalancer %s/%s: %w", name, listener, err)
	}
	// Vind's HAProxy can accept TCP before its NodePort backend becomes healthy.
	url := "http://" + address
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	var lastRequestErr error
	err = wait.For(func(ctx context.Context) (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		lastRequestErr = err
		if err != nil {
			return false, nil
		}
		// Any HTTP response shows that the connection reached Praxis. The
		// routing test makes the actual inference and verifies its response.
		return true, response.Body.Close()
	}, wait.WithContext(ctx), wait.WithTimeout(30*time.Second), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil {
		return "", fmt.Errorf("reach Praxis LoadBalancer %s from the test host: %w (last request: %v)", address, err, lastRequestErr)
	}
	return url, nil
}

func hasTrueCondition(obj *unstructured.Unstructured, conditionType, reason string) bool {
	status, _, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil {
		return false
	}
	for _, entry := range status {
		condition, ok := entry.(map[string]any)
		if ok && condition["type"] == conditionType && condition["status"] == "True" &&
			(reason == "" || condition["reason"] == reason) {
			return true
		}
	}
	return false
}
