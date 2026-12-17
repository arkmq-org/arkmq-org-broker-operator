/*
Copyright 2017 The Kubernetes Authors.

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

package draincontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/go-logr/logr"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const AnnotationStatefulSet = "statefulsets.kubernetes.io/drainer-pod-owner"

const LabelDrainPod = "drain-pod"
const DrainServiceAccountName = "drain-pod-service-account"
const DrainRoleName = "drain-pod-role"

var globalPodTemplateJson string = "{\n \"metadata\": {\n    \"labels\": {\n      \"app\": \"CRNAME-amq-drainer\"\n    }\n  },\n  \"spec\": {\n \"serviceAccount\": \"SERVICE_ACCOUNT\",\n \"serviceAccountName\": \"SERVICE_ACCOUNT_NAME\",\n \"terminationGracePeriodSeconds\": 5,\n    \"containers\": [\n {\n        \"env\": [\n          {\n            \"name\": \"AMQ_EXTRA_ARGS\",\n            \"value\": \"--no-autotune\"\n },\n          {\n            \"name\": \"HEADLESS_SVC_NAME\",\n            \"value\": \"HEADLESSSVCNAMEVALUE\"\n },\n          {\n            \"name\": \"PING_SVC_NAME\",\n            \"value\": \"PINGSVCNAMEVALUE\"\n },\n          {\n            \"name\": \"AMQ_USER\",\n \"value\": \"admin\"\n          },\n          {\n            \"name\": \"AMQ_PASSWORD\",\n            \"value\": \"admin\"\n },\n          {\n            \"name\": \"AMQ_ROLE\",\n \"value\": \"admin\"\n          },\n          {\n            \"name\": \"AMQ_NAME\",\n            \"value\": \"amq-broker\"\n },\n          {\n            \"name\": \"AMQ_TRANSPORTS\",\n \"value\": \"openwire,amqp,stomp,mqtt,hornetq\"\n          },\n {\n            \"name\": \"AMQ_GLOBAL_MAX_SIZE\",\n            \"value\": \"100mb\"\n          },\n          {\n            \"name\": \"AMQ_DATA_DIR\",\n            \"value\": \"/opt/CRNAME/data\"\n          },\n          {\n \"name\": \"AMQ_DATA_DIR_LOGGING\",\n            \"value\": \"true\"\n          },\n          {\n            \"name\": \"AMQ_CLUSTERED\",\n            \"value\": \"true\"\n },\n          {\n            \"name\": \"AMQ_REPLICAS\",\n \"value\": \"1\"\n          },\n          {\n            \"name\": \"AMQ_CLUSTER_USER\",\n            \"value\": \"CLUSTERUSER\"\n },\n          {\n            \"name\": \"AMQ_CLUSTER_PASSWORD\",\n            \"value\": \"CLUSTERPASS\"\n          },\n          {\n            \"name\": \"POD_NAMESPACE\",\n            \"valueFrom\": {\n \"fieldRef\": {\n                \"fieldPath\": \"metadata.namespace\"\n              }\n            }\n },\n          {\n            \"name\": \"OPENSHIFT_DNS_PING_SERVICE_PORT\",\n            \"value\": \"7800\"\n          }\n        ],\n        \"image\": \"SSIMAGE\",\n \"name\": \"drainer-amq\",\n\n        \"command\": [\"/bin/sh\", \"-c\", \"echo \\\"Starting the drainer\\\" ; /opt/amq/bin/drain.sh ; EXIT_CODE=$?  ; echo \\\"Drain completed! Exit code $?\\\"; exit $EXIT_CODE\"],\n        \"volumeMounts\": [\n          {\n            \"name\": \"CRNAME\",\n \"mountPath\": \"/opt/CRNAME/data\"\n          }\n ]\n      }\n    ]\n }\n}"

type Controller struct{}

func (c *Controller) ProcessStatefulSet(sts *appsv1.StatefulSet, rtclient client.Client, log logr.Logger, ssNames map[string]string, ownerRef *metav1.OwnerReference, resources corev1.ResourceRequirements) error {
	log.V(2).Info("Processing statefulset", "sts", sts.Name)

	if *sts.Spec.Replicas == 0 {
		log.V(2).Info("Ignoring StatefulSet " + sts.Name + " because replicas set to 0.")
		return nil
	}

	log.V(2).Info("Statefulset " + sts.Name + " Spec.Replicas set to " + strconv.Itoa(int(*sts.Spec.Replicas)))

	if len(sts.Spec.VolumeClaimTemplates) == 0 {
		log.V(1).Info("Ignoring StatefulSet " + sts.Name + " because it does not use any PersistentVolumeClaims.")
		return nil
	}
	log.V(2).Info("Statefulset " + sts.Name + " Spec.VolumeClaimTemplates is " + strconv.Itoa((len(sts.Spec.VolumeClaimTemplates))))

	claimsGroupedByOrdinal, err := getClaimsViaClient(sts, rtclient, log)
	if err != nil {
		err = fmt.Errorf("error while getting list of PVCs in namespace %s: %s", sts.Namespace, err)
		log.Error(err, "Error while getting list of PVCs in namespace "+sts.Namespace)
		return err
	}

	ordinals := make([]int, 0, len(claimsGroupedByOrdinal))
	for k := range claimsGroupedByOrdinal {
		ordinals = append(ordinals, k)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ordinals)))

	log.V(2).Info("Looking through all the pods...")
	for _, ordinal := range ordinals {

		log.V(2).Info("looking ordinal", "ordinal", ordinal)
		if ordinal == 0 {
			log.V(2).Info("Ignoring ordinal 0 as no other pod to drain to.")
			continue
		}

		podName := getPodName(sts, ordinal)
		log.V(2).Info("got pod name", "name", podName)

		pod := &corev1.Pod{}
		err := rtclient.Get(context.TODO(), types.NamespacedName{Name: podName, Namespace: sts.Namespace}, pod)
		if err != nil {
			if !errors.IsNotFound(err) {
				log.Error(err, "Error while getting Pod "+podName)
				return err
			}
			pod = nil
		}

		if isDrainPod(pod) {
			if ownerRef != nil && !hasOwner(pod, ownerRef.UID) {
				log.V(1).Info("Found stale drain pod from previous operator version, waiting for GC", "pod name", podName)
				return fmt.Errorf("stale drain pod %s pending deletion", podName)
			}
			log.V(1).Info("Found a drain pod", "pod name", podName)
			err = cleanUpDrainPodIfNeeded(sts, pod, ordinal, rtclient, log)
			if err != nil {
				return err
			}

			if sts.Spec.PodManagementPolicy == appsv1.OrderedReadyPodManagement {
				log.V(2).Info("sts has orderReadyPodManagement policy, break")
				break
			}
		}

		if int32(ordinal) >= *sts.Spec.Replicas {
			log.V(1).Info("ordinal is greater then replicas", "ordinal", ordinal, "replicas", *sts.Spec.Replicas)

			if pod == nil {
				log.V(1).Info("Found orphaned PVC(s) for ordinal " + strconv.Itoa(ordinal) + ". Creating drain pod " + podName)

				ordinalZeroPodName := getPodName(sts, 0)
				ordinalZeroPod := &corev1.Pod{}
				if err := rtclient.Get(context.TODO(), types.NamespacedName{Name: ordinalZeroPodName, Namespace: sts.Namespace}, ordinalZeroPod); err != nil {
					log.Error(err, "Error while getting ordinal zero pod "+podName+": "+err.Error())
					return err
				}

				if corev1.PodRunning != ordinalZeroPod.Status.Phase {
					log.V(2).Info("Ordinal zero pod " + sts.Name + " status phase not PodRunning, waiting for it to be Running.")
					continue
				}

				podConditions := ordinalZeroPod.Status.Conditions
				ordinalZeroPodReady := false
				for _, podCondition := range podConditions {
					if corev1.PodReady == podCondition.Type {
						if corev1.ConditionTrue != podCondition.Status {
							log.V(2).Info("Ordinal zero pod " + sts.Name + " podCondition Ready not True, waiting for it to True.")
						}
						if corev1.ConditionTrue == podCondition.Status {
							log.V(2).Info("Ordinal zero pod " + sts.Name + " podCondition Ready True, proceeding to create drainer pod.")
							ordinalZeroPodReady = true
						}
					}
				}

				if !ordinalZeroPodReady {
					continue
				}

				log.V(1).Info("Creating new drain pod...", "sts", sts.Name)
				drainPod, err := newPod(sts, ordinal, ssNames, log, ownerRef, resources, rtclient)
				if err != nil {
					log.Error(err, "error creating drain pod")
					return fmt.Errorf("can't create drain Pod object: %s", err)
				}
				log.V(2).Info("Now creating the drain pod in namespace "+sts.Namespace, "pod", drainPod.Name)
				if err = rtclient.Create(context.TODO(), drainPod); err != nil {
					log.Error(err, "Error while creating drain Pod "+podName+": ")
					return err
				}

				continue
			}
		}
	}

	return nil
}

func getClaimsViaClient(sts *appsv1.StatefulSet, rtclient client.Client, log logr.Logger) (claimsGroupedByOrdinal map[int][]*corev1.PersistentVolumeClaim, err error) {
	allClaims := &corev1.PersistentVolumeClaimList{}
	if err := rtclient.List(context.TODO(), allClaims, client.InNamespace(sts.Namespace)); err != nil {
		return nil, err
	}
	log.V(2).Info("getClaimsViaClient allClaims", "len", len(allClaims.Items))

	claimsMap := map[int][]*corev1.PersistentVolumeClaim{}
	for i := range allClaims.Items {
		pvc := &allClaims.Items[i]
		log.V(2).Info("getClaimsViaClient pvc name is " + pvc.Name)
		if pvc.DeletionTimestamp != nil {
			log.V(2).Info("PVC " + pvc.Name + " is being deleted. Ignoring it.")
			continue
		}

		name, ordinal, err := extractNameAndOrdinal(pvc.Name)
		if err != nil {
			continue
		}

		for _, t := range sts.Spec.VolumeClaimTemplates {
			if name == fmt.Sprintf("%s-%s", t.Name, sts.Name) {
				if claimsMap[ordinal] == nil {
					claimsMap[ordinal] = []*corev1.PersistentVolumeClaim{}
				}
				claimsMap[ordinal] = append(claimsMap[ordinal], pvc)
			}
		}
	}

	return claimsMap, nil
}

func ensureDrainRBACResources(rtclient client.Client, namespace string, log logr.Logger) {
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: DrainServiceAccountName, Namespace: namespace},
	}
	if err := rtclient.Create(context.TODO(), sa); err != nil && !errors.IsAlreadyExists(err) {
		log.Error(err, "Failed to create drain service account", "namespace", namespace)
	}

	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: DrainRoleName, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}},
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"endpoints"}, Verbs: []string{"get"}},
		},
	}
	if err := rtclient.Create(context.TODO(), role); err != nil && !errors.IsAlreadyExists(err) {
		log.Error(err, "Failed to create drain role", "namespace", namespace)
	}

	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: namespace + "-drain-rb", Namespace: namespace},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: DrainServiceAccountName}},
		RoleRef:    rbacv1.RoleRef{Kind: "Role", Name: DrainRoleName, APIGroup: "rbac.authorization.k8s.io"},
	}
	if err := rtclient.Create(context.TODO(), rb); err != nil && !errors.IsAlreadyExists(err) {
		log.Error(err, "Failed to create drain role binding", "namespace", namespace)
	}
}

func cleanUpDrainPodIfNeeded(sts *appsv1.StatefulSet, pod *corev1.Pod, ordinal int, rtclient client.Client, log logr.Logger) error {
	podName := getPodName(sts, ordinal)

	podPhase := pod.Status.Phase

	switch podPhase {
	case (corev1.PodSucceeded):
		log.V(1).Info("Drain pod " + podName + " finished.")

		for _, pvcTemplate := range sts.Spec.VolumeClaimTemplates {
			pvcName := getPVCName(sts, pvcTemplate.Name, int32(ordinal))
			log.V(1).Info("Deleting PVC " + pvcName)
			pvc := &corev1.PersistentVolumeClaim{}
			pvc.Name = pvcName
			pvc.Namespace = sts.Namespace
			if err := rtclient.Delete(context.TODO(), pvc); err != nil {
				return err
			}
		}

		log.V(1).Info("Deleting drain pod " + podName)
		podToDelete := &corev1.Pod{}
		podToDelete.Name = podName
		podToDelete.Namespace = sts.Namespace
		if err := rtclient.Delete(context.TODO(), podToDelete); err != nil {
			return err
		}

	case (corev1.PodFailed):
		log.V(1).Info("Drain pod " + podName + " failed.")

	default:
		str := fmt.Sprintf("Drain pod Phase was %s", pod.Status.Phase)
		log.V(2).Info(str)
	}

	return nil
}

func isDrainPod(pod *corev1.Pod) bool {
	return pod != nil && pod.ObjectMeta.Annotations[AnnotationStatefulSet] != ""
}

func hasOwner(pod *corev1.Pod, uid types.UID) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.UID == uid {
			return true
		}
	}
	return false
}

func newPod(sts *appsv1.StatefulSet, ordinal int, ssNames map[string]string, log logr.Logger, ownerRef *metav1.OwnerReference, resources corev1.ResourceRequirements, rtclient client.Client) (*corev1.Pod, error) {

	log.V(1).Info("Creating newPod for ss", "ss", sts.Name)

	if ssNames == nil {
		return nil, fmt.Errorf("No drain pod data for statefulset %s", sts.Name)
	}

	podTemplateJson := globalPodTemplateJson
	podTemplateJson = strings.Replace(podTemplateJson, "CRNAME", ssNames["CRNAME"], -1)
	podTemplateJson = strings.Replace(podTemplateJson, "HEADLESSSVCNAMEVALUE", ssNames["HEADLESSSVCNAMEVALUE"], 1)
	podTemplateJson = strings.Replace(podTemplateJson, "PINGSVCNAMEVALUE", ssNames["PINGSVCNAMEVALUE"], 1)

	ensureDrainRBACResources(rtclient, sts.Namespace, log)
	podTemplateJson = strings.Replace(podTemplateJson, "SERVICE_ACCOUNT", DrainServiceAccountName, 1)
	podTemplateJson = strings.Replace(podTemplateJson, "SERVICE_ACCOUNT_NAME", DrainServiceAccountName, 1)

	image := sts.Spec.Template.Spec.Containers[0].Image
	if image == "" {
		return nil, fmt.Errorf("No drain pod image configured for StatefulSet %s", sts.Name)
	}
	podTemplateJson = strings.Replace(podTemplateJson, "SSIMAGE", image, 1)
	if podTemplateJson == "" {
		return nil, fmt.Errorf("No drain pod template configured for StatefulSet %s", sts.Name)
	}
	pod := corev1.Pod{}
	err := json.Unmarshal([]byte(podTemplateJson), &pod)
	if err != nil {
		return nil, fmt.Errorf("Can't unmarshal DrainerPodTemplate JSON from annotation: %w", err)
	}

	pod.Name = getPodName(sts, ordinal)
	pod.Namespace = sts.Namespace

	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[LabelDrainPod] = pod.Name
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationStatefulSet] = sts.Name

	if ownerRef != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*ownerRef}
	}

	pod.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	pod.Spec.Containers[0].Resources = resources
	pod.Spec.Tolerations = sts.Spec.Template.Spec.Tolerations

	for _, pvcTemplate := range sts.Spec.VolumeClaimTemplates {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: pvcTemplate.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: getPVCName(sts, pvcTemplate.Name, int32(ordinal)),
				},
			},
		})
	}

	drainerHost := corev1.EnvVar{
		Name: "DRAINER_HOST",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "status.podIP",
			},
		},
	}
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, drainerHost)

	for i := 0; i < len(pod.Spec.Containers[0].Env); i++ {
		if pod.Spec.Containers[0].Env[i].Name == "AMQ_CLUSTER_USER" ||
			pod.Spec.Containers[0].Env[i].Name == "AMQ_CLUSTER_PASSWORD" {
			envVarSource := &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: ssNames["AMQ_CREDENTIALS_SECRET_NAME"],
					},
					Key:      pod.Spec.Containers[0].Env[i].Name,
					Optional: nil,
				},
			}
			pod.Spec.Containers[0].Env[i].Value = ""
			pod.Spec.Containers[0].Env[i].ValueFrom = envVarSource
		}
	}

	pod.Spec.SecurityContext = sts.Spec.Template.Spec.SecurityContext
	for i := 0; i < len(pod.Spec.Containers); i++ {
		pod.Spec.Containers[i].SecurityContext = sts.Spec.Template.Spec.Containers[0].SecurityContext
		pod.Spec.Containers[i].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	}

	return &pod, nil
}

func getPodName(sts *appsv1.StatefulSet, ordinal int) string {
	return fmt.Sprintf("%s-%d", sts.Name, ordinal)
}

func getPVCName(sts *appsv1.StatefulSet, volumeClaimName string, ordinal int32) string {
	return fmt.Sprintf("%s-%s-%d", volumeClaimName, sts.Name, ordinal)
}

func extractNameAndOrdinal(pvcName string) (string, int, error) {
	idx := strings.LastIndexAny(pvcName, "-")
	if idx == -1 {
		return "", 0, fmt.Errorf("PVC not created by a StatefulSet")
	}

	name := pvcName[:idx]
	ordinal, err := strconv.Atoi(pvcName[idx+1:])
	if err != nil {
		return "", 0, fmt.Errorf("PVC not created by a StatefulSet")
	}
	return name, ordinal, nil
}
