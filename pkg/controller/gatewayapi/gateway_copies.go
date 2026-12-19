package gatewayapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// how Programmed reports a copy that could not be written, in the words the
// publisher has for a child of the workload
const (
	reasonCertificatePublicationFailed = gatewayv1.GatewayConditionReason("CertificatePublicationFailed")
	certificatePublicationFailed       = "Publication failed at stage certificate. The controller will retry."
)

// a pod mounts only Secrets of its own namespace, so a listener certificate
// that a grant lets the gateway take from another is copied into the
// gateway's and served from there. a stopgap: the private key then also sits
// in the gateway's namespace, until certificates reach the proxy from the
// control plane. secrets are neither listed nor watched: each copy is made
// from the source as gather read it, and the names of the copies that may
// exist are recorded on a configmap the gateway owns, so each can be deleted
// by name once it is not needed.
const (
	// marks a secret as a copy, for the admission policy that bounds the
	// manager's secret writes
	certificateCopyLabel = "praxis.io/certificate-copy"
	// name the secret a copy was made from
	copySourceNamespaceAnnotation = "praxis.io/certificate-source-namespace"
	copySourceNameAnnotation      = "praxis.io/certificate-source-name"
	// the record's key, which lists the copies one name a line
	copiesKey = "copies"
)

// certificateCopy is the copy a gateway's listeners serve one certificate
// from.
type certificateCopy struct {
	source *corev1.Secret
	// those it is made for, in spec order
	listeners []gatewayv1.SectionName
}

// nameWithHash names an object of the gateway's in its namespace: as much of
// readable as fits in a dns subdomain, then a hash of key, which tells apart
// two whose readable parts are the same.
func nameWithHash(readable, key string) string {
	sum := sha256.Sum256([]byte(key))
	tail := "-" + hex.EncodeToString(sum[:])[:nameHashLength]
	prefix := readable[:min(len(readable), validation.DNS1123SubdomainMaxLength-len(tail))]
	return strings.TrimRight(prefix, "-.") + tail
}

// copyName names the copy of a source secret for a gateway, from both.
func copyName(gateway string, source types.NamespacedName) string {
	// no name holds a slash, so no two sources hash the same input
	return nameWithHash(gateway+"-"+source.Namespace+"-"+source.Name, gateway+"/"+source.Namespace+"/"+source.Name)
}

// copyRecordName names the configmap that records a gateway's copies.
func copyRecordName(gateway string) string {
	if name := gateway + "-certificate-copies"; len(validation.IsDNS1123Subdomain(name)) == 0 {
		return name
	}
	return nameWithHash(gateway+"-certificate-copies", gateway)
}

// plannedCopies returns, by name, the copies the gateway's listeners need:
// one for each certificate attach resolved in another namespace, from the
// secret gather read.
func plannedCopies(gateway *gatewayv1.Gateway, attached *ir.Gateway, secrets []*corev1.Secret) map[string]*certificateCopy {
	if attached == nil {
		return nil
	}
	read := make(map[types.NamespacedName]*corev1.Secret, len(secrets))
	for _, secret := range secrets {
		read[client.ObjectKeyFromObject(secret)] = secret
	}
	planned := map[string]*certificateCopy{}
	for _, port := range attached.Ports {
		for _, listener := range port.Listeners {
			ref := listener.Certificate
			if ref == nil || ref.Namespace == gateway.Namespace {
				continue
			}
			key := types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}
			source, found := read[key]
			if !found {
				// attach resolved it from what gather read, so this cannot be
				continue
			}
			name := copyName(gateway.Name, key)
			if planned[name] == nil {
				planned[name] = &certificateCopy{source: source}
			}
			planned[name].listeners = append(planned[name].listeners, gatewayv1.SectionName(listener.Name))
		}
	}
	return planned
}

// servedFrom returns the gateway as it is served: each certificate from
// another namespace replaced by its copy, and without the listeners refused.
// what attach made is left as it was, for the statuses it reports.
func servedFrom(namespace string, attached *ir.Gateway, planned map[string]*certificateCopy,
	refused map[gatewayv1.SectionName]string,
) *ir.Gateway {
	if attached == nil {
		return nil
	}
	copied := map[gatewayv1.SectionName]string{}
	for name, planned := range planned {
		for _, listener := range planned.listeners {
			copied[listener] = name
		}
	}
	served := &ir.Gateway{}
	for _, port := range attached.Ports {
		kept := port
		kept.Listeners = nil
		for _, listener := range port.Listeners {
			section := gatewayv1.SectionName(listener.Name)
			if _, out := refused[section]; out {
				continue
			}
			if name, ok := copied[section]; ok {
				listener.Certificate = &ir.SecretRef{Namespace: namespace, Name: name}
			}
			kept.Listeners = append(kept.Listeners, listener)
		}
		// a port is never without listeners
		if len(kept.Listeners) > 0 {
			served.Ports = append(served.Ports, kept)
		}
	}
	return served
}

