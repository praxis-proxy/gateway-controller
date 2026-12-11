package praxis

import (
	"encoding/json"
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
)

// TestReconcileProxy_PublishesWhatUpstreamPublishes holds what a Proxy publishes to what upstream publishes for the same
// fixtures: parityGolden is TestWriteParityGolden's output on upstream at 56484b8. Another startup revision or pod template would
// roll every Proxy on upgrade.
func TestReconcileProxy_PublishesWhatUpstreamPublishes(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(parityGolden)
	if err != nil {
		t.Fatalf("read what upstream publishes: %v", err)
	}
	var upstream map[string]parityResult
	if err := json.Unmarshal(raw, &upstream); err != nil {
		t.Fatalf("decode what upstream publishes: %v", err)
	}
	fixtures := parityFixtures()
	if len(upstream) != len(fixtures) {
		t.Fatalf("upstream published %d fixtures, want the %d here", len(upstream), len(fixtures))
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			want, ok := upstream[fixture.name]
			if !ok {
				t.Fatalf("upstream published nothing for %s", fixture.name)
			}
			got := parityPublish(t, fixture)
			if got.StartupRevision != want.StartupRevision {
				t.Errorf("startup revision = %s, want upstream's %s", got.StartupRevision, want.StartupRevision)
			}
			if got.DesiredRevision != want.DesiredRevision {
				t.Errorf("desired revision = %s, want upstream's %s", got.DesiredRevision, want.DesiredRevision)
			}
			if !equality.Semantic.DeepEqual(got.Template, want.Template) {
				gotJSON, err := json.Marshal(got.Template)
				if err != nil {
					t.Fatalf("marshal the pod template: %v", err)
				}
				wantJSON, err := json.Marshal(want.Template)
				if err != nil {
					t.Fatalf("marshal upstream's pod template: %v", err)
				}
				t.Errorf("pod template\n%s\nwant upstream's\n%s", gotJSON, wantJSON)
			}
		})
	}
}
