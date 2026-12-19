package gatewayapi

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// answers is a check that gives its answers in turn, and the last again once
// they run out.
type answers struct {
	mu    sync.Mutex
	given []answer
	asked int
}

type answer struct {
	missing []string
	err     error
}

func (a *answers) check(context.Context) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	next := a.given[min(a.asked, len(a.given)-1)]
	a.asked++
	return next.missing, next.err
}

func (a *answers) times() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.asked
}

func lacking(missing ...string) answer {
	return answer{missing: missing}
}

var (
	nothingLacking = answer{}
	checkFailed    = answer{err: errors.New("the discovery call timed out")}
)

// waiterOn returns a waiter that checks with the answers given, every
// millisecond, and counts how often it adds the layer.
func waiterOn(unserved, denied *answers) (*Waiter, *atomic.Int32) {
	adds := &atomic.Int32{}
	return &Waiter{
		Interval: time.Millisecond,
		unserved: unserved.check,
		denied:   denied.check,
		add: func() error {
			adds.Add(1)
			return nil
		},
	}, adds
}

// bounded is the test's context, cancelled after a while, which a waiter that
// never adds the layer returns at.
func bounded(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// logged returns a context whose logger keeps the lines it is given, and a
// read of them.
func logged(ctx context.Context) (context.Context, func() []string) {
	var mu sync.Mutex
	var lines []string
	logger := funcr.New(func(_, line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	}, funcr.Options{})

	return logf.IntoContext(ctx, logger), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(lines)
	}
}

// containing returns the lines that contain s.
func containing(lines []string, s string) []string {
	var found []string
	for _, line := range lines {
		if strings.Contains(line, s) {
			found = append(found, line)
		}
	}
	return found
}

// the layer is added once both checks pass, however many passes that takes,
// and once only: the waiter is done then.
func TestWaiterAddsTheLayerOnceTheChecksPass(t *testing.T) {
	t.Parallel()

	unserved := &answers{given: []answer{
		lacking("gateways.v1.gateway.networking.k8s.io"),
		lacking("gateways.v1.gateway.networking.k8s.io"),
		lacking("gateways.v1.gateway.networking.k8s.io"),
		nothingLacking,
	}}
	denied := &answers{given: []answer{lacking("watch gateways.gateway.networking.k8s.io"), nothingLacking}}
	waiter, adds := waiterOn(unserved, denied)

	if err := waiter.Start(bounded(t)); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if got := adds.Load(); got != 1 {
		t.Fatalf("the layer was added %d times, want once", got)
	}
	// access is reviewed only once the resources are served, and nothing is
	// checked once the layer is added
	if got := unserved.times(); got != 5 {
		t.Errorf("asked what is served %d times, want 5", got)
	}
	if got := denied.times(); got != 2 {
		t.Errorf("asked what is denied %d times, want 2", got)
	}
}

// what the layer waits for is said once, counting the check made before the
// manager starts, and again only when that changes.
func TestWaiterReportsWhatItWaitsForWhenThatChanges(t *testing.T) {
	t.Parallel()

	unserved := &answers{given: []answer{
		lacking("gatewayclasses.v1.gateway.networking.k8s.io"),
		lacking("gatewayclasses.v1.gateway.networking.k8s.io"),
		lacking("httproutes.v1.gateway.networking.k8s.io"),
		lacking("httproutes.v1.gateway.networking.k8s.io"),
		lacking("gatewayclasses.v1.gateway.networking.k8s.io"),
		nothingLacking,
	}}
	denied := &answers{given: []answer{
		lacking("watch services"),
		lacking("watch services"),
		nothingLacking,
	}}
	waiter, adds := waiterOn(unserved, denied)
	ctx, lines := logged(bounded(t))

	// the check main makes before the manager starts
	if ready, err := waiter.Check(ctx); ready || err != nil {
		t.Fatalf("Check() = %t, %v; want false, nil", ready, err)
	}
	if err := waiter.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if got := adds.Load(); got != 1 {
		t.Fatalf("the layer was added %d times, want once", got)
	}

	var reports []string
	for _, line := range lines() {
		if strings.Contains(line, `"unserved"=`) || strings.Contains(line, `"denied"=`) {
			reports = append(reports, line)
		}
	}
	want := []string{"gatewayclasses", "httproutes", "gatewayclasses", "watch services"}
	if len(reports) != len(want) {
		t.Fatalf("reported what the layer waits for %d times, want %d: %q", len(reports), len(want), reports)
	}
	for i, missing := range want {
		if !strings.Contains(reports[i], missing) {
			t.Errorf("report %d = %q, want it to name %s", i, reports[i], missing)
		}
	}
	if started := containing(lines(), "starting"); len(started) != 1 {
		t.Errorf("said it is starting the layer %d times, want once: %q", len(started), lines())
	}
}

// a failed check says nothing about the cluster: it is logged and tried
// again, and is no change in what the layer waits for.
func TestWaiterRetriesAFailedCheck(t *testing.T) {
	t.Parallel()

	unserved := &answers{given: []answer{
		lacking("gatewayclasses.v1.gateway.networking.k8s.io"),
		checkFailed,
		lacking("gatewayclasses.v1.gateway.networking.k8s.io"),
		checkFailed,
		nothingLacking,
	}}
	denied := &answers{given: []answer{checkFailed, nothingLacking}}
	waiter, adds := waiterOn(unserved, denied)
	ctx, lines := logged(bounded(t))

	if err := waiter.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v, want failed checks tried again", err)
	}
	if got := adds.Load(); got != 1 {
		t.Fatalf("the layer was added %d times, want once", got)
	}
	if failed := containing(lines(), checkFailed.err.Error()); len(failed) != 3 {
		t.Errorf("logged %d failed checks, want 3: %q", len(failed), lines())
	}
	if reports := containing(lines(), `"unserved"=`); len(reports) != 1 {
		t.Errorf("reported what the layer waits for %d times, want once: %q", len(reports), reports)
	}
}

// a waiter whose manager stops before the layer can start returns without
// adding it.
func TestWaiterStopsWithItsContext(t *testing.T) {
	t.Parallel()

	unserved := &answers{given: []answer{lacking("gatewayclasses.v1.gateway.networking.k8s.io")}}
	waiter, adds := waiterOn(unserved, &answers{given: []answer{nothingLacking}})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- waiter.Start(ctx) }()

	for deadline := time.Now().Add(10 * time.Second); unserved.times() < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the waiter does not check again")
		}
	}
	cancel()

	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Start() error = %v, want nil once its context is cancelled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start() did not return once its context was cancelled")
	}
	if got := adds.Load(); got != 0 {
		t.Errorf("the layer was added %d times, want never", got)
	}
}

// a layer that cannot be added stops the manager, as it does at start: part
// of it may be registered by then, which a second try would conflict with.
func TestWaiterReturnsAFailureToAdd(t *testing.T) {
	t.Parallel()

	failure := errors.New("indexer conflict")
	waiter, _ := waiterOn(&answers{given: []answer{nothingLacking}}, &answers{given: []answer{nothingLacking}})
	waiter.add = func() error { return failure }

	if err := waiter.Start(bounded(t)); !errors.Is(err, failure) {
		t.Errorf("Start() error = %v, want %v", err, failure)
	}
}

// every replica waits, as every replica registers the layer at start: one
// that takes over has the layer's controllers ready to run, rather than
// starting to wait for them then.
func TestWaiterRunsOnEveryReplica(t *testing.T) {
	t.Parallel()

	if (&Waiter{}).NeedLeaderElection() {
		t.Error("the waiter waits for leadership")
	}
}
