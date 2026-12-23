# Observability

This controller emits three kinds of signal, each for a different audience:

- **Conditions** — the user's signal: per-object state on a resource's `status`.
- **Metrics** — the operator's signal: aggregate counters and gauges on the
  manager's endpoint.
- **Logs** — the engineer's signal: per-attempt detail during triage.

A per-object condition and an aggregate metric are not interchangeable: a
condition tells one user why their object is blocked; a metric tells an operator
how often that happens across the fleet. The conventions for adding new signals
live in [observability-conventions.md](observability-conventions.md); this
document describes the signals available today and how to read them.

## Conditions

Proxy and Policy resources report their state through `status.conditions`. The full
vocabulary of condition types and reasons, and what each does and does not
claim, is in [status-reference.md](status-reference.md). Two distinctions matter
when reading them:

- For a Proxy, `Programmed` records that the ConfigMap, Deployment, and Service
  writes succeeded and `publishedRevision` was assigned. `Ready` records that
  the Deployment rollout completed for the startup revision. Neither confirms
  that running pods have hot-reloaded the configuration. For a Policy,
  `Programmed=True` records that a Proxy published configuration using it.
- Compare the condition's `observedGeneration` with `metadata.generation` to
  see whether the condition describes the current spec. A failed reconcile can
  leave both the condition and `status.observedGeneration` unchanged.

## Metrics

Metrics are served as plain HTTP on the manager's metrics endpoint (default
`:8080` in the shipped Deployment). See the [README metrics section](../README.md#operator-metrics)
for the metric definitions and scrape configuration. Alongside
controller-runtime's built-ins, the controller registers:

| Metric | Type | What it answers |
|---|---|---|
| `gateway_controller_reconcile_outcomes_total` | counter | Proxy and Policy reconciles by `controller` and `outcome`, including configuration and dependency failures reported in status |
| `gateway_controller_publication_failures_total` | counter | Failed child-resource writes by `stage` (`configmap`, `policydocuments`, `deployment`, `service`) |
| `gateway_controller_policy_status_conflicts_total` | counter | Optimistic-lock conflicts on shared policy status, by `writer` |
| `gateway_controller_unresolved_reference_proxies` | gauge | Proxies whose references are unresolved and are being polled |

The gauge starts at zero after a manager restart and is repopulated as the
controller reconciles existing Proxies. It can undercount while that work is
in progress.

A reconcile that reports a configuration problem in status and returns no
error or requeue appears as `result="success"` in
`controller_runtime_reconcile_total`. A scheduled `RequeueAfter` appears as
`result="requeue_after"`.
`gateway_controller_reconcile_outcomes_total` reports the outcome for Proxy and
Policy, including invalid configuration and unresolved references.

## Accessing the signals

```console
# Inspect conditions for an individual object (substitute namespace and name).
kubectl -n default get proxy example -o yaml

# Read controller logs (filter by resource name, namespace, or reconcile ID).
kubectl -n gateway-controller-system logs \
  deployment/gateway-controller-controller-manager --since=15m

# Open the metrics endpoint locally.
kubectl -n gateway-controller-system port-forward \
  deployment/gateway-controller-controller-manager 18080:8080

# In a second terminal:
curl -fsS http://127.0.0.1:18080/metrics
```

### Reconciliation backlog

Read `sum by (controller) (workqueue_depth)` on a single manager together with
active workers and the rate of completed reconciles. Use
`workqueue_queue_duration_seconds` to see how long items wait for a worker and
`controller_runtime_reconcile_time_seconds` to see how long the reconcile
takes. A short burst can fall between scrapes of queue depth. Changes in
`workqueue_adds_total` and the queue wait histogram can still show that work
waited in the queue. A depth series may appear only once the controller has
received work.

`workqueue_retries_total` counts both retries after an error and planned
`RequeueAfter` polls (for example, polling an unresolved dependency). Compare
the rates of `controller_runtime_reconcile_total{result="error"}` and
`controller_runtime_reconcile_total{result="requeue_after"}` for the controller
to distinguish failures from scheduled requeues.

### Publication failure and recovery

> A failed publication write is currently not reflected in the Proxy's status —
> `Programmed` keeps the last successful value — so diagnose it from the logs and
> metrics below.

1. Check `gateway_controller_publication_failures_total` by `stage` to identify
   the operation that failed. Look for a `Reconciler error` entry in the manager
   logs to find the affected Proxy and the underlying error.
2. Compare the Proxy's `Programmed.observedGeneration` with
   `metadata.generation`. After a failed write, `Programmed=True` can still
   refer to the last successful publication. Both `desiredRevision` and
   `publishedRevision` can retain their previous values, so their equality
   alone cannot confirm that the current spec was published. Use the log to
   diagnose a failed write at the same generation.
3. After retrying a spec update, look for `Programmed=True` for the current
   generation. If the published configuration changed the revision, confirm
   the new `publishedRevision`. The failure counter is cumulative, so it
   retains the earlier failures after recovery.

### Unresolved references and recovery

1. `gateway_controller_unresolved_reference_proxies` reports how many Proxies
   are currently waiting on a missing reference, and each Proxy's
   `ResolvedRefs` condition names the blocking references. Both are current
   state: they show that a Proxy is blocked, not the moment it clears.
2. When a Proxy's references become available, the controller logs
   `proxy references resolved` once for that Proxy (the reconcile logger
   carries its name and namespace). Filter the manager logs for this line to
   see when a blocked Proxy recovered, alongside the drop in the gauge.

### Prometheus scrape health

- `up=1` means the last scrape succeeded. Check reconcile counter changes
  separately to see whether the controller processed any work.
- `up=0` means a scrape failed.
- If the manager is missing from active targets, check that its pod exists and
  that discovery and relabeling select it. A successful `port-forward` verifies
  the local path. Use the scraper's target view to verify its own network path.
