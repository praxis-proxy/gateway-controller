package gatewayapi

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func TestCopyName(t *testing.T) {
	t.Parallel()

	shared := types.NamespacedName{Namespace: "certs", Name: "shared"}
	name := copyName("edge", shared)
	if !strings.HasPrefix(name, "edge-certs-shared-") || name != copyName("edge", shared) {
		t.Errorf("copyName() = %q, want edge-certs-shared- and a hash, the same each time", name)
	}
	// names that join the same way still differ
	if copyName("a-b", types.NamespacedName{Namespace: "c", Name: "d"}) == copyName("a", types.NamespacedName{Namespace: "b-c", Name: "d"}) {
		t.Error("two sources that join the same way share a copy")
	}
	if copyName("edge", shared) == copyName("other", shared) {
		t.Error("two gateways share a copy of one source")
	}

	longest := strings.Repeat("g", validation.DNS1123SubdomainMaxLength)
	for _, name := range []string{
		copyName(longest, types.NamespacedName{Namespace: strings.Repeat("n", 63), Name: strings.Repeat("s", 253)}),
		copyName("a.b", types.NamespacedName{Namespace: "c", Name: "d.e"}),
		copyRecordName(longest),
		copyRecordName("edge"),
	} {
		if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
			t.Errorf("%q is not a Secret or ConfigMap name: %v", name, problems)
		}
	}
	if got := copyRecordName("edge"); got != "edge-certificate-copies" {
		t.Errorf("copyRecordName() = %q", got)
	}
}

func TestPlannedCopiesAndServedFrom(t *testing.T) {
	t.Parallel()

	gateway := testGateway()
	listener := func(name, namespace, secret string) ir.Listener {
		listener := ir.Listener{Name: name}
		if secret != "" {
			listener.Certificate = &ir.SecretRef{Namespace: namespace, Name: secret}
		}
		return listener
	}
	attached := &ir.Gateway{Ports: []ir.Port{
		{Number: 8080, Listeners: []ir.Listener{listener("http", "", "")}},
		{Number: 8443, Listeners: []ir.Listener{
			listener("own", testNamespace, "own"), listener("a", "certs", "shared"), listener("b", "certs", "shared"),
		}},
		{Number: 9443, Listeners: []ir.Listener{listener("clashing", "certs", "other")}},
	}}
	secrets := []*corev1.Secret{sourceSecret("shared", "shared"), sourceSecret("other", "other")}

	planned := plannedCopies(gateway, attached, secrets)
	shared, other := copyName(gateway.Name, types.NamespacedName{Namespace: "certs", Name: "shared"}),
		copyName(gateway.Name, types.NamespacedName{Namespace: "certs", Name: "other"})
	if got := slices.Sorted(maps.Keys(planned)); !slices.Equal(got, sorted([]string{shared, other}, strings.Compare)) {
		t.Fatalf("planned %v, want a copy of each source", got)
	}
	if got := planned[shared].listeners; !slices.Equal(got, []gatewayv1.SectionName{"a", "b"}) {
		t.Errorf("the shared copy is for %v, want both listeners", got)
	}

	served := servedFrom(testNamespace, attached, planned, map[gatewayv1.SectionName]string{"clashing": "held"})
	if len(served.Ports) != 2 {
		t.Fatalf("served %d ports, want the clashing listener's left out", len(served.Ports))
	}
	for _, listener := range served.Ports[1].Listeners {
		want := testNamespace + "/" + map[string]string{"own": "own", "a": shared, "b": shared}[listener.Name]
		if got := listener.Certificate.Namespace + "/" + listener.Certificate.Name; got != want {
			t.Errorf("%s serves %s, want %s", listener.Name, got, want)
		}
	}
	if got := attached.Ports[1].Listeners[1].Certificate.Namespace; got != "certs" {
		t.Error("servedFrom changed what attach made")
	}
}

// sourceSecret is a kubernetes.io/tls Secret in namespace certs, with a key
// beyond the two a listener serves.
func sourceSecret(name, content string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "certs"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey: []byte(content + " certificate"), corev1.TLSPrivateKeyKey: []byte(content + " key"),
			"ca.crt": []byte("ca"),
		},
	}
}

