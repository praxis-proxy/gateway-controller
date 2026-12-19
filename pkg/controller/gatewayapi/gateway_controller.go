package gatewayapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// translator is the steps that turn what a reconcile gathers into what it
// publishes and reports. tests set their own.
type translator struct {
	Attach       func(*attach.Input) (*attach.Output, error)
	MarkUnserved func(attached *attach.Output, listener string, rule ir.RuleSource, message string)
	Compile      func(*ir.Gateway, compile.Options) (*compile.Output, error)
}

type GatewayReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// the praxis image the gateways run
	ProxyImage string
	translator

	// services, endpointslices and namespaces across the cluster, from the
	// layer's own cache
	backends client.Reader
	// the manager's cache, which holds the gateway api kinds, raw, and what
	// the layer published
	cache client.Reader
	// reads straight from the apiserver the pods prompt config delivery
	// annotates and the secrets the publisher resolves
	live client.Reader
	// reads which ready pods do not serve a config revision yet; nil reads
	// the pods
	lagging LaggingPods
	// what each gateway's pods were last seen to serve, and the config they
	// are being waited for
	waits revisionWaits
	// the time, which tests set; nil is the clock's
	now func() time.Time
}

// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;httproutes;referencegrants,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/status;httproutes/status,verbs=patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=services;configmaps;serviceaccounts,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;update;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;patch
// +kubebuilder:rbac:groups=praxis.io,resources=policies,verbs=get;list;watch

func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return requeueConflicts(r.reconcile(ctx, req))
}

func (r *GatewayReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	log.V(1).Info("reconciling gateway")

	rawGateway := raw(gatewayKind)
	if err := r.cache.Get(ctx, req.NamespacedName, rawGateway); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get gateway: %w", err)
		}
		return ctrl.Result{}, r.release(ctx, req.NamespacedName)
	}
	gateway, filters, unknown, err := decodeGateway(rawGateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	class, classUnknown, err := r.class(ctx, gateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	// nothing below may ever write to a gateway of another class. its
	// certificate copies go before release takes their record
	if class == nil {
		if err := r.dropCopies(ctx, gateway, nil); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.release(ctx, req.NamespacedName)
	}
	// a gateway on its way out is not published again, and what it published
	// is the garbage collector's to remove as the deletion asks: an orphaning
	// one keeps it. one whose namespace is being deleted is on its way out
	// too, and nothing can be created there.
	going, err := r.going(ctx, gateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	if going {
		return ctrl.Result{}, r.writeRouteStatuses(ctx, req.NamespacedName, nil, nil)
	}
	// a class the controller does not accept is not served, as if the gateway
	// had left it, and nor is a gateway with a field the controller does not
	// know, which can narrow or guard what it asks for; either is told why
	refusal := ""
	if _, why := classRefusal(class, classUnknown); why != "" {
		refusal = fmt.Sprintf("GatewayClass %q is not accepted: %s", class.Name, why)
	} else if len(unknown) > 0 {
		refusal = notUnderstood(kindGateway, unknown)
	}
	if refusal != "" {
		original := gateway.DeepCopy()
		setRefusedStatus(gateway, refusal)
		if err := r.dropCopies(ctx, gateway, nil); err != nil {
			return ctrl.Result{}, errors.Join(err, r.patchGatewayStatus(ctx, original, gateway))
		}
		return ctrl.Result{}, errors.Join(
			r.release(ctx, req.NamespacedName),
			r.patchGatewayStatus(ctx, original, gateway),
		)
	}

	found, err := r.gather(ctx, gateway, filters)
	if err != nil {
		return ctrl.Result{}, err
	}
	attached, err := r.Attach(found.Input)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("attach: %w", err)
	}
	outcome, err := r.program(ctx, gateway, found, attached)
	if err != nil {
		return ctrl.Result{}, err
	}
	// status follows what the pods serve, not what was published
	var gate servedGate
	if outcome.err != nil {
		gate = r.waits.standing(req.NamespacedName, r.clock())
	} else {
		gate = r.waits.observe(req.NamespacedName, outcome.revision, outcome.desired, outcome.ready, outcome.lagging, r.clock())
	}
	switch {
	case gate.pending == "":
	case outcome.reason == "":
		outcome.reason, outcome.message = gatewayv1.GatewayReasonPending, gate.pending
	case outcome.reason == gatewayv1.GatewayReasonPending:
		outcome.message += ". " + gate.pending
	}
	addresses, err := r.addresses(ctx, gateway)
	if err != nil {
		return ctrl.Result{}, err
	}
	if outcome.reason == "" {
		if len(addresses) == 0 {
			outcome.reason = gatewayv1.GatewayReasonAddressNotAssigned
			outcome.message = "The Service has not been given a load balancer address yet"
		} else if unmet := unmetAddresses(gateway.Spec.Addresses, addresses); len(unmet) > 0 {
			outcome.reason = gatewayv1.GatewayReasonAddressNotUsable
			outcome.message = fmt.Sprintf("spec.addresses asks for %s, which the Gateway was not given: "+
				"the controller cannot ask its load balancer for an address", strings.Join(unmet, ", "))
		}
	}

	original := gateway.DeepCopy()
	setGatewayStatus(gateway, attached, outcome.condition(), addresses, outcome.unserved)
	var routesErr error
	if !gate.holdRoutes {
		routesErr = r.writeRouteStatuses(ctx, req.NamespacedName, found.routes, slices.Concat(attached.Routes, found.refused))
	}
	if err := errors.Join(r.patchGatewayStatus(ctx, original, gateway), routesErr, outcome.err); err != nil {
		return ctrl.Result{}, err
	}

	// secrets are not watched, so a certificate that does not resolve is
	// looked for again; nor is what a pod serves
	retry := outcome.retry
	if certificatePending(attached.Listeners) {
		retry = sooner(retry, certificatePoll)
	}
	// nor what a policy reads from a secret or a configmap: one that is
	// missing is looked for again, and those that are there are read again
	// now and then, as a listener is not to go on being served once one goes
	missing, present := sourcesRead(found.Policies, found.PolicyProblems)
	if missing {
		retry = sooner(retry, certificatePoll)
	}
	if present {
		retry = sooner(retry, rotationPoll)
	}
	if gate.retry > 0 {
		retry = sooner(retry, gate.retry)
	}
	return ctrl.Result{RequeueAfter: retry}, nil
}

// class returns the gateway's class when it names this controller, with the
// fields of it the controller does not know; nil when it names another or
// does not exist.
func (r *GatewayReconciler) class(ctx context.Context, gateway *gatewayv1.Gateway) (*gatewayv1.GatewayClass, []string, error) {
	rawClass := raw(gatewayClassKind)
	err := r.cache.Get(ctx, types.NamespacedName{Name: string(gateway.Spec.GatewayClassName)}, rawClass)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get gatewayclass: %w", err)
	}
	class, unknown, err := decode[gatewayv1.GatewayClass](rawClass)
	if err != nil || !managed(class) {
		return nil, nil, err
	}
	return class, unknown, nil
}

