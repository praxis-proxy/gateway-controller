package gatewayapi

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	yamlv3 "go.yaml.in/yaml/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/attach"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/compile"
)

// each case under testdata/golden holds a cluster, in input.yaml, and what
// the test gateway is reconciled to there: the praxis configuration it
// publishes, in config.yaml, the policy documents it publishes beside that,
// in policies.yaml, and the status it settles with, in status.yaml. a change
// to the translator then reads in review as a diff of them. to accept one,
// rewrite them and review the diff:
//
//	UPDATE_GOLDEN=1 go test ./pkg/controller/gatewayapi/ -run '^TestGolden'
func TestGolden(t *testing.T) {
	t.Parallel()

	update := updatingGolden(t)
	cases, err := os.ReadDir(goldenDir)
	if err != nil {
		t.Fatalf("read the golden cases: %v", err)
	}
	for _, entry := range cases {
		dir := filepath.Join(goldenDir, entry.Name())
		if !entry.IsDir() {
			t.Errorf("%s is not a case directory", dir)
			continue
		}
		t.Run(entry.Name(), func(t *testing.T) {
			t.Parallel()

			root := openCase(t, dir)
			loaded := loadCase(t, root)
			var writes sent
			funcs := writes.funcs()
			if len(loaded.filters) > 0 {
				// the fake client keeps the gateway typed, without them
				newer := servedNewer(gatewayKind, testGatewayKey, loaded.putBackFilters)
				funcs.Get, funcs.List = newer.Get, newer.List
			}
			c := workloadClient(t, funcs, append(loaded.objects, kubernetesService())...)
			settle(t, c, &writes)

			produced := map[string]string{goldenStatus: statusYAML(t, c, loaded.routes)}
			if config, found := publishedConfig(t, c); found {
				produced[goldenConfig] = config
			}
			if policies, found := publishedPolicies(t, c); found {
				produced[goldenPolicies] = policies
			}
			for _, name := range slices.Sorted(maps.Keys(produced)) {
				if leaked(produced[name], loaded.keys) {
					t.Fatalf("%s would hold a private key the test generated for the case", name)
				}
			}
			checkGolden(t, root, produced, update)
		})
	}
}

const (
	goldenDir      = "testdata/golden"
	goldenInput    = "input.yaml"
	goldenConfig   = "config.yaml"
	goldenPolicies = "policies.yaml"
	goldenStatus   = "status.yaml"
	goldenUpdate   = "UPDATE_GOLDEN=1 go test ./pkg/controller/gatewayapi/ -run '^TestGolden'"

	// stands in a secret's stringData for each half of a key pair the test
	// generates, so that no key is checked in
	generatedKeyPair = "<generated>"
	// the key the config configmap holds the configuration under
	publishedConfigKey = "config.yaml"
	// reconciles a case may take before its gateway counts as never settling
	maxSettlePasses = 5
	// lines shown around each change in the diff of a golden file
	diffContext = 3
)

// the kinds a case puts in the cluster: what a gateway's reconcile reads, but
// for its class, which the fixtures provide
var caseKinds = []schema.GroupVersionKind{
	gatewayKind,
	httpRouteKind,
	referenceGrantKind,
	corev1.SchemeGroupVersion.WithKind("Namespace"),
	corev1.SchemeGroupVersion.WithKind(kindService),
	corev1.SchemeGroupVersion.WithKind(kindSecret),
	discoveryv1.SchemeGroupVersion.WithKind("EndpointSlice"),
	praxisv1alpha1.SchemeGroupVersion.WithKind(praxisv1alpha1.PolicyKind),
}

// kubernetesService is the service every cluster has, here an ipv4-primary
// one, whose family the publisher binds the readiness listener on.
func kubernetesService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"},
		Spec:       corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}},
	}
}

// updatingGolden reports whether UPDATE_GOLDEN asks for the golden files to
// be rewritten.
func updatingGolden(t *testing.T) bool {
	t.Helper()

	value := os.Getenv("UPDATE_GOLDEN")
	if value == "" {
		return false
	}
	update, err := strconv.ParseBool(value)
	if err != nil {
		t.Fatalf("UPDATE_GOLDEN=%s: %v", value, err)
	}
	return update
}

// openCase opens a case's directory, which holds every file the test reads or
// writes for the case.
func openCase(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("close %s: %v", dir, err)
		}
	})
	return root
}