// errRecordHeld is a record name some other owner holds.
var errRecordHeld = errors.New("held by another owner")

// copyRecord reads the record of the gateway's copies: nil when there is
// none, and errRecordHeld when its name is some other owner's. the cache
// says whether there is one, and the apiserver what it holds now: a copy
// recorded a moment ago must not be missed.
func (r *GatewayReconciler) copyRecord(ctx context.Context, gateway *gatewayv1.Gateway) (*corev1.ConfigMap, []string, error) {
	key := types.NamespacedName{Namespace: gateway.Namespace, Name: copyRecordName(gateway.Name)}
	found, err := get(ctx, r.cache, key, configMapMeta())
	if err != nil || !found {
		return nil, nil, err
	}
	record := &corev1.ConfigMap{}
	if found, err = get(ctx, r.Client, key, record); err != nil || !found {
		return nil, nil, err
	}
	if !metav1.IsControlledBy(record, gateway) {
		return record, nil, errRecordHeld
	}
	return record, strings.Fields(record.Data[copiesKey]), nil
}

// saveCopyRecord makes the record list names, creating it for the first and
// deleting it once there are none. each write is of the record as read.
func (r *GatewayReconciler) saveCopyRecord(ctx context.Context, gateway *gatewayv1.Gateway, record *corev1.ConfigMap,
	names []string,
) error {
	names = sorted(names, strings.Compare)
	switch {
	case record == nil && len(names) == 0:
		return nil
	case record == nil:
		record = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: copyRecordName(gateway.Name), Namespace: gateway.Namespace,
			Labels: map[string]string{managedByLabel: managedByValue},
		}}
		if err := controllerutil.SetControllerReference(gateway, record, r.Scheme); err != nil {
			return fmt.Errorf("own the record of certificate copies: %w", err)
		}
		record.Data = map[string]string{copiesKey: strings.Join(names, "\n")}
		if err := r.Create(ctx, record); err != nil {
			return fmt.Errorf("create the record of certificate copies: %w", err)
		}
	case len(names) == 0:
		err := r.Delete(ctx, record, client.Preconditions{UID: new(record.UID), ResourceVersion: new(record.ResourceVersion)})
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete the record of certificate copies: %w", err)
		}
	case record.Data[copiesKey] != strings.Join(names, "\n"):
		record.Data = map[string]string{copiesKey: strings.Join(names, "\n")}
		if err := r.Update(ctx, record); err != nil {
			return fmt.Errorf("update the record of certificate copies: %w", err)
		}
	}
	return nil
}

// copyState is what is found where a gateway's copies go.
type copyState struct {
	record   *corev1.ConfigMap
	recorded []string
	// each planned copy found, the gateway's, by name
	found map[string]*corev1.Secret
}

// readCopies reads where the planned copies go: their record and each copy's
// name. a name some other owner holds is left as it is, and the listeners
// that want it are refused, saying why.
func (r *GatewayReconciler) readCopies(ctx context.Context, gateway *gatewayv1.Gateway,
	planned map[string]*certificateCopy,
) (*copyState, map[gatewayv1.SectionName]string, error) {
	state := &copyState{found: map[string]*corev1.Secret{}}
	refused := map[gatewayv1.SectionName]string{}
	if len(planned) == 0 {
		return state, refused, nil
	}
	refuse := func(copy *certificateCopy, why string) {
		for _, listener := range copy.listeners {
			refused[listener] = why
		}
	}

	var err error
	state.record, state.recorded, err = r.copyRecord(ctx, gateway)
	if errors.Is(err, errRecordHeld) {
		held := fmt.Sprintf("ConfigMap %q, where the Gateway records its certificate copies, %s: "+
			"the Gateway does not adopt or overwrite it", state.record.Name, controlledBy(state.record))
		for _, copy := range planned {
			refuse(copy, certificateCopied(copy.source)+", and "+held)
		}
		return state, refused, nil
	}
	if err != nil {
		return nil, nil, err
	}

	for _, name := range slices.Sorted(maps.Keys(planned)) {
		existing := &corev1.Secret{}
		found, err := get(ctx, r.Client, types.NamespacedName{Namespace: gateway.Namespace, Name: name}, existing)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case !found:
		case metav1.IsControlledBy(existing, gateway):
			state.found[name] = existing
		default:
			refuse(planned[name], fmt.Sprintf("%s, and Secret %q there %s: the Gateway does not adopt or overwrite it",
				certificateCopied(planned[name].source), name, controlledBy(existing)))
		}
	}
	return state, refused, nil
}

