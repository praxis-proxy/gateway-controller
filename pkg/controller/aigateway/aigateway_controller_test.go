package aigateway

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestIsTenantReady(t *testing.T) {
	tests := []struct {
		name     string
		tenant   *aigatewayv1alpha1.Tenant
		expected bool
	}{
		{
			name:     "tenant with no conditions",
			tenant:   &aigatewayv1alpha1.Tenant{},
			expected: false,
		},
		{
			name: "tenant with Ready=True",
			tenant: &aigatewayv1alpha1.Tenant{
				Status: aigatewayv1alpha1.TenantStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionTrue},
					},
				},
			},
			expected: true,
		},
		{
			name: "tenant with Ready=False",
			tenant: &aigatewayv1alpha1.Tenant{
				Status: aigatewayv1alpha1.TenantStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isTenantReady(tt.tenant)
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestIsProxyReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		proxy    *praxisv1alpha1.Proxy
		expected bool
	}{
		{
			name:     "proxy with no conditions",
			proxy:    &praxisv1alpha1.Proxy{},
			expected: false,
		},
		{
			name: "proxy with Ready=True for the current generation",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "ResolvedRefs", Status: metav1.ConditionTrue, ObservedGeneration: 3},
						{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 3},
					},
				},
			},
			expected: true,
		},
		{
			// The Proxy controller stops before publishing on an unresolved
			// reference and leaves Ready as it found it, so a Proxy that was
			// serving still reports Ready=True for the current generation.
			name: "proxy with Ready=True but references unresolved",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "ResolvedRefs", Status: metav1.ConditionFalse, ObservedGeneration: 3, Reason: "UnresolvedRefs"},
						{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 3},
					},
				},
			},
			expected: false,
		},
		{
			name: "proxy with Ready=True and references resolved for an earlier generation",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 4},
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "ResolvedRefs", Status: metav1.ConditionTrue, ObservedGeneration: 3},
						{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 4},
					},
				},
			},
			expected: false,
		},
		{
			name: "proxy with Ready=True and no ResolvedRefs condition",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 3},
					},
				},
			},
			expected: false,
		},
		{
			name: "proxy with Ready=True from an earlier generation",
			proxy: &praxisv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 4},
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 3},
					},
				},
			},
			expected: false,
		},
		{
			name: "proxy with Ready=False",
			proxy: &praxisv1alpha1.Proxy{
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoReadyReplicas"},
					},
				},
			},
			expected: false,
		},
		{
			name: "proxy with Ready=Unknown",
			proxy: &praxisv1alpha1.Proxy{
				Status: praxisv1alpha1.ProxyStatus{
					Conditions: []metav1.Condition{
						{Type: "Ready", Status: metav1.ConditionUnknown},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isProxyReady(tt.proxy); got != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, got)
			}
		})
	}
}