// going reports a gateway being deleted, itself or with its namespace.
func (r *GatewayReconciler) going(ctx context.Context, gateway *gatewayv1.Gateway) (bool, error) {
	if !gateway.DeletionTimestamp.IsZero() {
		return true, nil
	}
	var namespace corev1.Namespace
	found, err := get(ctx, r.backends, types.NamespacedName{Name: gateway.Namespace}, &namespace)
	return found && !namespace.DeletionTimestamp.IsZero(), err
}

// release takes back what the controller wrote for a gateway that is gone or
// of another class: its parent statuses on routes and the objects it
// published. for any other gateway there is nothing to find.
func (r *GatewayReconciler) release(ctx context.Context, gateway types.NamespacedName) error {
	r.waits.forget(gateway)
	return errors.Join(
		r.writeRouteStatuses(ctx, gateway, nil, nil),
		r.unpublish(ctx, gateway, nil),
	)
}

func (r *GatewayReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// publisher runs the workload publisher on the reconciler's client, with pods
// and secrets read straight from the apiserver.
func (r *GatewayReconciler) publisher() *praxis.WorkloadPublisher {
	return &praxis.WorkloadPublisher{Client: livePods{Client: r.Client, pods: r.live}, APIReader: r.live, Scheme: r.Scheme}
}

// certificatePending reports a listener whose certificate does not resolve.
func certificatePending(listeners []gatewayv1.ListenerStatus) bool {
	return slices.ContainsFunc(listeners, func(listener gatewayv1.ListenerStatus) bool {
		resolved := meta.FindStatusCondition(listener.Conditions, string(gatewayv1.ListenerConditionResolvedRefs))
		return resolved != nil && resolved.Status == metav1.ConditionFalse &&
			resolved.Reason == string(gatewayv1.ListenerReasonInvalidCertificateRef)
	})
}

func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Attach == nil || r.MarkUnserved == nil || r.Compile == nil {
		return errors.New("the gateway controller needs every step of its translator")
	}

	ctx := context.Background()
	backends, err := newBackendCache(ctx, mgr)
	if err != nil {
		return err
	}
	if err := setupIndexes(ctx, mgr.GetFieldIndexer(), backends); err != nil {
		return err
	}
	r.backends, r.cache, r.live = backends, mgr.GetCache(), mgr.GetAPIReader()

	return ctrl.NewControllerManagedBy(mgr).
		For(raw(gatewayKind)).
		Owns(&corev1.ConfigMap{}, builder.OnlyMetadata).
		Owns(&corev1.ServiceAccount{}, builder.OnlyMetadata).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(raw(gatewayClassKind), handler.EnqueueRequestsFromMapFunc(r.gatewaysOfClass),
			builder.WithPredicates(classChanges())).
		Watches(raw(httpRouteKind), handler.EnqueueRequestsFromMapFunc(r.gatewaysOfRoute)).
		Watches(raw(referenceGrantKind), handler.EnqueueRequestsFromMapFunc(r.gatewaysOfGrant)).
		// its document reaches the pods through the publisher, which a
		// change to what it says has to bring round again
		Watches(&praxisv1alpha1.Policy{}, handler.EnqueueRequestsFromMapFunc(r.gatewaysOfPolicy),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Kind(backends, &corev1.Service{},
			handler.TypedEnqueueRequestsFromMapFunc(r.gatewaysOfService))).
		WatchesRawSource(source.Kind(backends, &discoveryv1.EndpointSlice{},
			handler.TypedEnqueueRequestsFromMapFunc(r.gatewaysOfSlice))).
		WatchesRawSource(source.Kind(backends, &corev1.Namespace{},
			handler.TypedEnqueueRequestsFromMapFunc(r.gatewaysOfNamespace), namespaceLabelsChange())).
		Named("gateway").
		Complete(r)
}

