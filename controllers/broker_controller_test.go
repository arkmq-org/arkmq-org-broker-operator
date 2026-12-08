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
// +kubebuilder:docs-gen:collapse=Apache License

/*
As usual, we start with the necessary imports. We also define some utility variables.
*/
package controllers

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1beta2 "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/brokerproperties"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/namer"
	ctrl "sigs.k8s.io/controller-runtime"
)

var _ = Describe("minimal", Label("bsvc"), func() {

	BeforeEach(func() {
		BeforeEachSpec()

		if verbose {
			fmt.Println("Time with MicroSeconds: ", time.Now().Format("2006-01-02 15:04:05.000000"), " test:", CurrentSpecReport())
		}

		if os.Getenv("USE_EXISTING_CLUSTER") == "true" {
			//if cert manager/trust manager is not installed, install it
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

		}

	})

	AfterEach(func() {
		AfterEachSpec()
	})

	Context("basic deploy", func() {
		It("verify ss resource version", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			// empty CRD, name is used for cert subject to match the headless service
			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}
			crd.Spec.BrokerProperties = []string{
				"messageCounterSamplePeriod=100",
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing restricted mtls broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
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

			controlPlane := mountControlPlane(ctx, &crd)

			By("Deploying the CRD " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}

			By("Checking ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("CR RV: %s CR GEN: %d STATUS: %v\n\n", createdCrd.ResourceVersion, createdCrd.Generation, createdCrd.Status)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("Checking SS version")

			var ssResourceVersion string
			var ssGeneration int64

			ssKey := types.NamespacedName{
				Name:      namer.CrToSS(crd.Name),
				Namespace: defaultNamespace,
			}
			currentSS := &appsv1.StatefulSet{}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ssKey, currentSS)).Should(Succeed())
				g.Expect(currentSS.Status.ReadyReplicas).Should(BeEquivalentTo(1))
				ssResourceVersion = currentSS.ResourceVersion
				ssGeneration = currentSS.Generation

				if verbose {
					fmt.Printf("SS RV: %s GEN: %d STATUS: %v\n\n", currentSS.ResourceVersion, currentSS.Generation, currentSS.Status)
				}
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("updating CR and verifying no rollout of SS")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())
				createdCrd.Spec.BrokerProperties = []string{
					"messageCounterSamplePeriod=600",
				}
				g.Expect(k8sClient.Update(ctx, createdCrd)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("Checking ready again at gen 2")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("AFTER UPDATE CR RV: %s CR GEN: %d STATUS: %v\n\n", createdCrd.ResourceVersion, createdCrd.Generation, createdCrd.Status)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())
				g.Expect(createdCrd.Generation).To(BeEquivalentTo(2))
				g.Expect(createdCrd.Status.ObservedGeneration).To(BeEquivalentTo(2))

			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("verifying no ss update")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ssKey, currentSS)).Should(Succeed())

				if verbose {
					fmt.Printf("AFTER SS RV: %s GEN: %d STATUS: %v\n\n", ssResourceVersion, currentSS.Generation, currentSS.Status)
				}

				g.Expect(currentSS.Status.ReadyReplicas).Should(BeEquivalentTo(1))
				g.Expect(currentSS.ResourceVersion).To(Equal(ssResourceVersion))
				g.Expect(currentSS.Generation).To(BeEquivalentTo(ssGeneration))

			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			pod0Key := types.NamespacedName{
				Name:      namer.CrToSSOrdinal(crd.Name, 0),
				Namespace: defaultNamespace,
			}
			currentPod := &corev1.Pod{}

			Expect(k8sClient.Get(ctx, pod0Key, currentPod)).Should(Succeed())

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())

			By("verifying pod not stuck in terminating")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, pod0Key, currentPod)).ShouldNot(Succeed())
			}, "10s").Should(Succeed())

		})
	})

	Context("restricted rbac", func() {

		It("operator role access", func() {

			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			// empty CRD, name is used for cert subject to match the headless service
			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing restricted mtls broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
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

			// how the jdk command line can be configured or modified
			crd.Spec.Env = []corev1.EnvVar{
				{Name: "JDK_JAVA_OPTIONS", Value: "-Djavax.net.debug=ssl -Djava.security.debug=logincontext"},
				//{Name: "JAVA_ARGS_APPEND", Value: "-DordinalProp=${STATEFUL_SET_ORDINAL}"},
			}
			crd.Spec.BrokerProperties = []string{
				"messageCounterSamplePeriod=500",
			}

			controlPlane := mountControlPlane(ctx, &crd)

			By("Deploying the CRD " + crd.ObjectMeta.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}

			By("Checking ready, operator can access broker status via jmx")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("STATUS: %v\n\n", createdCrd.Status.Conditions)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			serverName := common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)
			By("setting up operator identity on http client")
			httpClient := http.Client{
				Transport: http.DefaultTransport,
				// A timeout less than 3 seconds may cause connection issues when
				// the server requires to change the chiper.
				Timeout: time.Second * 3,
			}

			httpClientTransport := httpClient.Transport.(*http.Transport)
			httpClientTransport.TLSClientConfig = &tls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: false,
			}
			httpClientTransport.TLSClientConfig.GetClientCertificate =
				func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return common.GetOperatorClientCertificate(k8sClient, cri, ctrl.Log)
				}

			if rootCas, err := common.GetRootCAs(k8sClient, ctrl.Log); err == nil {
				httpClientTransport.TLSClientConfig.RootCAs = rootCas
			}

			By("Checking metrics with mtls are visible")
			Eventually(func(g Gomega) {

				resp, err := httpClient.Get("https://" + serverName + ":8888/metrics")
				if verbose {
					fmt.Printf("Resp form metrics get resp: %v, error: %v\n", resp, err)
				}
				g.Expect(err).Should(Succeed())

				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				g.Expect(err).Should(Succeed())

				lines := strings.Split(string(body), "\n")

				var done = false
				for _, line := range lines {
					if verbose {
						fmt.Printf("%s\n", line)
					}
					// the rbac guard fails the scrape when the operator may not query the mbeans
					if strings.Contains(line, "jmx_scrape_error 0.0") {
						done = true
					}
				}
				g.Expect(done).To(BeTrue())

			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, createdCrd)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())

			UninstallCert(common.DefaultOperatorCertSecretName, defaultNamespace)
			UninstallCert(sharedOperandCertName, defaultNamespace)
		})

	})

	Context("external config data checksum", func() {
		It("tracks checksum of -bp extra mount secret across updates", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			bpSecretName := crd.Name + "-app-bp"
			bpSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bpSecretName,
					Namespace: defaultNamespace,
				},
				Data: map[string][]byte{
					"app-alpha-capabilities.json": []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}}}}`),
				},
			}

			By("creating the -bp secret " + bpSecretName)
			Expect(k8sClient.Create(ctx, bpSecret)).Should(Succeed())

			initialChecksum := brokerproperties.DataChecksum(bpSecret.Data)

			crd.Spec.ExtraMounts.Secrets = []string{bpSecretName}

			controlPlane := mountControlPlane(ctx, &crd)

			By("deploying the Broker CR " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}

			By("waiting for ready and ExternalConfigs checksum to match initial secret data")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("STATUS: %v\n\n", createdCrd.Status)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

				var found bool
				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialChecksum),
							"ExternalConfigs checksum should match DataChecksum of the secret data")
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("updating the -bp secret with additional app data")
			bpSecretKey := types.NamespacedName{Name: bpSecretName, Namespace: defaultNamespace}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())

				bpSecret.Data["app-beta-capabilities.json"] = []byte(`{"addressConfigurations":{"beta-topic":{"routingTypes":"MULTICAST","queueConfigs":{"beta-client.beta-topic":{"routingType":"MULTICAST","address":"beta-topic","enabled":false}}}}}`)

				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			updatedChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			Expect(updatedChecksum).ShouldNot(Equal(initialChecksum))

			By("waiting for ExternalConfigs checksum to update to match new secret data")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("AFTER UPDATE STATUS: %v\n\n", createdCrd.Status)
				}

				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(updatedChecksum),
							"ExternalConfigs checksum should match DataChecksum of the updated secret data")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, bpSecret)).Should(Succeed())
		})

		It("converges after overlapping rapid updates", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			bpSecretName := crd.Name + "-app-bp"
			bpSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bpSecretName,
					Namespace: defaultNamespace,
				},
				Data: map[string][]byte{
					"app-alpha-capabilities.json": []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}}}}`),
				},
			}

			By("creating the -bp secret " + bpSecretName)
			Expect(k8sClient.Create(ctx, bpSecret)).Should(Succeed())

			initialChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			crd.Spec.ExtraMounts.Secrets = []string{bpSecretName}

			controlPlane := mountControlPlane(ctx, &crd)

			By("deploying the Broker CR " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}
			bpSecretKey := types.NamespacedName{Name: bpSecretName, Namespace: defaultNamespace}

			By("waiting for ready and initial checksum match")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

				var found bool
				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialChecksum))
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("first update: adding beta capabilities")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-beta-capabilities.json"] = []byte(`{"addressConfigurations":{"beta-topic":{"routingTypes":"MULTICAST"}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("second update immediately: adding gamma capabilities before first converges")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-gamma-capabilities.json"] = []byte(`{"addressConfigurations":{"gamma-queue":{"routingTypes":"ANYCAST","queueConfigs":{"gamma-queue":{"routingType":"ANYCAST","address":"gamma-queue","enabled":true}}}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			finalChecksum := brokerproperties.DataChecksum(bpSecret.Data)

			By("waiting for ExternalConfigs checksum to converge to final secret state")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("OVERLAPPING STATUS: %v\n\n", createdCrd.Status)
				}

				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(finalChecksum),
							"ExternalConfigs checksum should match DataChecksum of the final secret state after overlapping updates")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, bpSecret)).Should(Succeed())
		})

		It("tracks checksum across multiple sequential updates including key removal", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			bpSecretName := crd.Name + "-app-bp"
			bpSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bpSecretName,
					Namespace: defaultNamespace,
				},
				Data: map[string][]byte{
					"app-alpha-capabilities.json": []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}}}}`),
				},
			}

			By("creating the -bp secret " + bpSecretName)
			Expect(k8sClient.Create(ctx, bpSecret)).Should(Succeed())

			initialChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			crd.Spec.ExtraMounts.Secrets = []string{bpSecretName}

			controlPlane := mountControlPlane(ctx, &crd)

			By("deploying the Broker CR " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}
			bpSecretKey := types.NamespacedName{Name: bpSecretName, Namespace: defaultNamespace}

			waitForChecksum := func(expected string, description string) {
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

					if verbose {
						fmt.Printf("SEQUENTIAL %s STATUS: %v\n\n", description, createdCrd.Status)
					}

					for _, ec := range createdCrd.Status.ExternalConfigs {
						if ec.Name == bpSecretName {
							g.Expect(ec.DataChecksum).To(Equal(expected), description)
							return
						}
					}
					g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
				}, existingClusterTimeout, existingClusterInterval).Should(Succeed())
			}

			By("step 1: waiting for initial checksum match")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

				var found bool
				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialChecksum))
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("step 2: add beta capabilities")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-beta-capabilities.json"] = []byte(`{"addressConfigurations":{"beta-topic":{"routingTypes":"MULTICAST"}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())
			checksum2 := brokerproperties.DataChecksum(bpSecret.Data)
			waitForChecksum(checksum2, "after adding beta")

			By("step 3: add gamma capabilities")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-gamma-capabilities.json"] = []byte(`{"addressConfigurations":{"gamma-queue":{"routingTypes":"ANYCAST","queueConfigs":{"gamma-queue":{"routingType":"ANYCAST","address":"gamma-queue","enabled":true}}}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())
			checksum3 := brokerproperties.DataChecksum(bpSecret.Data)
			waitForChecksum(checksum3, "after adding gamma")

			By("step 4: remove beta capabilities")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				delete(bpSecret.Data, "app-beta-capabilities.json")
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())
			checksum4 := brokerproperties.DataChecksum(bpSecret.Data)
			Expect(checksum4).ShouldNot(Equal(checksum3))
			waitForChecksum(checksum4, "after removing beta")

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, bpSecret)).Should(Succeed())
		})

		It("tracks checksum when existing key content changes", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			bpSecretName := crd.Name + "-app-bp"
			bpSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bpSecretName,
					Namespace: defaultNamespace,
				},
				Data: map[string][]byte{
					"app-alpha-capabilities.json": []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}}}}`),
				},
			}

			By("creating the -bp secret " + bpSecretName)
			Expect(k8sClient.Create(ctx, bpSecret)).Should(Succeed())

			initialChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			crd.Spec.ExtraMounts.Secrets = []string{bpSecretName}

			controlPlane := mountControlPlane(ctx, &crd)

			By("deploying the Broker CR " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}
			bpSecretKey := types.NamespacedName{Name: bpSecretName, Namespace: defaultNamespace}

			By("waiting for ready and initial checksum match")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

				var found bool
				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialChecksum))
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("modifying existing key content: adding a second queue to alpha capabilities")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-alpha-capabilities.json"] = []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}},"alpha-topic":{"routingTypes":"MULTICAST","queueConfigs":{"alpha-client.alpha-topic":{"routingType":"MULTICAST","address":"alpha-topic","enabled":false}}}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			updatedChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			Expect(updatedChecksum).ShouldNot(Equal(initialChecksum))

			By("waiting for ExternalConfigs checksum to match updated content")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("CONTENT CHANGE STATUS: %v\n\n", createdCrd.Status)
				}

				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(updatedChecksum),
							"ExternalConfigs checksum should match after modifying existing key content")
						return
					}
				}
				g.Expect(false).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, bpSecret)).Should(Succeed())
		})

		It("converges when both -bp secrets update simultaneously", func() {
			if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
				return
			}

			By("installing operator cert")
			InstallCert(common.DefaultOperatorCertSecretName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = common.DefaultOperatorCertSecretName
				candidate.Spec.CommonName = common.OperatorName
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			ctx := context.Background()

			crd := v1beta2.Broker{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Broker",
					APIVersion: v1beta2.GroupVersion.Identifier(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NextSpecResourceName(),
					Namespace: defaultNamespace,
				},
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.OrdinalFQDNS(crd.Name, defaultNamespace, 0)}
				candidate.Spec.IssuerRef = cmmetav1.ObjectReference{
					Name: caIssuer.Name,
					Kind: "ClusterIssuer",
				}
			})

			bpSecretName := crd.Name + "-app-bp"
			bpSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bpSecretName,
					Namespace: defaultNamespace,
				},
				Data: map[string][]byte{
					"app-alpha-capabilities.json": []byte(`{"addressConfigurations":{"alpha-queue":{"routingTypes":"ANYCAST","queueConfigs":{"alpha-queue":{"routingType":"ANYCAST","address":"alpha-queue","enabled":true}}}}}`),
				},
			}

			By("creating the -bp secret " + bpSecretName)
			Expect(k8sClient.Create(ctx, bpSecret)).Should(Succeed())

			initialAppChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			crd.Spec.ExtraMounts.Secrets = []string{bpSecretName}

			controlPlane := mountControlPlane(ctx, &crd)
			cpSecretName := controlPlane.Name
			initialCpChecksum := brokerproperties.DataChecksum(controlPlane.Data)

			By("deploying the Broker CR " + crd.Name)
			Expect(k8sClient.Create(ctx, &crd)).Should(Succeed())

			brokerKey := types.NamespacedName{Name: crd.Name, Namespace: crd.Namespace}
			createdCrd := &v1beta2.Broker{}

			By("waiting for ready and both ExternalConfigs checksums to match")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("DUAL INIT STATUS: %v\n\n", createdCrd.Status)
				}
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ReadyConditionType)).Should(BeTrue())
				g.Expect(meta.IsStatusConditionTrue(createdCrd.Status.Conditions, v1beta2.ConfigAppliedConditionType)).Should(BeTrue())

				var foundApp, foundCp bool
				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialAppChecksum))
						foundApp = true
					}
					if ec.Name == cpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(initialCpChecksum))
						foundCp = true
					}
				}
				g.Expect(foundApp).To(BeTrue(), "ExternalConfigs should contain entry for %s", bpSecretName)
				g.Expect(foundCp).To(BeTrue(), "ExternalConfigs should contain entry for %s", cpSecretName)
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("updating both -bp secrets simultaneously")
			bpSecretKey := types.NamespacedName{Name: bpSecretName, Namespace: defaultNamespace}
			cpSecretKey := types.NamespacedName{Name: cpSecretName, Namespace: defaultNamespace}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, bpSecretKey, bpSecret)).Should(Succeed())
				bpSecret.Data["app-beta-capabilities.json"] = []byte(`{"addressConfigurations":{"beta-topic":{"routingTypes":"MULTICAST"}}}`)
				g.Expect(k8sClient.Update(ctx, bpSecret)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, cpSecretKey, controlPlane)).Should(Succeed())
				controlPlane.Data["extra-config.properties"] = []byte("addressesSettings.#.redeliveryMultiplier=2.3")
				g.Expect(k8sClient.Update(ctx, controlPlane)).Should(Succeed())
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			updatedAppChecksum := brokerproperties.DataChecksum(bpSecret.Data)
			updatedCpChecksum := brokerproperties.DataChecksum(controlPlane.Data)

			By("waiting for both ExternalConfigs checksums to converge")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, brokerKey, createdCrd)).Should(Succeed())

				if verbose {
					fmt.Printf("DUAL UPDATE STATUS: %v\n\n", createdCrd.Status)
				}

				for _, ec := range createdCrd.Status.ExternalConfigs {
					if ec.Name == bpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(updatedAppChecksum),
							"app-bp ExternalConfigs checksum should match after simultaneous update")
					}
					if ec.Name == cpSecretName {
						g.Expect(ec.DataChecksum).To(Equal(updatedCpChecksum),
							"control-plane-bp ExternalConfigs checksum should match after simultaneous update")
					}
				}
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, bpSecret)).Should(Succeed())
		})
	})
})

// mountControlPlane gives a standalone broker the control plane a BrokerService
// renders for its own, mounted the way the docs describe
func mountControlPlane(ctx context.Context, crd *v1beta2.Broker) *corev1.Secret {
	secretName := crd.Name + "-control-plane-bp"
	operandCertSecretName := common.GetOperandCertSecretName(crd, k8sClient, logr.Discard())
	caSecretName := common.GetOperatorCASecretName()

	var data map[string][]byte
	var cp *controlPlane
	Eventually(func(g Gomega) {
		var err error
		data, cp, err = renderControlPlane(k8sClient, crd, crd.Spec.Env, secretName, operandCertSecretName, caSecretName, nil, nil, logr.Discard())
		g.Expect(err).NotTo(HaveOccurred())
	}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: crd.Namespace},
		Data:       data,
	}
	Expect(k8sClient.Create(ctx, secret)).Should(Succeed())

	crd.Spec.ExtraMounts.Secrets = append(crd.Spec.ExtraMounts.Secrets, secretName, operandCertSecretName, caSecretName)
	crd.Spec.Env = controlPlaneEnv(crd.Spec.Env, cp.systemProps)
	crd.Spec.LivenessProbe = cp.livenessProbe

	return secret
}
