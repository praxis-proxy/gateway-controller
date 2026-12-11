package praxis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// Workload is the proxy runtime published for one owner.
type Workload struct {
	Owner     client.Object     // controller owner of every published object
	Name      string            // names the Deployment and Service, and prefixes the ConfigMap name
	Namespace string            // holds the published objects and resolves the spec's local references
	Labels    map[string]string // pod labels, which the Deployment and Service select on
	Spec      *praxisv1alpha1.ProxySpec

	ServicePorts         map[string]int32                 // Service port by listener name, where it is not the listener's own port
	Certificates         map[string][]ListenerCertificate // by listener name, served in place of the listener's spec TLS; several on a listener need RollOnlyForStartupSettings
	ExtraLabels          map[string]string                // added to the metadata of every published object, never to a selector
	PromptConfigDelivery bool                             // after publishing, annotate each pod lacking the config revision, so its kubelet syncs the config at once; with ServeConfigRevision, again one still behind
	ServeConfigRevision  bool                             // render the readiness listener in every config, in plaintext, also answering the config revision for ServedRevisions
	DrainOnStop          bool                             // a stopping pod keeps accepting connections for preStopWaitSeconds before Praxis stops, until its endpoints are gone

	// RollOnlyForStartupSettings has the startup revision hash what Praxis applies only when it starts: each rendered listener as it
	// is bound, without its filter chains, whether the chains it runs hold a compression filter, the rendered admin block and the
	// content of a listener's several certificates, besides the image, environment, identity and token projections. A change to
	// the chains a listener runs or to the insecure options then reloads in place. Off, the startup revision is the one a Proxy
	// has: computeStartupRevision of the spec, which hashes its listeners, admin and insecure options whole.
	RollOnlyForStartupSettings bool
	// KeepRolloutRestart keeps the kubectl.kubernetes.io/restartedAt stamp kubectl rollout restart puts on the pod template when
	// the publisher rewrites the template, so a restart rolls the pods. Off, the rewrite drops the stamp, as for a Proxy.
	KeepRolloutRestart bool
}

// ListenerCertificate is one certificate a listener serves, from a same-namespace kubernetes.io/tls Secret.
type ListenerCertificate struct {
	SecretName  string
	ServerNames []string // with several certificates, the SNI names it serves, required unless it is the default; unused for a lone one
	Default     bool     // with several certificates, served when no server name matches; at most one may be
}

// Validate reports why the workload cannot be published; it is empty when it can.
func (w *Workload) Validate() []string {
	if w.Spec == nil {
		return []string{"spec: required"}
	}
	findings := append(validateProxySpec(w.Spec), w.servicePortFindings()...)
	findings = append(findings, w.certificateFindings()...)
	return append(findings, w.extraLabelFindings()...)
}

// maxPort is the highest port a Service takes.
const maxPort = 65535

// servicePort returns the port the Service exposes a listener on.
func (w *Workload) servicePort(listener *praxisv1alpha1.Listener) int32 {
	if port := w.ServicePorts[listener.Name]; port != 0 {
		return port
	}
	return listener.Port
}

// servicePortFindings reports the Service ports that name no listener, are out of range or collide.
func (w *Workload) servicePortFindings() []string {
	if len(w.ServicePorts) == 0 {
		return nil
	}
	var findings []string
	listeners := make(map[string]bool, len(w.Spec.Listeners))
	takenBy := make(map[int32]string, len(w.Spec.Listeners))
	for i := range w.Spec.Listeners {
		listener := &w.Spec.Listeners[i]
		listeners[listener.Name] = true
		port := w.servicePort(listener)
		switch other, taken := takenBy[port]; {
		case port < 1 || port > maxPort:
			findings = append(findings, fmt.Sprintf("listener %q: service port %d is out of range", listener.Name, port))
		case taken:
			findings = append(findings, fmt.Sprintf("listener %q: service port %d is already taken by listener %q", listener.Name, port, other))
		default:
			takenBy[port] = listener.Name
		}
	}
	for _, name := range slices.Sorted(maps.Keys(w.ServicePorts)) {
		if !listeners[name] {
			findings = append(findings, fmt.Sprintf("service port for %q: no such listener", name))
		}
	}
	return findings
}

