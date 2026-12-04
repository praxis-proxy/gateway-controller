package controller

import (
	"testing"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestComputeRevision(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		inputA    []any
		inputB    []any
		wantEqual bool
	}{
		{
			name:      "deterministic: same input produces same output",
			inputA:    []any{"hello"},
			inputB:    []any{"hello"},
			wantEqual: true,
		},
		{
			name:      "unique: different inputs produce different outputs",
			inputA:    []any{"hello"},
			inputB:    []any{"world"},
			wantEqual: false,
		},
		{
			name:      "order-sensitive: swapped inputs produce different outputs",
			inputA:    []any{"a", "b"},
			inputB:    []any{"b", "a"},
			wantEqual: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			revA, err := computeRevision(tt.inputA...)
			if err != nil {
				t.Fatalf("unexpected error for inputA: %v", err)
			}

			revB, err := computeRevision(tt.inputB...)
			if err != nil {
				t.Fatalf("unexpected error for inputB: %v", err)
			}

			if tt.wantEqual && revA != revB {
				t.Errorf("expected equal revisions, got %q and %q", revA, revB)
			}
			if !tt.wantEqual && revA == revB {
				t.Errorf("expected different revisions, both are %q", revA)
			}
		})
	}
}

func TestIsPolicyRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  *praxisv1alpha1.PraxisFilterReference
		want bool
	}{
		{
			name: "nil ref returns false",
			ref:  nil,
			want: false,
		},
		{
			name: "correct group and kind returns true",
			ref: &praxisv1alpha1.PraxisFilterReference{
				Group: praxisv1alpha1.PraxisGroup,
				Kind:  praxisv1alpha1.PolicyKind,
				Name:  "test",
			},
			want: true,
		},
		{
			name: "wrong group returns false",
			ref: &praxisv1alpha1.PraxisFilterReference{
				Group: "wrong.io",
				Kind:  praxisv1alpha1.PolicyKind,
				Name:  "test",
			},
			want: false,
		},
		{
			name: "wrong kind returns false",
			ref: &praxisv1alpha1.PraxisFilterReference{
				Group: praxisv1alpha1.PraxisGroup,
				Kind:  "Filter",
				Name:  "test",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isPolicyRef(tt.ref); got != tt.want {
				t.Errorf("isPolicyRef() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRefNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ref       *praxisv1alpha1.PraxisFilterReference
		defaultNS string
		want      string
	}{
		{
			name: "explicit namespace is returned",
			ref: &praxisv1alpha1.PraxisFilterReference{
				Namespace: "custom-ns",
			},
			defaultNS: "default",
			want:      "custom-ns",
		},
		{
			name:      "empty namespace falls back to default",
			ref:       &praxisv1alpha1.PraxisFilterReference{},
			defaultNS: "default",
			want:      "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := refNamespace(tt.ref, tt.defaultNS); got != tt.want {
				t.Errorf("refNamespace() = %q, want %q", got, tt.want)
			}
		})
	}
}
