package gatewayapi

import (
	"slices"
	"testing"

	"sigs.k8s.io/gateway-api/pkg/features"
)

// status.supportedFeatures is a list map keyed by name: ascending by name,
// no repeats, at most 64 entries.
func TestSupportedFeaturesFitTheStatusField(t *testing.T) {
	t.Parallel()

	got := SupportedFeatures()
	if len(got) == 0 {
		t.Fatal("no supported features")
	}
	if len(got) > 64 {
		t.Errorf("%d supported features, the status field holds 64", len(got))
	}
	if !slices.IsSorted(got) {
		t.Errorf("supported features are not ascending by name: %v", got)
	}

	seen := map[features.FeatureName]bool{}
	for _, name := range got {
		if seen[name] {
			t.Errorf("supported feature %q is listed twice", name)
		}
		seen[name] = true

		if features.GetFeature(name).Name != name {
			t.Errorf("supported feature %q is not one the gateway-api module defines", name)
		}
	}
}

// the layer puts a gateway's infrastructure labels and annotations on what it
// runs and refuses its parametersRef, which is what the suite's tests of the
// feature check
func TestSupportedFeaturesClaimGatewayInfrastructure(t *testing.T) {
	t.Parallel()

	if got := SupportedFeatures(); !slices.Contains(got, features.SupportGatewayInfrastructure) {
		t.Errorf("supported features = %v, want %s among them", got, features.SupportGatewayInfrastructure)
	}
}

func TestSupportedFeaturesReturnsACopy(t *testing.T) {
	t.Parallel()

	want := SupportedFeatures()

	got := SupportedFeatures()
	got[0] = "Changed"

	if again := SupportedFeatures(); !slices.Equal(again, want) {
		t.Errorf("supported features = %v after a caller changed its copy, want %v", again, want)
	}
}
