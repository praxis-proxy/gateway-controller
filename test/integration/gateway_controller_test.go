package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// lagging fakes what the pods of each Gateway serve, since envtest runs none:
// by namespace, the pods that do not serve the config published yet. In a
// namespace not listed, one ready pod serves it.
var lagging = &laggingPods{pods: map[string][]string{}}

type laggingPods struct {
	sync.Mutex
	pods map[string][]string
}

func (l *laggingPods) read(_ context.Context, workload *praxis.Workload, _ string) (int, []string, error) {
	l.Lock()
	defer l.Unlock()
	return 1, l.pods[workload.Namespace], nil
}

func (l *laggingPods) set(namespace string, pods ...string) {
	l.Lock()
	defer l.Unlock()
	if len(pods) == 0 {
		delete(l.pods, namespace)
		return
	}
	l.pods[namespace] = pods
}

// The gateway controller runs here as it ships, translator included. Routes
// forward to a Service whose EndpointSlice a spec writes by hand, since
// envtest runs no endpoint controller. Every spec has a namespace and a
// GatewayClass of its own.
var _ = Describe("Gateway Controller", func() {
	const (
		gatewayName = "edge"
		routeName   = "app"
		backendName = "echo"
		address     = "192.0.2.10"
		// how long a spec watches for a write that must not happen
		quietPeriod = 2 * time.Second
	)

	var (
		namespace string
		className string
		// the backend's hand-made EndpointSlice
		backendEndpoints *discoveryv1.EndpointSlice
	)

	createClass := func(ctx context.Context, controller gatewayv1.GatewayController) string {
		class := &gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "gateway-test-"},
			Spec:       gatewayv1.GatewayClassSpec{ControllerName: controller},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, class))
		})
		return class.Name
	}

	// createBackend makes the Service routes forward to, with one ready
	// endpoint at the address given.
	createBackend := func(ctx context.Context, ip string) *discoveryv1.EndpointSlice {
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: backendName, Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": backendName},
				Ports:    []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(3000)}},
			},
		}
		Expect(k8sClient.Create(ctx, service)).To(Succeed())
		endpoints := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name: backendName + "-hand", Namespace: namespace,
				Labels: map[string]string{discoveryv1.LabelServiceName: backendName},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(3000))}},
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{ip}, Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
			}},
		}
		Expect(k8sClient.Create(ctx, endpoints)).To(Succeed())
		return endpoints
	}

	BeforeEach(func(ctx context.Context) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "gateway-test-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})
		namespace = ns.Name
		className = createClass(ctx, gatewayapi.ControllerName)
		backendEndpoints = createBackend(ctx, "10.244.0.10")
	})

	createGateway := func(ctx context.Context, name, class string) *gatewayv1.Gateway {
		gateway := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: gatewayv1.ObjectName(class),
				Listeners: []gatewayv1.Listener{{
					Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, gateway))
		})
		return gateway
	}

	createRoute := func(ctx context.Context, parent string) *gatewayv1.HTTPRoute {
		route := &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: namespace},
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{
					ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(parent)}},
				},
				Rules: []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Name: backendName, Port: new(gatewayv1.PortNumber(8080)),
					}},
				}}}},
			},
		}
		Expect(k8sClient.Create(ctx, route)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, route))
		})
		return route
	}

	get := func(ctx context.Context, gom Gomega, obj client.Object, name string) {
		gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)).To(Succeed())
	}

	// configName is the config ConfigMap the Deployment of that name mounts,
	// whose name carries the mount layout.
	configName := func(ctx context.Context, gom Gomega, name string) string {
		deploy := &appsv1.Deployment{}
		get(ctx, gom, deploy, name)
		for _, volume := range deploy.Spec.Template.Spec.Volumes {
			if volume.Name == "praxis-config" && volume.ConfigMap != nil {
				return volume.ConfigMap.Name
			}
		}
		gom.Expect(deploy.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("Name", "praxis-config")))
		return ""
	}

	// workloadObjects are the ConfigMap, Deployment and Service published
	// under a name, as found now.
	workloadObjects := func(ctx context.Context, gom Gomega, name string) []client.Object {
		objects := []client.Object{&corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Service{}}
		get(ctx, gom, objects[0], configName(ctx, gom, name))
		get(ctx, gom, objects[1], name)
		get(ctx, gom, objects[2], name)
		return objects
	}

	// expectPublishedBy waits for the gateway's workload, each object of it
	// controlled by the gateway.
	expectPublishedBy := func(ctx context.Context, gateway *gatewayv1.Gateway) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			name := gateway.Name + "-" + className
			// a gateway's pods run as a serviceaccount of its own, which a proxy's do not have
			account := &corev1.ServiceAccount{}
			get(ctx, gom, account, name)
			for _, obj := range append(workloadObjects(ctx, gom, name), account) {
				owner := metav1.GetControllerOf(obj)
				gom.Expect(owner).NotTo(BeNil(), "%T", obj)
				gom.Expect(owner.Kind).To(Equal("Gateway"))
				gom.Expect(owner.UID).To(Equal(gateway.UID))
			}
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	// expectWorkloadGone waits for every object of the workload to go.
	expectWorkloadGone := func(ctx context.Context, name string) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			var configMaps corev1.ConfigMapList
			gom.Expect(k8sClient.List(ctx, &configMaps, client.InNamespace(namespace))).To(Succeed())
			for _, configMap := range configMaps.Items {
				gom.Expect(configMap.Name).NotTo(HavePrefix(name+"-config"), "configmap %s", configMap.Name)
			}
			for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &corev1.ServiceAccount{}} {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)
				gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s: %v", obj, name, err)
			}
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	// expectProgrammed waits for the gateway's Programmed condition at its
	// current generation, and for its listener's.
	expectProgrammed := func(ctx context.Context, gateway *gatewayv1.Gateway, status metav1.ConditionStatus,
		reason gatewayv1.GatewayConditionReason, listenerReason gatewayv1.ListenerConditionReason,
	) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gateway.Name)
			programmed := meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(status))
			gom.Expect(programmed.Reason).To(Equal(string(reason)))
			gom.Expect(programmed.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(got.Status.Listeners).To(HaveLen(1))
			listener := meta.FindStatusCondition(got.Status.Listeners[0].Conditions,
				string(gatewayv1.ListenerConditionProgrammed))
			gom.Expect(listener).NotTo(BeNil())
			gom.Expect(listener.Status).To(Equal(status))
			gom.Expect(listener.Reason).To(Equal(string(listenerReason)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	// ourParent returns this controller's parent status for the test gateway, or nil.
	ourParent := func(route *gatewayv1.HTTPRoute) *gatewayv1.RouteParentStatus {
		for i := range route.Status.Parents {
			parent := &route.Status.Parents[i]
			if parent.ControllerName == gatewayapi.ControllerName && string(parent.ParentRef.Name) == gatewayName {
				return parent
			}
		}
		return nil
	}

	expectAttached := func(ctx context.Context) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			parent := ourParent(route)
			gom.Expect(parent).NotTo(BeNil())
			accepted := meta.FindStatusCondition(parent.Conditions, string(gatewayv1.RouteConditionAccepted))
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(accepted.ObservedGeneration).To(Equal(route.Generation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	expectDetached := func(ctx context.Context) {
		GinkgoHelper()

		Eventually(func(gom Gomega, ctx context.Context) {
			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			gom.Expect(ourParent(route)).To(BeNil())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	// envtest runs no deployment controller and no load balancer, so a spec
	// reports the rollout and assigns the address itself.
	markReady := func(ctx context.Context, name string) {
		Eventually(func(gom Gomega, ctx context.Context) {
			deploy := &appsv1.Deployment{}
			get(ctx, gom, deploy, name)
			replicas := *deploy.Spec.Replicas
			deploy.Status = appsv1.DeploymentStatus{
				ObservedGeneration: deploy.Generation, Replicas: replicas, UpdatedReplicas: replicas,
				ReadyReplicas: replicas, AvailableReplicas: replicas,
			}
			gom.Expect(k8sClient.Status().Update(ctx, deploy)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	assignAddress := func(ctx context.Context, name string) {
		Eventually(func(gom Gomega, ctx context.Context) {
			service := &corev1.Service{}
			get(ctx, gom, service, name)
			service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: address}}
			gom.Expect(k8sClient.Status().Update(ctx, service)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	}

	It("publishes what a Gateway of its class runs, and programs it once ready and addressed", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		workload := gatewayName + "-" + className

		expectPublishedBy(ctx, gateway)
		Eventually(func(gom Gomega, ctx context.Context) {
			objects := workloadObjects(ctx, gom, workload)
			for _, obj := range objects {
				gom.Expect(obj.GetLabels()).To(HaveKeyWithValue(gatewayv1.GatewayNameLabelKey, gatewayName))
			}
			deploy, service := objects[1].(*appsv1.Deployment), objects[2].(*corev1.Service)
			gom.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
			container := deploy.Spec.Template.Spec.Containers[0]
			gom.Expect(container.Image).To(Equal(gatewayProxyImage))
			// the gateway's port 80 is served from an unprivileged container port
			gom.Expect(container.Ports).To(ContainElement(SatisfyAll(
				HaveField("Name", "port-80"), HaveField("ContainerPort", BeNumerically(">=", 1024)))))
			gom.Expect(service.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
			gom.Expect(service.Spec.Selector).To(Equal(deploy.Spec.Selector.MatchLabels))
			gom.Expect(service.Spec.Ports).To(HaveLen(1))
			gom.Expect(service.Spec.Ports[0].Port).To(BeEquivalentTo(80))
			gom.Expect(service.Spec.Ports[0].TargetPort.String()).To(Equal("port-80"))
			// the pods' identity is the gateway's alone, and comes with no API token
			gom.Expect(deploy.Spec.Template.Spec.ServiceAccountName).To(Equal(workload))
			account := &corev1.ServiceAccount{}
			get(ctx, gom, account, workload)
			gom.Expect(account.Labels).To(HaveKeyWithValue(gatewayv1.GatewayNameLabelKey, gatewayName))
			gom.Expect(account.AutomountServiceAccountToken).To(HaveValue(BeFalse()))

			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gatewayName)
			accepted := meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
			gom.Expect(accepted).NotTo(BeNil())
			gom.Expect(accepted.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(accepted.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
			gatewayv1.ListenerReasonPending)

		markReady(ctx, workload)
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonAddressNotAssigned,
			gatewayv1.ListenerReasonPending)

		assignAddress(ctx, workload)
		expectProgrammed(ctx, gateway, metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
			gatewayv1.ListenerReasonProgrammed)
		got := &gatewayv1.Gateway{}
		get(ctx, Default, got, gatewayName)
		Expect(got.Status.Addresses).To(ConsistOf(gatewayv1.GatewayStatusAddress{
			Type: new(gatewayv1.IPAddressType), Value: address,
		}))
	})

	It("publishes the endpoints a route forwards to, and follows them when they change", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectPublishedBy(ctx, gateway)
		expectAttached(ctx)

		expectConfig := func(ctx context.Context, present, absent string) {
			GinkgoHelper()

			Eventually(func(gom Gomega, ctx context.Context) {
				config := &corev1.ConfigMap{}
				get(ctx, gom, config, configName(ctx, gom, gatewayName+"-"+className))
				gom.Expect(config.Data).To(HaveKeyWithValue("config.yaml", ContainSubstring(present)))
				gom.Expect(config.Data["config.yaml"]).NotTo(ContainSubstring(absent))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		}
		expectConfig(ctx, "10.244.0.10:3000", "10.244.0.11:3000")

		// envtest runs no endpoint controller, so the spec moves the backend
		patch := client.MergeFrom(backendEndpoints.DeepCopy())
		backendEndpoints.Endpoints[0].Addresses = []string{"10.244.0.11"}
		Expect(k8sClient.Patch(ctx, backendEndpoints, patch)).To(Succeed())

		expectConfig(ctx, "10.244.0.11:3000", "10.244.0.10:3000")
	})

	// GatewaySecretReferenceGrantAllInNamespace's grant permits the references
	// of the conformance suite's other GatewaySecret tests while they run
	// beside it, so their Gateways take this path
	// a certificate in another namespace that a grant lets the Gateway take
	// is copied into the Gateway's namespace, as a pod mounts only Secrets of
	// its own
	Describe("a listener certificate from another namespace", func() {
		var certs string

		createSource := func(ctx context.Context) *corev1.Secret {
			GinkgoHelper()

			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "gateway-test-certs-"}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
			})
			certs = ns.Name
			certificate, key := selfSignedCertificate()
			source := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "certificate", Namespace: certs},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key, "ca.crt": certificate,
				},
			}
			Expect(k8sClient.Create(ctx, source)).To(Succeed())
			return source
		}
		createGrant := func(ctx context.Context) *gatewayv1.ReferenceGrant {
			GinkgoHelper()

			grant := &gatewayv1.ReferenceGrant{
				ObjectMeta: metav1.ObjectMeta{Name: "all-in-namespace", Namespace: certs},
				Spec: gatewayv1.ReferenceGrantSpec{
					From: []gatewayv1.ReferenceGrantFrom{{
						Group: gatewayv1.GroupName, Kind: "Gateway", Namespace: gatewayv1.Namespace(namespace),
					}},
					To: []gatewayv1.ReferenceGrantTo{{Group: "", Kind: "Secret"}},
				},
			}
			Expect(k8sClient.Create(ctx, grant)).To(Succeed())
			return grant
		}
		createHTTPSGateway := func(ctx context.Context) *gatewayv1.Gateway {
			GinkgoHelper()

			gateway := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: namespace},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(className),
					Listeners: []gatewayv1.Listener{{
						Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType,
					}, {
						Name: "https", Port: 443, Protocol: gatewayv1.HTTPSProtocolType,
						TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{{
							Name: "certificate", Namespace: new(gatewayv1.Namespace(certs)),
						}}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				return client.IgnoreNotFound(k8sClient.Delete(ctx, gateway))
			})
			return gateway
		}

		// copies lists the copies in the gateway's namespace, which the
		// controller itself never does
		copies := func(ctx context.Context, gom Gomega) []corev1.Secret {
			var list corev1.SecretList
			gom.Expect(k8sClient.List(ctx, &list, client.InNamespace(namespace),
				client.MatchingLabels{"praxis.io/certificate-copy": "true"})).To(Succeed())
			return list.Items
		}
		// expectCopy waits for the one copy, holding what the source holds
		expectCopy := func(ctx context.Context, gateway *gatewayv1.Gateway, source *corev1.Secret) *corev1.Secret {
			GinkgoHelper()

			var copied corev1.Secret
			Eventually(func(gom Gomega, ctx context.Context) {
				found := copies(ctx, gom)
				gom.Expect(found).To(HaveLen(1))
				copied = found[0]
				gom.Expect(copied.Type).To(Equal(corev1.SecretTypeTLS))
				gom.Expect(copied.Data).To(Equal(map[string][]byte{
					corev1.TLSCertKey: source.Data[corev1.TLSCertKey], corev1.TLSPrivateKeyKey: source.Data[corev1.TLSPrivateKeyKey],
				}))
				gom.Expect(copied.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "gateway-controller"))
				gom.Expect(copied.Annotations).To(And(
					HaveKeyWithValue("praxis.io/certificate-source-namespace", certs),
					HaveKeyWithValue("praxis.io/certificate-source-name", source.Name)))
				owner := metav1.GetControllerOf(&copied)
				gom.Expect(owner).NotTo(BeNil())
				gom.Expect(owner.Kind).To(Equal("Gateway"))
				gom.Expect(owner.UID).To(Equal(gateway.UID))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
			return &copied
		}
		// expectHTTPS waits for the https listener's condition of the type
		expectHTTPS := func(ctx context.Context, conditionType gatewayv1.ListenerConditionType,
			status metav1.ConditionStatus, reason gatewayv1.ListenerConditionReason,
		) {
			GinkgoHelper()

			Eventually(func(gom Gomega, ctx context.Context) {
				got := &gatewayv1.Gateway{}
				get(ctx, gom, got, gatewayName)
				gom.Expect(got.Status.Listeners).To(HaveLen(2))
				condition := meta.FindStatusCondition(got.Status.Listeners[1].Conditions, string(conditionType))
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(status))
				gom.Expect(condition.Reason).To(Equal(string(reason)))
				gom.Expect(condition.ObservedGeneration).To(Equal(got.Generation))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		}

		It("is served from a copy, which follows the source and goes with the grant", func(ctx context.Context) {
			source := createSource(ctx)
			grant := createGrant(ctx)
			gateway := createHTTPSGateway(ctx)

			copied := expectCopy(ctx, gateway, source)
			expectHTTPS(ctx, gatewayv1.ListenerConditionResolvedRefs, metav1.ConditionTrue, gatewayv1.ListenerReasonResolvedRefs)
			Eventually(func(gom Gomega, ctx context.Context) {
				deploy := &appsv1.Deployment{}
				get(ctx, gom, deploy, gatewayName+"-"+className)
				gom.Expect(deploy.Spec.Template.Spec.Volumes).To(ContainElement(
					HaveField("VolumeSource.Secret.SecretName", copied.Name)))
				// both listeners served
				service := &corev1.Service{}
				get(ctx, gom, service, gatewayName+"-"+className)
				gom.Expect(service.Spec.Ports).To(ConsistOf(HaveField("Port", int32(80)), HaveField("Port", int32(443))))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

			// a new certificate reaches the copy. the controller reads a
			// source again every minute; a change to the Gateway brings that
			// look now
			certificate, key := selfSignedCertificate()
			source.Data = map[string][]byte{corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key}
			Expect(k8sClient.Update(ctx, source)).To(Succeed())
			touched := gateway.DeepCopy()
			touched.Annotations = map[string]string{"example.com/touched": "now"}
			Expect(k8sClient.Patch(ctx, touched, client.MergeFrom(gateway))).To(Succeed())
			expectCopy(ctx, gateway, source)

			// without the grant the reference resolves no more, and the copy
			// goes
			Expect(k8sClient.Delete(ctx, grant)).To(Succeed())
			expectHTTPS(ctx, gatewayv1.ListenerConditionResolvedRefs, metav1.ConditionFalse,
				gatewayv1.ListenerReasonRefNotPermitted)
			Eventually(func(gom Gomega, ctx context.Context) []corev1.Secret {
				return copies(ctx, gom)
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(BeEmpty())
		})

		It("is not served when another owner holds the copy's name", func(ctx context.Context) {
			source := createSource(ctx)
			grant := createGrant(ctx)
			gateway := createHTTPSGateway(ctx)
			name := expectCopy(ctx, gateway, source).Name

			// the copy goes with the grant, and something else takes its name
			Expect(k8sClient.Delete(ctx, grant)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) []corev1.Secret {
				return copies(ctx, gom)
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(BeEmpty())
			taken := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				StringData: map[string]string{"note": "someone else's"},
			}
			Expect(k8sClient.Create(ctx, taken)).To(Succeed())
			createGrant(ctx)

			Eventually(func(gom Gomega, ctx context.Context) {
				got := &gatewayv1.Gateway{}
				get(ctx, gom, got, gatewayName)
				gom.Expect(got.Status.Listeners).To(HaveLen(2))
				programmed := meta.FindStatusCondition(got.Status.Listeners[1].Conditions,
					string(gatewayv1.ListenerConditionProgrammed))
				gom.Expect(programmed).NotTo(BeNil())
				gom.Expect(programmed.Status).To(Equal(metav1.ConditionFalse))
				gom.Expect(programmed.Reason).To(Equal(string(gatewayv1.ListenerReasonInvalid)))
				gom.Expect(programmed.Message).To(ContainSubstring(`Secret "` + name + `" there has no controller: ` +
					"the Gateway does not adopt or overwrite it"))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
			Consistently(func(gom Gomega, ctx context.Context) {
				got := &corev1.Secret{}
				get(ctx, gom, got, name)
				gom.Expect(got.Data).To(Equal(map[string][]byte{"note": []byte("someone else's")}))
				gom.Expect(got.OwnerReferences).To(BeEmpty())
			}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
		})
	})

	It("puts back a hand edit to what it published, as soon as it is made", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectPublishedBy(ctx, gateway)
		expectAttached(ctx)
		name := gatewayName + "-" + className

		// settled, with the route served, and quiet, so only the edit can
		// bring the gateway back to its reconciler
		config := &corev1.ConfigMap{}
		Eventually(func(gom Gomega, ctx context.Context) {
			get(ctx, gom, config, configName(ctx, gom, name))
			gom.Expect(config.Data).NotTo(BeEmpty())
			gom.Expect(config.Data).To(HaveEach(ContainSubstring("filter: load_balancer")))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		Consistently(func(gom Gomega, ctx context.Context) {
			got := &corev1.ConfigMap{}
			get(ctx, gom, got, config.Name)
			gom.Expect(got.ResourceVersion).To(Equal(config.ResourceVersion))
		}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
		published := maps.Clone(config.Data)
		for key := range config.Data {
			config.Data[key] += "\n# edited by hand\n"
		}
		Expect(k8sClient.Update(ctx, config)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &corev1.ConfigMap{}
			get(ctx, gom, got, config.Name)
			gom.Expect(got.Data).To(Equal(published))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("puts back what it sets on a Gateway's ServiceAccount and keeps what others add", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		expectPublishedBy(ctx, gateway)
		name := gatewayName + "-" + className

		account := &corev1.ServiceAccount{}
		get(ctx, Default, account, name)
		// what a cloud identity binding and a registry controller add, and an
		// edit that would hand the pods an API token
		account.Annotations = map[string]string{"example.com/cloud-identity": "edge"}
		account.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry"}}
		account.AutomountServiceAccountToken = new(true)
		Expect(k8sClient.Update(ctx, account)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &corev1.ServiceAccount{}
			get(ctx, gom, got, name)
			gom.Expect(got.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			gom.Expect(got.Annotations).To(HaveKeyWithValue("example.com/cloud-identity", "edge"))
			gom.Expect(got.ImagePullSecrets).To(ConsistOf(corev1.LocalObjectReference{Name: "registry"}))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("follows a Gateway's infrastructure labels and annotations on what it runs", func(ctx context.Context) {
		gateway := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: namespace},
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: gatewayv1.ObjectName(className),
				Listeners: []gatewayv1.Listener{{
					Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType,
				}},
				Infrastructure: &gatewayv1.GatewayInfrastructure{
					// with a key of the controller's own of each, which the
					// gateway cannot set
					Labels: map[gatewayv1.LabelKey]gatewayv1.LabelValue{
						"example.com/team": "edge", "tier": "frontend", gatewayv1.GatewayNameLabelKey: "spoofed",
					},
					Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{
						"example.com/owner": "edge-team", "praxis.io/startup-revision": "spoofed",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, gateway))
		})
		expectPublishedBy(ctx, gateway)
		name := gatewayName + "-" + className

		// metadata reads each object the gateway runs, and its pod template
		metadata := func(ctx context.Context, gom Gomega) map[string]metav1.Object {
			account := &corev1.ServiceAccount{}
			get(ctx, gom, account, name)
			objects := workloadObjects(ctx, gom, name)
			deploy := objects[1].(*appsv1.Deployment)
			return map[string]metav1.Object{
				"configmap": objects[0], "deployment": deploy, "service": objects[2], "serviceaccount": account,
				"pod template": &deploy.Spec.Template.ObjectMeta,
			}
		}
		Eventually(func(gom Gomega, ctx context.Context) {
			for what, obj := range metadata(ctx, gom) {
				gom.Expect(obj.GetLabels()).To(SatisfyAll(
					HaveKeyWithValue("example.com/team", "edge"), HaveKeyWithValue("tier", "frontend"),
					HaveKeyWithValue(gatewayv1.GatewayNameLabelKey, gatewayName),
					HaveKeyWithValue(gatewayv1.GatewayClassNameLabelKey, className)), what)
				gom.Expect(obj.GetAnnotations()).To(HaveKeyWithValue("example.com/owner", "edge-team"), what)
			}
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		deploy := &appsv1.Deployment{}
		get(ctx, Default, deploy, name)
		Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue("praxis.io/startup-revision", Not(Equal("spoofed"))))

		// a label someone else puts on the Service stays when the gateway
		// drops one of its own
		Eventually(func(gom Gomega, ctx context.Context) {
			service := &corev1.Service{}
			get(ctx, gom, service, name)
			service.Labels["example.com/added-by"] = "someone-else"
			gom.Expect(k8sClient.Update(ctx, service)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		patch := client.MergeFrom(gateway.DeepCopy())
		delete(gateway.Spec.Infrastructure.Labels, "tier")
		Expect(k8sClient.Patch(ctx, gateway, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			for what, obj := range metadata(ctx, gom) {
				gom.Expect(obj.GetLabels()).NotTo(HaveKey("tier"), what)
				gom.Expect(obj.GetLabels()).To(HaveKeyWithValue("example.com/team", "edge"), what)
			}
			service := &corev1.Service{}
			get(ctx, gom, service, name)
			gom.Expect(service.Labels).To(HaveKeyWithValue("example.com/added-by", "someone-else"))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("leaves a Gateway's replica count to whoever scales its Deployment", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		expectPublishedBy(ctx, gateway)
		name := gatewayName + "-" + className
		deploy := &appsv1.Deployment{}
		get(ctx, Default, deploy, name)
		Expect(deploy.Spec.Replicas).To(HaveValue(BeEquivalentTo(1)))

		// as kubectl scale and a HorizontalPodAutoscaler do it
		scale := &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       autoscalingv1.ScaleSpec{Replicas: 3},
		}
		Expect(k8sClient.SubResource("scale").Update(ctx, deploy, client.WithSubResourceBody(scale))).To(Succeed())

		// a change to the Gateway that rewrites the pod template
		patch := client.MergeFrom(gateway.DeepCopy())
		gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
			Annotations: map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/owner": "edge-team"},
		}
		Expect(k8sClient.Patch(ctx, gateway, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &appsv1.Deployment{}
			get(ctx, gom, got, name)
			gom.Expect(got.Spec.Template.Annotations).To(HaveKeyWithValue("example.com/owner", "edge-team"))
			gom.Expect(got.Spec.Replicas).To(HaveValue(BeEquivalentTo(3)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		Consistently(func(gom Gomega, ctx context.Context) {
			got := &appsv1.Deployment{}
			get(ctx, gom, got, name)
			gom.Expect(got.Spec.Replicas).To(HaveValue(BeEquivalentTo(3)))
		}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
	})

	It("holds a route's status back until the pods serve the config that carries it", func(ctx context.Context) {
		const pod = "edge-praxis-5d4f-x2k9q"
		lagging.set(namespace, pod)
		DeferCleanup(func() { lagging.set(namespace) })
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectPublishedBy(ctx, gateway)
		markReady(ctx, gatewayName+"-"+className)
		assignAddress(ctx, gatewayName+"-"+className)

		Eventually(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gatewayName)
			programmed := meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Reason).To(Equal(string(gatewayv1.GatewayReasonPending)))
			gom.Expect(programmed.Message).To(SatisfyAll(ContainSubstring("Config revision"), ContainSubstring(pod)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		Consistently(func(gom Gomega, ctx context.Context) {
			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			gom.Expect(route.Status.Parents).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(time.Second).Should(Succeed())

		lagging.set(namespace)
		expectAttached(ctx)
		expectProgrammed(ctx, gateway, metav1.ConditionTrue, gatewayv1.GatewayReasonProgrammed,
			gatewayv1.ListenerReasonProgrammed)
	})

	It("reports a listener compile cannot serve and serves the rest", func(ctx context.Context) {
		certificate, key := selfSignedCertificate()
		listeners := make([]gatewayv1.Listener, 0, 2)
		for _, listener := range []struct{ name, hostname string }{{"wild", "*.example"}, {"fallback", ""}} {
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: listener.name, Namespace: namespace},
				Type:       corev1.SecretTypeTLS,
				Data:       map[string][]byte{corev1.TLSCertKey: certificate, corev1.TLSPrivateKeyKey: key},
			})).To(Succeed())
			https := gatewayv1.Listener{
				Name: gatewayv1.SectionName(listener.name), Port: 443, Protocol: gatewayv1.HTTPSProtocolType,
				TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{{
					Name: gatewayv1.ObjectName(listener.name),
				}}},
			}
			if listener.hostname != "" {
				https.Hostname = new(gatewayv1.Hostname(listener.hostname))
			}
			listeners = append(listeners, https)
		}
		gateway := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: namespace},
			Spec:       gatewayv1.GatewaySpec{GatewayClassName: gatewayv1.ObjectName(className), Listeners: listeners},
		}
		Expect(k8sClient.Create(ctx, gateway)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, gateway))
		})

		// Praxis takes no wildcard of two labels as a server name, so it
		// cannot choose that listener's certificate by SNI
		expectPublishedBy(ctx, gateway)
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gatewayName)
			gom.Expect(got.Status.Listeners).To(HaveLen(2))
			wild, fallback := got.Status.Listeners[0].Conditions, got.Status.Listeners[1].Conditions
			programmed := meta.FindStatusCondition(wild, string(gatewayv1.ListenerConditionProgrammed))
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(programmed.Reason).To(Equal(string(gatewayv1.ListenerReasonInvalid)))
			gom.Expect(programmed.ObservedGeneration).To(Equal(got.Generation))
			gom.Expect(programmed.Message).To(ContainSubstring(`refuses "*.example" as a server name`))
			// everything else about it is attach's, as before
			gom.Expect(meta.IsStatusConditionTrue(wild, string(gatewayv1.ListenerConditionAccepted))).To(BeTrue())
			gom.Expect(meta.IsStatusConditionTrue(wild, string(gatewayv1.ListenerConditionResolvedRefs))).To(BeTrue())
			// the other follows the Gateway, which waits for its rollout
			programmed = meta.FindStatusCondition(fallback, string(gatewayv1.ListenerConditionProgrammed))
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Reason).To(Equal(string(gatewayv1.ListenerReasonPending)))
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
	})

	It("never touches a Gateway of another class", func(ctx context.Context) {
		theirs := createGateway(ctx, "theirs", createClass(ctx, "example.net/gateway-controller"))
		createRoute(ctx, theirs.Name)

		// a gateway created afterwards and published shows the controller has
		// been through the events up to and past the other one
		expectPublishedBy(ctx, createGateway(ctx, gatewayName, className))

		Consistently(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, theirs.Name)
			gom.Expect(got.ResourceVersion).To(Equal(theirs.ResourceVersion))
			for _, entry := range got.ManagedFields {
				gom.Expect(entry.Subresource).To(BeEmpty(), "status written by %s", entry.Manager)
			}

			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			gom.Expect(route.Status.Parents).To(BeEmpty())

			deployments := &appsv1.DeploymentList{}
			gom.Expect(k8sClient.List(ctx, deployments, client.InNamespace(namespace))).To(Succeed())
			gom.Expect(deployments.Items).To(HaveLen(1))
			gom.Expect(metav1.GetControllerOf(&deployments.Items[0]).Name).To(Equal(gatewayName))
		}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
	})

	It("writes an attached route's parent status and takes it back when the parentRef goes", func(ctx context.Context) {
		createGateway(ctx, gatewayName, className)
		route := createRoute(ctx, gatewayName)
		expectAttached(ctx)

		patch := client.MergeFrom(route.DeepCopy())
		route.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "elsewhere"}}
		Expect(k8sClient.Patch(ctx, route, patch)).To(Succeed())

		expectDetached(ctx)
	})

	It("keeps the conditions other writers set on a Gateway and its listeners", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
			gatewayv1.ListenerReasonPending)

		foreign := metav1.Condition{
			Type: "example.net/Audited", Status: metav1.ConditionTrue, Reason: "Audited", Message: "audited",
			ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
		}
		// what the apiserver stored, read off the update's response
		var seeded, seededListener *metav1.Condition
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gatewayName)
			got.Status.Conditions = append(got.Status.Conditions, foreign)
			got.Status.Listeners[0].Conditions = append(got.Status.Listeners[0].Conditions, foreign)
			gom.Expect(k8sClient.Status().Update(ctx, got)).To(Succeed())
			seeded = meta.FindStatusCondition(got.Status.Conditions, foreign.Type)
			seededListener = meta.FindStatusCondition(got.Status.Listeners[0].Conditions, foreign.Type)
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		Expect(seeded).NotTo(BeNil())
		Expect(seededListener).NotTo(BeNil())

		// a new generation makes the controller rewrite its own conditions
		// with the other writer's in place
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &gatewayv1.Gateway{}
			get(ctx, gom, got, gatewayName)
			got.Spec.Listeners[0].Hostname = new(gatewayv1.Hostname("edge.example.com"))
			gom.Expect(k8sClient.Update(ctx, got)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonPending,
			gatewayv1.ListenerReasonPending)
		got := &gatewayv1.Gateway{}
		get(ctx, Default, got, gatewayName)
		Expect(got.Generation).To(BeNumerically(">", 1))
		Expect(meta.FindStatusCondition(got.Status.Conditions, foreign.Type)).To(Equal(seeded))
		Expect(meta.FindStatusCondition(got.Status.Listeners[0].Conditions, foreign.Type)).To(Equal(seededListener))
	})

	It("keeps the parent entries other controllers write on a route", func(ctx context.Context) {
		createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectAttached(ctx)

		foreign := gatewayv1.RouteParentStatus{
			ParentRef: gatewayv1.ParentReference{
				Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")),
				Name: "unmanaged", Namespace: new(gatewayv1.Namespace(namespace)),
			},
			ControllerName: "example.net/gateway-controller",
			Conditions: []metav1.Condition{{
				Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue,
				Reason: string(gatewayv1.RouteReasonAccepted), Message: "theirs", ObservedGeneration: 1,
				LastTransitionTime: metav1.Now(),
			}},
		}
		// what the apiserver stored, read off the update's response
		var seeded gatewayv1.RouteParentStatus
		Eventually(func(gom Gomega, ctx context.Context) {
			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			route.Status.Parents = append(route.Status.Parents, foreign)
			gom.Expect(k8sClient.Status().Update(ctx, route)).To(Succeed())
			gom.Expect(route.Status.Parents).NotTo(BeEmpty())
			seeded = route.Status.Parents[len(route.Status.Parents)-1]
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		Expect(seeded.ControllerName).To(Equal(foreign.ControllerName))

		Eventually(func(gom Gomega, ctx context.Context) {
			route := &gatewayv1.HTTPRoute{}
			get(ctx, gom, route, routeName)
			route.Spec.Hostnames = []gatewayv1.Hostname{"app.example.com"}
			gom.Expect(k8sClient.Update(ctx, route)).To(Succeed())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())

		expectAttached(ctx)
		route := &gatewayv1.HTTPRoute{}
		get(ctx, Default, route, routeName)
		Expect(route.Generation).To(BeNumerically(">", 1))
		Expect(route.Status.Parents).To(ContainElement(Equal(seeded)))
	})

	It("reports a child write the API server refuses and recovers once it goes through", func(ctx context.Context) {
		workload := gatewayName + "-" + className
		gateway := createGateway(ctx, gatewayName, className)
		expectPublishedBy(ctx, gateway)
		refused := func() float64 {
			return counterValue(scrapeMetrics(), `gateway_controller_publication_failures_total{stage="configmap"}`)
		}
		before := refused()

		// the api server refuses a change to this configmap from here on, and
		// a route changes the config it holds
		config := &corev1.ConfigMap{}
		get(ctx, Default, config, configName(ctx, Default, workload))
		config.Immutable = new(true)
		Expect(k8sClient.Update(ctx, config)).To(Succeed())
		createRoute(ctx, gatewayName)

		expectProgrammed(ctx, gateway, metav1.ConditionFalse, "ConfigMapPublicationFailed", gatewayv1.ListenerReasonPending)
		got := &gatewayv1.Gateway{}
		get(ctx, Default, got, gatewayName)
		Expect(meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)).Message).
			To(Equal("Publication failed at stage configmap. The controller will retry."))
		Eventually(refused).WithTimeout(envtestReconcileTimeout).Should(BeNumerically(">", before))

		// with that one gone the controller writes the config anew
		Expect(k8sClient.Delete(ctx, config)).To(Succeed())
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonPending, gatewayv1.ListenerReasonPending)
	})

	It("refuses a name a Proxy's workload holds and leaves the Proxy alone", func(ctx context.Context) {
		workload := gatewayName + "-" + className
		proxy := validProxy(workload)
		proxy.GenerateName, proxy.Name, proxy.Namespace = "", workload, namespace
		createProxy(ctx, proxy)

		var before []client.Object
		Eventually(func(gom Gomega, ctx context.Context) {
			before = workloadObjects(ctx, gom, workload)
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		gateway := createGateway(ctx, gatewayName, className)
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
			gatewayv1.ListenerReasonPending)
		got := &gatewayv1.Gateway{}
		get(ctx, Default, got, gatewayName)
		Expect(meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)).Message).
			To(ContainSubstring("exists and is controlled by Proxy %q", workload))

		Consistently(func(gom Gomega, ctx context.Context) {
			for i, obj := range workloadObjects(ctx, gom, workload) {
				gom.Expect(obj.GetResourceVersion()).To(Equal(before[i].GetResourceVersion()), "%T", obj)
				gom.Expect(metav1.IsControlledBy(obj, proxy)).To(BeTrue(), "%T", obj)
			}
		}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
	})

	It("runs no pod as a ServiceAccount someone else made under its workload's name", func(ctx context.Context) {
		workload := gatewayName + "-" + className
		theirs := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name: workload, Namespace: namespace, Annotations: map[string]string{"example.com/role": "admin"},
		}}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())

		gateway := createGateway(ctx, gatewayName, className)
		expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonNoResources,
			gatewayv1.ListenerReasonPending)
		got := &gatewayv1.Gateway{}
		get(ctx, Default, got, gatewayName)
		Expect(meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed)).Message).
			To(ContainSubstring("ServiceAccount %q exists and has no controller", workload))

		Consistently(func(gom Gomega, ctx context.Context) {
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: workload}, &appsv1.Deployment{})
			gom.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "deployment: %v", err)
			account := &corev1.ServiceAccount{}
			get(ctx, gom, account, workload)
			gom.Expect(account.ResourceVersion).To(Equal(theirs.ResourceVersion))
		}).WithContext(ctx).WithTimeout(quietPeriod).Should(Succeed())
	})

	It("serves no Gateway of a class it does not accept, and serves it once the class is", func(ctx context.Context) {
		// a GatewayClass parametersRef is not supported, so it is how a class
		// stops being accepted
		setParameters := func(ctx context.Context, ref *gatewayv1.ParametersReference, accepted metav1.ConditionStatus) {
			Eventually(func(gom Gomega, ctx context.Context) {
				class := &gatewayv1.GatewayClass{}
				gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: className}, class)).To(Succeed())
				class.Spec.ParametersRef = ref
				gom.Expect(k8sClient.Update(ctx, class)).To(Succeed())
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
			// the class's own status says the manager has seen the change
			Eventually(func(gom Gomega, ctx context.Context) {
				class := &gatewayv1.GatewayClass{}
				gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: className}, class)).To(Succeed())
				condition := meta.FindStatusCondition(class.Status.Conditions,
					string(gatewayv1.GatewayClassConditionStatusAccepted))
				gom.Expect(condition).NotTo(BeNil())
				gom.Expect(condition.Status).To(Equal(accepted))
				gom.Expect(condition.ObservedGeneration).To(Equal(class.Generation))
			}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		}
		expectRefused := func(ctx context.Context, gateway *gatewayv1.Gateway) {
			GinkgoHelper()

			expectProgrammed(ctx, gateway, metav1.ConditionFalse, gatewayv1.GatewayReasonInvalid,
				gatewayv1.ListenerReasonInvalid)
			got := &gatewayv1.Gateway{}
			get(ctx, Default, got, gatewayName)
			accepted := meta.FindStatusCondition(got.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
			Expect(accepted).NotTo(BeNil())
			Expect(accepted.Status).To(Equal(metav1.ConditionFalse))
			Expect(accepted.Reason).To(Equal(string(gatewayv1.GatewayReasonInvalid)))
			Expect(accepted.ObservedGeneration).To(Equal(got.Generation))
			Expect(accepted.Message).To(ContainSubstring("GatewayClass %q is not accepted", className))
			expectWorkloadGone(ctx, gatewayName+"-"+className)
			expectDetached(ctx)
		}
		parameters := &gatewayv1.ParametersReference{
			Kind: "ConfigMap", Name: "gateway-parameters", Namespace: new(gatewayv1.Namespace(namespace)),
		}

		setParameters(ctx, parameters, metav1.ConditionFalse)
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectRefused(ctx, gateway)

		setParameters(ctx, nil, metav1.ConditionTrue)
		expectPublishedBy(ctx, gateway)
		expectAttached(ctx)

		setParameters(ctx, parameters, metav1.ConditionFalse)
		expectRefused(ctx, gateway)
	})

	It("takes back what it published and wrote when the Gateway is deleted", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectPublishedBy(ctx, gateway)
		expectAttached(ctx)

		// envtest has no garbage collector, so this is the controller's doing
		Expect(k8sClient.Delete(ctx, gateway)).To(Succeed())

		expectWorkloadGone(ctx, gatewayName+"-"+className)
		expectDetached(ctx)
	})

	It("takes back what it published and wrote when the Gateway moves to another class", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		createRoute(ctx, gatewayName)
		expectPublishedBy(ctx, gateway)
		expectAttached(ctx)

		patch := client.MergeFrom(gateway.DeepCopy())
		gateway.Spec.GatewayClassName = gatewayv1.ObjectName(createClass(ctx, "example.net/gateway-controller"))
		Expect(k8sClient.Patch(ctx, gateway, patch)).To(Succeed())

		expectWorkloadGone(ctx, gatewayName+"-"+className)
		expectDetached(ctx)
	})

	It("takes back the old workload when the Gateway moves to another of its classes", func(ctx context.Context) {
		gateway := createGateway(ctx, gatewayName, className)
		expectPublishedBy(ctx, gateway)

		// accepted, so the manager's cache holds the class before the Gateway names it
		moved := createClass(ctx, gatewayapi.ControllerName)
		Eventually(func(gom Gomega, ctx context.Context) {
			class := &gatewayv1.GatewayClass{}
			gom.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: moved}, class)).To(Succeed())
			gom.Expect(meta.IsStatusConditionTrue(class.Status.Conditions,
				string(gatewayv1.GatewayClassConditionStatusAccepted))).To(BeTrue())
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		patch := client.MergeFrom(gateway.DeepCopy())
		gateway.Spec.GatewayClassName = gatewayv1.ObjectName(moved)
		Expect(k8sClient.Patch(ctx, gateway, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			account := &corev1.ServiceAccount{}
			get(ctx, gom, account, gatewayName+"-"+moved)
			for _, obj := range append(workloadObjects(ctx, gom, gatewayName+"-"+moved), account) {
				gom.Expect(metav1.IsControlledBy(obj, gateway)).To(BeTrue(), "%T", obj)
			}
		}).WithContext(ctx).WithTimeout(envtestReconcileTimeout).Should(Succeed())
		expectWorkloadGone(ctx, gatewayName+"-"+className)
	})
})

// selfSignedCertificate returns a PEM certificate and key that pair.
func selfSignedCertificate() ([]byte, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "gateway-test"},
		DNSNames:     []string{"*.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	encodedKey, err := x509.MarshalECPrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encodedKey})
}
