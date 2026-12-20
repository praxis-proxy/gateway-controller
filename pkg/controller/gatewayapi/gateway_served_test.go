package gatewayapi

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestRevisionWaits(t *testing.T) {
	t.Parallel()

	start := time.Unix(1700000000, 0)
	lagging := []string{"edge-praxis-5d4f-x2k9q"}

	t.Run("nothing published holds nothing", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		if gate := waits.observe(testGatewayKey, "", 1, 0, nil, start); gate != (servedGate{}) {
			t.Errorf("observe() = %+v, want nothing", gate)
		}
	})

	t.Run("a revision pods are slow to serve holds routes, looking again sooner at first", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		const looks = 6
		retries := make([]time.Duration, 0, looks)
		for look := range looks {
			gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start.Add(time.Duration(look)*time.Second))
			if !gate.holdRoutes || !strings.Contains(gate.pending, "revision r1") ||
				!strings.Contains(gate.pending, lagging[0]) {
				t.Fatalf("look %d: observe() = %+v, want routes held and the revision and pod named", look, gate)
			}
			retries = append(retries, gate.retry)
		}
		want := []time.Duration{
			250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second,
		}
		if !slices.Equal(retries, want) {
			t.Errorf("retries = %v, want %v", retries, want)
		}

		// served, it holds nothing, and holds nothing again for it
		if gate := waits.observe(testGatewayKey, "r1", 1, 1, nil, start.Add(7*time.Second)); gate != (servedGate{}) {
			t.Errorf("observe() once served = %+v, want nothing", gate)
		}
		if gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start.Add(8*time.Second)); gate != (servedGate{}) {
			t.Errorf("observe() of a revision served before = %+v, want nothing: the config did not change", gate)
		}
	})

	t.Run("pods that do not come round hold routes no longer than the bound", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		waits.observe(testGatewayKey, "r1", 1, 1, lagging, start)
		gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start.Add(servedBound))
		if gate.holdRoutes || gate.retry != servedPoll ||
			!strings.Contains(gate.pending, "revision r1") || !strings.Contains(gate.pending, lagging[0]) {
			t.Errorf("observe() at the bound = %+v, want routes written, the pod named and a look every %s", gate, servedPoll)
		}
	})

	t.Run("a newer revision starts the wait again", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		waits.observe(testGatewayKey, "r1", 1, 1, lagging, start)
		gate := waits.observe(testGatewayKey, "r2", 1, 1, lagging, start.Add(servedBound))
		if !gate.holdRoutes || gate.retry != firstServedPoll {
			t.Errorf("observe() of a newer revision = %+v, want a fresh wait", gate)
		}
	})

	t.Run("no ready pod serves anything", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		gate := waits.observe(testGatewayKey, "r1", 1, 0, nil, start)
		if !gate.holdRoutes || !strings.Contains(gate.pending, "any ready pod") {
			t.Errorf("observe() without a ready pod = %+v, want routes held", gate)
		}
	})

	t.Run("a deployment that asks for no pod holds nothing, and serves nothing", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		if gate := waits.observe(testGatewayKey, "r1", 0, 0, nil, start); gate != (servedGate{}) {
			t.Errorf("observe() with no replica asked for = %+v, want nothing", gate)
		}
		if gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start); !gate.holdRoutes {
			t.Errorf("observe() once scaled up = %+v, want the revision awaited", gate)
		}
	})

	t.Run("what fewer pods than the deployment asks for serve holds nothing, but is looked at again", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		if gate := waits.observe(testGatewayKey, "r1", 3, 2, nil, start); gate != (servedGate{}) {
			t.Errorf("observe() with two of three ready = %+v, want nothing held", gate)
		}
		gate := waits.observe(testGatewayKey, "r1", 3, 3, lagging, start)
		if !gate.holdRoutes || !strings.Contains(gate.pending, lagging[0]) {
			t.Errorf("observe() once a third is ready on another revision = %+v, want it awaited", gate)
		}
	})

	t.Run("a gateway forgotten is looked at afresh", func(t *testing.T) {
		t.Parallel()

		var waits revisionWaits
		waits.observe(testGatewayKey, "r1", 1, 1, nil, start)
		waits.forget(testGatewayKey)
		if gate := waits.observe(testGatewayKey, "r1", 1, 1, lagging, start); !gate.holdRoutes {
			t.Errorf("observe() after forget = %+v, want the revision awaited again", gate)
		}
	})
}

