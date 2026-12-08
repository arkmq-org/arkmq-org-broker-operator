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
	"fmt"
	"os"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	broker "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
)

var _ = Describe("broker-service address sharing scenarios", Label("bsvc"), func() {

	BeforeEach(func() {
		BeforeEachSpec()

		if verbose {
			fmt.Println("Time with MicroSeconds: ", time.Now().Format("2006-01-02 15:04:05.000000"), " test:", CurrentSpecReport())
		}

		if os.Getenv("USE_EXISTING_CLUSTER") == "true" {
			if !CertManagerInstalled() {
				Expect(InstallCertManager()).To(Succeed())
			}

			rootIssuer = InstallClusteredIssuer(rootIssuerName, nil)

			rootCert = InstallCert(rootCertName, rootCertNamespce, func(candidate *cmv1.Certificate) {
				candidate.Spec.IsCA = true
				candidate.Spec.CommonName = "artemis.root.ca"
				candidate.Spec.SecretName = rootCertSecretName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: rootIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			caIssuer = InstallClusteredIssuer(caIssuerName, func(candidate *cmv1.ClusterIssuer) {
				candidate.Spec.SelfSigned = nil
				candidate.Spec.CA = &cmv1.CAIssuer{
					SecretName: rootCertSecretName,
				}
			})
			InstallCaBundle(common.DefaultOperatorCASecretName, rootCertSecretName, caPemTrustStoreName)

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
		}
	})

	AfterEach(func() {
		AfterEachSpec()
	})

	Context("Phase 2: Same-Namespace Sharing", func() {

		It("Scenario 1: should allow apps in same namespace to share via addressRef", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "address-sharing",
					},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			createdService := &broker.BrokerService{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			ownerAppName := NextSpecResourceName()
			By("creating owner app that declares and uses 'orders' address")
			ownerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Addresses: []broker.AddressType{{Address: "orders", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", defaultNamespace)}},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{
								{Address: "orders"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&ownerApp)
			Expect(k8sClient.Create(ctx, &ownerApp)).Should(Succeed())

			consumerAppName := NextSpecResourceName()
			By("creating consumer app that references 'orders' from owner")
			consumerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      consumerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{
									Address:      "orders",
									AppNamespace: defaultNamespace,
									AppName:      ownerAppName,
								},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&consumerApp)
			Expect(k8sClient.Create(ctx, &consumerApp)).Should(Succeed())

			By("verifying both apps are provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				if verbose {
					fmt.Printf("Service ProvisionedApps: %v\n", createdService.Status.ProvisionedApps)
				}
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(2))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(ownerAppName)))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(consumerAppName)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &consumerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &ownerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			CleanupAppCerts(consumerAppName, defaultNamespace)
			CleanupAppCerts(ownerAppName, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})

		It("Scenario 5: should allow app to declare addresses without capabilities, lifecycle", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "address-sharing",
					},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			registryAppName := NextSpecResourceName()
			By("creating address registry app (no capabilities, just declares addresses)")
			registryApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      registryAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Addresses: []broker.AddressType{
						{Address: "events", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", defaultNamespace)},
						{Address: "commands", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", defaultNamespace)},
						{Address: "queries", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", defaultNamespace)},
					},
					// No capabilities - just owns the addresses
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			}
			InstallAppCert(&registryApp)
			Expect(k8sClient.Create(ctx, &registryApp)).Should(Succeed())

			consumerAppName := NextSpecResourceName()
			By("creating consumer app that references 'events' from registry")
			consumerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      consumerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{
									Address:      "events",
									AppNamespace: defaultNamespace,
									AppName:      registryAppName,
								},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&consumerApp)
			Expect(k8sClient.Create(ctx, &consumerApp)).Should(Succeed())

			createdService := &broker.BrokerService{}
			By("verifying both apps are provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				if verbose {
					fmt.Printf("Service ProvisionedApps: %v\n", createdService.Status.ProvisionedApps)
				}
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(2))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(registryAppName)))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(consumerAppName)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &consumerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &registryApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			CleanupAppCerts(consumerAppName, defaultNamespace)
			CleanupAppCerts(registryAppName, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})

	})

	Context("Phase 3: Clash Detection", func() {

		It("Scenario 4: should reject second app that declares same direct address", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "address-sharing",
					},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			app1Name := NextSpecResourceName()
			By("creating app1 that declares 'orders' directly")
			app1 := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      app1Name,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{
								{Address: "orders"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&app1)
			Expect(k8sClient.Create(ctx, &app1)).Should(Succeed())

			createdService := &broker.BrokerService{}
			By("verifying app1 is provisioned (first wins)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				if verbose {
					fmt.Printf("Service Status: %v\n", createdService.Status)
				}
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(1))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(app1Name)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			app2Name := NextSpecResourceName()
			By("creating app2 that also declares 'orders' directly (clash!)")
			app2 := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      app2Name,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-sharing",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{Address: "orders"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&app2)
			Expect(k8sClient.Create(ctx, &app2)).Should(Succeed())

			createdApp2 := &broker.BrokerApp{}
			By("verifying app2 is Valid but cannot be Deployed due to address clash")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: app2Name, Namespace: defaultNamespace}, createdApp2)).Should(Succeed())
				if verbose {
					fmt.Printf("App2 conditions: %v\n", createdApp2.Status.Conditions)
				}

				// Spec is well-formed, so Valid=True
				validCondition := meta.FindStatusCondition(createdApp2.Status.Conditions, broker.ValidConditionType)
				g.Expect(validCondition).ShouldNot(BeNil())
				g.Expect(validCondition.Status).Should(Equal(metav1.ConditionTrue))

				// But cannot be deployed due to address clash
				deployedCondition := meta.FindStatusCondition(createdApp2.Status.Conditions, broker.DeployedConditionType)
				g.Expect(deployedCondition).ShouldNot(BeNil())
				g.Expect(deployedCondition.Status).Should(Equal(metav1.ConditionFalse))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("already declared"))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("orders"))
				g.Expect(deployedCondition.Message).Should(ContainSubstring(app1Name))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("verifying app2 does not bind to service")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: app2Name, Namespace: defaultNamespace}, createdApp2)).Should(Succeed())
				g.Expect(createdApp2.Status.Service).Should(BeNil())
			}, duration, interval).Should(Succeed())

			By("verifying only app1 is in ProvisionedApps")
			g := NewWithT(GinkgoT())
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
			g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(1))
			g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(app1Name)))

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &app2)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &app1)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			CleanupAppCerts(app2Name, defaultNamespace)
			CleanupAppCerts(app1Name, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})
	})

	Context("Phase 4: Cross-Namespace Support", func() {

		It("Scenario 2: should allow cross-namespace sharing when CEL permits both namespaces", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			By("ensuring other namespace exists")
			otherNs := corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: otherNamespace,
				},
			}
			err := k8sClient.Create(ctx, &otherNs)
			if err != nil && !errors.IsAlreadyExists(err) {
				Fail(fmt.Sprintf("Failed to create other namespace: %v", err))
			}

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService with CEL allowing both namespaces")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "cross-namespace",
					},
				},
				Spec: broker.BrokerServiceSpec{
					AppSelectorExpression: fmt.Sprintf(`app.metadata.namespace in ["%s", "%s"]`, defaultNamespace, otherNamespace),
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			ownerAppName := NextSpecResourceName()
			ownerCertName := ownerAppName + "-cert"
			By("installing owner app cert in default namespace")
			InstallCert(ownerCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = ownerCertName
				candidate.Spec.CommonName = ownerAppName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating owner app in default namespace")
			ownerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "cross-namespace",
						},
					},
					Addresses: []broker.AddressType{{Address: "shared-events", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", otherNamespace)}},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{
								{Address: "shared-events"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&ownerApp)
			Expect(k8sClient.Create(ctx, &ownerApp)).Should(Succeed())

			consumerAppName := NextSpecResourceName()
			consumerCertName := consumerAppName + "-cert"
			By("installing consumer app cert in other namespace")
			InstallCert(consumerCertName, otherNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = consumerCertName
				candidate.Spec.CommonName = consumerAppName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating consumer app in other namespace that references owner")
			consumerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      consumerAppName,
					Namespace: otherNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "cross-namespace",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{
									Address:      "shared-events",
									AppNamespace: defaultNamespace,
									AppName:      ownerAppName,
								},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&consumerApp)
			Expect(k8sClient.Create(ctx, &consumerApp)).Should(Succeed())

			createdService := &broker.BrokerService{}
			By("verifying both apps are provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				if verbose {
					fmt.Printf("Service ProvisionedApps: %v\n", createdService.Status.ProvisionedApps)
				}
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(2))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(ownerAppName)))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(consumerAppName)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &consumerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &ownerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			UninstallCert(consumerAppName+common.AppCertSecretSuffix, otherNamespace)
			UninstallCert(consumerCertName, otherNamespace)
			UninstallCert(ownerAppName+common.AppCertSecretSuffix, defaultNamespace)
			UninstallCert(ownerCertName, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})
	})

	Context("Phase 6: Address Sharing Validation", func() {

		It("Scenario 11: should allow app with shared addresses via CEL selectors", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "shared-only",
					},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			ownerAppName := NextSpecResourceName()

			By("creating owner app with shared address (CEL selector)")
			ownerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "shared-only",
						},
					},
					Addresses: []broker.AddressType{{Address: "public-api", ConsumerOfAppSelector: fmt.Sprintf("app.metadata.namespace == '%s'", defaultNamespace)}},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{
								{Address: "public-api"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&ownerApp)
			Expect(k8sClient.Create(ctx, &ownerApp)).Should(Succeed())

			consumerAppName := NextSpecResourceName()

			By("creating consumer app that references shared address owner")
			consumerApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      consumerAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "shared-only",
						},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{
									Address:      "public-api",
									AppNamespace: defaultNamespace,
									AppName:      ownerAppName,
								},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&consumerApp)
			Expect(k8sClient.Create(ctx, &consumerApp)).Should(Succeed())

			createdService := &broker.BrokerService{}
			By("verifying both apps are provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				if verbose {
					fmt.Printf("Service ProvisionedApps: %v\n", createdService.Status.ProvisionedApps)
				}
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(2))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(ownerAppName)))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(consumerAppName)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &consumerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &ownerApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			CleanupAppCerts(consumerAppName, defaultNamespace)
			CleanupAppCerts(ownerAppName, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})

		It("should reject address clashes between shared and between private and shared addresses", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			ctx := context.Background()
			serviceName := NextSpecResourceName()

			sharedOperandCertName := serviceName + "-" + common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = serviceName
				candidate.Spec.DNSNames = []string{serviceName, fmt.Sprintf("%s.%s", serviceName, defaultNamespace), fmt.Sprintf("%s.%s.svc.%s", serviceName, defaultNamespace, common.GetClusterDomain()), common.ClusterDNSWildCard(serviceName, defaultNamespace)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			prometheusCertName := common.DefaultPrometheusCertSecretName
			By("installing prometheus cert")
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			service := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels: map[string]string{
						"test": "address-clash",
					},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &service)).Should(Succeed())

			app1Name := NextSpecResourceName()

			By("creating app1 with private address 'data' and shared address 'api'")
			app1 := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      app1Name,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-clash",
						},
					},
					Addresses: []broker.AddressType{
						{Address: "data"},
						{Address: "api", ConsumerOfAppSelector: "true"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{
								{Address: "data"},
								{Address: "api"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&app1)
			Expect(k8sClient.Create(ctx, &app1)).Should(Succeed())

			createdService := &broker.BrokerService{}
			By("verifying app1 is provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, createdService)).Should(Succeed())
				g.Expect(createdService.Status.ProvisionedApps).Should(HaveLen(1))
				g.Expect(createdService.Status.ProvisionedApps).Should(ContainElement(ContainSubstring(app1Name)))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			clashAppName := NextSpecResourceName()

			By("creating clash app that declares 'data' as shared (private vs shared clash)")
			clashApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      clashAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-clash",
						},
					},
					Addresses: []broker.AddressType{{Address: "data", ConsumerOfAppSelector: "true"}},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{Address: "data"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&clashApp)
			Expect(k8sClient.Create(ctx, &clashApp)).Should(Succeed())

			createdClashApp := &broker.BrokerApp{}
			By("verifying clash app is rejected due to private vs shared address clash")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clashAppName, Namespace: defaultNamespace}, createdClashApp)).Should(Succeed())
				if verbose {
					fmt.Printf("clash app conditions: %v\n", createdClashApp.Status.Conditions)
				}

				validCondition := meta.FindStatusCondition(createdClashApp.Status.Conditions, broker.ValidConditionType)
				g.Expect(validCondition).ShouldNot(BeNil())
				g.Expect(validCondition.Status).Should(Equal(metav1.ConditionTrue))

				deployedCondition := meta.FindStatusCondition(createdClashApp.Status.Conditions, broker.DeployedConditionType)
				g.Expect(deployedCondition).ShouldNot(BeNil())
				g.Expect(deployedCondition.Status).Should(Equal(metav1.ConditionFalse))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("already declared"))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("data"))
				g.Expect(createdClashApp.Status.Service).Should(BeNil())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("deleting clash app")
			Expect(k8sClient.Delete(ctx, &clashApp)).Should(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: clashAppName, Namespace: defaultNamespace}, &broker.BrokerApp{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			sharedClashAppName := NextSpecResourceName()

			By("creating app that also declares 'api' as shared address (shared vs shared clash)")
			sharedClashApp := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      sharedClashAppName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"test": "address-clash",
						},
					},
					Addresses: []broker.AddressType{{Address: "api", ConsumerOfAppSelector: "true"}},
					Capabilities: []broker.AppCapabilityType{
						{
							ConsumerOf: []broker.AddressRef{
								{Address: "api"},
							},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			}
			InstallAppCert(&sharedClashApp)
			Expect(k8sClient.Create(ctx, &sharedClashApp)).Should(Succeed())

			createdSharedClashApp := &broker.BrokerApp{}
			By("verifying shared clash app is rejected due to shared vs shared address clash")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sharedClashAppName, Namespace: defaultNamespace}, createdSharedClashApp)).Should(Succeed())
				if verbose {
					fmt.Printf("shared clash app conditions: %v\n", createdSharedClashApp.Status.Conditions)
				}

				validCondition := meta.FindStatusCondition(createdSharedClashApp.Status.Conditions, broker.ValidConditionType)
				g.Expect(validCondition).ShouldNot(BeNil())
				g.Expect(validCondition.Status).Should(Equal(metav1.ConditionTrue))

				deployedCondition := meta.FindStatusCondition(createdSharedClashApp.Status.Conditions, broker.DeployedConditionType)
				g.Expect(deployedCondition).ShouldNot(BeNil())
				g.Expect(deployedCondition.Status).Should(Equal(metav1.ConditionFalse))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("already declared"))
				g.Expect(deployedCondition.Message).Should(ContainSubstring("api"))
				g.Expect(createdSharedClashApp.Status.Service).Should(BeNil())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, &sharedClashApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &app1)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &service)).Should(Succeed())
			// let drain complete before cert cleanup
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}, &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())
			CleanupAppCerts(sharedClashAppName, defaultNamespace)
			CleanupAppCerts(clashAppName, defaultNamespace)
			CleanupAppCerts(app1Name, defaultNamespace)
			CleanupServiceCerts(serviceName, defaultNamespace)
		})
	})
})
