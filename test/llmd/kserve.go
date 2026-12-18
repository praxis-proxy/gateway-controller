package llmd

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/praxis-proxy/e2e-framework/klient/decoder"
	"github.com/praxis-proxy/e2e-framework/klient/k8s"
	"github.com/praxis-proxy/e2e-framework/klient/k8s/resources"
	"github.com/praxis-proxy/e2e-framework/klient/wait"
	"github.com/praxis-proxy/e2e-framework/klient/wait/conditions"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"
)

const (
	kserveRelease    = "v0.20.0"
	modelService     = "llmd"
	workerCount      = 2
	workerDeployment = modelService + "-kserve"
	pickerDeployment = modelService + "-kserve-router-scheduler"
	pickerService    = "llmd-epp"
	workerSelector   = "app.kubernetes.io/name=llmd,kserve.io/component=workload"
	pickerSelector   = "app.kubernetes.io/name=llmd,app.kubernetes.io/component=llminferenceservice-router-scheduler"
)

//go:embed fixtures/worker-pod.yaml
var workerPod string

//go:embed fixtures/kserve-presets.yaml
var kservePresets string

func installKServe(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
	ctxInstall, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	r := cfg.Client().Resources()
	apply := decoder.ApplyHandler(r, func(opts *metav1.PatchOptions) {
		opts.FieldManager = "llmd-e2e"
	})
	for _, manifest := range []string{
		"https://github.com/cert-manager/cert-manager/releases/download/v1.17.0/cert-manager.yaml",
		"https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.5.1/standard-install.yaml",
		"https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/v1.5.0/v1-manifests.yaml",
	} {
		if err := decoder.DecodeURL(ctxInstall, manifest, apply); err != nil {
			return ctx, fmt.Errorf("install KServe prerequisite %s: %w", manifest, err)
		}
	}
	ready := conditions.New(r)
	for _, name := range []string{"cert-manager", "cert-manager-cainjector", "cert-manager-webhook"} {
		if err := wait.For(ready.DeploymentAvailable(name, "cert-manager"),
			wait.WithContext(ctxInstall), wait.WithTimeout(3*time.Minute), wait.WithInterval(time.Second)); err != nil {
			return ctx, fmt.Errorf("wait for %s: %w", name, err)
		}
	}
	if err := r.Create(ctxInstall, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kserve"}}); err != nil {
		return ctx, err
	}
	for _, chart := range []string{"kserve-llmisvc-crd", "kserve-llmisvc-resources"} {
		asset := fmt.Sprintf("https://github.com/kserve/kserve/releases/download/%s/helm-chart-%s-%s.tgz", kserveRelease, chart, kserveRelease)
		cmd := exec.CommandContext(ctxInstall, "helm", "template", chart, asset, "--namespace", "kserve")
		if chart == "kserve-llmisvc-resources" {
			cmd.Args = append(cmd.Args, "--set", "kserve.llmisvc.createGIECRDs=false")
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		rendered, err := cmd.Output()
		if err != nil {
			return ctx, fmt.Errorf("render %s: %w: %s", chart, err, stderr.String())
		}
		if err := decoder.DecodeEach(ctxInstall, bytes.NewReader(rendered), apply); err != nil {
			return ctx, fmt.Errorf("apply %s: %w", chart, err)
		}
	}
	if err := wait.For(ready.DeploymentAvailable("llmisvc-controller-manager", "kserve"),
		wait.WithContext(ctxInstall), wait.WithTimeout(4*time.Minute), wait.WithInterval(time.Second)); err != nil {
		return ctx, fmt.Errorf("wait for KServe LLMInferenceService controller: %w", err)
	}
	if err := applyKServeResource(ctxInstall, kservePresets, apply); err != nil {
		return ctx, fmt.Errorf("install KServe fixture presets: %w", err)
	}
	return ctx, nil
}

// Deployment availability can precede webhook Service reachability and CA
// injection. Retry transient admission errors, but surface invalid specs at once.
func applyKServeResource(ctx context.Context, manifest string, apply decoder.HandlerFunc) error {
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = decoder.DecodeEach(ctx, strings.NewReader(manifest), apply)
		if apierrors.IsInternalError(lastErr) || apierrors.IsServiceUnavailable(lastErr) {
			return false, nil
		}
		return lastErr == nil, lastErr
	}, wait.WithContext(ctx), wait.WithTimeout(time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
	if err != nil && lastErr != nil {
		return lastErr
	}
	return err
}

func llmService(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("serving.kserve.io/v1alpha2")
	obj.SetKind("LLMInferenceService")
	obj.SetName(name)
	obj.SetNamespace(fixtureNamespace)
	return obj
}

func installModel(ctx context.Context, r *resources.Resources, apply decoder.HandlerFunc) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "worker-ingress", Namespace: fixtureNamespace}, Data: map[string]string{"request_log.py": workerLogger}}
	if err := r.Create(ctx, cm); err != nil {
		return err
	}
	if err := applyModel(ctx, apply, modelService, workerCount); err != nil {
		return err
	}
	return waitForModelChildren(ctx, r, modelService)
}