// writeCopies makes each copy needed, or brings it in line with its source,
// and records every copy that may exist before it makes any.
func (r *GatewayReconciler) writeCopies(ctx context.Context, gateway *gatewayv1.Gateway,
	planned map[string]*certificateCopy, needed sets.Set[string], state *copyState,
) error {
	if needed.Len() == 0 {
		return nil
	}
	// recorded first, so no copy is ever left unrecorded
	if want := sets.New(state.recorded...).Union(needed); want.Len() > len(state.recorded) {
		if err := r.saveCopyRecord(ctx, gateway, state.record, sets.List(want)); err != nil {
			return err
		}
	}
	for _, name := range sets.List(needed) {
		if err := r.writeCopy(ctx, gateway, name, planned[name].source, state.found[name]); err != nil {
			return err
		}
	}
	return nil
}

// writeCopy creates the copy of source, or updates the copy found when it no
// longer matches.
func (r *GatewayReconciler) writeCopy(ctx context.Context, gateway *gatewayv1.Gateway, name string,
	source, found *corev1.Secret,
) error {
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: gateway.Namespace,
			// none of the gateway's infrastructure labels and annotations, here
			// or on the record: a copy holds a private key, and the gateway's
			// author must not steer what other controllers do with it
			Labels: map[string]string{managedByLabel: managedByValue, certificateCopyLabel: "true"},
			Annotations: map[string]string{
				copySourceNamespaceAnnotation: source.Namespace, copySourceNameAnnotation: source.Name,
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       source.Data[corev1.TLSCertKey],
			corev1.TLSPrivateKeyKey: source.Data[corev1.TLSPrivateKeyKey],
		},
	}
	if err := controllerutil.SetControllerReference(gateway, desired, r.Scheme); err != nil {
		return fmt.Errorf("own the certificate copy %s: %w", desired.Name, err)
	}
	if found == nil {
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("copy certificate Secret %s to %s: %w", client.ObjectKeyFromObject(source), name, err)
		}
		return nil
	}

	updated := found.DeepCopy()
	updated.Data = desired.Data
	updated.Labels = mergedStrings(updated.Labels, desired.Labels)
	updated.Annotations = mergedStrings(updated.Annotations, desired.Annotations)
	if equality.Semantic.DeepEqual(updated, found) {
		return nil
	}
	if err := r.Update(ctx, updated); err != nil {
		return fmt.Errorf("update the copy %s of certificate Secret %s: %w", name, client.ObjectKeyFromObject(source), err)
	}
	return nil
}

// dropCopies deletes every recorded copy of the gateway's that is not kept,
// and records what is left. a copy some other owner has taken since is left
// alone.
func (r *GatewayReconciler) dropCopies(ctx context.Context, gateway *gatewayv1.Gateway, keep sets.Set[string]) error {
	record, recorded, err := r.copyRecord(ctx, gateway)
	if errors.Is(err, errRecordHeld) {
		return nil
	}
	if err != nil || record == nil {
		return err
	}
	var errs []error
	for _, name := range recorded {
		if keep.Has(name) {
			continue
		}
		copied := &corev1.Secret{}
		found, err := get(ctx, r.Client, types.NamespacedName{Namespace: gateway.Namespace, Name: name}, copied)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !found || !metav1.IsControlledBy(copied, gateway) {
			continue
		}
		err = r.Delete(ctx, copied, client.Preconditions{UID: new(copied.UID), ResourceVersion: new(copied.ResourceVersion)})
		if client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete certificate copy %s: %w", name, err))
		}
	}
	if len(errs) > 0 {
		// recorded still, to be deleted on the next pass
		return errors.Join(errs...)
	}
	return r.saveCopyRecord(ctx, gateway, record, sets.List(keep.Intersection(sets.New(recorded...))))
}

// copiesServed returns the copies the compiled listeners serve.
func copiesServed(namespace string, compiled *compile.Output, planned map[string]*certificateCopy) sets.Set[string] {
	served := sets.New[string]()
	for _, extras := range compiled.Listeners {
		for _, certificate := range extras.Certificates {
			if certificate.Secret.Namespace == namespace && planned[certificate.Secret.Name] != nil {
				served.Insert(certificate.Secret.Name)
			}
		}
	}
	return served
}

// certificateCopied says that a listener's certificate is served from a copy.
func certificateCopied(source *corev1.Secret) string {
	return fmt.Sprintf("certificate Secret %s is in another namespace, so it is copied into the Gateway's to be served",
		client.ObjectKeyFromObject(source))
}

// controlledBy describes who controls an object.
func controlledBy(obj client.Object) string {
	if ref := metav1.GetControllerOf(obj); ref != nil {
		return fmt.Sprintf("is controlled by %s %q", ref.Kind, ref.Name)
	}
	return "has no controller"
}

// mergedStrings returns base with every key of extra set as extra has it.
func mergedStrings(base, extra map[string]string) map[string]string {
	merged := maps.Clone(base)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, extra)
	return merged
}
