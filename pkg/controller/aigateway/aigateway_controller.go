package aigateway

import (
	"context"
	"errors"
	"fmt"
	"maps"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// AIGatewayReconciler reconciles AIGateway objects.
type AIGatewayReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// PraxisImage is the runtime image rendered into the Proxy resources
	// this controller owns. An AIGateway carries no image field: the
	// generated Proxy is an implementation detail its author never sees, so
	// the image is the installation's choice rather than the user's.
	PraxisImage string
}

// +kubebuilder:rbac:groups=aigateway.praxis.io,resources=aigateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=aigateway.praxis.io,resources=aigateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=aigateway.praxis.io,resources=aigateways/finalizers,verbs=update
// +kubebuilder:rbac:groups=aigateway.praxis.io,resources=tenants,verbs=get;list;watch
// +kubebuilder:rbac:groups=praxis.io,resources=proxies,verbs=get;list;watch;create;update;patch

func (r *AIGatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	log.V(1).Info("reconciling aigateway", "name", req.Name, "namespace", req.Namespace)

	// Fetch the AIGateway.
	gw := &aigatewayv1alpha1.AIGateway{}
	if err := r.Get(ctx, req.NamespacedName, gw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	patch := client.MergeFrom(gw.DeepCopy())

	if err := r.reconcileGateway(ctx, gw); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.Status().Patch(ctx, gw, patch); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// gatewayVerdict is one reconcile's outcome, as the Ready condition reports
// it. Every verdict names a reason, because metav1.Condition requires one and
// the apiserver rejects a status write without it. A verdict that is not ready
// also names the blocking resource in its message.
type gatewayVerdict struct {
	ready   bool
	reason  string
	message string
}

// reconcileGateway resolves the gateway's dependencies, provisions its Proxy
// and records the outcome in the Ready condition. It returns an error only
// for API failures the caller should retry; a spec or dependency problem is
// reported through the condition instead.
func (r *AIGatewayReconciler) reconcileGateway(ctx context.Context, gw *aigatewayv1alpha1.AIGateway) error {
	verdict, err := r.resolveDependencies(ctx, gw)
	if err != nil {
		return err
	}

	// Provision only once the configuration is known good: a gateway whose
	// Tenant is absent, or whose governance that Tenant does not authorize,
	// has no business standing up a runtime. A Proxy provisioned earlier is
	// left running rather than torn down over a dependency blip.
	if verdict.ready {
		verdict, err = r.reconcileProxy(ctx, gw)
		if err != nil {
			return err
		}
	}

	gw.Status.ObservedGeneration = gw.Generation

	status := metav1.ConditionFalse
	if verdict.ready {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&gw.Status.Conditions, metav1.Condition{
		Type:               aigatewayv1alpha1.ConditionTypeReady,
		Status:             status,
		ObservedGeneration: gw.Generation,
		Reason:             verdict.reason,
		Message:            verdict.message,
	})

	return nil
}

// resolveDependencies reports whether the gateway's cross-resource
// requirements hold. Structural constraints are enforced by the apiserver
// through the CRD schema and CEL rules, so only cross-resource checks live
// here.
func (r *AIGatewayReconciler) resolveDependencies(ctx context.Context, gw *aigatewayv1alpha1.AIGateway) (gatewayVerdict, error) {
	// Only a genuine absence is a dependency verdict; any other error is
	// transient and must be retried, or a blip would leave a wrong status that
	// nothing corrects.
	tenant := &aigatewayv1alpha1.Tenant{}
	tenantKey := types.NamespacedName{Name: gw.Spec.TenantRef.Name, Namespace: gw.Namespace}
	switch err := r.Get(ctx, tenantKey, tenant); {
	case apierrors.IsNotFound(err):
		return gatewayVerdict{
			reason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			message: fmt.Sprintf("Tenant %q not found in namespace %q", gw.Spec.TenantRef.Name, gw.Namespace),
		}, nil
	case err != nil:
		return gatewayVerdict{}, fmt.Errorf("get tenant %s: %w", tenantKey, err)
	case !isTenantReady(tenant):
		return gatewayVerdict{
			reason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			message: fmt.Sprintf("Tenant %q is not ready", gw.Spec.TenantRef.Name),
		}, nil
	}

	// Authentication types must be a subset of the Tenant's authorized types.
	if gw.Spec.Governance != nil {
		authorizedTypes := make(map[aigatewayv1alpha1.IdentityType]bool, len(tenant.Spec.AuthorizedIdentities))
		for _, id := range tenant.Spec.AuthorizedIdentities {
			authorizedTypes[id.Type] = true
		}

		for _, auth := range gw.Spec.Governance.Authentication {
			if !authorizedTypes[auth.Type] {
				return gatewayVerdict{
					reason:  aigatewayv1alpha1.ReasonInvalid,
					message: fmt.Sprintf("authentication type %q is not authorized by Tenant %q", auth.Type, tenant.Name),
				}, nil
			}
		}
	}

	return gatewayVerdict{ready: true, reason: aigatewayv1alpha1.ReasonReady}, nil
}

// reconcileProxy renders the gateway's Proxy and applies it, owned by the
// gateway so it is garbage collected with it.
func (r *AIGatewayReconciler) reconcileProxy(ctx context.Context, gw *aigatewayv1alpha1.AIGateway) (gatewayVerdict, error) {
	key := types.NamespacedName{Name: gw.Name, Namespace: gw.Namespace}
	existing := &praxisv1alpha1.Proxy{}
	switch err := r.Get(ctx, key, existing); {
	case err == nil && !metav1.IsControlledBy(existing, gw):
		return proxyConflict(existing), nil
	case err != nil && !apierrors.IsNotFound(err):
		return gatewayVerdict{}, fmt.Errorf("get proxy %s: %w", key, err)
	}

	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, proxy, func() error {
		// CreateOrUpdate reads the Proxy again, so one that appeared since
		// the check above arrives here instead, and abandoning the mutation
		// is what stops it being overwritten. The owner reference is no
		// guard on its own: SetControllerReference rejects a Proxy under a
		// different controller but adopts one carrying none.
		//
		// An empty resourceVersion is the create path, where this is still
		// the bare object built below and there is nothing to adopt. It is
		// preferred to creationTimestamp, which the fake client leaves unset
		// on stored objects, so a test would have to forge one to reach this
		// guard at all.
		if proxy.ResourceVersion != "" && !metav1.IsControlledBy(proxy, gw) {
			return errProxyConflict
		}
		rendered := renderProxy(gw, r.PraxisImage)
		// The spec is the controller's to own outright, so it is replaced.
		// Labels are merged, so labels another actor placed on the generated
		// Proxy survive while the ones identifying it stay asserted.
		if proxy.Labels == nil {
			proxy.Labels = map[string]string{}
		}
		maps.Copy(proxy.Labels, rendered.Labels)
		proxy.Spec = rendered.Spec
		return controllerutil.SetControllerReference(gw, proxy, r.Scheme)
	}); err != nil {
		if errors.Is(err, errProxyConflict) {
			return proxyConflict(proxy), nil
		}
		return gatewayVerdict{}, fmt.Errorf("apply proxy %s: %w", key, err)
	}

	if !isProxyReady(proxy) {
		return gatewayVerdict{
			reason:  aigatewayv1alpha1.ReasonDependencyNotReady,
			message: fmt.Sprintf("Proxy %q is not ready: %s", key.Name, proxyReadyDetail(proxy)),
		}, nil
	}

	return gatewayVerdict{
		ready:   true,
		reason:  aigatewayv1alpha1.ReasonReady,
		message: "Gateway configuration is applied and the runtime is ready.",
	}, nil
}

// errProxyConflict abandons the Proxy mutation when CreateOrUpdate fetched one
// the gateway does not control, leaving nothing written. The caller turns it
// into a verdict rather than a reconcile error: a Proxy belonging to someone
// else does not resolve itself, so retrying says nothing the gateway's status
// does not already say, and the watch on Proxies brings the gateway back when
// the collision clears.
var errProxyConflict = errors.New("proxy is not controlled by this gateway")

// proxyConflict reports the verdict for a Proxy holding the gateway's name
// that the gateway does not control. A Proxy with no controller at all is as
// much of a block as one owned elsewhere, so the owner reads "none" rather
// than the message claiming an owner there is not.
func proxyConflict(proxy *praxisv1alpha1.Proxy) gatewayVerdict {
	owner := "none"
	if ref := metav1.GetControllerOf(proxy); ref != nil {
		owner = fmt.Sprintf("%s %q", ref.Kind, ref.Name)
	}
	return gatewayVerdict{
		reason:  aigatewayv1alpha1.ReasonConflict,
		message: fmt.Sprintf("Proxy %q already exists and is controlled by %s; refusing to adopt it", proxy.Name, owner),
	}
}

// isProxyReady reports whether the Proxy is ready for the configuration the
// gateway just applied. Both conditions it reads must be reported at the
// Proxy's current generation: one left from an earlier generation describes a
// configuration that is no longer current, so applying a change makes the
// gateway not ready until the runtime catches up.
//
// ResolvedRefs counts alongside Ready because the Proxy controller stops
// before publishing when a reference does not resolve, and leaves Ready as it
// found it. A Proxy serving when a referenced Secret is removed therefore
// holds Ready=True and ResolvedRefs=False at the same generation, which Ready
// alone would report as ready.
func isProxyReady(proxy *praxisv1alpha1.Proxy) bool {
	resolved := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	return resolved != nil &&
		resolved.Status == metav1.ConditionTrue &&
		resolved.ObservedGeneration == proxy.Generation &&
		ready != nil &&
		ready.Status == metav1.ConditionTrue &&
		ready.ObservedGeneration == proxy.Generation
}

// proxyReadyDetail describes why the Proxy is not ready, for the gateway's
// own condition message.
//
// An unresolved reference is reported ahead of Ready, because the Proxy
// controller stops before publishing without touching Ready: whatever Ready
// says there describes the configuration last published rather than the one
// that is blocked.
func proxyReadyDetail(proxy *praxisv1alpha1.Proxy) string {
	resolved := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeResolvedRefs)
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	switch {
	case resolved != nil && resolved.Status != metav1.ConditionTrue &&
		resolved.ObservedGeneration == proxy.Generation:
		return conditionDetail(resolved)
	case ready == nil:
		return "no Ready condition reported yet"
	case ready.ObservedGeneration != proxy.Generation:
		return "the applied configuration has not been observed yet"
	case ready.Status != metav1.ConditionTrue:
		return conditionDetail(ready)
	default:
		// Ready is current and satisfied, so ResolvedRefs is the one
		// missing or left at an earlier generation.
		return "the applied configuration has not been observed yet"
	}
}

