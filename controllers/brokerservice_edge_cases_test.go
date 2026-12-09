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
	"strings"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	broker "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/brokerproperties"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
)

var _ = Describe("broker-service edge cases and concurrent operations", Label("verySlow", "bsvc"), func() {

	BeforeEach(func() {
		BeforeEachSpec()

		if verbose {
			fmt.Println("Time with MicroSeconds: ", time.Now().Format("2006-01-02 15:04:05.000000"), " test:", CurrentSpecReport())
		}
	})

	AfterEach(func() {
		AfterEachSpec()
	})

	Context("concurrent app creation", func() {

		It("should handle rapid app creation and deletion", func() {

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"rapid": "test"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating multiple apps rapidly")
			numApps := 3
			apps := make([]*broker.BrokerApp, numApps)
			appCerts := make([]string, numApps)

			for i := 0; i < numApps; i++ {
				appName := fmt.Sprintf("rapid-app-%d", i)
				apps[i] = &broker.BrokerApp{
					TypeMeta: metav1.TypeMeta{
						Kind:       "BrokerApp",
						APIVersion: broker.GroupVersion.Identifier(),
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      appName,
						Namespace: defaultNamespace,
					},
					Spec: broker.BrokerAppSpec{
						ServiceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"rapid": "test"},
						},
						Capabilities: []broker.AppCapabilityType{
							{
								ProducerOf: []broker.AddressRef{{Address: fmt.Sprintf("RAPID.Q%d", i)}},
								ConsumerOf: []broker.AddressRef{{Address: fmt.Sprintf("RAPID.Q%d", i)}},
							},
						},
					},
				}

				appCerts[i] = appName + common.AppCertSecretSuffix
				InstallCert(appCerts[i], defaultNamespace, func(candidate *cmv1.Certificate) {
					candidate.Spec.SecretName = appCerts[i]
					candidate.Spec.CommonName = appName
					candidate.Spec.Subject.Organizations = nil
					candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
					candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
						Name: caIssuer.Name,
						Kind: "ClusterIssuer",
					}
				})

				Expect(k8sClient.Create(ctx, apps[i])).Should(Succeed())
			}

			By("verifying all apps eventually become ready")
			for i := 0; i < numApps; i++ {
				appKey := types.NamespacedName{Name: apps[i].Name, Namespace: defaultNamespace}
				createdApp := &broker.BrokerApp{}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
					g.Expect(meta.IsStatusConditionTrue(createdApp.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
				}, existingClusterTimeout, existingClusterInterval).Should(Succeed())
			}

			By("verifying all apps are provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					fmt.Printf("ProvisionedApps count: %d\n", len(createdCrd.Status.ProvisionedApps))
				}
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(numApps))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup - deleting all apps")
			for i := 0; i < numApps; i++ {
				Expect(k8sClient.Delete(ctx, apps[i])).Should(Succeed())
			}

			By("verifying all apps are removed from ProvisionedApps")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					fmt.Printf("ProvisionedApps after cleanup: %v\n", createdCrd.Status.ProvisionedApps)
				}
				g.Expect(createdCrd.Status.ProvisionedApps).Should(BeEmpty())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("final cleanup")
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			By("wait for deletion to ensure finalizer is gone before cert cleanup")
			Eventually(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))).Should(BeTrue(),
					"service deletion completed, finalizer removed")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			for i := 0; i < numApps; i++ {
				UninstallCert(appCerts[i], defaultNamespace)
			}
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})

	Context("provisioned apps convergence after drain", func() {

		It("should clear ProvisionedApps after app with owned addresses is deleted and drained", func() {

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

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"drain-convergence": "test"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating app with owned addresses (triggers drain finalizer)")
			appName := NextSpecResourceName()
			app := &broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      appName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"drain-convergence": "test"},
					},
					Addresses: []broker.AddressType{
						{Address: "drain-test-queue"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "drain-test-queue"}},
							ConsumerOf: []broker.AddressRef{{Address: "drain-test-queue"}},
						},
					},
				},
			}
			appCertName := appName + common.AppCertSecretSuffix
			InstallCert(appCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = appCertName
				candidate.Spec.CommonName = appName
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app)).Should(Succeed())

			By("waiting for app to be provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(1))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("deleting app — drain finalizer should process and ProvisionedApps should converge to 0")
			Expect(k8sClient.Delete(ctx, app)).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					fmt.Printf("DRAIN CONVERGENCE ProvisionedApps=%v PendingEmpty=%v\n",
						createdCrd.Status.ProvisionedApps, createdCrd.Status.PendingEmpty)
				}
				g.Expect(createdCrd.Status.ProvisionedApps).Should(BeEmpty(),
					"ProvisionedApps should be empty after app deletion and drain completion")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			UninstallCert(appCertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})

		It("should converge AppsProvisioned with two apps with owned addresses", func() {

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

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"two-app-converge": "test"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating app1 with address 'orders'")
			app1Name := NextSpecResourceName()
			app1 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"two-app-converge": "test"},
					},
					Addresses: []broker.AddressType{{Address: "orders"}},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "orders"}},
						},
					},
				},
			}
			app1CertName := app1Name + common.AppCertSecretSuffix
			InstallCert(app1CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app1CertName
				candidate.Spec.CommonName = app1Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app1)).Should(Succeed())

			By("creating app2 with address 'shipments'")
			app2Name := NextSpecResourceName()
			app2 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"two-app-converge": "test"},
					},
					Addresses: []broker.AddressType{{Address: "shipments"}},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "shipments"}},
						},
					},
				},
			}
			app2CertName := app2Name + common.AppCertSecretSuffix
			InstallCert(app2CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app2CertName
				candidate.Spec.CommonName = app2Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app2)).Should(Succeed())

			By("waiting for both apps to be provisioned — exercises checksum convergence with two apps")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					apCond := meta.FindStatusCondition(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)
					fmt.Printf("TWO APP CONVERGE ProvisionedApps=%v AppsProvisioned=%v\n",
						createdCrd.Status.ProvisionedApps, apCond)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(2))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, app1)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, app2)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			UninstallCert(app1CertName, defaultNamespace)
			UninstallCert(app2CertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})

	Context("special characters and edge cases", func() {

		It("should handle apps with dots and hyphens in names", func() {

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"special": "chars"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating app with dots and hyphens in name")
			// Valid DNS subdomain name with dots and hyphens
			appName := "my-app.v1-test"
			app := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      appName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"special": "chars"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "SPECIAL.QUEUE"}},
						},
					},
				},
			}

			appCertName := appName + common.AppCertSecretSuffix
			InstallCert(appCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = appCertName
				candidate.Spec.CommonName = appName
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			Expect(k8sClient.Create(ctx, &app)).Should(Succeed())

			By("verifying app becomes ready despite special characters")
			appKey := types.NamespacedName{Name: appName, Namespace: defaultNamespace}
			createdApp := &broker.BrokerApp{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdApp.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("verifying app is in secret with escaped keys")
			secretName := AppPropertiesSecretName(serviceName)
			secret := &corev1.Secret{}
			secretKey := types.NamespacedName{Name: secretName, Namespace: defaultNamespace}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, secretKey, secret)).Should(Succeed())
				// Check that the app config is present
				found := false
				for key := range secret.Data {
					if verbose {
						fmt.Printf("Secret key: %s\n", key)
					}
					// The key should contain the app name in some form
					if strings.Contains(key, appKey.Name) {
						found = true
						break
					}
				}
				g.Expect(found).Should(BeTrue(), "app configuration should be in secret")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, createdApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			By("wait for deletion to ensure finalizer is gone before cert cleanup")
			Eventually(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))).Should(BeTrue(),
					"service deletion completed, finalizer removed")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			UninstallCert(appCertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})

	Context("service deletion with apps", func() {

		It("should handle service deletion gracefully when apps exist", func() {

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"deletion": "test"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating app bound to service")
			appName := "orphan-app"
			app := broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      appName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"deletion": "test"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "ORPHAN.QUEUE"}},
						},
					},
				},
			}

			appCertName := app.Name + common.AppCertSecretSuffix
			InstallCert(appCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = appCertName
				candidate.Spec.CommonName = app.Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			Expect(k8sClient.Create(ctx, &app)).Should(Succeed())

			appKey := types.NamespacedName{Name: appName, Namespace: defaultNamespace}
			createdApp := &broker.BrokerApp{}

			By("waiting for app to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdApp.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("deleting service while app still exists")
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			By("verifying app condition reflects missing service")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
				// App should not be Ready anymore since service is gone
				readyCond := meta.FindStatusCondition(createdApp.Status.Conditions, broker.ReadyConditionType)
				if readyCond != nil && verbose {
					fmt.Printf("App Ready condition after service deletion: Status=%s, Reason=%s\n",
						readyCond.Status, readyCond.Reason)
					fmt.Printf("App status after service deletion: Status=%v\n",
						createdApp.Status)
				}
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, createdApp)).Should(Succeed())

			By("wait for deletion to ensure finalizer is gone before whacking certs")
			Eventually(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdApp), createdApp))).Should(BeTrue(),
					"app deletion completed")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			UninstallCert(appCertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})

	Context("checksum convergence under concurrent controller updates", func() {

		It("should converge when app binds while broker CR spec is being updated", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			Expect(os.Setenv("BROKER_NETWORK_POLICY", "true")).To(Succeed())
			defer func() { Expect(os.Unsetenv("BROKER_NETWORK_POLICY")).To(Succeed()) }()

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"concurrent-update": "test"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating first app to establish baseline")
			app1Name := NextSpecResourceName()
			app1 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"concurrent-update": "test"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "CONCURRENT.Q1"}},
							ConsumerOf: []broker.AddressRef{{Address: "CONCURRENT.Q1"}},
						},
					},
				},
			}
			app1CertName := app1Name + common.AppCertSecretSuffix
			InstallCert(app1CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app1CertName
				candidate.Spec.CommonName = app1Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app1)).Should(Succeed())

			By("waiting for first app to be fully provisioned with checksum converged")
			appPropsSecretName := AppPropertiesSecretName(serviceName)
			appPropsKey := types.NamespacedName{Name: appPropsSecretName, Namespace: defaultNamespace}
			appPropsSecret := &corev1.Secret{}
			brokerKey := types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}
			brokerCR := &broker.Broker{}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(1))

				g.Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
				checksum := brokerproperties.DataChecksum(appPropsSecret.Data)

				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				for _, ec := range brokerCR.Status.ExternalConfigs {
					if ec.Name == appPropsSecretName {
						g.Expect(ec.DataChecksum).To(Equal(checksum))
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", appPropsSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("now creating a second app - this triggers BrokerService to update both the secret AND the broker CR spec (network policy ports)")
			app2Name := NextSpecResourceName()
			app2 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"concurrent-update": "test"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "CONCURRENT.Q2"}},
							ConsumerOf: []broker.AddressRef{{Address: "CONCURRENT.Q2"}},
						},
					},
				},
			}
			app2CertName := app2Name + common.AppCertSecretSuffix
			InstallCert(app2CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app2CertName
				candidate.Spec.CommonName = app2Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app2)).Should(Succeed())

			By("verifying both apps provisioned AND broker CR ExternalConfig checksum converges")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					provisionedCond := meta.FindStatusCondition(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)
					fmt.Printf("CONCURRENT ProvisionedApps=%v, AppsProvisioned=%v\n",
						createdCrd.Status.ProvisionedApps, provisionedCond)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(2))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
			finalChecksum := brokerproperties.DataChecksum(appPropsSecret.Data)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				if verbose {
					fmt.Printf("CONCURRENT broker ExternalConfigs: %v\n", brokerCR.Status.ExternalConfigs)
				}
				for _, ec := range brokerCR.Status.ExternalConfigs {
					if ec.Name == appPropsSecretName {
						g.Expect(ec.DataChecksum).To(Equal(finalChecksum),
							"broker CR checksum must match after concurrent secret+spec update from app binding with network policy")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", appPropsSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("also verifying the network policy was created with ports from both apps")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				g.Expect(brokerCR.Spec.ResourceTemplates).ShouldNot(BeEmpty(), "network policy resource template should be present")
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, app1)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, app2)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			UninstallCert(app1CertName, defaultNamespace)
			UninstallCert(app2CertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})

	Context("checksum convergence through BrokerService app binding", func() {

		It("should converge ExternalConfig checksum when multiple apps bind in rapid succession", func() {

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"checksum-convergence": "rapid-bind"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating first app and waiting for it to be provisioned")
			app1Name := NextSpecResourceName()
			app1 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"checksum-convergence": "rapid-bind"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "RAPID.Q1"}},
							ConsumerOf: []broker.AddressRef{{Address: "RAPID.Q1"}},
						},
					},
				},
			}
			app1CertName := app1Name + common.AppCertSecretSuffix
			InstallCert(app1CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app1CertName
				candidate.Spec.CommonName = app1Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app1)).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(1))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("recording checksum after first app binding")
			appPropsSecretName := AppPropertiesSecretName(serviceName)
			appPropsSecret := &corev1.Secret{}
			appPropsKey := types.NamespacedName{Name: appPropsSecretName, Namespace: defaultNamespace}
			Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
			checksumAfterApp1 := brokerproperties.DataChecksum(appPropsSecret.Data)

			brokerCRName := serviceName
			brokerCR := &broker.Broker{}
			brokerKey := types.NamespacedName{Name: brokerCRName, Namespace: defaultNamespace}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				for _, ec := range brokerCR.Status.ExternalConfigs {
					if ec.Name == appPropsSecretName {
						g.Expect(ec.DataChecksum).To(Equal(checksumAfterApp1), "broker CR checksum should match after first app")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", appPropsSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating second and third apps in rapid succession without waiting between")
			app2Name := NextSpecResourceName()
			app2 := &broker.BrokerApp{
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
						MatchLabels: map[string]string{"checksum-convergence": "rapid-bind"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "RAPID.Q2"}},
							ConsumerOf: []broker.AddressRef{{Address: "RAPID.Q2"}},
						},
					},
				},
			}
			app2CertName := app2Name + common.AppCertSecretSuffix
			InstallCert(app2CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app2CertName
				candidate.Spec.CommonName = app2Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app2)).Should(Succeed())

			app3Name := NextSpecResourceName()
			app3 := &broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      app3Name,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"checksum-convergence": "rapid-bind"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "RAPID.Q3"}},
							ConsumerOf: []broker.AddressRef{{Address: "RAPID.Q3"}},
						},
					},
				},
			}
			app3CertName := app3Name + common.AppCertSecretSuffix
			InstallCert(app3CertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = app3CertName
				candidate.Spec.CommonName = app3Name
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app3)).Should(Succeed())

			By("waiting for all 3 apps to be provisioned")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				if verbose {
					fmt.Printf("ProvisionedApps: %v, conditions: %v\n", createdCrd.Status.ProvisionedApps, createdCrd.Status.Conditions)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Status.ProvisionedApps).Should(HaveLen(3))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("verifying broker CR ExternalConfig checksum matches the final app-props secret")
			Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
			finalChecksum := brokerproperties.DataChecksum(appPropsSecret.Data)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				if verbose {
					fmt.Printf("RAPID BIND broker ExternalConfigs: %v\n", brokerCR.Status.ExternalConfigs)
				}
				for _, ec := range brokerCR.Status.ExternalConfigs {
					if ec.Name == appPropsSecretName {
						g.Expect(ec.DataChecksum).To(Equal(finalChecksum),
							"broker CR ExternalConfig checksum should match after rapid successive app bindings")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", appPropsSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, app1)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, app2)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, app3)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			UninstallCert(app1CertName, defaultNamespace)
			UninstallCert(app2CertName, defaultNamespace)
			UninstallCert(app3CertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})

		It("should converge ExternalConfig checksum when app rebinds after update", func() {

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
			InstallCert(prometheusCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = prometheusCertName
				candidate.Spec.CommonName = "prometheus"
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			By("creating BrokerService")
			crd := broker.BrokerService{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerService",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: defaultNamespace,
					Labels:    map[string]string{"checksum-convergence": "rebind"},
				},
				Spec: broker.BrokerServiceSpec{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			serviceKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &broker.BrokerService{}

			By("waiting for service to be ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("creating app and waiting for provisioning")
			appName := NextSpecResourceName()
			app := &broker.BrokerApp{
				TypeMeta: metav1.TypeMeta{
					Kind:       "BrokerApp",
					APIVersion: broker.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      appName,
					Namespace: defaultNamespace,
				},
				Spec: broker.BrokerAppSpec{
					ServiceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"checksum-convergence": "rebind"},
					},
					Capabilities: []broker.AppCapabilityType{
						{
							ProducerOf: []broker.AddressRef{{Address: "REBIND.QUEUE"}},
							ConsumerOf: []broker.AddressRef{{Address: "REBIND.QUEUE"}},
						},
					},
				},
			}
			appCertName := appName + common.AppCertSecretSuffix
			InstallCert(appCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = appCertName
				candidate.Spec.CommonName = appName
				candidate.Spec.Subject.Organizations = nil
				candidate.Spec.Subject.OrganizationalUnits = []string{defaultNamespace}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})
			Expect(k8sClient.Create(ctx, app)).Should(Succeed())

			appKey := types.NamespacedName{Name: appName, Namespace: defaultNamespace}
			createdApp := &broker.BrokerApp{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdApp.Status.Conditions, broker.ReadyConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			appPropsSecretName := AppPropertiesSecretName(serviceName)
			appPropsKey := types.NamespacedName{Name: appPropsSecretName, Namespace: defaultNamespace}
			appPropsSecret := &corev1.Secret{}
			brokerKey := types.NamespacedName{Name: serviceName, Namespace: defaultNamespace}
			brokerCR := &broker.Broker{}

			By("recording initial checksum")
			Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
			initialChecksum := brokerproperties.DataChecksum(appPropsSecret.Data)

			By("updating app capabilities to add a second address")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, appKey, createdApp)).Should(Succeed())
				createdApp.Spec.Capabilities = []broker.AppCapabilityType{
					{
						ProducerOf: []broker.AddressRef{{Address: "REBIND.QUEUE"}, {Address: "REBIND.TOPIC"}},
						ConsumerOf: []broker.AddressRef{{Address: "REBIND.QUEUE"}, {Address: "REBIND.TOPIC"}},
					},
				}
				g.Expect(k8sClient.Update(ctx, createdApp)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("waiting for AppsProvisioned to re-sync after the capability update")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, serviceKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, broker.AppsProvisionedConditionType)).Should(BeTrue())

				g.Expect(k8sClient.Get(ctx, appPropsKey, appPropsSecret)).Should(Succeed())
				updatedChecksum := brokerproperties.DataChecksum(appPropsSecret.Data)
				g.Expect(updatedChecksum).ShouldNot(Equal(initialChecksum), "app-props secret should have new checksum after capability update")

				g.Expect(k8sClient.Get(ctx, brokerKey, brokerCR)).Should(Succeed())
				if verbose {
					fmt.Printf("REBIND broker ExternalConfigs: %v\n", brokerCR.Status.ExternalConfigs)
				}
				for _, ec := range brokerCR.Status.ExternalConfigs {
					if ec.Name == appPropsSecretName {
						g.Expect(ec.DataChecksum).To(Equal(updatedChecksum),
							"broker CR ExternalConfig checksum should converge after app capability update")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", appPropsSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("cleanup")
			Expect(k8sClient.Delete(ctx, createdApp)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdCrd), &broker.BrokerService{}))
			}, existingClusterTimeout, existingClusterInterval).Should(BeTrue())

			UninstallCert(appCertName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})
	})
})