// listenerCertificates returns the certificates a listener serves: the workload's where it sets them, else the one its spec TLS names.
func (w *Workload) listenerCertificates(listener *praxisv1alpha1.Listener) []ListenerCertificate {
	if certificates := w.Certificates[listener.Name]; len(certificates) > 0 {
		return certificates
	}
	if listener.TLS == nil {
		return nil
	}
	return []ListenerCertificate{{SecretName: listener.TLS.CertificateRef.Name}}
}

// certificateMount returns the volume and directory of certificate i of a listener's n; a lone one is mounted as the spec TLS
// always was, and the cert- prefix keeps several clear of every tls- volume whatever the listener names.
func certificateMount(listener string, i, n int) (volume, dir string) {
	if n == 1 {
		return "tls-" + listener, fmt.Sprintf("%s/%s", tlsMountPrefix, listener)
	}
	return fmt.Sprintf("cert-%s-%d", listener, i), fmt.Sprintf("%s/%s/%d", tlsMountPrefix, listener, i)
}

// listenerSecret is a Secret a listener mounts a certificate from.
type listenerSecret struct {
	listener *praxisv1alpha1.Listener
	secret   string
}

// certificateSecrets returns the Secrets each listener mounts certificates from, each once per listener.
func (w *Workload) certificateSecrets() []listenerSecret {
	var secrets []listenerSecret
	for i := range w.Spec.Listeners {
		listener := &w.Spec.Listeners[i]
		seen := map[string]bool{}
		for _, certificate := range w.listenerCertificates(listener) {
			if !seen[certificate.SecretName] {
				seen[certificate.SecretName] = true
				secrets = append(secrets, listenerSecret{listener: listener, secret: certificate.SecretName})
			}
		}
	}
	return secrets
}

