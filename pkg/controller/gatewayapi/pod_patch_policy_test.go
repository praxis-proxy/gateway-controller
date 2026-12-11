package gatewayapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// policyPrompts returns the annotations the install's admission policy lets
// the manager change on a pod: its prompts variable, a list of strings.
func policyPrompts(t *testing.T) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "rbac", "gatewayapi", "pod_patch_policy.yaml"))
	if err != nil {
		t.Fatalf("read the pod patch policy: %v", err)
	}
	decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), len(data))
	for {
		policy := &unstructured.Unstructured{}
		if err := decoder.Decode(&policy.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("read the pod patch policy: %v", err)
		}
		if policy.GetKind() != "ValidatingAdmissionPolicy" {
			continue
		}
		variables, _, err := unstructured.NestedSlice(policy.Object, "spec", "variables")
		if err != nil {
			t.Fatalf("read the pod patch policy's variables: %v", err)
		}
		for _, variable := range variables {
			fields, _ := variable.(map[string]any)
			if fields["name"] != "prompts" {
				continue
			}
			// a cel list of single-quoted strings reads as json once quoted
			expression, _ := fields["expression"].(string)
			var prompts []string
			if err := json.Unmarshal([]byte(strings.ReplaceAll(expression, "'", `"`)), &prompts); err != nil {
				t.Fatalf("prompts = %s, want a list of quoted annotation names: %v", expression, err)
			}
			return prompts
		}
	}
	t.Fatal("the pod patch policy has no prompts variable")
	return nil
}

// the policy names the annotations it allows rather than reading them from
// the publisher, so this checks a real prompt against it: every annotation a
// prompt writes, and nothing else, is in its list
func TestPodPatchPolicyAllowsWhatAPromptWrites(t *testing.T) {
	t.Parallel()

	var patches [][]byte
	c := workloadClient(t, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				patches = append(patches, data)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, testGateway(), livePod())
	mustReconcileGateway(t, c, &translation{})

	if len(patches) != 1 {
		t.Fatalf("sent %d pod patches, want the one prompt", len(patches))
	}
	var prompt map[string]map[string]map[string]any
	if err := json.Unmarshal(patches[0], &prompt); err != nil {
		t.Fatalf("read the prompt %s: %v", patches[0], err)
	}
	if len(prompt) != 1 || len(prompt["metadata"]) != 1 || prompt["metadata"]["annotations"] == nil {
		t.Fatalf("prompt = %s, want a change to annotations alone", patches[0])
	}
	written := slices.Sorted(maps.Keys(prompt["metadata"]["annotations"]))
	if allowed := slices.Sorted(slices.Values(policyPrompts(t))); !slices.Equal(written, allowed) {
		t.Errorf("a prompt writes %v, and the pod patch policy allows %v: make them the same", written, allowed)
	}
}