func waitForModelChildren(ctx context.Context, r *resources.Resources, name string) error {
	svc := llmService(name)
	if err := r.Get(ctx, name, fixtureNamespace, svc); err != nil {
		return err
	}
	pool := &unstructured.Unstructured{}
	pool.SetAPIVersion("inference.networking.k8s.io/v1")
	pool.SetKind("InferencePool")
	for _, child := range []struct {
		name string
		obj  k8s.Object
	}{
		{name + "-kserve", &appsv1.Deployment{}},
		{name + "-kserve-router-scheduler", &appsv1.Deployment{}},
		{name + "-epp", &corev1.Service{}},
		{name + "-inference-pool", pool},
	} {
		err := wait.For(func(ctx context.Context) (bool, error) {
			if err := r.Get(ctx, child.name, fixtureNamespace, child.obj); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			if !metav1.IsControlledBy(child.obj, svc) {
				return false, fmt.Errorf("expected controller owner UID %s", svc.GetUID())
			}
			return true, nil
		}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(time.Second), wait.WithImmediate())
		if err != nil {
			return fmt.Errorf("wait for KServe-owned %s: %w", child.name, err)
		}
	}
	return nil
}

func applyModel(ctx context.Context, apply decoder.HandlerFunc, name string, replicas int) error {
	indent := func(source, padding string) string {
		return padding + strings.ReplaceAll(strings.TrimSuffix(source, "\n"), "\n", "\n"+padding)
	}
	manifest, err := renderFixture("llminferenceservice.yaml.tmpl", map[string]string{
		"Name": name, "Replicas": strconv.Itoa(replicas),
		"WorkerPod":    indent(workerPod, "    "),
		"PickerConfig": indent(prefixPicker, "          "),
	})
	if err != nil {
		return err
	}
	if err := applyKServeResource(ctx, string(manifest), apply); err != nil {
		return fmt.Errorf("apply LLMInferenceService %s: %w", name, err)
	}
	return nil
}

func stopPicker(t *testing.T, ctx context.Context, r *resources.Resources) func(context.Context) {
	t.Helper()
	g := NewWithT(t)
	var deployment appsv1.Deployment
	g.Expect(r.Get(ctx, pickerDeployment, fixtureNamespace, &deployment)).To(Succeed())
	original := *deployment.Spec.Replicas
	scale := func(ctx context.Context, replicas int32) {
		payload, err := json.Marshal(map[string]any{"spec": map[string]int32{"replicas": replicas}})
		g.Expect(err).NotTo(HaveOccurred())
		// The response is a Scale, not a Deployment. Keep the patch target
		// separate from the object used to read the original replica count.
		target := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: pickerDeployment, Namespace: fixtureNamespace}}
		g.Expect(r.PatchSubresource(ctx, target, "scale", k8s.Patch{
			PatchType: types.MergePatchType,
			Data:      payload,
		})).To(Succeed(), "scale KServe-managed picker to %d replicas", replicas)
	}
	restored := false
	restore := func(ctx context.Context) {
		if !restored {
			scale(ctx, original)
			restored = true
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		restore(ctx)
	})
	// With scheduler.replicas omitted, KServe preserves /scale changes.
	// Its admission webhook rejects an explicit scheduler.replicas of zero.
	scale(ctx, 0)
	return restore
}