// certificateFindings reports certificates set for no listener, and lists of certificates Praxis would refuse.
func (w *Workload) certificateFindings() []string {
	if len(w.Certificates) == 0 {
		return nil
	}
	var findings []string
	listeners := make(map[string]bool, len(w.Spec.Listeners))
	for i := range w.Spec.Listeners {
		name := w.Spec.Listeners[i].Name
		listeners[name] = true
		findings = append(findings, certificateListFindings(name, w.Certificates[name])...)
		if len(w.Certificates[name]) > 1 && !w.RollOnlyForStartupSettings {
			findings = append(findings, fmt.Sprintf("listener %q: several certificates need RollOnlyForStartupSettings, "+
				"as Praxis applies them only when it starts", name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(w.Certificates)) {
		if !listeners[name] {
			findings = append(findings, fmt.Sprintf("certificates for %q: no such listener", name))
		}
	}
	return findings
}

// certificateListFindings reports a certificate without a Secret and, among several, what Praxis refuses: two defaults, server
// names missing from one that is not the default, and the server names serverNameFindings reports.
func certificateListFindings(listener string, certificates []ListenerCertificate) []string {
	var findings []string
	for i, certificate := range certificates {
		if certificate.SecretName == "" {
			findings = append(findings, fmt.Sprintf("listener %q: certificate %d names no secret", listener, i))
		}
	}
	if len(certificates) <= 1 {
		return findings
	}
	defaults := 0
	for _, certificate := range certificates {
		switch {
		case certificate.Default:
			defaults++
		case len(certificate.ServerNames) == 0:
			findings = append(findings, fmt.Sprintf("listener %q: the certificate from secret %q needs server names, as it is not the default", listener, certificate.SecretName))
		}
	}
	if defaults > 1 {
		findings = append(findings, fmt.Sprintf("listener %q: %d certificates are the default, and at most one may be", listener, defaults))
	}
	return append(findings, serverNameFindings(listener, certificates)...)
}

// serverNameFindings reports the server names of several certificates Praxis refuses to load, and those listed twice, which it
// refuses only at startup.
func serverNameFindings(listener string, certificates []ListenerCertificate) []string {
	var findings []string
	refused, listed, duplicated := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, certificate := range certificates {
		for _, serverName := range certificate.ServerNames {
			if problem := serverNameProblem(serverName); problem != "" {
				if !refused[serverName] {
					refused[serverName] = true
					findings = append(findings, fmt.Sprintf("listener %q: server name %q: %s", listener, serverName, problem))
				}
				continue
			}
			// praxis compares names ignoring ascii case, and a name it accepts is ascii
			name := strings.ToLower(serverName)
			if listed[name] && !duplicated[name] {
				duplicated[name] = true
				findings = append(findings, fmt.Sprintf("listener %q: server name %q is listed more than once", listener, serverName))
			}
			listed[name] = true
		}
	}
	return findings
}

// serverNameProblem returns why Praxis refuses a certificate's server name, in its words, or "" when it accepts the name: it
// ports validate_pattern for single-label wildcards from crates/tls/src/sni_match.rs, with the sni_name.rs and dns.rs checks
// it runs first, in their order.
func serverNameProblem(name string) string {
	const (
		maxNameLength     = 253
		minWildcardLabels = 3
	)
	switch {
	case name == "":
		return "must not be empty"
	case len(name) > maxNameLength:
		return "exceeds 253 characters"
	case name == "*":
		return "wildcard requires a domain suffix"
	}
	hostname := strings.TrimPrefix(name, "*.")
	if net.ParseIP(hostname) != nil {
		return "must be a hostname, not an IP address"
	}
	if strings.Contains(hostname, "*") {
		return "wildcard is only permitted as the complete leftmost label"
	}
	for label := range strings.SplitSeq(hostname, ".") {
		if problem := dnsLabelProblem(label); problem != "" {
			return problem
		}
	}
	if strings.HasPrefix(name, "*.") && strings.Count(name, ".")+1 < minWildcardLabels {
		return "wildcard requires at least 3 labels (e.g. *.example.com)"
	}
	return ""
}

// dnsLabelProblem returns why Praxis refuses a DNS label, in its words, or "" when it accepts it: validate_dns_label in
// crates/tls/src/dns.rs.
func dnsLabelProblem(label string) string {
	const maxLabelLength = 63
	switch {
	case label == "":
		return "label is empty"
	case len(label) > maxLabelLength:
		return "label exceeds 63 characters"
	}
	for i := range len(label) {
		if !dnsLabelByte(label[i]) {
			return "contains invalid characters"
		}
	}
	if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return "label must not start or end with a hyphen"
	}
	return ""
}

// dnsLabelByte reports whether a DNS label may hold the byte: an ascii letter, digit or hyphen.
func dnsLabelByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// extraLabelFindings reports the extra labels the API server would refuse on every write.
func (w *Workload) extraLabelFindings() []string {
	var findings []string
	for _, key := range slices.Sorted(maps.Keys(w.ExtraLabels)) {
		problems := append(validation.IsQualifiedName(key), validation.IsValidLabelValue(w.ExtraLabels[key])...)
		if len(problems) > 0 {
			findings = append(findings, fmt.Sprintf("extra label %q: %s", key, strings.Join(problems, "; ")))
		}
	}
	return findings
}

// addExtraLabels merges the extra labels into a published object's own.
func (w *Workload) addExtraLabels(obj metav1.Object) {
	if len(w.ExtraLabels) == 0 {
		return
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, w.ExtraLabels)
	obj.SetLabels(labels)
}

// rendersReadinessListener reports whether the config carries the readiness listener: when no spec listener answers the
// kubelet's probe on the pod IP, and always when the workload serves its config revision there.
func (w *Workload) rendersReadinessListener(primary corev1.IPFamily) bool {
	return w.ServeConfigRevision || podIPListener(w.Spec, primary) == nil
}

// revisionPath is the path the readiness listener answers with the config revision, when the workload serves it.
const revisionPath = "/praxis/config-revision"

// revisionResponse returns the readiness chain's answer limited to revisionPath, to go ahead of the unconditional one, with the
// config revision as its body once that is known.
func revisionResponse(answer map[string]any) map[string]any {
	served := maps.Clone(answer)
	served["body"] = ""
	served["conditions"] = []map[string]any{{"when": map[string]any{"path": revisionPath}}}
	return served
}

// preStopWaitSeconds is how long a stopping pod of a workload with DrainOnStop keeps accepting connections before Praxis gets
// SIGTERM and refuses new ones: in the timed rollouts every refused connection came within 1.0 s of the pod's deletion, while
// kube-proxy, syncing at most once a second, still sent it some; five times that leaves room for a slower sync.
const preStopWaitSeconds = 5

// stopping returns the container's lifecycle and the pod's termination grace period: with DrainOnStop, a preStop sleep, and a
// grace period that adds the sleep to the 30 s Praxis has after SIGTERM, its 5 s drain and the shutdown of its runtimes.
func (w *Workload) stopping() (*corev1.Lifecycle, int64) {
	if !w.DrainOnStop {
		return nil, defaultTerminationGracePeriod
	}
	// the sleep action, beta and on by default from kubernetes 1.30, needs nothing from the image
	preStop := &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: preStopWaitSeconds}}
	return &corev1.Lifecycle{PreStop: preStop}, defaultTerminationGracePeriod + preStopWaitSeconds
}

