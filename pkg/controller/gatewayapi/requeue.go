package gatewayapi

import (
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
)

// how soon to try again after losing an optimistic-lock race, by when the
// cache holds the write that won
const conflictRetry = 200 * time.Millisecond

// requeueConflicts retries a reconcile that only lost optimistic-lock races,
// which is no failure: the next pass reads the write that won. any other
// error is returned, and logged as one.
func requeueConflicts(result ctrl.Result, err error) (ctrl.Result, error) {
	if err == nil || !onlyConflicts(err) {
		return result, err
	}
	return ctrl.Result{RequeueAfter: sooner(result.RequeueAfter, conflictRetry)}, nil
}

// onlyConflicts reports an error made of lost optimistic-lock races alone,
// however many writes it joins.
func onlyConflicts(err error) bool {
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		return apierrors.IsConflict(err)
	}
	for _, each := range joined.Unwrap() {
		if !onlyConflicts(each) {
			return false
		}
	}
	return true
}