// copied is the test gateway with an https listener whose certificate is in
// namespace certs, and a translation in which attach resolves it, as it does
// with a grant, and compile serves what it is given. source names the
// secret, and can be changed between reconciles.
func copied(source *string) (*gatewayv1.Gateway, *translation) {
	gateway := testGateway(func(gateway *gatewayv1.Gateway) {
		gateway.Spec.Listeners = append(gateway.Spec.Listeners, gatewayv1.Listener{
			Name: "https", Port: 8443, Protocol: gatewayv1.HTTPSProtocolType,
			TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{
				{Name: gatewayv1.ObjectName(*source), Namespace: new(gatewayv1.Namespace("certs"))},
			}},
		})
	})
	tr := &translation{
		attached: func(out *attach.Output) {
			for i := range out.Gateway.Ports {
				for j := range out.Gateway.Ports[i].Listeners {
					if listener := &out.Gateway.Ports[i].Listeners[j]; listener.Name == "https" && *source != "" {
						listener.Certificate = &ir.SecretRef{Namespace: "certs", Name: *source}
					}
				}
			}
		},
		compileFrom: func(served *ir.Gateway) *compile.Output {
			// as compile makes nothing of no listener
			if len(served.Ports) == 0 {
				return &compile.Output{}
			}
			compiled := compiledListener(testImage)
			compiled.Spec.Listeners, compiled.Listeners = nil, map[string]compile.ListenerExtras{}
			for _, port := range served.Ports {
				name := "port-" + strconv.Itoa(int(port.Number))
				compiled.Spec.Listeners = append(compiled.Spec.Listeners, praxisv1alpha1.Listener{
					Name: name, Port: port.Number, FilterChains: []string{"routes"},
				})
				extras := compile.ListenerExtras{ServicePort: port.Number}
				for _, listener := range port.Listeners {
					if listener.Certificate != nil {
						extras.Certificates = append(extras.Certificates, compile.Certificate{Secret: *listener.Certificate})
					}
				}
				compiled.Listeners[name] = extras
			}
			return compiled
		},
	}
	return gateway, tr
}

func copyKey(source string) types.NamespacedName {
	return types.NamespacedName{
		Namespace: testNamespace, Name: copyName(testGatewayKey.Name, types.NamespacedName{Namespace: "certs", Name: source}),
	}
}

var recordKey = types.NamespacedName{Namespace: testNamespace, Name: copyRecordName(testGatewayKey.Name)}

// recordedCopies reads the record of the gateway's copies, nil when there is none.
func recordedCopies(t *testing.T, c client.Client) []string {
	t.Helper()

	record := &corev1.ConfigMap{}
	if err := c.Get(t.Context(), recordKey, record); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		t.Fatalf("get the record: %v", err)
	}
	if !metav1.IsControlledBy(record, storedGateway(t, c)) {
		t.Errorf("the record's controller = %+v, want the gateway", metav1.GetControllerOf(record))
	}
	return strings.Fields(record.Data[copiesKey])
}

func requireNoCopy(t *testing.T, c client.Client, source string) {
	t.Helper()

	if err := c.Get(t.Context(), copyKey(source), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("get the copy of %s = %v, want it gone", source, err)
	}
}

