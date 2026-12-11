package gatewayapi

import (
	"errors"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestRequeueConflicts(t *testing.T) {
	t.Parallel()

	conflict := func(name string) error {
		return apierrors.NewConflict(schema.GroupResource{Resource: "gateways"}, name, errors.New("modified"))
	}
	failure := errors.New("apiserver unavailable")

	tests := []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{name: "a conflict", err: conflict("a"), wantRetry: true},
		{name: "a conflict, wrapped", err: fmt.Errorf("patch gateway status: %w", conflict("a")), wantRetry: true},
		{
			name:      "conflicts joined",
			err:       errors.Join(conflict("a"), fmt.Errorf("routes: %w", errors.Join(conflict("b"), conflict("c")))),
			wantRetry: true,
		},
		{name: "a conflict joined with a failure", err: errors.Join(conflict("a"), failure)},
		{name: "a failure", err: failure},
		{name: "a refusal the apiserver reports as invalid", err: apierrors.NewBadRequest("invalid")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := requeueConflicts(ctrl.Result{}, tt.err)
			if tt.wantRetry && (err != nil || result.RequeueAfter != conflictRetry) {
				t.Errorf("requeueConflicts() = %+v, %v, want a retry after %s", result, err, conflictRetry)
			}
			if !tt.wantRetry && !errors.Is(err, tt.err) {
				t.Errorf("requeueConflicts() error = %v, want %v", err, tt.err)
			}
		})
	}

	// what has no error passes through, a sooner retry included
	sooner := ctrl.Result{RequeueAfter: conflictRetry / 2}
	if result, err := requeueConflicts(sooner, nil); err != nil || result != sooner {
		t.Errorf("requeueConflicts() = %+v, %v, want %+v", result, err, sooner)
	}
}
