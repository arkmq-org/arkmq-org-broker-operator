/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/brokerproperties"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/templates"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/selectors"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func hasKeyContaining(data map[string][]byte, substring string) bool {
	for k := range data {
		if strings.Contains(k, substring) {
			return true
		}
	}
	return false
}

func newBrokerApp(namespace, name string) v1beta2.BrokerApp {
	app := v1beta2.BrokerApp{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	WithBoundSpec(&app)
	return app
}

type appCert struct {
	namespace  string
	appName    string
	commonName string
}

func mustGenerateKeyPairCN(commonName string) (certPEM, keyPEM []byte) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM
}

func newServiceReconcilerForApps(apps []v1beta2.BrokerApp) *BrokerServiceInstanceReconciler {
	certs := make([]appCert, 0, len(apps))
	for _, app := range apps {
		certs = append(certs, appCert{namespace: app.Namespace, appName: app.Name, commonName: app.Name})
	}
	return newServiceReconcilerWithCerts(certs...)
}

func newServiceReconcilerWithCerts(certs ...appCert) *BrokerServiceInstanceReconciler {
	scheme := NewServiceUnitTestScheme()

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, c := range certs {
		certPEM, keyPEM := mustGenerateKeyPairCN(c.commonName)
		builder = builder.WithObjects(WithCerts(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      c.appName + common.AppCertSecretSuffix,
				Namespace: c.namespace,
			},
			Data: map[string][]byte{"tls.crt": certPEM, "tls.key": keyPEM},
		})...)
	}

	return newServiceReconcilerWithClient(builder.Build())
}

func newServiceReconcilerWithClient(cl client.Client) *BrokerServiceInstanceReconciler {
	return &BrokerServiceInstanceReconciler{
		BrokerServiceReconciler: &BrokerServiceReconciler{
			ReconcilerLoop: &ReconcilerLoop{
				KubeBits: &KubeBits{Client: cl, log: logr.Discard()},
			},
		},
	}
}

func ownerApp(namespace, name string, capabilities ...v1beta2.AppCapabilityType) v1beta2.BrokerApp {
	app := v1beta2.BrokerApp{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       v1beta2.BrokerAppSpec{Capabilities: capabilities},
	}
	WithBoundSpec(&app)
	return app
}