func TestReconcileServesACertificateFromAnotherNamespaceFromACopy(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	// the record is written before the copy, so a copy is never unrecorded
	var recordedFirst bool
	c := workloadClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				record := &corev1.ConfigMap{}
				recordedFirst = inner.Get(ctx, recordKey, record) == nil &&
					slices.Contains(strings.Fields(record.Data[copiesKey]), obj.GetName())
			}
			return inner.Create(ctx, obj, opts...)
		},
	}, gateway, sourceSecret(source, "first"))

	result := mustReconcileGateway(t, c, tr)

	copy := stored(t, c, &corev1.Secret{}, copyKey(source))
	if copy.Type != corev1.SecretTypeTLS ||
		!maps.EqualFunc(copy.Data, map[string][]byte{"tls.crt": []byte("first certificate"), "tls.key": []byte("first key")}, slices.Equal) {
		t.Errorf("copy = %s %v, want tls.crt and tls.key alone", copy.Type, copy.Data)
	}
	if copy.Labels[managedByLabel] != managedByValue || copy.Labels[certificateCopyLabel] != "true" {
		t.Errorf("copy labels = %v, want managed-by and the copy label", copy.Labels)
	}
	if copy.Annotations[copySourceNamespaceAnnotation] != "certs" || copy.Annotations[copySourceNameAnnotation] != source {
		t.Errorf("copy annotations = %v, want the source named", copy.Annotations)
	}
	if !metav1.IsControlledBy(copy, storedGateway(t, c)) {
		t.Errorf("copy controller = %+v, want the gateway", metav1.GetControllerOf(copy))
	}
	if !recordedFirst {
		t.Error("the copy was made before the record listed it")
	}
	if got := recordedCopies(t, c); !slices.Equal(got, []string{copyKey(source).Name}) {
		t.Errorf("recorded %v, want the copy", got)
	}

	// served from the copy, as a certificate of the gateway's namespace
	listener := tr.compiledFrom.Ports[1].Listeners[0]
	if got := *listener.Certificate; got != (ir.SecretRef{Namespace: testNamespace, Name: copyKey(source).Name}) {
		t.Errorf("compiled https with %+v, want the copy", got)
	}
	deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey)
	if !slices.ContainsFunc(deploy.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Secret != nil && volume.Secret.SecretName == copyKey(source).Name
	}) {
		t.Errorf("volumes = %+v, want the copy mounted", deploy.Spec.Template.Spec.Volumes)
	}
	if https := storedGateway(t, c).Status.Listeners[1]; slices.ContainsFunc(https.Conditions, func(condition metav1.Condition) bool {
		return condition.Type == string(gatewayv1.ListenerConditionProgrammed) && condition.Reason == string(gatewayv1.ListenerReasonInvalid)
	}) {
		t.Errorf("https = %+v, want it served", https)
	}
	// no watch says a source changed, so it is read again
	if result.RequeueAfter == 0 || result.RequeueAfter > rotationPoll {
		t.Errorf("RequeueAfter = %s, want a look within %s", result.RequeueAfter, rotationPoll)
	}

	// a changed source reaches the copy on the next pass
	changed := sourceSecret(source, "second")
	changed.ResourceVersion = stored(t, c, &corev1.Secret{}, types.NamespacedName{Namespace: "certs", Name: source}).ResourceVersion
	if err := c.Update(t.Context(), changed); err != nil {
		t.Fatalf("update the source: %v", err)
	}
	mustReconcileGateway(t, c, tr)
	if got := stored(t, c, &corev1.Secret{}, copyKey(source)).Data["tls.crt"]; string(got) != "second certificate" {
		t.Errorf("copy tls.crt = %q after the source changed, want the new one", got)
	}
}

// a copy goes once nothing serves it: the reference changes, then the grant
// goes, which attach reports by resolving no certificate
// a copy holds a private key, so neither it nor its record carries the
// gateway's infrastructure labels and annotations, which what it runs does
func TestReconcilePutsNoInfrastructureMetadataOnCopies(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
		Labels:      map[gatewayv1.LabelKey]gatewayv1.LabelValue{"example.com/team": "edge"},
		Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/owner": "edge-team"},
	}
	c := workloadClient(t, interceptor.Funcs{}, gateway, sourceSecret(source, "first"))
	mustReconcileGateway(t, c, tr)

	secret := stored(t, c, &corev1.Secret{}, copyKey(source))
	if want := map[string]string{managedByLabel: managedByValue, certificateCopyLabel: "true"}; !maps.Equal(secret.Labels, want) {
		t.Errorf("copy labels = %v, want %v", secret.Labels, want)
	}
	want := map[string]string{copySourceNamespaceAnnotation: "certs", copySourceNameAnnotation: source}
	if !maps.Equal(secret.Annotations, want) {
		t.Errorf("copy annotations = %v, want %v", secret.Annotations, want)
	}
	record := stored(t, c, &corev1.ConfigMap{}, recordKey)
	if want := map[string]string{managedByLabel: managedByValue}; !maps.Equal(record.Labels, want) || len(record.Annotations) != 0 {
		t.Errorf("record labels = %v, annotations = %v, want %v and none", record.Labels, record.Annotations, want)
	}
	if deploy := stored(t, c, &appsv1.Deployment{}, testWorkloadKey); deploy.Labels["example.com/team"] != "edge" {
		t.Errorf("deployment labels = %v, want the infrastructure's", deploy.Labels)
	}
}