// classChanges passes a class of this controller when it appears, goes, or
// starts or stops being accepted. what makes a class this controller's cannot
// change.
func classChanges() predicate.Predicate {
	// a class of this controller, and why it is refused, empty when it is not
	ours := func(obj client.Object) (string, bool) {
		rawClass, isRaw := obj.(*unstructured.Unstructured)
		if !isRaw {
			return "", false
		}
		class, unknown, err := decode[gatewayv1.GatewayClass](rawClass)
		if err != nil || !managed(class) {
			return "", false
		}
		_, refusal := classRefusal(class, unknown)
		return refusal, true
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := ours(e.Object)
			return ok
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			_, ok := ours(e.Object)
			return ok
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok := ours(e.ObjectOld)
			after, stillOurs := ours(e.ObjectNew)
			return ok && stillOurs && before != after
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// namespaceLabelsChange passes a namespace when it appears or its labels
// change, which is all a listener's namespace selector reads.
func namespaceLabelsChange() predicate.TypedPredicate[*corev1.Namespace] {
	return predicate.TypedFuncs[*corev1.Namespace]{
		CreateFunc: func(event.TypedCreateEvent[*corev1.Namespace]) bool { return true },
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.Namespace]) bool {
			return !maps.Equal(e.ObjectOld.Labels, e.ObjectNew.Labels)
		},
		DeleteFunc:  func(event.TypedDeleteEvent[*corev1.Namespace]) bool { return false },
		GenericFunc: func(event.TypedGenericEvent[*corev1.Namespace]) bool { return false },
	}
}

func (r *GatewayReconciler) gatewaysOfClass(ctx context.Context, obj client.Object) []reconcile.Request {
	gateways := rawList(gatewayKind)
	if err := r.cache.List(ctx, gateways, client.MatchingFields{indexGatewayClass: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "list gateways of class", "name", obj.GetName())
		return nil
	}
	names := make([]types.NamespacedName, 0, len(gateways.Items))
	for i := range gateways.Items {
		names = append(names, client.ObjectKeyFromObject(&gateways.Items[i]))
	}
	return requestsFor(names)
}

// gatewaysOfPolicy maps a policy to the gateways beside it whose listeners'
// request filters name it.
func (r *GatewayReconciler) gatewaysOfPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	gateways := rawList(gatewayKind)
	if err := r.cache.List(ctx, gateways, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{indexGatewayPolicies: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "list gateways of policy", "name", obj.GetName(), "namespace", obj.GetNamespace())
		return nil
	}
	names := make([]types.NamespacedName, 0, len(gateways.Items))
	for i := range gateways.Items {
		names = append(names, client.ObjectKeyFromObject(&gateways.Items[i]))
	}
	return requestsFor(names)
}