// goldenCase is what a case's input.yaml puts in the cluster.
type goldenCase struct {
	objects []client.Object
	// in the order the input gives them
	routes []types.NamespacedName
	// generated for the case's secrets, which no golden file may hold
	keys [][]byte
	// the request filters of the gateway's listeners, by the listener's
	// place, which the gateway type cannot hold
	filters map[int]any
}

// putBackFilters gives a raw gateway the request filters the case's input
// has, as an apiserver with the crd that defines them would serve it.
func (c goldenCase) putBackFilters(obj map[string]any) {
	spec, _ := obj["spec"].(map[string]any)
	listeners, _ := spec["listeners"].([]any)
	for at, filters := range c.filters {
		if listener, isObject := listeners[at].(map[string]any); isObject {
			listener["filters"] = runtime.DeepCopyJSONValue(filters)
		}
	}
}

// loadCase reads a case's input strictly: a field or a kind the types do not
// know fails the case rather than going unread. the one field read apart is
// a gateway listener's filters, which the layer reads raw as well.
func loadCase(t *testing.T, root *os.Root) goldenCase {
	t.Helper()

	path := filepath.Join(root.Name(), goldenInput)
	data, err := root.ReadFile(goldenInput)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	decoder := serializer.NewCodecFactory(workloadScheme(t), serializer.EnableStrict).UniversalDeserializer()
	documents := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var loaded goldenCase
	gateways := 0
	for {
		document, err := documents.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		content, err := yaml.YAMLToJSONStrict(document)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		// a document of nothing but comments puts nothing in the cluster
		if bytes.Equal(content, []byte("null")) {
			continue
		}
		if content, err = loaded.takeFilters(content); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		decoded, kind, err := decoder.Decode(content, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		obj, isObject := decoded.(client.Object)
		if !isObject || !slices.Contains(caseKinds, *kind) {
			t.Fatalf("%s: a case puts no %s %s in the cluster", path, kind.GroupVersion(), kind.Kind)
		}
		switch typed := obj.(type) {
		case *gatewayv1.Gateway:
			gateways++
			if client.ObjectKeyFromObject(typed) != testGatewayKey || typed.Spec.GatewayClassName != "praxis" {
				t.Fatalf("%s: the gateway is %s of class %s, want the one the fixtures settle, %s of class praxis",
					path, client.ObjectKeyFromObject(typed), typed.Spec.GatewayClassName, testGatewayKey)
			}
			requireStoredMetadata(t, path, typed)
		case *gatewayv1.HTTPRoute:
			requireStoredMetadata(t, path, typed)
			loaded.routes = append(loaded.routes, client.ObjectKeyFromObject(typed))
		case *corev1.Secret:
			if key := fillKeyPair(t, path, typed); key != nil {
				loaded.keys = append(loaded.keys, key)
			}
		}
		loaded.objects = append(loaded.objects, obj)
	}
	if gateways != 1 {
		t.Fatalf("%s: %d gateways, want one", path, gateways)
	}
	return loaded
}

// takeFilters takes the listeners' filters out of a gateway's document and
// keeps them for the case, leaving any other document as it is.
func (c *goldenCase) takeFilters(document []byte) ([]byte, error) {
	var content map[string]any
	if err := json.Unmarshal(document, &content); err != nil {
		return nil, err
	}
	if content["kind"] != kindGateway {
		return document, nil
	}
	taken := takeRequestFilters(content)
	if len(taken) == 0 {
		return document, nil
	}
	c.filters = taken
	return json.Marshal(content)
}

// requireStoredMetadata fails a gateway or route that lacks what the
// apiserver gives every object and the layer reads: a uid, which owner
// references bind to, a generation, which conditions observe, and a creation
// time, which ranks routes. without them the golden files would show what no
// cluster does.
func requireStoredMetadata(t *testing.T, path string, obj client.Object) {
	t.Helper()

	created := obj.GetCreationTimestamp()
	if obj.GetUID() == "" || obj.GetGeneration() == 0 || created.IsZero() {
		t.Fatalf("%s: %s %s needs the uid, generation and creationTimestamp the apiserver would give it",
			path, obj.GetObjectKind().GroupVersionKind().Kind, client.ObjectKeyFromObject(obj))
	}
}

// fillKeyPair generates a key pair for a secret whose stringData holds the
// placeholder for one and puts it in data, where the apiserver puts
// stringData. it returns the key, or nil for a secret without stringData.
func fillKeyPair(t *testing.T, path string, secret *corev1.Secret) []byte {
	t.Helper()

	if secret.StringData == nil {
		return nil
	}
	placeholder := map[string]string{corev1.TLSCertKey: generatedKeyPair, corev1.TLSPrivateKeyKey: generatedKeyPair}
	if !maps.Equal(secret.StringData, placeholder) {
		t.Fatalf("%s: secret %s: stringData may hold only %s and %s, each as %q, for a key pair the test generates",
			path, secret.Name, corev1.TLSCertKey, corev1.TLSPrivateKeyKey, generatedKeyPair)
	}
	certificate, key := generateKeyPair(t)
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey] = certificate, key
	secret.StringData = nil
	return key
}