func TestReconcileHoldsRouteStatusUntilThePodsServeTheConfig(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	pods := &podsServing{ready: 1, lagging: []string{"edge-praxis-5d4f-x2k9q"}}
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = pods.read

	reconcile := func() time.Duration {
		t.Helper()
		result, err := r.Reconcile(t.Context(), reconcileRequest())
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		return result.RequeueAfter
	}

	if retry := reconcile(); retry != firstServedPoll {
		t.Errorf("requeue after %s, want %s", retry, firstServedPoll)
	}
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "revision "+pods.asked[0]) ||
		!strings.Contains(programmed.Message, "edge-praxis-5d4f-x2k9q") {
		t.Errorf("message = %q, want the revision awaited and the pod not serving it", programmed.Message)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 0 {
		t.Errorf("parents = %+v before any pod serves the route", parents)
	}

	// the deployment ready and addressed is not enough while the pods lag
	markReady(t, c)
	assignAddress(t, c)
	if retry := reconcile(); retry != 2*firstServedPoll {
		t.Errorf("requeue after %s, want %s", retry, 2*firstServedPoll)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)

	pods.lagging = nil
	if retry := reconcile(); retry != 0 {
		t.Errorf("requeue after %s once served, want none", retry)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
		gatewayv1.ListenerReasonProgrammed)
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 1 {
		t.Errorf("parents = %+v once the pods serve the route", parents)
	}
}

func TestReconcileWritesRouteStatusOnceTheWaitIsOver(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	now := time.Unix(1700000000, 0)
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = (&podsServing{ready: 1, lagging: []string{"edge-praxis-5d4f-x2k9q"}}).read
	r.now = func() time.Time { return now }
	if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	now = now.Add(servedBound)
	result, err := r.Reconcile(t.Context(), reconcileRequest())
	if err != nil || result.RequeueAfter != servedPoll {
		t.Fatalf("Reconcile() = %+v, %v, want a look every %s", result, err, servedPoll)
	}
	if parents := storedRoute(t, c).Status.Parents; len(parents) != 1 {
		t.Errorf("parents = %+v after the wait, want the route's", parents)
	}
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
		gatewayv1.ListenerReasonPending)
	if !strings.Contains(programmed.Message, "edge-praxis-5d4f-x2k9q") || !strings.Contains(programmed.Message, "after 30s") {
		t.Errorf("message = %q, want the pod named and the wait it outlasted", programmed.Message)
	}
}

// a reconcile that changes nothing the pods serve has nothing to wait for,
// whatever a pod answers just then
func TestReconcileHoldsNothingBackForAConfigThePodsServe(t *testing.T) {
	t.Parallel()

	c := workloadClient(t, interceptor.Funcs{}, testGateway(), testRoute(testRouteName, parentRef("edge")))
	pods := &podsServing{ready: 1}
	r := gatewayReconciler(t, c, &translation{})
	r.lagging = pods.read
	markReadyAfter := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}
	markReadyAfter()
	markReady(t, c)
	assignAddress(t, c)
	markReadyAfter()

	// a pod restarts, and a route arrives that the fake compile leaves the
	// config as it was for
	pods.lagging = []string{"edge-praxis-5d4f-x2k9q"}
	if err := c.Create(t.Context(), testRoute("other", parentRef("edge"))); err != nil {
		t.Fatalf("create route: %v", err)
	}
	result, err := r.Reconcile(t.Context(), reconcileRequest())
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v, want nothing to wait for", result, err)
	}
	other := stored(t, c, &gatewayv1.HTTPRoute{}, routeKey("other"))
	if len(other.Status.Parents) != 1 {
		t.Errorf("parents = %+v, want the new route's written at once", other.Status.Parents)
	}
	requireProgrammed(t, storedGateway(t, c), metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
		gatewayv1.ListenerReasonProgrammed)
	if len(pods.asked) < 2 || pods.asked[0] != pods.asked[len(pods.asked)-1] {
		t.Errorf("revisions asked about = %v, want one config throughout", pods.asked)
	}
}

// what a pod serves counts only while it takes requests, and only for a pod
// of the workload's deployment
func TestLaggingPodsCountsTheReadyPodsOfTheWorkload(t *testing.T) {
	t.Parallel()

	ready := livePod()
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	starting := livePod()
	starting.Name = testWorkload + "-5d4f-starting"
	foreign := livePod()
	foreign.Name = "someone-else"
	foreign.OwnerReferences[0].Name = "someone-else-5d4f"
	c := workloadClient(t, interceptor.Funcs{}, ready, starting, foreign)
	workload, _ := gatewayWorkload(testGateway(), compiledListener(testImage))

	// a pod without an address answers nothing, so it serves no revision yet
	count, lagging, err := gatewayReconciler(t, c, &translation{}).laggingPods(t.Context(), workload, "r1")
	if err != nil {
		t.Fatalf("laggingPods() error = %v", err)
	}
	if count != 1 || !slices.Equal(lagging, []string{ready.Name}) {
		t.Errorf("laggingPods() = %d, %v, want the one ready pod, not serving r1 yet", count, lagging)
	}
}