func TestReconcileDeletesACopyNoLongerServed(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	c := workloadClient(t, interceptor.Funcs{}, gateway, sourceSecret("shared", "shared"),
		sourceSecret("other", "other"))
	mustReconcileGateway(t, c, tr)

	source = "other"
	updated := storedGateway(t, c)
	updated.Spec.Listeners[1].TLS.CertificateRefs[0].Name = "other"
	if err := c.Update(t.Context(), updated); err != nil {
		t.Fatalf("update the gateway: %v", err)
	}
	mustReconcileGateway(t, c, tr)
	requireNoCopy(t, c, "shared")
	stored(t, c, &corev1.Secret{}, copyKey("other"))
	if got := recordedCopies(t, c); !slices.Equal(got, []string{copyKey("other").Name}) {
		t.Errorf("recorded %v, want the new copy alone", got)
	}

	source = ""
	result := mustReconcileGateway(t, c, tr)
	requireNoCopy(t, c, "other")
	if got := recordedCopies(t, c); got != nil {
		t.Errorf("recorded %v with no copy left, want no record", got)
	}
	if result.RequeueAfter == rotationPoll {
		t.Error("a gateway without copies still looks again for their sources")
	}
}

// a name some other owner holds is never written, and the listener that
// wants it is refused, saying why, while the rest are served
func TestReconcileRefusesAListenerWhoseCopyIsTaken(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	taken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: copyKey(source).Name, Namespace: testNamespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{"tls.crt": []byte("theirs"), "tls.key": []byte("theirs")},
	}
	var writes sent
	c := workloadClient(t, writes.funcs(), gateway, sourceSecret(source, "shared"), taken)
	mustReconcileGateway(t, c, tr)

	if got := stored(t, c, &corev1.Secret{}, copyKey(source)); string(got.Data["tls.crt"]) != "theirs" || got.OwnerReferences != nil {
		t.Errorf("the taken Secret = %+v, want it as it was", got)
	}
	if got := recordedCopies(t, c); got != nil {
		t.Errorf("recorded %v, want the taken name left out", got)
	}
	https := requireCondition(t, storedGateway(t, c).Status.Listeners[1].Conditions,
		string(gatewayv1.ListenerConditionProgrammed), metav1.ConditionFalse, string(gatewayv1.ListenerReasonInvalid), 1)
	if want := "certificate Secret certs/shared is in another namespace, so it is copied into the Gateway's to be served, " +
		"and Secret \"" + copyKey(source).Name + "\" there has no controller: the Gateway does not adopt or overwrite it"; https.Message != want {
		t.Errorf("https message = %q, want %q", https.Message, want)
	}
	if ports := tr.compiledFrom.Ports; len(ports) != 1 || ports[0].Listeners[0].Name != "http" {
		t.Errorf("compiled %+v, want the http listener alone", ports)
	}
	if got := published(t, c); len(got) != 4 {
		t.Errorf("published %d objects, want the rest served", len(got))
	}

	// a record that lists a name another owner has taken since leaves it be
	if err := (&GatewayReconciler{Client: c, Scheme: c.Scheme(), cache: c}).saveCopyRecord(t.Context(),
		storedGateway(t, c), nil, []string{copyKey(source).Name}); err != nil {
		t.Fatalf("record the taken name: %v", err)
	}
	source = ""
	mustReconcileGateway(t, c, tr)
	stored(t, c, &corev1.Secret{}, copyKey("shared"))
}