// generateKeyPair makes a self-signed certificate and its key, in pem.
func generateKeyPair(t *testing.T) (certificate, key []byte) {
	t.Helper()

	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	// attach reads no dates, and fixed ones keep the clock out of the test
	notBefore := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "golden"},
		NotBefore:    notBefore,
		NotAfter:     notBefore.AddDate(10, 0, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatalf("make a certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatalf("encode the key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// leaked reports whether content holds a line of any of the pem keys.
func leaked(content string, keys [][]byte) bool {
	for _, key := range keys {
		for line := range strings.Lines(string(key)) {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "-----") && strings.Contains(content, line) {
				return true
			}
		}
	}
	return false
}

// realTranslator is the translator setup.go wires in.
func realTranslator() translator {
	return translator{
		Attach:       attach.Attach,
		MarkUnserved: (*attach.Output).MarkUnserved,
		Compile:      compile.Compile,
	}
}

// settle reconciles the test gateway, with the translator setup.go wires in,
// until a pass writes nothing. before each pass after the first it does what
// the cluster would with what was published: the deployment rolls out and
// the service is given an address. the pods serve whatever was published, as
// gatewayReconciler has them do.
func settle(t *testing.T, c client.Client, writes *sent) {
	t.Helper()

	r := gatewayReconciler(t, c, &translation{})
	r.translator = realTranslator()
	exists := func(obj client.Object) bool {
		found, err := get(t.Context(), c, testWorkloadKey, obj)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	for pass := 1; ; pass++ {
		if pass > 1 && exists(&appsv1.Deployment{}) {
			markReady(t, c)
		}
		if pass > 1 && exists(&corev1.Service{}) {
			assignAddress(t, c)
		}
		*writes = sent{}
		if _, err := r.Reconcile(t.Context(), reconcileRequest()); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		switch {
		case pass > 1 && writes.total() == 0:
			return
		case pass == maxSettlePasses:
			t.Fatalf("the gateway has not settled after %d passes: the last sent %+v", pass, *writes)
		}
	}
}

// publishedConfig returns the praxis configuration the published deployment
// mounts, as its configmap holds it. found is false when no deployment was
// published.
func publishedConfig(t *testing.T, c client.Client) (config string, found bool) {
	t.Helper()

	var deploy appsv1.Deployment
	found, err := get(t.Context(), c, testWorkloadKey, &deploy)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return "", false
	}
	configMap := stored(t, c, &corev1.ConfigMap{}, mountedConfigKey(t, &deploy))
	config, found = configMap.Data[publishedConfigKey]
	if !found || len(configMap.Data) != 1 || len(configMap.BinaryData) > 0 {
		t.Fatalf("configmap %s holds %v, want %s alone", configMap.Name,
			slices.Sorted(maps.Keys(configMap.Data)), publishedConfigKey)
	}
	return config, true
}

// publishedPolicies returns the policy documents the published deployment
// mounts, as their configmap holds them: each under the name of its file.
// found is false when the deployment mounts none.
func publishedPolicies(t *testing.T, c client.Client) (documents string, found bool) {
	t.Helper()

	var deploy appsv1.Deployment
	if exists, err := get(t.Context(), c, testWorkloadKey, &deploy); err != nil {
		t.Fatal(err)
	} else if !exists {
		return "", false
	}
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.ConfigMap == nil || !strings.HasPrefix(volume.ConfigMap.Name, testWorkload+"-policies-") {
			continue
		}
		configMap := stored(t, c, &corev1.ConfigMap{},
			types.NamespacedName{Namespace: testNamespace, Name: volume.ConfigMap.Name})
		if len(configMap.Data) == 0 || len(configMap.BinaryData) > 0 {
			t.Fatalf("configmap %s holds no policy document, or binary data", configMap.Name)
		}
		var out strings.Builder
		for _, name := range slices.Sorted(maps.Keys(configMap.Data)) {
			out.WriteString("# " + name + "\n" + configMap.Data[name])
			if !strings.HasSuffix(configMap.Data[name], "\n") {
				out.WriteString("\n")
			}
			out.WriteString("---\n")
		}
		return out.String(), true
	}
	return "", false
}