// podLabels returns a copy, so no two published objects share a map.
func (w *Workload) podLabels() map[string]string {
	return maps.Clone(w.Labels)
}

// WorkloadPublisher publishes a Workload: after Workload.Validate, call Render, ResolveReferences, ServiceFamilyConflict, Publish and Readiness in that order, then ServedRevisions to see what the pods have loaded.
type WorkloadPublisher struct {
	client.Client
	// APIReader reads the referenced Secrets, ConfigMaps and ServiceAccounts straight from the API server, as ProxyReconciler.APIReader does
	APIReader client.Reader
	Scheme    *runtime.Scheme

	// dialPod connects to a pod's readiness listener; nil dials it directly
	dialPod func(ctx context.Context, network, address string) (net.Conn, error)
	// now reads the clock prompts are timed by; nil reads the system's
	now func() time.Time
}

// RenderedWorkload is what Render produced, in the form Publish takes.
type RenderedWorkload struct {
	config  *renderedConfig
	primary corev1.IPFamily
}

// Revision is the revision of the rendered config, which ServedRevisions reports for a pod that has loaded it.
func (r *RenderedWorkload) Revision() string {
	return r.config.Revision
}

// WorkloadReadiness is what the published Deployment reports.
type WorkloadReadiness struct {
	DeploymentFound bool
	DesiredReplicas int32
	UpdatedReplicas int32
	ReadyReplicas   int32
	Ready           bool // every desired replica runs the current startup settings and is ready
}

// PublishResult is what Publish leaves for a later publish to finish.
type PublishResult struct {
	// PrunePending is set while a ConfigMap of a superseded mount layout is kept for pods that may still mount it; it goes once
	// the Deployment has rolled out, on a publish after that
	PrunePending bool
}

// publishError names the published object whose write failed.
type publishError struct {
	stage publicationStage
	err   error
}

func (e *publishError) Error() string { return e.err.Error() }

func (e *publishError) Unwrap() error { return e.err }

// Render renders the workload's Praxis configuration; renderErr reports a spec that does not render, err a failed read.
func (r *WorkloadPublisher) Render(ctx context.Context, workload *Workload) (rendered *RenderedWorkload, renderErr, err error) {
	// the pod network's primary family decides which wildcard the
	// readiness listener binds and which spec listeners the probe reaches
	primary, err := clusterPrimaryIPFamily(ctx, r.Client)
	if err != nil {
		return nil, nil, fmt.Errorf("read cluster primary IP family: %w", err)
	}
	config, renderErr := renderProxyConfig(ctx, r.Client, workload, primary)
	if renderErr != nil {
		return nil, renderErr, nil
	}
	// Canonicalise the projection order once so reference resolution, the
	// mount-layout key, and the rendered volumes all see a stable ordering.
	// planProjections preserves declaration order, so without this a pure
	// reordering of file declarations — identical mount layout — would
	// reorder the pod template's volumes and roll the Deployment for nothing.
	sortProjections(config.Projections)
	return &RenderedWorkload{config: config, primary: primary}, nil, nil
}

