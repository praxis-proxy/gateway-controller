package gatewayapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// how soon to look again at what no watch reports
const (
	// a certificate secret that does not resolve, which the conformance suite
	// creates after the gateway that names it
	certificatePoll = 5 * time.Second
	// a name another owner holds, which stays taken until someone acts
	clashPoll = 30 * time.Second
	// the content of a listener's several certificates, which only a restart
	// brings into praxis
	rotationPoll = time.Minute
	// a configmap of a superseded mount layout, which goes once the deployment
	// has rolled out: its status normally brings the next pass, and this backs
	// that up, as the proxy controller does
	prunePoll = 15 * time.Second
)

// sooner returns the shorter of two retry intervals, zero being none.
func sooner(retry, other time.Duration) time.Duration {
	if retry == 0 || other < retry {
		return other
	}
	return retry
}

// programming is how far publishing a gateway got.
type programming struct {
	// reason is why the gateway is not programmed. empty when it is.
	reason  gatewayv1.GatewayConditionReason
	message string
	// unserved says why each listener that is not served is not
	unserved map[gatewayv1.SectionName]string
	// revision is the config revision published, empty when none was; desired
	// counts the replicas the deployment asks for, ready the ready pods, and
	// lagging names those that do not serve it yet
	revision string
	desired  int32
	ready    int
	lagging  []string
	// retry is set when nothing watched will tell that the cause has gone
	retry time.Duration
	// err is returned once the status is written, so the reconcile is retried
	err error
}

func invalid(message string) programming {
	return programming{reason: gatewayv1.GatewayReasonInvalid, message: message}
}

func pending(message string) programming {
	return programming{reason: gatewayv1.GatewayReasonPending, message: message}
}

func (p programming) condition() metav1.Condition {
	if p.reason == "" {
		return metav1.Condition{
			Type:    string(gatewayv1.GatewayConditionProgrammed),
			Status:  metav1.ConditionTrue,
			Reason:  string(gatewayv1.GatewayReasonProgrammed),
			Message: "The proxy is ready and has an address",
		}
	}
	return metav1.Condition{
		Type:    string(gatewayv1.GatewayConditionProgrammed),
		Status:  metav1.ConditionFalse,
		Reason:  string(p.reason),
		Message: p.message,
	}
}

// program compiles what attach decided, publishes it and reports how far it
// got. whatever stops a new config, the one published before goes on serving,
// unless no listener is valid and there is nothing left to serve.
func (r *GatewayReconciler) program(ctx context.Context, gateway *gatewayv1.Gateway, found *gathering,
	attached *attach.Output,
) (programming, error) {
	secrets := found.Secrets
	// a certificate from another namespace is served from a copy in the
	// gateway's, and a listener whose copy's name is taken is left out
	planned := plannedCopies(gateway, attached.Gateway, secrets)
	copies, leftOut, err := r.readCopies(ctx, gateway, planned)
	if err != nil {
		return programming{}, err
	}
	served := servedFrom(gateway.Namespace, attached.Gateway, planned, leftOut)
	compiled, err := r.Compile(served, compile.Options{Image: r.ProxyImage})
	if err != nil {
		// compile is pure, so a retry would fail the same way: the next
		// change to the gateway or its routes is what brings another pass
		logf.FromContext(ctx).Error(err, "compile gateway")
		outcome := invalid("The proxy configuration could not be generated: " + err.Error())
		outcome.unserved = unservedListeners(attached, nil)
		maps.Copy(outcome.unserved, leftOut)
		return outcome, nil
	}
	for _, rule := range compiled.Unserved {
		r.MarkUnserved(attached, rule.Listener, rule.Source, rule.Message)
	}
	// made before anything is published that mounts them
	inUse := copiesServed(gateway.Namespace, compiled, planned)
	if err := r.writeCopies(ctx, gateway, planned, inUse, copies); err != nil {
		// reported as a failed write of the workload is, unless it only lost a race
		if onlyConflicts(err) {
			return programming{}, err
		}
		outcome := programming{reason: reasonCertificatePublicationFailed, message: certificatePublicationFailed, err: err}
		outcome.unserved = unservedListeners(attached, compiled)
		maps.Copy(outcome.unserved, leftOut)
		return outcome, nil
	}

	outcome, err := r.publishCompiled(ctx, gateway, found.Policies, attached, served, compiled)
	outcome.unserved = unservedListeners(attached, compiled)
	maps.Copy(outcome.unserved, leftOut)
	if err != nil || outcome.revision == "" {
		return outcome, err
	}
	// once a config is published, the copies it does not serve go, and the
	// sources of those it does are read again, as no watch says they changed
	if inUse.Len() > 0 {
		outcome.retry = sooner(outcome.retry, rotationPoll)
	}
	return outcome, r.dropCopies(ctx, gateway, inUse)
}

