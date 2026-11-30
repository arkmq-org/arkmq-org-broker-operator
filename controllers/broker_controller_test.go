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
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
		It("verify deployment resource version", func() {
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
			crd.Spec.BrokerProperties = []string{
				"messageCounterSamplePeriod=100",
			}

			sharedOperandCertName := common.DefaultOperandCertSecretName
			By("installing restricted mtls broker cert")
			InstallCert(sharedOperandCertName, defaultNamespace, func(candidate *cmv1.Certificate) {
				candidate.Spec.SecretName = sharedOperandCertName
				candidate.Spec.CommonName = "arkmq-org-broker-operand"
				candidate.Spec.DNSNames = []string{common.ServiceFQDNS(crd.Name, defaultNamespace)}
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

			CreateBrokerServiceForTest(&crd)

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

			By("Checking Deployment version")

			var depResourceVersion string
			var depGeneration int64

			depKey := types.NamespacedName{
				Name:      crd.Name,
				Namespace: defaultNamespace,
			}
			currentDep := &appsv1.Deployment{}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, depKey, currentDep)).Should(Succeed())
				g.Expect(currentDep.Status.ReadyReplicas).Should(BeEquivalentTo(1))
				depResourceVersion = currentDep.ResourceVersion
				depGeneration = currentDep.Generation

				if verbose {
					fmt.Printf("Dep RV: %s GEN: %d STATUS: %v\n\n", currentDep.ResourceVersion, currentDep.Generation, currentDep.Status)
				}
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("updating CR and verifying no rollout of Deployment")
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

			By("verifying no deployment update")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, depKey, currentDep)).Should(Succeed())

				if verbose {
					fmt.Printf("AFTER Dep RV: %s GEN: %d STATUS: %v\n\n", depResourceVersion, currentDep.Generation, currentDep.Status)
				}

				g.Expect(currentDep.Status.ReadyReplicas).Should(BeEquivalentTo(1))
				g.Expect(currentDep.ResourceVersion).To(Equal(depResourceVersion))
				g.Expect(currentDep.Generation).To(BeEquivalentTo(depGeneration))

			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			By("verifying pod exists via label selector")
			podList := &corev1.PodList{}
			labels := GetDefaultLabelsForBroker(createdCrd)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, podList,
					client.InNamespace(defaultNamespace),
					client.MatchingLabels(labels),
				)).Should(Succeed())
				g.Expect(podList.Items).To(HaveLen(1))
			}, existingClusterTimeout, existingClusterInterval).Should(Succeed())

			podName := podList.Items[0].Name

			CleanResource(createdCrd, createdCrd.Name, defaultNamespace)
			Expect(k8sClient.Delete(ctx, controlPlane)).Should(Succeed())

			By("verifying pod not stuck in terminating")
			Eventually(func(g Gomega) {
				currentPod := &corev1.Pod{}
				podKey := types.NamespacedName{Name: podName, Namespace: defaultNamespace}
				g.Expect(k8sClient.Get(ctx, podKey, currentPod)).ShouldNot(Succeed())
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
				candidate.Spec.DNSNames = []string{common.ServiceFQDNS(crd.Name, defaultNamespace)}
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

			crd.Spec.Env = []corev1.EnvVar{
				{Name: "JDK_JAVA_OPTIONS", Value: "-Djavax.net.debug=ssl -Djava.security.debug=logincontext"},
			}
			crd.Spec.BrokerProperties = []string{
				"messageCounterSamplePeriod=500",
			}

			controlPlane := mountControlPlane(ctx, &crd)

			CreateBrokerServiceForTest(&crd)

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

			serverName := common.ServiceFQDNS(crd.Name, defaultNamespace)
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