// ResolveReferences reports the references of the rendered workload that do not resolve: the Secrets and file sources missing
// from the cluster or lacking a key, a ServiceAccount the spec names that does not exist, and those the render found it cannot
// serve. It is empty when all resolve.
func (r *WorkloadPublisher) ResolveReferences(ctx context.Context, workload *Workload, rendered *RenderedWorkload) []string {
	return append(r.resolveReferences(ctx, workload, rendered.config.Projections), rendered.config.UnresolvedRefs...)
}

// ServiceFamilyConflict reports a spec whose Service IP families the existing Service cannot take; err is a failed read.
func (r *WorkloadPublisher) ServiceFamilyConflict(ctx context.Context, workload *Workload) (conflict, err error) {
	var existing corev1.Service
	key := client.ObjectKey{Namespace: workload.Namespace, Name: workload.Name}
	if err := r.Get(ctx, key, &existing); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get service: %w", err)
	}
	return retainedFamilyConflict(workload, &existing), nil
}

// Publish writes the config ConfigMap, the policy documents ConfigMap when there are documents, and the Deployment; removes the
// ConfigMaps of a superseded mount layout once the Deployment has rolled out; writes the Service; then with PromptConfigDelivery
// annotates the pods. It stops at the first failure.
func (r *WorkloadPublisher) Publish(ctx context.Context, workload *Workload, rendered *RenderedWorkload) (PublishResult, error) {
	config := rendered.config
	// computed first, so a failed read of a certificate leaves nothing published
	startupRevision, err := r.startupRevision(ctx, workload, rendered)
	if err != nil {
		return PublishResult{}, err
	}

	// The config ConfigMap name is keyed on the pod's mount layout, not just
	// the config content: an edit that keeps the same mounts hot-reloads through
	// the existing ConfigMap, but one that changes which paths a pod must mount
	// can only take effect in a fresh pod, so it must publish under a new name
	// and roll the Deployment rather than mutate the ConfigMap pods have already
	// mounted. The layout covers file projections and the generated policy
	// document names: changing a config_path must publish a fresh pair so it
	// cannot race independent ConfigMap volume updates in running pods.
	layoutKey, err := mountLayoutKey(config.Projections, slices.Collect(maps.Keys(config.PolicyDocuments)),
		workload.Spec.ServiceAccountName, config.TokenProjections)
	if err != nil {
		return PublishResult{}, err
	}
	cmName := configMapName(workload, layoutKey)

	if err := r.reconcileConfigMap(ctx, workload, config.Config, cmName); err != nil {
		return PublishResult{}, &publishError{stage: stageConfigMap, err: fmt.Errorf("reconcile configmap: %w", err)}
	}

	// Publish the policy documents the Deployment mounts before it is
	// reconciled, so the ConfigMap exists when the pod template references it.
	// The policy-documents ConfigMap is keyed on the same mount layout as the
	// config ConfigMap, so a changed document filename or file projection rolls
	// onto a fresh pair. When a workload references no policy
	// documents nothing is published: any prior <name>-policies-<hash>
	// revision is reclaimed after rollout by pruneOrphanConfigMaps, never
	// deleted eagerly here (an eager delete would also risk removing a
	// like-named user-owned ConfigMap the controller does not own).
	policyDocsCMName := ""
	if len(config.PolicyDocuments) > 0 {
		policiesName := policiesConfigMapName(workload, layoutKey)
		if err := r.reconcilePolicyDocuments(ctx, workload, policiesName, config.PolicyDocuments); err != nil {
			return PublishResult{}, &publishError{stage: stagePolicyDocuments, err: fmt.Errorf("reconcile policy documents: %w", err)}
		}
		policyDocsCMName = policiesName
	}

	if err := r.reconcileDeployment(ctx, workload, startupRevision, cmName, config.Projections, policyDocsCMName,
		rendered.primary, config.TokenProjections); err != nil {
		return PublishResult{}, &publishError{stage: stageDeployment, err: fmt.Errorf("reconcile deployment: %w", err)}
	}

	// A mount-layout change publishes a new ConfigMap name without
	// removing the one the previous generation of pods mounted; prune it
	// once it is safe to, i.e. once the Deployment rollout that moved
	// pods onto the new name has fully converged.
	pending, err := r.pruneOrphanConfigMaps(ctx, workload, cmName, policyDocsCMName)
	if err != nil {
		return PublishResult{}, fmt.Errorf("prune orphan configmaps: %w", err)
	}

	if err := r.reconcileService(ctx, workload); err != nil {
		return PublishResult{}, &publishError{stage: stageService, err: fmt.Errorf("reconcile service: %w", err)}
	}
	if workload.PromptConfigDelivery {
		if err := r.annotatePods(ctx, workload, config.Revision); err != nil {
			return PublishResult{}, fmt.Errorf("annotate pods: %w", err)
		}
	}
	return PublishResult{PrunePending: pending}, nil
}