// conditionDetail renders a condition's reason and message. The reason
// classifies the problem and the message names the resource or condition
// behind it, which is what there is to act on; a condition may carry a reason
// and no message, where there is nothing to append.
func conditionDetail(c *metav1.Condition) string {
	if c.Message == "" {
		return c.Reason
	}
	return fmt.Sprintf("%s: %s", c.Reason, c.Message)
}

// isTenantReady reports whether the Tenant is ready for its current spec.
//
// A Ready condition left over from an earlier generation says nothing about
// the spec in hand, so it does not count: docs/design/api-v1alpha1.md requires
// an observedGeneration matching metadata.generation before readiness is
// established. Until the Tenant controller catches up, the gateway waits.
func isTenantReady(tenant *aigatewayv1alpha1.Tenant) bool {
	ready := meta.FindStatusCondition(tenant.Status.Conditions, aigatewayv1alpha1.ConditionTypeReady)
	return ready != nil &&
		ready.Status == metav1.ConditionTrue &&
		ready.ObservedGeneration == tenant.Generation
}

// mapTenantToGateways enqueues every AIGateway in the changed Tenant's
// namespace that references it.
//
// This watch carries no generation predicate on purpose. A gateway's readiness
// tracks its Tenant's Ready condition, and status writes go through the status
// subresource, which does not bump metadata.generation. Filtering on generation
// would discard exactly the events this watch exists to deliver, leaving a
// gateway created before its Tenant became ready stuck until the next resync.
func (r *AIGatewayReconciler) mapTenantToGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	tenant, ok := obj.(*aigatewayv1alpha1.Tenant)
	if !ok {
		logf.FromContext(ctx).Error(nil, "unexpected object type in tenant watch",
			"type", fmt.Sprintf("%T", obj))
		return nil
	}

	gateways := &aigatewayv1alpha1.AIGatewayList{}
	if err := r.List(ctx, gateways, client.InNamespace(tenant.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "list aigateways for tenant mapping",
			"namespace", tenant.Namespace, "tenant", tenant.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(gateways.Items))
	for _, gw := range gateways.Items {
		if gw.Spec.TenantRef.Name == tenant.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      gw.Name,
					Namespace: gw.Namespace,
				},
			})
		}
	}
	return requests
}

