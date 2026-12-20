// Package utils provides shared test utilities for the integration and e2e
// suites.
package utils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
)

// findRepoRoot walks up the directory tree from the working directory to find
// the repository root (directory containing go.mod). go test sets the working
// directory to the package under test, so this holds wherever the suite is run
// from. It starts from the working directory rather than runtime.Caller because
// the latter reports a compile-time path that -trimpath rewrites to one that
// does not exist on disk.
func findRepoRoot() (string, error) {
	start, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}

	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod in %s or any parent", start)
		}
		dir = parent
	}
}

// CRDDirectoryPaths locates the generated CRDs relative to the repository root.
// It fails the test rather than returning a relative path, which envtest would
// otherwise report as a missing CRD directory without naming the cause.
func CRDDirectoryPaths(tb testing.TB) []string {
	tb.Helper()

	project, gatewayAPI := crdDirectories(tb)
	return []string{project, gatewayAPI}
}

// crdDirectories locates the project's generated CRDs and the Gateway API CRDs.
func crdDirectories(tb testing.TB) (project, gatewayAPI string) {
	tb.Helper()

	repoRoot, err := findRepoRoot()
	if err != nil {
		tb.Fatalf("locate repository root: %v", err)
	}

	return filepath.Join(repoRoot, "config", "crd", "bases"), gatewayAPICRDDirectory(tb, repoRoot)
}

// gatewayAPICRDDirectory locates the standard channel crds inside the
// gateway-api module, so the suite installs the version go.mod builds against.
func gatewayAPICRDDirectory(tb testing.TB, repoRoot string) string {
	tb.Helper()

	cmd := exec.CommandContext(tb.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		tb.Fatalf("locate the gateway-api module: %v", err)
	}

	// go list prints no directory for a module it has not downloaded
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		tb.Fatal("the gateway-api module is not in the module cache: run go mod download")
	}

	return filepath.Join(dir, "config", "crd", "standard")
}

// Kustomize renders the kustomization at path, relative to the repository
// root, with the kustomize binary in KUSTOMIZE, or the one the Makefile
// installs.
func Kustomize(ctx context.Context, path string) ([]*unstructured.Unstructured, error) {
	root, err := findRepoRoot()
	if err != nil {
		return nil, err
	}
	binary := os.Getenv("KUSTOMIZE")
	if binary == "" {
		binary = filepath.Join(root, "bin", "kustomize")
	}
	dir := filepath.Join(root, path)
	cmd := exec.CommandContext(ctx, binary, "build", dir) //nolint:gosec // the Makefile's own kustomize
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kustomize build %s (make kustomize installs it): %w: %s", path, err, stderr.String())
	}

	var objects []*unstructured.Unstructured
	decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), len(out))
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				return objects, nil
			}
			return nil, fmt.Errorf("read what kustomize rendered of %s: %w", path, err)
		}
		if len(obj.Object) > 0 {
			objects = append(objects, obj)
		}
	}
}

// NewScheme returns a scheme with the Kubernetes built-ins, both project API
// groups and the Gateway API types registered.
func NewScheme(tb testing.TB) *k8sruntime.Scheme {
	tb.Helper()

	scheme := k8sruntime.NewScheme()
	for _, add := range []func(*k8sruntime.Scheme) error{
		clientgoscheme.AddToScheme,
		praxisv1alpha1.AddToScheme,
		aigatewayv1alpha1.AddToScheme,
		gatewayapi.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			tb.Fatalf("build scheme: %v", err)
		}
	}

	return scheme
}

// StartEnvtest brings up a control plane with the project and Gateway API CRDs
// installed and returns a client backed by the project scheme. The environment
// is stopped when the test finishes.
func StartEnvtest(tb testing.TB) (client.Client, *rest.Config) {
	tb.Helper()

	return startEnvtest(tb, CRDDirectoryPaths(tb))
}

// StartEnvtestWithoutGatewayAPI is StartEnvtest for a control plane that does
// not serve Gateway API until the test installs the CRDs in the directory it
// returns.
func StartEnvtestWithoutGatewayAPI(tb testing.TB) (client.Client, *rest.Config, string) {
	tb.Helper()

	project, gatewayAPI := crdDirectories(tb)
	c, cfg := startEnvtest(tb, []string{project})
	return c, cfg, gatewayAPI
}

func startEnvtest(tb testing.TB, crdPaths []string) (client.Client, *rest.Config) {
	tb.Helper()

	env := &envtest.Environment{
		CRDDirectoryPaths:     crdPaths,
		ErrorIfCRDPathMissing: true,
	}

	// Registered before Start, because Start brings the control plane up and
	// then installs the CRDs: a failure in that second phase returns an error
	// with etcd and the apiserver still running.
	tb.Cleanup(func() {
		if err := env.Stop(); err != nil {
			tb.Errorf("stop envtest: %v", err)
		}
	})

	cfg, err := env.Start()
	if err != nil {
		tb.Fatalf("start envtest: %v", err)
	}

	c, err := client.New(cfg, client.Options{Scheme: NewScheme(tb)})
	if err != nil {
		tb.Fatalf("new client: %v", err)
	}

	return c, cfg
}