// a gateway that leaves the class takes its copies with it; a deleted one
// leaves them to the garbage collector, as it does what it published
func TestReconcileTakesBackCopies(t *testing.T) {
	t.Parallel()

	t.Run("when the gateway leaves the class", func(t *testing.T) {
		t.Parallel()

		source := "shared"
		gateway, tr := copied(&source)
		other := testClass(otherController)
		other.Name = "other"
		// fails every read of the record while set
		var failure error
		c := workloadClient(t, interceptor.Funcs{
			Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && key == recordKey && failure != nil {
					return failure
				}
				return inner.Get(ctx, key, obj, opts...)
			},
		}, gateway, sourceSecret(source, "shared"), other)
		mustReconcileGateway(t, c, tr)

		moved := storedGateway(t, c)
		moved.Spec.GatewayClassName = "other"
		if err := c.Update(t.Context(), moved); err != nil {
			t.Fatalf("move the gateway: %v", err)
		}
		// a pass that cannot read the record keeps both for the next
		failure = errors.New("apiserver unavailable")
		if _, err := reconcileGateway(t, c, tr); !errors.Is(err, failure) {
			t.Errorf("Reconcile() error = %v, want %v", err, failure)
		}
		failure = nil
		stored(t, c, &corev1.Secret{}, copyKey(source))
		if got := recordedCopies(t, c); !slices.Equal(got, []string{copyKey(source).Name}) {
			t.Errorf("recorded %v after the record could not be read, want the copy still recorded", got)
		}

		mustReconcileGateway(t, c, tr)
		requireNoCopy(t, c, source)
		if err := c.Get(t.Context(), recordKey, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
			t.Errorf("get the record = %v, want it gone", err)
		}
	})

	t.Run("when the gateway is deleted", func(t *testing.T) {
		t.Parallel()

		source := "shared"
		gateway, tr := copied(&source)
		var deletes []string
		c := workloadClient(t, interceptor.Funcs{
			Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					deletes = append(deletes, obj.GetName())
				}
				return inner.Delete(ctx, obj, opts...)
			},
		}, gateway, sourceSecret(source, "shared"))
		mustReconcileGateway(t, c, tr)

		if err := c.Delete(t.Context(), storedGateway(t, c)); err != nil {
			t.Fatalf("delete the gateway: %v", err)
		}
		mustReconcileGateway(t, c, tr)
		if len(deletes) != 0 {
			t.Errorf("deleted Secrets %v, want them left to the garbage collector", deletes)
		}
	})
}

func TestReconcileServesNothingWhenEveryListenerIsLeftOut(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	gateway.Spec.Listeners = gateway.Spec.Listeners[1:]
	taken := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: copyKey(source).Name, Namespace: testNamespace}}
	c := workloadClient(t, interceptor.Funcs{}, gateway, sourceSecret(source, "shared"), taken)
	mustReconcileGateway(t, c, tr)

	if got := published(t, c); len(got) != 0 {
		t.Errorf("published %d objects with every listener left out", len(got))
	}
	programmed := requireProgrammed(t, storedGateway(t, c), metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid,
		gatewayv1.ListenerReasonInvalid)
	if !strings.Contains(programmed.Message, "Every valid listener is left out") {
		t.Errorf("message = %q, want why nothing is served", programmed.Message)
	}
}

// a pass with nothing changed writes nothing: a write to the record would
// bring the gateway back to its reconciler
func TestReconcileWritesNoCopyTwice(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	var writes sent
	c := workloadClient(t, writes.funcs(), gateway, sourceSecret(source, "shared"))
	mustReconcileGateway(t, c, tr)

	writes = sent{}
	mustReconcileGateway(t, c, tr)
	if writes.total() != 0 {
		t.Errorf("a pass with nothing changed sent %+v", writes)
	}
}

// a listener compile leaves out gets no copy, so none is made and taken back
// on every pass
func TestReconcileMakesNoCopyForAListenerCompileLeavesOut(t *testing.T) {
	t.Parallel()

	source := "shared"
	gateway, tr := copied(&source)
	compileFrom := tr.compileFrom
	tr.compileFrom = func(served *ir.Gateway) *compile.Output {
		compiled := compileFrom(&ir.Gateway{Ports: served.Ports[:1]})
		compiled.UnservedListeners = []compile.UnservedListener{{Name: "https", Message: "left out"}}
		return compiled
	}
	var writes sent
	c := workloadClient(t, writes.funcs(), gateway, sourceSecret(source, "shared"))
	mustReconcileGateway(t, c, tr)
	writes = sent{}
	mustReconcileGateway(t, c, tr)

	requireNoCopy(t, c, source)
	if got := recordedCopies(t, c); got != nil {
		t.Errorf("recorded %v for a listener compile left out", got)
	}
	if writes.total() != 0 {
		t.Errorf("a second pass sent %+v", writes)
	}
}