// Readiness reads how far the published Deployment has rolled out to what Render rendered.
func (r *WorkloadPublisher) Readiness(ctx context.Context, workload *Workload, rendered *RenderedWorkload) (WorkloadReadiness, error) {
	return r.readiness(ctx, workload, func() (string, error) { return r.startupRevision(ctx, workload, rendered) })
}

// readiness reads how far the published Deployment has rolled out to the startup revision startup returns, which it asks for
// only once it has found the Deployment.
func (r *WorkloadPublisher) readiness(ctx context.Context, workload *Workload, startup func() (string, error)) (WorkloadReadiness, error) {
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: workload.Namespace, Name: workload.Name}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if !apierrors.IsNotFound(err) {
			return WorkloadReadiness{}, fmt.Errorf("get deployment: %w", err)
		}
		return WorkloadReadiness{}, nil
	}
	desired := int32(1)
	if workload.Spec.Replicas != nil {
		desired = *workload.Spec.Replicas
	}
	startupRevision, err := startup()
	if err != nil {
		return WorkloadReadiness{}, err
	}
	return WorkloadReadiness{
		DeploymentFound: true,
		DesiredReplicas: desired,
		UpdatedReplicas: deploy.Status.UpdatedReplicas,
		ReadyReplicas:   deploy.Status.ReadyReplicas,
		Ready: deploy.Spec.Replicas != nil && *deploy.Spec.Replicas == desired &&
			deploy.Spec.Template.Annotations[startupRevisionAnnotation] == startupRevision &&
			deploy.Status.ObservedGeneration >= deploy.Generation &&
			deploy.Status.UpdatedReplicas == desired &&
			deploy.Status.ReadyReplicas == desired &&
			deploy.Status.UnavailableReplicas == 0,
	}, nil
}

// startupRevision hashes the settings that need a Praxis restart: the spec's, as computeStartupRevision hashes them, unless the
// workload rolls only for startup settings. Then it hashes what Praxis reads only when it starts: the startup part of the
// rendered config, the content of each certificate on a listener with several, whose files it never re-reads, its image and
// environment, and the pod's identity and token projections.
func (r *WorkloadPublisher) startupRevision(ctx context.Context, workload *Workload, rendered *RenderedWorkload) (string, error) {
	if !workload.RollOnlyForStartupSettings {
		return startupRevisionWithTokens(workload.Spec, rendered.config.TokenProjections)
	}
	contents := map[string][][]byte{}
	for i := range workload.Spec.Listeners {
		certificates := workload.listenerCertificates(&workload.Spec.Listeners[i])
		if len(certificates) <= 1 {
			continue
		}
		for _, certificate := range certificates {
			if _, read := contents[certificate.SecretName]; read {
				continue
			}
			secret := &corev1.Secret{}
			key := client.ObjectKey{Namespace: workload.Namespace, Name: certificate.SecretName}
			if err := r.APIReader.Get(ctx, key, secret); err != nil {
				return "", fmt.Errorf("get TLS certificate secret %q: %w", certificate.SecretName, err)
			}
			contents[certificate.SecretName] = [][]byte{secret.Data[tlsCertificateKey], secret.Data[tlsPrivateKeyKey]}
		}
	}
	return computeRevision(rendered.config.Startup, contents, workload.Spec.Image, workload.Spec.SecretEnv,
		workload.Spec.ServiceAccountName, rendered.config.TokenProjections)
}

