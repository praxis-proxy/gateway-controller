package gatewayapi

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// how long a waiter waits between checks, unless told otherwise
const waitInterval = 30 * time.Second

// Waiter adds the layer to a manager that started without it, once the
// cluster serves what the layer needs and the manager may watch it. it runs
// on every replica, as the layer registers on every replica at start; the
// controllers it adds wait for leadership as any do.
type Waiter struct {
	// how long it waits between checks; zero is 30 seconds
	Interval time.Duration

	// what the cluster does not serve, and what the manager may not watch
	unserved func(context.Context) ([]string, error)
	denied   func(context.Context) ([]string, error)
	add      func() error

	// what it last said is missing
	reportedUnserved, reportedDenied []string
}

// NewWaiter returns a waiter that adds the layer to mgr with opts, learning
// what the cluster serves through dc.
func NewWaiter(mgr ctrl.Manager, opts Options, dc discovery.ServerResourcesInterfaceWithContext) *Waiter {
	return &Waiter{
		unserved: func(ctx context.Context) ([]string, error) { return UnservedResources(ctx, dc) },
		denied:   func(ctx context.Context) ([]string, error) { return DeniedWatches(ctx, mgr.GetClient()) },
		add:      func() error { return AddToManager(mgr, opts) },
	}
}

// Check reports whether the layer can start, and logs what it lacks when
// that differs from what it logged last.
func (w *Waiter) Check(ctx context.Context) (bool, error) {
	unserved, err := w.unserved(ctx)
	if err != nil {
		return false, err
	}
	// access is reviewed once there is something to watch
	var denied []string
	if len(unserved) == 0 {
		if denied, err = w.denied(ctx); err != nil {
			return false, err
		}
	}

	if !slices.Equal(unserved, w.reportedUnserved) || !slices.Equal(denied, w.reportedDenied) {
		w.reportedUnserved, w.reportedDenied = unserved, denied
		log := logf.FromContext(ctx)
		switch {
		case len(unserved) > 0:
			log.Info("gateway api controllers waiting: the cluster does not serve the resources they need; "+
				"install the gateway api crds", "unserved", unserved)
		case len(denied) > 0:
			log.Info("gateway api controllers waiting: the manager is not allowed to watch the resources "+
				"they need; bind the gatewayapi clusterrole", "denied", denied)
		}
	}
	return len(unserved) == 0 && len(denied) == 0, nil
}

// Start checks every interval until the layer can start, then adds it and
// returns. a check that fails is logged and made again. a failure to add the
// layer stops the manager, as it does at start: part of the layer may be
// registered by then, which a second try would conflict with.
func (w *Waiter) Start(ctx context.Context) error {
	ticker := time.NewTicker(cmp.Or(w.Interval, waitInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		ready, err := w.Check(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			logf.FromContext(ctx).Error(err, "could not check whether the gateway api controllers can start")
		case ready:
			logf.FromContext(ctx).Info("starting the gateway api controllers")
			if err := w.add(); err != nil {
				return fmt.Errorf("add the gateway api controllers: %w", err)
			}
			return nil
		}
	}
}

// NeedLeaderElection has every replica wait, not the leader alone.
func (w *Waiter) NeedLeaderElection() bool {
	return false
}