// mapProxyToGateway enqueues the AIGateway a Proxy this controller does not
// control would collide with.
//
// Owns delivers events only for Proxies the gateway controls, so a gateway
// parked on ReasonConflict sees nothing when the Proxy blocking it is deleted
// or handed over, and stays blocked until the next resync. The generated Proxy
// takes the gateway's name, so the collision is decided by name alone and the
// request needs no lookup: a reconcile for a name carrying no AIGateway is
// dropped by the Get at the top of Reconcile.
//
// The suppression requires the owner's name to match the Proxy's, because Owns
// enqueues the owner reference's name rather than the Proxy's. A Proxy
// controlled by an AIGateway it is not named after reaches that gateway
// through Owns while blocking the one sharing its name, which only this watch
// can reach.
func (r *AIGatewayReconciler) mapProxyToGateway(_ context.Context, obj client.Object) []reconcile.Request {
	if ref := metav1.GetControllerOf(obj); ref != nil &&
		ref.Kind == "AIGateway" && ref.APIVersion == aigatewayv1alpha1.GroupVersion.String() &&
		ref.Name == obj.GetName() {
		// Owns already delivers this one.
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()},
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *AIGatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&aigatewayv1alpha1.AIGateway{}).
		Owns(&praxisv1alpha1.Proxy{}).
		Watches(&praxisv1alpha1.Proxy{},
			handler.EnqueueRequestsFromMapFunc(r.mapProxyToGateway)).
		Watches(&aigatewayv1alpha1.Tenant{},
			handler.EnqueueRequestsFromMapFunc(r.mapTenantToGateways)).
		Named("aigateway").
		Complete(r)
}