var _ = Describe("brokerservice controller unit", Label(unitLabel), func() {

	It("reconcile with app move", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		s1Name := "service1"
		s2Name := "service2"
		appName := "my-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}

		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		s1 := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: s1Name, Namespace: ns, UID: types.UID("uid-s1")},
			Status:     v1beta2.BrokerServiceStatus{},
		}
		s2 := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: s2Name, Namespace: ns, UID: types.UID("uid-s2")},
			Status:     v1beta2.BrokerServiceStatus{},
		}
		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("uid-app")},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: s1Name, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(WithCerts(namespace, oc, s1, s2, app)...).WithStatusSubresource(s1, s2, app)
		builder.WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
			app := rawObj.(*v1beta2.BrokerApp)
			if app.Status.Service != nil {
				return []string{app.Status.Service.Key()}
			}
			return nil
		})
		cl := builder.Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		reqS1 := ctrl.Request{NamespacedName: types.NamespacedName{Name: s1Name, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), reqS1)
		Expect(err).NotTo(HaveOccurred())

		secretS1 := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: AppPropertiesSecretName(s1Name), Namespace: ns}, secretS1)
		Expect(err).NotTo(HaveOccurred())
		Expect(hasKeyContaining(secretS1.Data, appName)).To(BeTrue(), "S1 secret should contain app config")

		err = cl.Get(context.TODO(), types.NamespacedName{Name: appName, Namespace: ns}, app)
		Expect(err).NotTo(HaveOccurred())
		app.Status.Service = &v1beta2.BrokerServiceBindingStatus{
			Name: s2Name, Namespace: ns, Secret: "app-binding-secret", AssignedPort: 61617,
		}
		Expect(cl.Status().Update(context.TODO(), app)).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), reqS1)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), types.NamespacedName{Name: AppPropertiesSecretName(s1Name), Namespace: ns}, secretS1)
		Expect(err).NotTo(HaveOccurred())
		Expect(hasKeyContaining(secretS1.Data, appName)).To(BeFalse(), "S1 secret should NOT contain app config after move")

		reqS2 := ctrl.Request{NamespacedName: types.NamespacedName{Name: s2Name, Namespace: ns}}
		_, err = r.Reconcile(context.TODO(), reqS2)
		Expect(err).NotTo(HaveOccurred())

		secretS2 := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: AppPropertiesSecretName(s2Name), Namespace: ns}, secretS2)
		Expect(err).NotTo(HaveOccurred())
		Expect(hasKeyContaining(secretS2.Data, appName)).To(BeTrue(), "S2 secret should contain app config after move")
	})

	It("status update failure", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		s1Name := "service1"
		ns := "default"
		s1 := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: s1Name, Namespace: ns, UID: types.UID("uid-s1")},
		}

		interceptorFuncs := interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return fmt.Errorf("simulated status update error")
			},
		}

		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(WithCerts(s1)...).WithStatusSubresource(s1).WithInterceptorFuncs(interceptorFuncs)
		builder.WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
			return nil
		})
		cl := builder.Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		reqS1 := ctrl.Request{NamespacedName: types.NamespacedName{Name: s1Name, Namespace: ns}}
		result, err := r.Reconcile(context.TODO(), reqS1)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("simulated status update error"))
		Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
	})

	It("requires index", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		s1Name := "service1"
		appName := "my-app"

		s1 := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: s1Name, Namespace: ns, UID: types.UID("uid-s1")},
		}
		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("uid-app")},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(WithCerts(s1, app)...).WithStatusSubresource(s1, app).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		reqS1 := ctrl.Request{NamespacedName: types.NamespacedName{Name: s1Name, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), reqS1)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("index"))
	})

	It("deployed condition transition", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-broker-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Status:     v1beta2.BrokerServiceStatus{},
		}

		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(WithCerts(svc)...).WithStatusSubresource(svc, &v1beta2.Broker{})
		builder.WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
			app := rawObj.(*v1beta2.BrokerApp)
			if app.Status.Service != nil {
				return []string{app.Status.Service.Key()}
			}
			return nil
		})
		cl := builder.Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		deployedCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).NotTo(BeNil())
		Expect(deployedCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNotReadyReason))
		creationTime := deployedCond.LastTransitionTime

		time.Sleep(1 * time.Second)

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		meta.SetStatusCondition(&brokerCR.Status.Conditions, metav1.Condition{
			Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue,
		})
		meta.SetStatusCondition(&brokerCR.Status.Conditions, metav1.Condition{
			Type: v1beta2.DeployedConditionType, Status: metav1.ConditionTrue,
		})
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		ss := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: BrokerCRName(svcName), Namespace: ns},
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							selectors.LabelAppKubernetesInstance: svcName,
							selectors.LabelBrokerService:         svcName,
						},
					},
				},
			},
		}
		err = cl.Create(context.TODO(), ss)
		Expect(err).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		deployedCond = meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).NotTo(BeNil())
		Expect(deployedCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(deployedCond.Reason).To(Equal(v1beta2.ReadyConditionReason))
		Expect(deployedCond.LastTransitionTime.After(creationTime.Time)).To(BeTrue())
	})

	It("status applied apps", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		appName := "my-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}
		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(BeEmpty())

		secretName := AppPropertiesSecretName(svcName)
		secret := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(secret.ResourceVersion).NotTo(BeEmpty())
		Expect(secret.Annotations[common.ProvisionedAppsAnnotation]).To(Equal(AppIdentityWithGeneration(app)))

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "Ready"},
		}
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: brokerproperties.DataChecksum(secret.Data)},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(Equal([]string{AppIdentityWithGeneration(app)}))
	})

	It("status applied apps incremental", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		app1Name := "my-app-1"
		app2Name := "my-app-2"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}
		app1 := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: app1Name, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app1)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app1)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		secretName := AppPropertiesSecretName(svcName)
		secret := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())
		secretChecksum := brokerproperties.DataChecksum(secret.Data)

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())
		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "Ready"},
		}
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: secretChecksum},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(Equal([]string{AppIdentityWithGeneration(app1)}))

		app2 := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: app2Name, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app2)
		err = cl.Create(context.TODO(), app2)
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.Create(context.TODO(), NewAppCertSecret(app2Name, ns))).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())
		secretChecksumV2 := brokerproperties.DataChecksum(secret.Data)
		Expect(secretChecksumV2).NotTo(Equal(secretChecksum))

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(Equal([]string{AppIdentityWithGeneration(app1)}))

		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: secretChecksumV2},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		expectedApps := []string{AppIdentityWithGeneration(app1), AppIdentityWithGeneration(app2)}
		sort.Strings(expectedApps)
		sort.Strings(updatedSvc.Status.ProvisionedApps)
		Expect(updatedSvc.Status.ProvisionedApps).To(Equal(expectedApps))
	})

	It("apps provisioned condition", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(svc)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).
			Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1beta2.AppsProvisionedConditionWaitingReason))

		secretName := AppPropertiesSecretName(svcName)
		secret := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(secret.ResourceVersion).NotTo(BeEmpty())

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "Ready"},
		}
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: brokerproperties.DataChecksum(secret.Data)},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		currentSecretResourceVersion := secret.ResourceVersion

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(secret.ResourceVersion).To(Equal(currentSecretResourceVersion))

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		cond = meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(v1beta2.AppsProvisionedConditionSyncedReason))
	})

	It("prometheus control-plane secret", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		appName := "metrics-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}
		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
			Spec: v1beta2.BrokerAppSpec{
				Capabilities: []v1beta2.AppCapabilityType{
					{
						ConsumerOf: []v1beta2.AddressRef{
							{Address: "TEST.QUEUE.ONE"},
							{Address: "TEST.QUEUE.TWO"},
						},
						ProducerOf: []v1beta2.AddressRef{
							{Address: "TEST.QUEUE.ONE"},
						},
					},
				},
			},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		prometheusYaml, ok := controlPlaneData(cl, svcName, ns)[PrometheusConfigFileName]
		Expect(ok).To(BeTrue(), "should have prometheus key")
		Expect(prometheusYaml).NotTo(BeEmpty())

		prometheusConfig := string(prometheusYaml)
		Expect(prometheusConfig).To(ContainSubstring("org.apache.activemq.artemis:broker=*,component=addresses,address=*,subcomponent=queues,routing-type=*,queue=*"))
		Expect(prometheusConfig).To(ContainSubstring("TEST.QUEUE.ONE"))
		Expect(prometheusConfig).To(ContainSubstring("TEST.QUEUE.TWO"))
		Expect(prometheusConfig).To(ContainSubstring("MessageCount"))
		Expect(prometheusConfig).To(ContainSubstring("ConsumerCount"))
		Expect(prometheusConfig).To(ContainSubstring("DeliveringCount"))
	})

	It("prometheus control-plane secret no apps", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		prometheusYaml, ok := controlPlaneData(cl, svcName, ns)[PrometheusConfigFileName]
		Expect(ok).To(BeTrue(), "should have prometheus key")
		Expect(prometheusYaml).NotTo(BeEmpty())

		prometheusConfig := string(prometheusYaml)
		Expect(prometheusConfig).To(ContainSubstring("component=addresses,address=*,subcomponent=queues"))
	})

	It("broker runs the control plane it is given", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}
		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec: v1beta2.BrokerServiceSpec{
				Image: StringToPtr("placeholder"),
				Env:   []corev1.EnvVar{{Name: "JAVA_ARGS_APPEND", Value: "-Duser.flag=true"}},
			},
		}

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				app := rawObj.(*v1beta2.BrokerApp)
				if app.Status.Service != nil {
					return []string{app.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		data := controlPlaneData(cl, svcName, ns)
		for _, key := range []string{"_security.config", "login.config", "_jolokia.config", "_cert.pemcfg", PrometheusConfigFileName, "aa_restricted.json", "aa_rbac.json"} {
			Expect(data).To(HaveKey(key))
		}

		brokerCr := &v1beta2.Broker{}
		Expect(cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCr)).To(Succeed())

		Expect(brokerCr.Spec.ExtraMounts.Secrets).To(ContainElements(svcName+"-control-plane-bp", common.GetOperandCertSecretName(brokerCr, cl, logr.Discard()), "op_ca"))
		Expect(brokerCr.Spec.LivenessProbe).NotTo(BeNil())
		Expect(brokerCr.Spec.LivenessProbe.Exec.Command[2]).To(ContainSubstring("/jolokia/read/"))

		env := brokerCr.Spec.Env
		Expect(env[0].Name).To(Equal("POD_NAME"), "kubernetes only expands $(POD_NAME) when it is declared first")
		javaArgs := env[len(env)-1]
		Expect(javaArgs.Name).To(Equal("JAVA_ARGS_APPEND"))
		Expect(javaArgs.Value).To(ContainSubstring("-javaagent:/opt/agents/jolokia.jar=host=$(POD_NAME),config=/amq/extra/secrets/" + svcName + "-control-plane-bp/_jolokia.config"))
		Expect(javaArgs.Value).To(ContainSubstring("-javaagent:/opt/agents/prometheus.jar=$(POD_NAME):8888:"))
		Expect(javaArgs.Value).To(HaveSuffix(" -Duser.flag=true"), "the user's own flags come last")
	})

	Context("valid condition", func() {
		It("sets Valid=True for valid spec", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()

			ns := "default"
			svcName := "my-broker-service"

			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
				Status:     v1beta2.BrokerServiceStatus{},
			}

			cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(svc)...).
				WithStatusSubresource(svc)).
				Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updatedSvc := &v1beta2.BrokerService{}
			err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
			Expect(err).NotTo(HaveOccurred())

			validCondition := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil())
			Expect(validCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(validCondition.Reason).To(Equal(v1beta2.ValidConditionSuccessReason))
		})

		It("sets Valid=False for invalid resource name", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()

			ns := "default"
			invalidName := "broker/service"
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: invalidName, Namespace: ns},
				Status:     v1beta2.BrokerServiceStatus{},
			}

			cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(svc)...).
				WithStatusSubresource(svc)).
				Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: invalidName, Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updatedSvc := &v1beta2.BrokerService{}
			err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
			Expect(err).NotTo(HaveOccurred())

			validCondition := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil(), "Valid condition should be set for validation errors")
			Expect(validCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(validCondition.Reason).To(Equal(v1beta2.ValidConditionInvalidResourceName))
			Expect(validCondition.Message).NotTo(BeEmpty())

			deployedCondition := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCondition).To(BeNil(), "Deployed should not be set on first reconcile with validation error")
		})

		It("preserves Deployed=True on validation failure", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()

			ns := "default"
			invalidName := "broker/service"
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: invalidName, Namespace: ns},
				Status: v1beta2.BrokerServiceStatus{
					Conditions: []metav1.Condition{
						{
							Type:               v1beta2.DeployedConditionType,
							Status:             metav1.ConditionTrue,
							Reason:             v1beta2.ReadyConditionReason,
							Message:            "All pods ready",
							ObservedGeneration: 1,
						},
					},
				},
			}

			cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(svc)...).
				WithStatusSubresource(svc)).
				Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: invalidName, Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updatedSvc := &v1beta2.BrokerService{}
			err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
			Expect(err).NotTo(HaveOccurred())

			validCondition := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil())
			Expect(validCondition.Status).To(Equal(metav1.ConditionFalse))

			deployedCondition := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCondition).NotTo(BeNil())
			Expect(deployedCondition.Status).To(Equal(metav1.ConditionTrue), "should preserve Deployed=True from before validation failure")
			Expect(deployedCondition.Reason).To(Equal(v1beta2.ReadyConditionReason), "should preserve the original reason")
			Expect(deployedCondition.ObservedGeneration).To(Equal(int64(1)), "should preserve the old ObservedGeneration")
		})

		It("Valid condition persists across reconciles", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()

			ns := "default"
			svcName := "my-broker-service-persist"
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
				Status:     v1beta2.BrokerServiceStatus{},
			}

			cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(svc)...).
				WithStatusSubresource(svc)).
				Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svc.Name, Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updatedSvc := &v1beta2.BrokerService{}
			err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
			Expect(err).NotTo(HaveOccurred())
			validCondition1 := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition1).NotTo(BeNil())
			Expect(validCondition1.Status).To(Equal(metav1.ConditionTrue))

			_, err = r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
			Expect(err).NotTo(HaveOccurred())
			validCondition2 := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition2).NotTo(BeNil())
			Expect(validCondition2.Status).To(Equal(metav1.ConditionTrue))

			Expect(validCondition1.LastTransitionTime).To(Equal(validCondition2.LastTransitionTime))
		})
	})

	It("idempotent status after creation", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "test-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Status:     v1beta2.BrokerServiceStatus{},
		}

		cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(svc)...).
			WithStatusSubresource(svc)).
			Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		initialStatus := updatedSvc.Status.DeepCopy()
		Expect(meta.FindStatusCondition(initialStatus.Conditions, v1beta2.AppsProvisionedConditionType).Message).To(ContainSubstring("not found"))

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		firstStatus := updatedSvc.Status

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		secondStatus := updatedSvc.Status

		Expect(firstStatus.Conditions).To(Equal(secondStatus.Conditions))
		Expect(meta.FindStatusCondition(secondStatus.Conditions, v1beta2.ValidConditionType)).NotTo(BeNil())
		Expect(meta.FindStatusCondition(secondStatus.Conditions, v1beta2.DeployedConditionType)).NotTo(BeNil())
		Expect(meta.FindStatusCondition(secondStatus.Conditions, v1beta2.AppsProvisionedConditionType)).NotTo(BeNil())
		Expect(meta.FindStatusCondition(secondStatus.Conditions, v1beta2.ReadyConditionType)).NotTo(BeNil())
	})

	It("condition independence", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "test-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Status:     v1beta2.BrokerServiceStatus{},
		}

		cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(svc)...).
			WithStatusSubresource(svc)).
			Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		validCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
		Expect(validCond).NotTo(BeNil())
		Expect(validCond.Status).To(Equal(metav1.ConditionTrue))

		deployedCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).NotTo(BeNil())
		Expect(deployedCond.Status).To(Equal(metav1.ConditionFalse))

		appsCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)
		Expect(appsCond).NotTo(BeNil())
		Expect(appsCond.Status).To(Equal(metav1.ConditionFalse))

		readyCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ReadyConditionType)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
	})

	It("valid reports runtime errors, deployed untouched", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "test-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Status:     v1beta2.BrokerServiceStatus{},
		}

		interceptorFuncs := interceptor.Funcs{
			Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return fmt.Errorf("simulated API get Secret error")
				}
				return client.Get(ctx, key, obj, opts...)
			},
		}

		cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(svc)...).
			WithStatusSubresource(svc).
			WithInterceptorFuncs(interceptorFuncs)).
			Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).To(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		validCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
		Expect(validCond).NotTo(BeNil())
		Expect(validCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(validCond.Reason).To(Equal(v1beta2.ValidConditionResourceErrorReason))

		deployedCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).To(BeNil(), "Deployed should not be set on first reconcile with runtime error")
	})

	It("condition transitions on recovery", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "test-service"

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Status:     v1beta2.BrokerServiceStatus{},
		}

		cl := SetupBrokerAppIndexer(fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(svc)...).
			WithStatusSubresource(svc, &v1beta2.Broker{})).
			Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		validCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
		Expect(validCond).NotTo(BeNil())
		Expect(validCond.Status).To(Equal(metav1.ConditionTrue))

		deployedCond := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).NotTo(BeNil())
		Expect(deployedCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNotReadyReason))

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue},
			{Type: v1beta2.DeployedConditionType, Status: metav1.ConditionTrue},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		ss := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: BrokerCRName(svcName), Namespace: ns},
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							selectors.LabelAppKubernetesInstance: svcName,
							selectors.LabelBrokerService:         svcName,
						},
					},
				},
			},
		}
		err = cl.Create(context.TODO(), ss)
		Expect(err).NotTo(HaveOccurred())

		_, err = r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())

		validCond = meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.ValidConditionType)
		Expect(validCond).NotTo(BeNil())
		Expect(validCond.Status).To(Equal(metav1.ConditionTrue))

		deployedCond = meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.DeployedConditionType)
		Expect(deployedCond).NotTo(BeNil())
		Expect(deployedCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(deployedCond.Reason).To(Equal(v1beta2.ReadyConditionReason))
	})

	It("grants queryMBeans to app metrics role", Label(unitLabel), func() {
		reconciler := BrokerServiceInstanceReconcilerForTest()

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: "my-app", Namespace: "ns1"},
			Spec: v1beta2.BrokerAppSpec{
				Capabilities: []v1beta2.AppCapabilityType{{
					ProducerOf: []v1beta2.AddressRef{{Address: "my-address"}},
					ConsumerOf: []v1beta2.AddressRef{{Address: "my-address"}},
				}},
			},
		}
		WithBoundSpec(app)

		secret := &corev1.Secret{}
		tracker, trackerErr := reconciler.buildAddressTracker(app)
		Expect(trackerErr).NotTo(HaveOccurred())
		Expect(reconciler.processCapabilities(secret, app, tracker)).NotTo(HaveOccurred())

		var cfg brokerproperties.CapabilitiesJSON
		Expect(json.Unmarshal(secret.Data[AppIdentityPrefixed(app, "capabilities.json")], &cfg)).NotTo(HaveOccurred())

		appMetricsRole := metricsRole(AppIdentity(app))
		Expect(cfg.SecurityRoles["mops.mbeanserver.queryMBeans"][appMetricsRole].View).To(BeTrue(),
			"app metrics role needs the queryMBeans gate to enumerate its own mbeans")

		Expect(cfg.SecurityRoles["mops.queue.my-address"][appMetricsRole].View).To(BeTrue())
	})

	It("omits queryMBeans without queues", Label(unitLabel), func() {
		reconciler := BrokerServiceInstanceReconcilerForTest()

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: "quiet-app", Namespace: "ns1"},
			Spec:       v1beta2.BrokerAppSpec{},
		}
		WithBoundSpec(app)

		secret := &corev1.Secret{}
		tracker, trackerErr := reconciler.buildAddressTracker(app)
		Expect(trackerErr).NotTo(HaveOccurred())
		Expect(reconciler.processCapabilities(secret, app, tracker)).NotTo(HaveOccurred())

		var cfg brokerproperties.CapabilitiesJSON
		Expect(json.Unmarshal(secret.Data[AppIdentityPrefixed(app, "capabilities.json")], &cfg)).NotTo(HaveOccurred())

		_, hasQueryMBeans := cfg.SecurityRoles["mops.mbeanserver.queryMBeans"]
		Expect(hasQueryMBeans).To(BeFalse())
	})

	It("app identity entries are order independent", Label(unitLabel), func() {
		apps := []v1beta2.BrokerApp{
			newBrokerApp("ns2", "app-alpha"), newBrokerApp("ns1", "app-beta"), newBrokerApp("ns1", "app-alpha"),
		}
		reconciler := newServiceReconcilerForApps(apps)

		forward, err := reconciler.appIdentityEntries(apps)
		Expect(err).NotTo(HaveOccurred())

		reversed, err := reconciler.appIdentityEntries([]v1beta2.BrokerApp{apps[2], apps[0], apps[1]})
		Expect(err).NotTo(HaveOccurred())

		Expect(forward).To(Equal(reversed), "entries must not depend on list order")

		identities := make([]string, 0, len(forward))
		for _, e := range forward {
			identities = append(identities, e.Identity)
		}
		Expect(identities).To(Equal([]string{
			AppIdentity(&apps[2]), AppIdentity(&apps[1]), AppIdentity(&apps[0]),
		}))
	})

	It("app identity entries use the cert common name", Label(unitLabel), func() {
		reconciler := newServiceReconcilerWithCerts(
			appCert{namespace: "ns1", appName: "app-alpha", commonName: "app-alpha.ns1.svc"})

		entries, err := reconciler.appIdentityEntries([]v1beta2.BrokerApp{newBrokerApp("ns1", "app-alpha")})
		Expect(err).NotTo(HaveOccurred())

		Expect(entries).To(HaveLen(1))
		app := newBrokerApp("ns1", "app-alpha")
		Expect(entries[0].Identity).To(Equal(AppIdentity(&app)))
		Expect(entries[0].CNPattern).To(Equal(common.EscapeForRegex("app-alpha.ns1.svc")),
			"pattern must come from the cert CN, not the app name")
	})

	It("app identity entries escape the common name", Label(unitLabel), func() {
		reconciler := newServiceReconcilerWithCerts(
			appCert{namespace: "ns1", appName: "my-app", commonName: "my.app-1.ns1.svc"})

		entries, err := reconciler.appIdentityEntries([]v1beta2.BrokerApp{newBrokerApp("ns1", "my-app")})
		Expect(err).NotTo(HaveOccurred())

		Expect(entries).To(HaveLen(1))
		Expect(entries[0].CNPattern).To(Equal(`my\.app\-1\.ns1\.svc`))
	})

	It("app identity entries fail without app cert", Label(unitLabel), func() {
		reconciler := newServiceReconcilerWithCerts()

		_, err := reconciler.appIdentityEntries([]v1beta2.BrokerApp{newBrokerApp("ns1", "app-alpha")})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("app-alpha" + common.AppCertSecretSuffix))
	})

	It("app identity entries fail on unreadable app cert", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "app-alpha" + common.AppCertSecretSuffix,
				Namespace: "ns1",
			},
			Data: map[string][]byte{"tls.crt": []byte("not a certificate")},
		}).Build()

		reconciler := newServiceReconcilerWithClient(cl)

		_, err := reconciler.appIdentityEntries([]v1beta2.BrokerApp{newBrokerApp("ns1", "app-alpha")})
		Expect(err).To(HaveOccurred())
	})

	It("requeues when broker deployed but external configs empty", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		appName := "my-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns,
					Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				a := rawObj.(*v1beta2.BrokerApp)
				if a.Status.Service != nil {
					return []string{a.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.DeployedConditionType, Status: metav1.ConditionTrue, Reason: "AllPodsReady"},
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "ResourceReady"},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		result, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		Expect(result.RequeueAfter > 0).To(BeTrue(),
			"expected RequeueAfter when broker is Deployed but AppsProvisioned is not synced, got %v", result)

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(BeEmpty())

		appsProv := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)
		Expect(appsProv).NotTo(BeNil())
		Expect(appsProv.Status).To(Equal(metav1.ConditionFalse))
	})

	It("requeues when external config version stale", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		appName := "my-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns,
					Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				a := rawObj.(*v1beta2.BrokerApp)
				if a.Status.Service != nil {
					return []string{a.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		secretName := AppPropertiesSecretName(svcName)
		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.DeployedConditionType, Status: metav1.ConditionTrue, Reason: "AllPodsReady"},
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "ResourceReady"},
		}
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: "stale-version-that-wont-match"},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		result, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		Expect(result.RequeueAfter > 0).To(BeTrue(),
			"expected RequeueAfter when ExternalConfigs version is stale and broker is Deployed, got %v", result)

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).To(BeEmpty())
	})

	It("no requeue when external configs synced", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "my-service"
		appName := "my-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}
		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("bla")},
		}

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			Spec:       v1beta2.BrokerServiceSpec{Image: StringToPtr("placeholder")},
		}

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
			Spec:       v1beta2.BrokerAppSpec{},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns,
					Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
			WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				a := rawObj.(*v1beta2.BrokerApp)
				if a.Status.Service != nil {
					return []string{a.Status.Service.Key()}
				}
				return nil
			}).Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		secretName := AppPropertiesSecretName(svcName)
		secret := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)
		Expect(err).NotTo(HaveOccurred())

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)
		Expect(err).NotTo(HaveOccurred())

		brokerCR.Status.Conditions = []metav1.Condition{
			{Type: v1beta2.DeployedConditionType, Status: metav1.ConditionTrue, Reason: "AllPodsReady"},
			{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "ResourceReady"},
		}
		brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
			{Name: secretName, DataChecksum: brokerproperties.DataChecksum(secret.Data)},
		}
		err = cl.Status().Update(context.TODO(), brokerCR)
		Expect(err).NotTo(HaveOccurred())

		result, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Duration(0)), "should not requeue when ExternalConfigs is synced")

		updatedSvc := &v1beta2.BrokerService{}
		err = cl.Get(context.TODO(), req.NamespacedName, updatedSvc)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedSvc.Status.ProvisionedApps).NotTo(BeEmpty())

		appsProv := meta.FindStatusCondition(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)
		Expect(appsProv).NotTo(BeNil())
		Expect(appsProv.Status).To(Equal(metav1.ConditionTrue))
	})

	It("queue owners give an owned anycast queue to its app", Label(unitLabel), func() {
		owners := queueOwners([]v1beta2.BrokerApp{
			ownerApp("ns-a", "producer", v1beta2.AppCapabilityType{ProducerOf: []v1beta2.AddressRef{{Address: "ORDERS"}}}),
		}, logr.Discard())

		Expect(owners["ORDERS"]).To(Equal(templates.QueueOwner{OwnerNamespace: "ns-a", OwnerApp: "producer"}))
	})

	It("queue owners give a referenced anycast queue to the app it names", Label(unitLabel), func() {
		owners := queueOwners([]v1beta2.BrokerApp{
			ownerApp("ns-b", "consumer", v1beta2.AppCapabilityType{ConsumerOf: []v1beta2.AddressRef{
				{Address: "ORDERS", AppName: "producer", AppNamespace: "ns-a"},
				{Address: "LOCAL.REF", AppName: "sibling"},
			}}),
		}, logr.Discard())

		Expect(owners["ORDERS"]).To(Equal(templates.QueueOwner{OwnerNamespace: "ns-a", OwnerApp: "producer"}),
			"the referencing app does not own the queue it consumes from")
		Expect(owners["LOCAL.REF"]).To(Equal(templates.QueueOwner{OwnerNamespace: "ns-b", OwnerApp: "sibling"}),
			"a reference without a namespace names an app beside the referencing one")
	})

	It("queue owners give a subscription queue to the subscriber", Label(unitLabel), func() {
		owners := queueOwners([]v1beta2.BrokerApp{
			ownerApp("ns-b", "subscriber", v1beta2.AppCapabilityType{ConsumerOf: []v1beta2.AddressRef{
				{Address: "NEWS", AppName: "publisher", AppNamespace: "ns-a", Subscriptions: []string{"sub-client.news"}},
			}}),
		}, logr.Discard())

		Expect(owners["NEWS"+FQQNSeparator+"sub-client.news"]).To(Equal(templates.QueueOwner{OwnerNamespace: "ns-b", OwnerApp: "subscriber"}))
		Expect(owners).NotTo(HaveKey("NEWS"), "a multicast address is not a queue")
	})

	It("queue owners keep the first claim whatever the order", Label(unitLabel), func() {
		first := ownerApp("ns-a", "first", v1beta2.AppCapabilityType{ProducerOf: []v1beta2.AddressRef{{Address: "SHARED"}}})
		second := ownerApp("ns-b", "second", v1beta2.AppCapabilityType{ProducerOf: []v1beta2.AddressRef{{Address: "SHARED"}}})

		Expect(queueOwners([]v1beta2.BrokerApp{second, first}, logr.Discard())).To(Equal(queueOwners([]v1beta2.BrokerApp{first, second}, logr.Discard())))
		Expect(queueOwners([]v1beta2.BrokerApp{second, first}, logr.Discard())["SHARED"].OwnerApp).To(Equal("first"))
	})

	It("creates resources without owner references", Label(unitLabel), func() {
		scheme := NewServiceUnitTestScheme()

		ns := "default"
		svcName := "no-owner-svc"
		appName := "no-owner-app"

		common.SetOperatorCASecretName("op_ca")
		DeferCleanup(common.UnsetOperatorCASecretName)

		common.SetOperatorNameSpace(ns)
		DeferCleanup(common.UnsetOperatorNameSpace)

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}

		oc := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns},
			Data:       map[string][]byte{"ca.pem": []byte("test")},
		}

		svc := &v1beta2.BrokerService{
			ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-svc")},
		}

		app := &v1beta2.BrokerApp{
			ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("uid-app")},
			Spec: v1beta2.BrokerAppSpec{
				Addresses:    []v1beta2.AddressType{{Address: "orders"}},
				Capabilities: []v1beta2.AppCapabilityType{{ProducerOf: []v1beta2.AddressRef{{Address: "orders"}}}},
			},
			Status: v1beta2.BrokerAppStatus{
				Service: &v1beta2.BrokerServiceBindingStatus{
					Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
				},
			},
		}
		WithBoundSpec(app)

		builder := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(WithCerts(namespace, oc, svc, app)...).
			WithStatusSubresource(svc, app, &v1beta2.Broker{})
		builder.WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
			a := rawObj.(*v1beta2.BrokerApp)
			if a.Status.Service != nil {
				return []string{a.Status.Service.Key()}
			}
			return nil
		})
		cl := builder.Build()

		r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())

		appSecret := &corev1.Secret{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: AppPropertiesSecretName(svcName), Namespace: ns}, appSecret)
		Expect(err).NotTo(HaveOccurred())
		Expect(appSecret.GetOwnerReferences()).To(BeEmpty(),
			"app properties secret should have no owner references")

		brokerCR := &v1beta2.Broker{}
		err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(svcName), Namespace: ns}, brokerCR)
		Expect(err).NotTo(HaveOccurred())
		Expect(brokerCR.GetOwnerReferences()).To(BeEmpty(),
			"broker CR should have no owner references")

	})

	Context("CEL Expression Validation", func() {
		var (
			ns      string
			svcName string
		)

		BeforeEach(func() {
			ns = "default"
			svcName = "cel-test-service"

			common.SetOperatorCASecretName("op_ca")
			DeferCleanup(common.UnsetOperatorCASecretName)

			common.SetOperatorNameSpace(ns)
			DeferCleanup(common.UnsetOperatorNameSpace)
		})

		reconcileService := func(svc *v1beta2.BrokerService) *v1beta2.BrokerService {
			scheme := NewServiceUnitTestScheme()
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(WithCerts(
					&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
					svc,
				)...).
				WithStatusSubresource(svc)
			builder.WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
				a := rawObj.(*v1beta2.BrokerApp)
				if a.Status.Service != nil {
					return []string{a.Status.Service.Key()}
				}
				return nil
			})
			cl := builder.Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.BrokerService{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updated)).To(Succeed())
			return updated
		}

		It("sets Valid=False when appSelectorExpression has syntax error", func() {
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-cel-1")},
				Spec: v1beta2.BrokerServiceSpec{
					AppSelectorExpression: `app.metadata.namespace ==`,
				},
			}

			updated := reconcileService(svc)

			validCondition := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil())
			Expect(validCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(validCondition.Reason).To(Equal(v1beta2.ValidConditionSpecSelectorError))
			Expect(validCondition.Message).To(ContainSubstring("invalid appSelectorExpression"))
			Expect(validCondition.Message).To(ContainSubstring("failed to compile CEL expression"))
		})

		It("sets Valid=False when appSelectorExpression returns non-boolean", func() {
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-cel-2")},
				Spec: v1beta2.BrokerServiceSpec{
					AppSelectorExpression: `app.metadata.namespace`,
				},
			}

			updated := reconcileService(svc)

			validCondition := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil())
			Expect(validCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(validCondition.Reason).To(Equal(v1beta2.ValidConditionSpecSelectorError))
			Expect(validCondition.Message).To(ContainSubstring("invalid appSelectorExpression"))
			Expect(validCondition.Message).To(ContainSubstring("must return boolean"))
		})

		It("sets Valid=True when appSelectorExpression is valid", func() {
			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-cel-3")},
				Spec: v1beta2.BrokerServiceSpec{
					AppSelectorExpression: `app.metadata.namespace.startsWith("team-")`,
				},
			}

			updated := reconcileService(svc)

			validCondition := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCondition).NotTo(BeNil())
			Expect(validCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(validCondition.Reason).To(Equal(v1beta2.ValidConditionSuccessReason))
		})
	})

	Context("app generation bump without config change", func() {

		It("annotation generation bump does not change the data checksum", Label(unitLabel), func() {
			ns := "default"
			svcName := "gen-bump-svc"
			appName := "gen-bump-app"

			common.SetOperatorCASecretName("op_ca")
			DeferCleanup(common.UnsetOperatorCASecretName)
			common.SetOperatorNameSpace(ns)
			DeferCleanup(common.UnsetOperatorNameSpace)

			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-svc")},
			}
			app := &v1beta2.BrokerApp{
				ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("uid-app"), Generation: 1},
				Spec: v1beta2.BrokerAppSpec{
					Addresses:    []v1beta2.AddressType{{Address: "orders"}},
					Capabilities: []v1beta2.AppCapabilityType{{ProducerOf: []v1beta2.AddressRef{{Address: "orders"}}}},
				},
				Status: v1beta2.BrokerAppStatus{
					Service: &v1beta2.BrokerServiceBindingStatus{
						Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
					},
				},
			}
			WithBoundSpec(app)

			scheme := NewServiceUnitTestScheme()
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(WithCerts(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns}, Data: map[string][]byte{"ca.pem": []byte("test")}},
					svc, app)...).
				WithStatusSubresource(svc, app, &v1beta2.Broker{})
			builder = SetupBrokerAppIndexer(builder)
			cl := builder.Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

			By("first reconcile provisions the app at generation 1")
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			secretName := AppPropertiesSecretName(svcName)
			secret := &corev1.Secret{}
			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)).To(Succeed())

			initialChecksum := brokerproperties.DataChecksum(secret.Data)
			Expect(secret.Annotations[common.ProvisionedAppsAnnotation]).To(ContainSubstring("@1"),
				"annotation should contain generation 1")

			By("bumping the app bound generation without changing the spec content")
			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: appName, Namespace: ns}, app)).To(Succeed())
			app.Generation = 2
			app.Status.BoundSpec.Generation = 2
			Expect(cl.Status().Update(context.TODO(), app)).To(Succeed())

			By("second reconcile with bumped generation")
			_, err = r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)).To(Succeed())

			Expect(secret.Annotations[common.ProvisionedAppsAnnotation]).To(ContainSubstring("@2"),
				"annotation should advance to generation 2")
			Expect(brokerproperties.DataChecksum(secret.Data)).To(Equal(initialChecksum),
				"data checksum should be unchanged — the annotation bump does not affect "+
					"resolveAppsProvisioned because it compares data checksums, not ResourceVersion")
		})

		It("external metadata change on the app-bp secret breaks AppsProvisioned", Label(unitLabel), func() {
			ns := "default"
			svcName := "meta-bump-svc"
			appName := "meta-bump-app"

			common.SetOperatorCASecretName("op_ca")
			DeferCleanup(common.UnsetOperatorCASecretName)
			common.SetOperatorNameSpace(ns)
			DeferCleanup(common.UnsetOperatorNameSpace)

			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns, UID: types.UID("uid-svc")},
			}
			app := &v1beta2.BrokerApp{
				ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns, UID: types.UID("uid-app"), Generation: 1},
				Spec: v1beta2.BrokerAppSpec{
					Addresses:    []v1beta2.AddressType{{Address: "orders"}},
					Capabilities: []v1beta2.AppCapabilityType{{ProducerOf: []v1beta2.AddressRef{{Address: "orders"}}}},
				},
				Status: v1beta2.BrokerAppStatus{
					Service: &v1beta2.BrokerServiceBindingStatus{
						Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
					},
				},
			}
			WithBoundSpec(app)

			scheme := NewServiceUnitTestScheme()
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(WithCerts(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns}, Data: map[string][]byte{"ca.pem": []byte("test")}},
					svc, app)...).
				WithStatusSubresource(svc, app, &v1beta2.Broker{})
			builder = SetupBrokerAppIndexer(builder)
			cl := builder.Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}}

			By("reconcile and reach provisioned state")
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			secretName := AppPropertiesSecretName(svcName)
			secret := &corev1.Secret{}
			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)).To(Succeed())
			appliedChecksum := brokerproperties.DataChecksum(secret.Data)

			brokerCR := &v1beta2.Broker{}
			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(req.Name), Namespace: req.Namespace}, brokerCR)).To(Succeed())
			brokerCR.Status.Conditions = []metav1.Condition{
				{Type: v1beta2.ReadyConditionType, Status: metav1.ConditionTrue, Reason: "Ready"},
			}
			brokerCR.Status.ExternalConfigs = []v1beta2.BrokerExternalConfigStatus{
				{Name: secretName, DataChecksum: appliedChecksum},
			}
			Expect(cl.Status().Update(context.TODO(), brokerCR)).To(Succeed())

			_, err = r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			updatedSvc := &v1beta2.BrokerService{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedSvc)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)).To(BeTrue(),
				"precondition: AppsProvisioned should be True")

			By("external actor adds a label to the secret — bumps ResourceVersion without changing data")
			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)).To(Succeed())
			labels := secret.GetLabels()
			if labels == nil {
				labels = make(map[string]string)
			}
			labels["external-controller"] = "touched"
			secret.SetLabels(labels)
			Expect(cl.Update(context.TODO(), secret)).To(Succeed())

			Expect(cl.Get(context.TODO(), types.NamespacedName{Name: secretName, Namespace: ns}, secret)).To(Succeed())
			Expect(secret.ResourceVersion).NotTo(Equal(appliedChecksum),
				"ResourceVersion should have changed from the label update")
			Expect(brokerproperties.DataChecksum(secret.Data)).To(Equal(appliedChecksum),
				"data checksum should be unchanged — only metadata was modified")

			By("reconcile after external metadata change")
			_, err = r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())

			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedSvc)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(updatedSvc.Status.Conditions, v1beta2.AppsProvisionedConditionType)).To(BeTrue(),
				"AppsProvisioned should stay True after a metadata-only change because "+
					"resolveAppsProvisioned compares data checksums, not ResourceVersion")
		})
	})

	Context("data-plane service ports", func() {

		It("headless service carries app acceptor ports", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()
			ns := "default"
			svcName := "orders"
			appName := "shop"

			common.SetOperatorCASecretName("op_ca")
			DeferCleanup(common.UnsetOperatorCASecretName)
			common.SetOperatorNameSpace(ns)
			DeferCleanup(common.UnsetOperatorNameSpace)

			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			}
			app := &v1beta2.BrokerApp{
				ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns},
				Status: v1beta2.BrokerAppStatus{
					Service: &v1beta2.BrokerServiceBindingStatus{
						Name: svcName, Namespace: ns, Secret: "binding-secret", AssignedPort: 61616,
					},
				},
			}
			WithBoundSpec(app)

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(
					&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns}, Data: map[string][]byte{"ca.pem": []byte("ca")}},
					svc, app,
				)...).
				WithStatusSubresource(svc, &v1beta2.Broker{}, &v1beta2.BrokerApp{}).
				WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
					a := rawObj.(*v1beta2.BrokerApp)
					if a.Status.Service != nil {
						return []string{a.Status.Service.Key()}
					}
					return nil
				}).Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
			_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())

			k8sSvc := &corev1.Service{}
			err = cl.Get(context.TODO(), types.NamespacedName{Name: svcName, Namespace: ns}, k8sSvc)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sSvc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone), "data-plane service should be headless")
			Expect(k8sSvc.Spec.Ports).To(HaveLen(1), "should have one port for the bound app")
			Expect(k8sSvc.Spec.Ports[0].Port).To(Equal(int32(61616)))
			Expect(k8sSvc.Spec.Ports[0].Name).To(Equal("tcp-61616"))
			Expect(k8sSvc.Labels).NotTo(HaveKey(selectors.LabelAppKubernetesName),
				"headless service must not carry app.kubernetes.io/name")
		})
	})

	Context("broker CR naming and labelling", func() {

		It("creates broker CR with -0 suffix and service label", Label(unitLabel), func() {
			scheme := NewServiceUnitTestScheme()
			ns := "default"
			svcName := "orders"

			common.SetOperatorCASecretName("op_ca")
			DeferCleanup(common.UnsetOperatorCASecretName)
			common.SetOperatorNameSpace(ns)
			DeferCleanup(common.UnsetOperatorNameSpace)

			svc := &v1beta2.BrokerService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: ns},
			}

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(WithCerts(
					&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "op_ca", Namespace: ns}, Data: map[string][]byte{"ca.pem": []byte("ca")}},
					svc,
				)...).
				WithStatusSubresource(svc, &v1beta2.Broker{}).
				WithIndex(&v1beta2.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
					app := rawObj.(*v1beta2.BrokerApp)
					if app.Status.Service != nil {
						return []string{app.Status.Service.Key()}
					}
					return nil
				}).Build()

			r := NewBrokerServiceReconciler(cl, scheme, nil, logr.New(log.NullLogSink{}))
			_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: types.NamespacedName{Name: svcName, Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())

			brokerCR := &v1beta2.Broker{}
			err = cl.Get(context.TODO(), types.NamespacedName{Name: BrokerCRName(svcName), Namespace: ns}, brokerCR)
			Expect(err).NotTo(HaveOccurred(), "broker CR should be named <service>-0")

			Expect(brokerCR.Labels).To(HaveKeyWithValue(selectors.LabelBrokerService, svcName),
				"broker CR should have label pointing back to the BrokerService")
		})
	})
})

// controlPlaneData returns the control-plane config a service renders for its broker
func controlPlaneData(cl client.Client, name, ns string) map[string][]byte {
	secret := &corev1.Secret{}
	Expect(cl.Get(context.TODO(), types.NamespacedName{Name: name + "-control-plane-bp", Namespace: ns}, secret)).To(Succeed())
	return secret.Data
}
