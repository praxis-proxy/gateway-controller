package aigateway

import (
	"strings"
	"testing"
)

func TestResolveImage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  string
		want string
	}{
		{
			name: "unset env selects the compiled-in default",
			env:  "",
			want: DefaultImage,
		},
		{
			name: "env overrides the default",
			env:  "registry.example.com/praxis@sha256:abc",
			want: "registry.example.com/praxis@sha256:abc",
		},
		{
			name: "a tag-form override is taken as given",
			env:  "registry.example.com/praxis:dev",
			want: "registry.example.com/praxis:dev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ResolveImage(tt.env); got != tt.want {
				t.Errorf("ResolveImage(%q) = %q, want %q", tt.env, got, tt.want)
			}
		})
	}
}

// TestDefaultImageIsDigestPinned guards the property the doc comment claims:
// a tag here would let the runtime move underneath a controller release.
func TestDefaultImageIsDigestPinned(t *testing.T) {
	t.Parallel()

	const digestSeparator = "@sha256:"
	if !strings.Contains(DefaultImage, digestSeparator) {
		t.Errorf("DefaultImage = %q, want a %s digest pin", DefaultImage, digestSeparator)
	}
}