func scaleModel(t *testing.T, ctx context.Context, r *resources.Resources, path ...string) func(context.Context) {
	t.Helper()
	return setModelField(t, ctx, r, int64(0), path...)
}

func setModelField(t *testing.T, ctx context.Context, r *resources.Resources, value any, path ...string) func(context.Context) {
	t.Helper()
	g := NewWithT(t)
	fields := append([]string{"spec"}, path...)
	svc := llmService(modelService)
	g.Expect(r.Get(ctx, modelService, fixtureNamespace, svc)).To(Succeed())
	original, found, err := unstructured.NestedFieldCopy(svc.Object, fields...)
	g.Expect(err).NotTo(HaveOccurred())

	update := func(ctx context.Context, value any, present bool) {
		t.Helper()
		g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := llmService(modelService)
			if err := r.Get(ctx, modelService, fixtureNamespace, current); err != nil {
				return err
			}
			if present {
				if err := unstructured.SetNestedField(current.Object, value, fields...); err != nil {
					return err
				}
			} else {
				unstructured.RemoveNestedField(current.Object, fields...)
			}
			return r.Update(ctx, current)
		})).To(Succeed(), "update LLMInferenceService field %v", fields)
	}

	restored := false
	restore := func(ctx context.Context) {
		if !restored {
			update(ctx, original, found)
			restored = true
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		restore(ctx)
	})
	update(ctx, value, true)
	return restore
}

func configurePicker(t *testing.T, ctx context.Context, r *resources.Resources, config string) {
	t.Helper()
	g := NewWithT(t)
	var desired map[string]any
	g.Expect(yaml.Unmarshal([]byte(config), &desired)).To(Succeed())
	// Decode through Unstructured to use Kubernetes's JSON number types.
	data, err := json.Marshal(desired)
	g.Expect(err).NotTo(HaveOccurred())
	var inline unstructured.Unstructured
	g.Expect(inline.UnmarshalJSON(data)).To(Succeed())

	// setModelField registers restoration after this, so it runs first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		waitForPickerConfig(t, ctx, r, prefixPicker)
	})
	setModelField(t, ctx, r, inline.Object, "router", "scheduler", "config", "inline")
	waitForPickerConfig(t, ctx, r, config)
}

func waitForPickerConfig(t *testing.T, ctx context.Context, r *resources.Resources, config string) {
	t.Helper()
	g := NewWithT(t)
	expected, err := yaml.YAMLToJSON([]byte(config))
	g.Expect(err).NotTo(HaveOccurred())
	// Wait for the new configuration to serve, not merely for the
	// Deployment to report Available while its old pod is terminating.
	g.Eventually(func(g Gomega) {
		var pods corev1.PodList
		g.Expect(r.List(ctx, &pods, resources.WithLabelSelector(pickerSelector))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(1))
		pod := pods.Items[0]
		g.Expect(pod.DeletionTimestamp).To(BeNil())
		g.Expect(pod.Status.Conditions).To(ContainElement(And(
			HaveField("Type", corev1.PodReady), HaveField("Status", corev1.ConditionTrue),
		)))
		args := pod.Spec.Containers[0].Args
		index := slices.Index(args, "--config-text")
		g.Expect(index).To(BeNumerically(">=", 0))
		g.Expect(len(args)).To(BeNumerically(">", index+1))
		actual, err := yaml.YAMLToJSON([]byte(args[index+1]))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(bytes.TrimSpace(actual)).To(MatchJSON(expected))
	}).WithContext(ctx).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
}