// statusView is what status.yaml shows of the gateway's status and its
// routes', in the order a reader takes it in, without the times conditions
// last changed, which come from the clock.
type statusView struct {
	Gateway    gatewayView `yaml:"gateway"`
	HTTPRoutes []routeView `yaml:"httpRoutes,omitempty"`
}

type gatewayView struct {
	Conditions []conditionView `yaml:"conditions"`
	Addresses  []addressView   `yaml:"addresses,omitempty"`
	Listeners  []listenerView  `yaml:"listeners"`
}

// addressView, kindView and parentRefView are the api's own types under yaml
// names, which each converts from
type addressView struct {
	Type  *gatewayv1.AddressType `yaml:"type,omitempty"`
	Value string                 `yaml:"value"`
}

type listenerView struct {
	Name           gatewayv1.SectionName `yaml:"name"`
	AttachedRoutes int32                 `yaml:"attachedRoutes"`
	SupportedKinds []kindView            `yaml:"supportedKinds"`
	Conditions     []conditionView       `yaml:"conditions"`
}

type kindView struct {
	Group *gatewayv1.Group `yaml:"group,omitempty"`
	Kind  gatewayv1.Kind   `yaml:"kind"`
}

type routeView struct {
	Namespace string       `yaml:"namespace"`
	Name      string       `yaml:"name"`
	Parents   []parentView `yaml:"parents"`
}

type parentView struct {
	ParentRef      parentRefView               `yaml:"parentRef"`
	ControllerName gatewayv1.GatewayController `yaml:"controllerName"`
	Conditions     []conditionView             `yaml:"conditions"`
}

type parentRefView struct {
	Group       *gatewayv1.Group       `yaml:"group,omitempty"`
	Kind        *gatewayv1.Kind        `yaml:"kind,omitempty"`
	Namespace   *gatewayv1.Namespace   `yaml:"namespace,omitempty"`
	Name        gatewayv1.ObjectName   `yaml:"name"`
	SectionName *gatewayv1.SectionName `yaml:"sectionName,omitempty"`
	Port        *gatewayv1.PortNumber  `yaml:"port,omitempty"`
}

type conditionView struct {
	Type               string                 `yaml:"type"`
	Status             metav1.ConditionStatus `yaml:"status"`
	Reason             string                 `yaml:"reason"`
	Message            string                 `yaml:"message"`
	ObservedGeneration int64                  `yaml:"observedGeneration"`
}

func conditionViews(conditions []metav1.Condition) []conditionView {
	views := make([]conditionView, 0, len(conditions))
	for _, condition := range conditions {
		views = append(views, conditionView{
			Type:               condition.Type,
			Status:             condition.Status,
			Reason:             condition.Reason,
			Message:            condition.Message,
			ObservedGeneration: condition.ObservedGeneration,
		})
	}
	return views
}