// gatewaysOfRoute maps a route to the gateways its parentRefs name and to
// those this controller wrote a status for, which a parentRef that has gone
// leaves behind.
func (r *GatewayReconciler) gatewaysOfRoute(_ context.Context, obj client.Object) []reconcile.Request {
	route, ok := decodeLoose[gatewayv1.HTTPRoute](obj)
	if !ok {
		return nil
	}
	return requestsFor(append(routeGateways(route), routeStatusGateways(route)...))
}

// gatewaysOfGrant maps a grant to the gateways whose references it can allow:
// those in a namespace it grants from that refer into its own, and those of
// the routes there that do. a grant with a field the controller does not know
// grants nothing, which they have to hear of too; having no status, the grant
// is reported in the log.
func (r *GatewayReconciler) gatewaysOfGrant(ctx context.Context, obj client.Object) []reconcile.Request {
	rawGrant, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	grant, unknown, err := decode[gatewayv1.ReferenceGrant](rawGrant)
	if err != nil {
		logf.FromContext(ctx).Error(err, "read referencegrant", "name", obj.GetName(), "namespace", obj.GetNamespace())
		return nil
	}
	if len(unknown) > 0 {
		logf.FromContext(ctx).Info("referencegrant grants nothing: "+notUnderstood("ReferenceGrant", unknown),
			"name", grant.Name, "namespace", grant.Namespace)
	}

	var affected []types.NamespacedName
	for _, from := range grant.Spec.From {
		if from.Group != gatewayv1.GroupName {
			continue
		}
		switch from.Kind {
		case kindGateway:
			gateways, err := listLoose[gatewayv1.Gateway](ctx, r.cache, gatewayKind, client.InNamespace(string(from.Namespace)))
			if err != nil {
				logf.FromContext(ctx).Error(err, "list gateways a referencegrant grants from", "namespace", from.Namespace)
				continue
			}
			for _, gateway := range gateways {
				if slices.Contains(gatewayGrantNamespaces(gateway), grant.Namespace) {
					affected = append(affected, client.ObjectKeyFromObject(gateway))
				}
			}
		case kindHTTPRoute:
			affected = append(affected, r.routeParents(ctx, func(route *gatewayv1.HTTPRoute) bool {
				return slices.Contains(routeGrantNamespaces(route), grant.Namespace)
			}, client.InNamespace(string(from.Namespace)))...)
		}
	}
	return requestsFor(affected)
}

func (r *GatewayReconciler) gatewaysOfService(ctx context.Context, service *corev1.Service) []reconcile.Request {
	return r.gatewaysOfBackend(ctx, client.ObjectKeyFromObject(service))
}

func (r *GatewayReconciler) gatewaysOfSlice(ctx context.Context, endpoints *discoveryv1.EndpointSlice) []reconcile.Request {
	service := endpoints.Labels[discoveryv1.LabelServiceName]
	if service == "" {
		return nil
	}
	return r.gatewaysOfBackend(ctx, types.NamespacedName{Namespace: endpoints.Namespace, Name: service})
}

// gatewaysOfBackend maps a service to the gateways whose routes name it.
func (r *GatewayReconciler) gatewaysOfBackend(ctx context.Context, service types.NamespacedName) []reconcile.Request {
	return requestsFor(r.routeParents(ctx, nil, client.MatchingFields{indexRouteBackends: service.String()}))
}

// gatewaysOfNamespace maps a namespace to the gateways its routes name.
func (r *GatewayReconciler) gatewaysOfNamespace(ctx context.Context, namespace *corev1.Namespace) []reconcile.Request {
	return requestsFor(r.routeParents(ctx, nil, client.InNamespace(namespace.Name)))
}

// routeParents returns the gateways named by the listed routes that match.
func (r *GatewayReconciler) routeParents(ctx context.Context, match func(*gatewayv1.HTTPRoute) bool, opts ...client.ListOption) []types.NamespacedName {
	routes, err := listLoose[gatewayv1.HTTPRoute](ctx, r.cache, httpRouteKind, opts...)
	if err != nil {
		logf.FromContext(ctx).Error(err, "list httproutes to find their gateways")
		return nil
	}
	var gateways []types.NamespacedName
	for _, route := range routes {
		if match == nil || match(route) {
			gateways = append(gateways, routeGateways(route)...)
		}
	}
	return gateways
}

// requestsFor returns one request for each gateway named.
func requestsFor(gateways []types.NamespacedName) []reconcile.Request {
	out := make([]reconcile.Request, 0, len(gateways))
	for _, gateway := range sorted(gateways, compareNames) {
		out = append(out, reconcile.Request{NamespacedName: gateway})
	}
	return out
}
