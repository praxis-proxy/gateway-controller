package aigateway

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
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
// it. A verdict that is not ready names the reason and the blocking resource.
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

	return gatewayVerdict{ready: true}, nil
}

// reconcileProxy renders the gateway's Proxy and applies it, owned by the
// gateway so it is garbage collected with it.
func (r *AIGatewayReconciler) reconcileProxy(ctx context.Context, gw *aigatewayv1alpha1.AIGateway) (gatewayVerdict, error) {
	// The Proxy takes the gateway's name, and its CRD requires a DNS label.
	// An AIGateway name is a DNS subdomain, which is longer and admits dots,
	// so a create would be rejected on every reconcile without this.
	if errs := validation.IsDNS1123Label(gw.Name); len(errs) > 0 {
		return gatewayVerdict{
			reason:  aigatewayv1alpha1.ReasonInvalid,
			message: fmt.Sprintf("cannot name a Proxy after AIGateway %q: %s", gw.Name, strings.Join(errs, "; ")),
		}, nil
	}

	key := types.NamespacedName{Name: gw.Name, Namespace: gw.Namespace}
	existing := &praxisv1alpha1.Proxy{}
	switch err := r.Get(ctx, key, existing); {
	case err == nil && !metav1.IsControlledBy(existing, gw):
		owner := "none"
		if ref := metav1.GetControllerOf(existing); ref != nil {
			owner = fmt.Sprintf("%s %q", ref.Kind, ref.Name)
		}
		return gatewayVerdict{
			reason:  aigatewayv1alpha1.ReasonConflict,
			message: fmt.Sprintf("Proxy %q already exists and is controlled by %s; refusing to adopt it", key.Name, owner),
		}, nil
	case err != nil && !apierrors.IsNotFound(err):
		return gatewayVerdict{}, fmt.Errorf("get proxy %s: %w", key, err)
	}

	proxy := &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, proxy, func() error {
		rendered := renderProxy(gw, r.PraxisImage)
		proxy.Labels = rendered.Labels
		proxy.Spec = rendered.Spec
		return controllerutil.SetControllerReference(gw, proxy, r.Scheme)
	}); err != nil {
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

// isProxyReady reports whether the Proxy is ready for the configuration the
// gateway just applied. A Ready condition left from an earlier generation
// describes a configuration that is no longer current, so it does not count:
// applying a change makes the gateway not ready until the runtime catches up.
func isProxyReady(proxy *praxisv1alpha1.Proxy) bool {
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	return ready != nil &&
		ready.Status == metav1.ConditionTrue &&
		ready.ObservedGeneration == proxy.Generation
}

// proxyReadyDetail describes why the Proxy is not ready, for the gateway's
// own condition message.
func proxyReadyDetail(proxy *praxisv1alpha1.Proxy) string {
	ready := meta.FindStatusCondition(proxy.Status.Conditions, praxisv1alpha1.ConditionTypeReady)
	switch {
	case ready == nil:
		return "no Ready condition reported yet"
	case ready.ObservedGeneration != proxy.Generation:
		return "the applied configuration has not been observed yet"
	default:
		return ready.Reason
	}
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

// SetupWithManager sets up the controller with the Manager.
func (r *AIGatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&aigatewayv1alpha1.AIGateway{}).
		Owns(&praxisv1alpha1.Proxy{}).
		Watches(&aigatewayv1alpha1.Tenant{},
			handler.EnqueueRequestsFromMapFunc(r.mapTenantToGateways)).
		Named("aigateway").
		Complete(r)
}