// statusYAML renders the stored status of the test gateway and of the routes
// named, as status.yaml shows it.
func statusYAML(t *testing.T, c client.Client, routes []types.NamespacedName) string {
	t.Helper()

	gateway := storedGateway(t, c)
	view := statusView{Gateway: gatewayView{Conditions: conditionViews(gateway.Status.Conditions)}}
	for _, address := range gateway.Status.Addresses {
		view.Gateway.Addresses = append(view.Gateway.Addresses, addressView(address))
	}
	for _, listener := range gateway.Status.Listeners {
		kinds := make([]kindView, 0, len(listener.SupportedKinds))
		for _, kind := range listener.SupportedKinds {
			kinds = append(kinds, kindView(kind))
		}
		view.Gateway.Listeners = append(view.Gateway.Listeners, listenerView{
			Name:           listener.Name,
			AttachedRoutes: listener.AttachedRoutes,
			SupportedKinds: kinds,
			Conditions:     conditionViews(listener.Conditions),
		})
	}
	for _, key := range routes {
		route := stored(t, c, &gatewayv1.HTTPRoute{}, key)
		parents := make([]parentView, 0, len(route.Status.Parents))
		for _, parent := range route.Status.Parents {
			parents = append(parents, parentView{
				ParentRef:      parentRefView(parent.ParentRef),
				ControllerName: parent.ControllerName,
				Conditions:     conditionViews(parent.Conditions),
			})
		}
		view.HTTPRoutes = append(view.HTTPRoutes, routeView{Namespace: key.Namespace, Name: key.Name, Parents: parents})
	}

	var out bytes.Buffer
	encoder := yamlv3.NewEncoder(&out)
	encoder.SetIndent(2)
	encoder.CompactSeqIndent()
	if err := encoder.Encode(view); err != nil {
		t.Fatalf("render the status: %v", err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatalf("render the status: %v", err)
	}
	return out.String()
}

// checkGolden compares what a case produced with its golden files or, when
// updating, writes them. a file in the case the test does not read fails it.
func checkGolden(t *testing.T, root *os.Root, produced map[string]string, update bool) {
	t.Helper()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		t.Fatalf("read %s: %v", root.Name(), err)
	}
	for _, entry := range entries {
		path := filepath.Join(root.Name(), entry.Name())
		_, read := produced[entry.Name()]
		switch {
		case entry.IsDir():
			t.Errorf("%s is a directory, which a case does not have", path)
		case entry.Name() == goldenInput || read:
		case (entry.Name() == goldenConfig || entry.Name() == goldenPolicies) && update:
			if err := root.Remove(entry.Name()); err != nil {
				t.Errorf("remove %s: %v", path, err)
			}
		case entry.Name() == goldenConfig || entry.Name() == goldenPolicies:
			t.Errorf("%s is there, but the case publishes none; to remove it, run %s", path, goldenUpdate)
		default:
			t.Errorf("%s is not a file the test reads", path)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(produced)) {
		path := filepath.Join(root.Name(), name)
		if update {
			if err := root.WriteFile(name, []byte(produced[name]), 0o600); err != nil {
				t.Errorf("write %s: %v", path, err)
			}
			continue
		}
		golden, err := root.ReadFile(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			t.Errorf("%s is missing; to write it, run %s", path, goldenUpdate)
		case err != nil:
			t.Errorf("read %s: %v", path, err)
		case string(golden) != produced[name]:
			t.Errorf("%s differs from what the case produces (-golden +produced):\n%s\nif the change is meant, run %s and review the diff",
				path, lineDiff(string(golden), produced[name]), goldenUpdate)
		}
	}
}

// lineDiff shows the lines of want that got does without, marked -, and those
// it has instead, marked +, each change with a few lines around it.
func lineDiff(want, got string) string {
	before, after := strings.Split(want, "\n"), strings.Split(got, "\n")
	// common[i][j] is how many lines before[i:] and after[j:] have in common, in order
	common := make([][]int, len(before)+1)
	for row := range common {
		common[row] = make([]int, len(after)+1)
	}
	for row, wanted := range slices.Backward(before) {
		for col, line := range slices.Backward(after) {
			if wanted == line {
				common[row][col] = common[row+1][col+1] + 1
			} else {
				common[row][col] = max(common[row+1][col], common[row][col+1])
			}
		}
	}

	var lines []string
	for row, col := 0, 0; row < len(before) || col < len(after); {
		switch {
		case row < len(before) && col < len(after) && before[row] == after[col]:
			lines = append(lines, "  "+before[row])
			row, col = row+1, col+1
		case row < len(before) && (col == len(after) || common[row+1][col] >= common[row][col+1]):
			lines = append(lines, "- "+before[row])
			row++
		default:
			lines = append(lines, "+ "+after[col])
			col++
		}
	}

	var out strings.Builder
	shown := -1
	for at, line := range lines {
		near := slices.ContainsFunc(lines[max(0, at-diffContext):min(len(lines), at+diffContext+1)],
			func(other string) bool { return other[0] != ' ' })
		if !near {
			continue
		}
		if shown >= 0 && at > shown+1 {
			out.WriteString("  ...\n")
		}
		out.WriteString(line + "\n")
		shown = at
	}
	return out.String()
}