// publishCompiled publishes what compile made of the gateway.
func (r *GatewayReconciler) publishCompiled(ctx context.Context, gateway *gatewayv1.Gateway,
	policies []*praxisv1alpha1.Policy, attached *attach.Output, served *ir.Gateway, compiled *compile.Output,
) (programming, error) {
	if compiled.Spec == nil {
		// a workload left in place would go on serving listeners that are
		// gone. the copies go first, as their record is one of the objects
		if err := r.dropCopies(ctx, gateway, nil); err != nil {
			return programming{}, err
		}
		if err := r.unpublish(ctx, client.ObjectKeyFromObject(gateway), nil); err != nil {
			return programming{}, err
		}
		switch {
		case attached.Gateway == nil || len(attached.Gateway.Ports) == 0:
			return invalid("No listener can be served, so there is nothing to serve: each listener's status says why"), nil
		case len(served.Ports) == 0:
			return invalid("Every valid listener is left out, so there is nothing to serve: each listener's status says why"), nil
		}
		return invalid("No valid listener compiles to Praxis configuration, so there is nothing to serve"), nil
	}

	workload, unsupported := gatewayWorkload(gateway, compiled)
	if len(unsupported) > 0 {
		return invalid(strings.Join(unsupported, "; ")), nil
	}
	outcome, err := r.publish(ctx, gateway, workload, policies)
	if err == nil && certificatesReadAtStartup(workload) {
		outcome.retry = sooner(outcome.retry, rotationPoll)
	}
	return outcome, err
}

// publish takes the workload through the publisher's steps, in its order, and
// reports the one that stopped it. the gateway is programmed only when the
// config is written and the workload is ready on its current startup
// settings; the caller adds the address. the publisher renders the policies
// given, which are those attach decided on.
func (r *GatewayReconciler) publish(ctx context.Context, gateway *gatewayv1.Gateway, workload *praxis.Workload,
	policies []*praxisv1alpha1.Policy,
) (programming, error) {
	if problems := workload.Validate(); len(problems) > 0 {
		return invalid(strings.Join(problems, "; ")), nil
	}

	publisher := r.publisherOf(policies)
	rendered, renderErr, err := publisher.Render(ctx, workload)
	if err != nil {
		return programming{}, err
	}
	if renderErr != nil {
		return invalid(renderErr.Error()), nil
	}

	// attach resolved the certificates a moment ago, and gather asked after
	// what the policies read, so one missing here went since, and the next
	// pass reports it on its listener
	if unresolved := publisher.ResolveReferences(ctx, workload, rendered); len(unresolved) > 0 {
		outcome := pending(strings.Join(unresolved, "; "))
		outcome.retry = certificatePoll
		return outcome, nil
	}

	conflict, err := publisher.ServiceFamilyConflict(ctx, workload)
	if err != nil {
		return programming{}, err
	}
	if conflict != nil {
		// of a service the gateway controls: one it does not is left to the
		// publisher's ownership guard, and reported as held
		return invalid(conflict.Error()), nil
	}

	// found before any of the workload is written and reported once, as a
	// proxy's is: the api server would refuse it on every retry
	if failure, oversized := rendered.OversizedConfigMap(); oversized {
		return programming{reason: gatewayv1.GatewayConditionReason(failure.Reason), message: failure.Message}, nil
	}

	published, err := publisher.Publish(ctx, workload, rendered)
	if err != nil {
		return r.refused(ctx, gateway, err)
	}
	// the workload of a class the gateway has left serves until this one is
	// published
	if err := r.unpublishOthers(ctx, gateway, workload.Name); err != nil {
		return programming{}, err
	}

	readiness, err := publisher.Readiness(ctx, workload, rendered)
	if err != nil {
		return programming{}, err
	}
	read := r.lagging
	if read == nil {
		read = r.laggingPods
	}
	ready, lagging, err := read(ctx, workload, rendered.Revision())
	if err != nil {
		return programming{}, fmt.Errorf("read the config revisions the pods serve: %w", err)
	}

	outcome := programming{revision: rendered.Revision(), desired: readiness.DesiredReplicas, ready: ready, lagging: lagging}
	if published.PrunePending {
		outcome.retry = prunePoll
	}
	// as a proxy's status says of its own deployment
	stalled := ""
	if readiness.RolloutFailure != "" {
		stalled = ". " + readiness.RolloutFailure
	}
	switch {
	case readiness.Ready:
	case readiness.DeploymentFound && readiness.DesiredReplicas == 0:
		outcome.reason = gatewayv1.GatewayReasonPending
		outcome.message = "The proxy's Deployment is scaled to zero, so no pod serves the Gateway"
	case readiness.UpdatedReplicas < readiness.Replicas:
		// a ready pod may be one the rollout has yet to replace
		outcome.reason = gatewayv1.GatewayReasonPending
		outcome.message = fmt.Sprintf("Waiting for the proxy to roll out: %d of %d pods run the current settings",
			readiness.UpdatedReplicas, readiness.Replicas) + stalled
	default:
		outcome.reason = gatewayv1.GatewayReasonPending
		outcome.message = fmt.Sprintf("Waiting for the proxy: %d of %d replicas ready",
			readiness.ReadyReplicas, readiness.DesiredReplicas) + stalled
	}
	return outcome, nil
}

