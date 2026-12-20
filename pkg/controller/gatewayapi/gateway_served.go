package gatewayapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// how a gateway's status waits for its pods to serve a new config
const (
	// the first look again: prompt config delivery and praxis's half-second
	// reload bring a config in within about a second
	firstServedPoll = 250 * time.Millisecond
	// each look again doubles the last, up to this
	maxServedPoll = 2 * time.Second
	// route status waits no longer than this for pods that do not come round
	servedBound = 30 * time.Second
	// and the gateway is looked at this often after, until they do
	servedPoll = 5 * time.Second
)

// LaggingPods reads how many ready pods a gateway's workload has, and which of them do not serve a config revision yet.
type LaggingPods func(ctx context.Context, workload *praxis.Workload, revision string) (ready int, lagging []string, err error)

// laggingPods reads, from each ready pod of the workload, the config revision
// it serves.
func (r *GatewayReconciler) laggingPods(ctx context.Context, workload *praxis.Workload, revision string) (int, []string, error) {
	served, err := r.publisher().ServedRevisions(ctx, workload)
	if err != nil {
		return 0, nil, err
	}
	var pods corev1.PodList
	if err := r.live.List(ctx, &pods, client.InNamespace(workload.Namespace),
		client.MatchingLabels(workload.Labels)); err != nil {
		return 0, nil, fmt.Errorf("list pods: %w", err)
	}

	ready := 0
	var lagging []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		answer, live := served[pod.Name]
		// a pod that is not ready takes no requests, so what it serves is moot
		if !live || !podReady(pod) {
			continue
		}
		ready++
		if answer != revision {
			lagging = append(lagging, pod.Name)
		}
	}
	slices.Sort(lagging)
	return ready, lagging, nil
}

func podReady(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
	})
}

// servedGate is what a gateway's status does about the config its pods serve.
type servedGate struct {
	// holdRoutes keeps route status as it is, as the routes are not served
	// as attach decided yet
	holdRoutes bool
	// pending says why the gateway is not programmed yet; empty when the
	// pods give no reason
	pending string
	retry   time.Duration
}

// revisionWaits remembers, by gateway, the config revision its pods were last
// seen to serve and the one they are being waited for. it lives as long as the
// controller: a fresh one looks at the pods again.
type revisionWaits struct {
	mu      sync.Mutex
	served  map[types.NamespacedName]string
	waiting map[types.NamespacedName]*revisionWait
}

type revisionWait struct {
	revision string
	since    time.Time
	// looks so far, which the next look's delay doubles with
	looks int
}

// observe takes what the ready pods serve against the revision published,
// empty when nothing was, with the replicas the deployment asks for, and says
// what the gateway's status does about it. a revision all of them were seen
// to serve changes nothing they serve, so it holds nothing back, and nor does
// a deployment that asks for none: scaling it up is a change to it, which
// brings the next pass.
func (w *revisionWaits) observe(gateway types.NamespacedName, revision string, desired int32, ready int,
	lagging []string, now time.Time,
) servedGate {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.served == nil {
		w.served, w.waiting = map[types.NamespacedName]string{}, map[types.NamespacedName]*revisionWait{}
	}

	switch {
	case revision == "", desired == 0, w.served[gateway] == revision:
		delete(w.waiting, gateway)
		return servedGate{}
	case ready > 0 && len(lagging) == 0:
		// remembered only once every replica serves it: one not ready yet can
		// come up serving another
		if ready >= int(desired) {
			w.served[gateway] = revision
		}
		delete(w.waiting, gateway)
		return servedGate{}
	}

	wait := w.waiting[gateway]
	if wait == nil || wait.revision != revision {
		wait = &revisionWait{revision: revision, since: now}
		w.waiting[gateway] = wait
	}
	pods := "any ready pod"
	if len(lagging) > 0 {
		pods = strings.Join(lagging, ", ")
	}
	if waited := now.Sub(wait.since); waited >= servedBound {
		return servedGate{
			pending: fmt.Sprintf("Config revision %s is still not served by %s after %s", revision, pods, servedBound),
			retry:   servedPoll,
		}
	}
	retry := min(firstServedPoll<<min(wait.looks, maxServedLooks), maxServedPoll)
	wait.looks++
	return servedGate{
		holdRoutes: true,
		pending:    fmt.Sprintf("Config revision %s is not yet served by %s", revision, pods),
		retry:      retry,
	}
}

// standing is the gate of a pass that could not publish, which found out
// nothing of what the pods serve. a wait in progress stands, and holds route
// status back for as long as it is within its bound. nothing is taken as
// served any more: an earlier write of that pass may have changed what the
// pods load.
func (w *revisionWaits) standing(gateway types.NamespacedName, now time.Time) servedGate {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.served, gateway)
	wait := w.waiting[gateway]
	return servedGate{holdRoutes: wait != nil && now.Sub(wait.since) < servedBound}
}

// maxServedLooks keeps the doubled delay from overflowing; it is capped long before.
const maxServedLooks = 8

// forget drops what is remembered of a gateway that is no longer served.
func (w *revisionWaits) forget(gateway types.NamespacedName) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.served, gateway)
	delete(w.waiting, gateway)
}