const (
	// configRevisionAnnotation records on a pod the config revision its kubelet was last prompted to sync.
	configRevisionAnnotation = "praxis.io/config-revision"
	// configPromptedAnnotation and configPromptsAnnotation record, for a workload that serves its config revision, when a pod
	// was last prompted for it and how often.
	configPromptedAnnotation = "praxis.io/config-prompted-at"
	configPromptsAnnotation  = "praxis.io/config-prompts"
)

const (
	// repromptAfter is how long a prompted pod may serve another config revision before it is prompted again: in the timed runs
	// every pod served a prompted config within 0.73 s of its write, 0.5 s of that Praxis's own debounce.
	repromptAfter = 2 * time.Second
	// maxConfigPrompts bounds the prompts for one revision: one, then three more for a kubelet that remounted stale content; a
	// pod still behind after those is not waiting on its volume.
	maxConfigPrompts = 4
	// promptWindow is how long after its last prompt a pod is checked: by then its kubelet's periodic sync, every 60 to 90 s,
	// has remounted the config anyway.
	promptWindow = 90 * time.Second
)

// annotatePods records the config revision on each of the Deployment's pods that lacks it: a pod update makes the kubelet sync
// the pod's volumes at once, instead of at its next periodic sync. With ServeConfigRevision it also records when and how often
// it prompted the pod, and prompts again a pod still serving another revision repromptAfter its last prompt: a kubelet that
// remounted before its ConfigMap watch had the new content would otherwise leave the pod waiting for the periodic sync. A
// failed patch does not stop the others.
func (r *WorkloadPublisher) annotatePods(ctx context.Context, workload *Workload, revision string) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(workload.Namespace), client.MatchingLabels(workload.Labels)); err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	now := r.clock()
	var errs []error
	var due []*corev1.Pod
	var prompts []int
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !workload.runsPod(pod) {
			continue
		}
		if pod.Annotations[configRevisionAnnotation] != revision {
			errs = append(errs, r.prompt(ctx, workload, pod, revision, 1, now))
			continue
		}
		if made, ok := repromptDue(pod, now); workload.ServeConfigRevision && ok {
			due, prompts = append(due, pod), append(prompts, made)
		}
	}
	for i, served := range r.readRevisions(ctx, workload, due) {
		// a pod that answers no revision is starting or stopping, which a prompt does not help
		if served != "" && served != revision {
			errs = append(errs, r.prompt(ctx, workload, due[i], revision, prompts[i]+1, now))
		}
	}
	return errors.Join(errs...)
}

// repromptDue returns how often a pod was prompted for the revision it carries, and whether it may be prompted again should it
// serve another: no sooner than repromptAfter its last prompt, no later than promptWindow, and fewer than maxConfigPrompts times.
func repromptDue(pod *corev1.Pod, now time.Time) (int, bool) {
	prompted, err := time.Parse(time.RFC3339Nano, pod.Annotations[configPromptedAnnotation])
	if err != nil {
		return 0, false
	}
	prompts, err := strconv.Atoi(pod.Annotations[configPromptsAnnotation])
	if err != nil {
		return 0, false
	}
	since := now.Sub(prompted)
	return prompts, prompts < maxConfigPrompts && since >= repromptAfter && since < promptWindow
}