// livePods reads pods through its own reader and everything else through its
// client. the manager's client reads pods from its cache, where the first list
// would start an informer on every pod in the cluster.
type livePods struct {
	client.Client
	pods client.Reader
}

func (c livePods) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return c.pods.Get(ctx, key, obj, opts...)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c livePods) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		return c.pods.List(ctx, list, opts...)
	}
	return c.Client.List(ctx, list, opts...)
}

// clash reports a name another owner holds: the gateway is valid, but what it
// needs cannot be created.
func clash(held string) programming {
	return programming{reason: gatewayv1.GatewayReasonNoResources, message: held, retry: clashPoll}
}

// refused tells a publish error the gateway has to report from one to retry.
// a name another owner holds is reported as held, and a write that lost a
// race is retried and nothing more: neither is a failed write. any other
// child write that failed is counted and reported by the stage it failed at,
// as a proxy's is, and retried: what the api server said of it stays in the
// log.
func (r *GatewayReconciler) refused(ctx context.Context, gateway *gatewayv1.Gateway, publishErr error) (programming, error) {
	if apierrors.IsConflict(publishErr) {
		held, err := r.conflictHolder(ctx, gateway, publishErr)
		if err != nil {
			return programming{}, err
		}
		if held == "" {
			return programming{}, publishErr
		}
		return clash(held), nil
	}
	failure, ok := r.publisher().FailedPublication(publishErr)
	if !ok {
		return programming{}, publishErr
	}
	return programming{reason: gatewayv1.GatewayConditionReason(failure.Reason), message: failure.Message, err: publishErr}, nil
}

// conflictHolder describes the object a conflict names when the gateway does
// not control it. the publisher's ownership guard and a lost update are both
// conflicts, and only the first is the gateway's to report.
func (r *GatewayReconciler) conflictHolder(ctx context.Context, gateway *gatewayv1.Gateway, conflict error) (string, error) {
	status, ok := errors.AsType[*apierrors.StatusError](conflict)
	if !ok || status.ErrStatus.Details == nil {
		return "", nil
	}

	var (
		obj  client.Object
		kind string
	)
	switch status.ErrStatus.Details.Kind {
	case "configmaps":
		obj, kind = &corev1.ConfigMap{}, kindConfigMap
	case "serviceaccounts":
		obj, kind = &corev1.ServiceAccount{}, kindServiceAccount
	case "deployments":
		obj, kind = &appsv1.Deployment{}, "Deployment"
	case "services":
		obj, kind = &corev1.Service{}, kindService
	default:
		return "", nil
	}
	return r.heldBy(ctx, gateway, obj, kind, status.ErrStatus.Details.Name)
}

// heldBy describes who controls the object of that name in the gateway's
// namespace. empty when the gateway does, or when there is no such object.
func (r *GatewayReconciler) heldBy(ctx context.Context, gateway *gatewayv1.Gateway, obj client.Object, kind, name string) (string, error) {
	err := r.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get %s %s: %w", kind, name, err)
	}
	if metav1.IsControlledBy(obj, gateway) {
		return "", nil
	}

	owner := "has no controller"
	if ref := metav1.GetControllerOf(obj); ref != nil {
		owner = fmt.Sprintf("is controlled by %s %q", ref.Kind, ref.Name)
	}
	return fmt.Sprintf("%s %q exists and %s: the Gateway does not adopt or overwrite it", kind, name, owner), nil
}

// addresses reads what the load balancer gave the published service. one the
// gateway does not control, or one on its way out, gives it nothing.
func (r *GatewayReconciler) addresses(ctx context.Context, gateway *gatewayv1.Gateway) ([]gatewayv1.GatewayStatusAddress, error) {
	var service corev1.Service
	key := types.NamespacedName{Namespace: gateway.Namespace, Name: gatewayWorkloadName(gateway)}
	err := r.Get(ctx, key, &service)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get service: %w", err)
	}
	if !metav1.IsControlledBy(&service, gateway) || !service.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return serviceAddresses(&service), nil
}

// unpublish deletes what the layer published for the gateway of that name.
// the names follow the class, which a gateway that has left it no longer
// tells, so the objects are found by their controller in the manager's
// cache, which holds the services and deployments that carry the managed-by
// label and the metadata of configmaps and serviceaccounts. each delete is of
// the object as read: one changed since, orphaned by a deletion that asked
// for that for example, conflicts and is looked at again. keep, when set,
// spares what it reports.
func (r *GatewayReconciler) unpublish(ctx context.Context, gateway types.NamespacedName, keep func(client.Object) bool) error {
	var errs []error
	for _, list := range []client.ObjectList{
		&corev1.ServiceList{}, &appsv1.DeploymentList{}, metaListOf(kindServiceAccount), metaListOf(kindConfigMap),
	} {
		err := r.cache.List(ctx, list, client.InNamespace(gateway.Namespace),
			client.MatchingFields{indexOwnerGateway: gateway.Name})
		if err != nil {
			errs = append(errs, fmt.Errorf("list published %T: %w", list, err))
			continue
		}
		items, err := meta.ExtractList(list)
		if err != nil {
			errs = append(errs, fmt.Errorf("read published %T: %w", list, err))
			continue
		}
		for _, item := range items {
			obj, ok := item.(client.Object)
			if !ok {
				continue
			}
			if partial, ok := obj.(*metav1.PartialObjectMetadata); ok {
				// an item of a list does not say its kind, which keep and the delete need
				kind := list.GetObjectKind().GroupVersionKind()
				kind.Kind = strings.TrimSuffix(kind.Kind, "List")
				partial.SetGroupVersionKind(kind)
			}
			if !obj.GetDeletionTimestamp().IsZero() || (keep != nil && keep(obj)) {
				continue
			}
			err := r.Delete(ctx, obj, client.Preconditions{
				UID:             new(obj.GetUID()),
				ResourceVersion: new(obj.GetResourceVersion()),
			})
			if client.IgnoreNotFound(err) != nil {
				errs = append(errs, fmt.Errorf("delete published %T %s: %w", obj, obj.GetName(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// unpublishOthers deletes what the gateway published under a workload name
// other than this one, which a move to another class of this controller
// leaves behind. the record of its copies stays, as the copies follow the
// gateway's name alone, and so does what it does not control.
func (r *GatewayReconciler) unpublishOthers(ctx context.Context, gateway *gatewayv1.Gateway, workload string) error {
	return r.unpublish(ctx, client.ObjectKeyFromObject(gateway), func(obj client.Object) bool {
		if !metav1.IsControlledBy(obj, gateway) {
			return true
		}
		name := obj.GetName()
		// all but a configmap take the workload's name
		if obj.GetObjectKind().GroupVersionKind().Kind != kindConfigMap {
			return name == workload
		}
		if name == copyRecordName(gateway.Name) {
			return true
		}
		// the workload's configmaps, with those of an earlier mount layout,
		// which pruneOrphanConfigMaps deletes once the deployment has rolled out
		for _, base := range []string{workload + "-config", workload + "-policies"} {
			if name == base || strings.HasPrefix(name, base+"-") {
				return true
			}
		}
		return false
	})
}