// prompt records the revision on a pod, and for a workload that serves its config revision when and how often the pod was
// prompted for it; a pod deleted since the list has nothing left to sync.
func (r *WorkloadPublisher) prompt(ctx context.Context, workload *Workload, pod *corev1.Pod, revision string, prompts int, now time.Time) error {
	patch := client.MergeFrom(pod.DeepCopy())
	metav1.SetMetaDataAnnotation(&pod.ObjectMeta, configRevisionAnnotation, revision)
	if workload.ServeConfigRevision {
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, configPromptedAnnotation, now.UTC().Format(time.RFC3339Nano))
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, configPromptsAnnotation, strconv.Itoa(prompts))
	}
	if err := r.Patch(ctx, pod, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("patch pod %s: %w", pod.Name, err)
	}
	return nil
}

// clock reads the time prompts are recorded at.
func (r *WorkloadPublisher) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// runsPod reports whether a pod is a live one of the workload's Deployment, whose ReplicaSets are named after it and the pod template hash.
func (w *Workload) runsPod(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	hash := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	return owner != nil && owner.APIVersion == appsv1.SchemeGroupVersion.String() && owner.Kind == "ReplicaSet" &&
		hash != "" && owner.Name == w.Name+"-"+hash &&
		pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

const (
	// revisionTimeout bounds each read of a pod's served revision, as long as the readiness probe waits for its connection.
	revisionTimeout = 2 * time.Second
	// maxRevisionBytes bounds what is read of an answer, many times a revision's length.
	maxRevisionBytes = 64
)

// ServedRevisions reports, by pod name, the config revision each live pod of the workload's Deployment serves on its readiness
// listener, or "" for a pod that answers none in time; it lists the pods through the publisher's client, reads them in
// parallel, and needs ServeConfigRevision.
func (r *WorkloadPublisher) ServedRevisions(ctx context.Context, workload *Workload) (map[string]string, error) {
	if !workload.ServeConfigRevision {
		return nil, errors.New("the workload does not serve its config revision")
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(workload.Namespace), client.MatchingLabels(workload.Labels)); err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	var live []*corev1.Pod
	for i := range pods.Items {
		if workload.runsPod(&pods.Items[i]) {
			live = append(live, &pods.Items[i])
		}
	}
	revisions := r.readRevisions(ctx, workload, live)
	served := make(map[string]string, len(live))
	for index, pod := range live {
		served[pod.Name] = revisions[index]
	}
	return served, nil
}

// readRevisions reads, in parallel, what each pod's readiness listener answers on revisionPath, "" where it answers none in time.
func (r *WorkloadPublisher) readRevisions(ctx context.Context, workload *Workload, pods []*corev1.Pod) []string {
	revisions := make([]string, len(pods))
	if len(pods) == 0 {
		return revisions
	}
	port := strconv.Itoa(int(readinessPort(workload.Spec)))
	httpClient := &http.Client{
		// straight to the pod, never through a proxy from the environment, and never on to where a redirect points
		Transport:     &http.Transport{DialContext: r.dialPod, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var wg sync.WaitGroup
	for index, pod := range pods {
		if pod.Status.PodIP == "" {
			continue
		}
		wg.Go(func() {
			revision, err := servedRevision(ctx, httpClient, net.JoinHostPort(pod.Status.PodIP, port))
			if err != nil {
				log.FromContext(ctx).V(1).Info("read served config revision", "pod", pod.Name, "namespace", pod.Namespace, "error", err)
				return
			}
			revisions[index] = revision
		})
	}
	wg.Wait()
	return revisions
}

// servedRevision reads what the readiness listener at address answers on revisionPath.
func servedRevision(ctx context.Context, httpClient *http.Client, address string) (revision string, err error) {
	ctx, cancel := context.WithTimeout(ctx, revisionTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+revisionPath, http.NoBody)
	if err != nil {
		return "", err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("answered %s", response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxRevisionBytes))
	if err != nil {
		return "", err
	}
	return string(body), nil
}
