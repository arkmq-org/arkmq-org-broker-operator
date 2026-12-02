/*
Copyright 2026.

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

package deployments

import (
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/resources/pods"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func MakeDeployment(currentDeployment *appsv1.Deployment, name string, namespacedName types.NamespacedName, annotations map[string]string, labels map[string]string, replicas *int32) *appsv1.Deployment {

	if currentDeployment == nil {
		currentDeployment = &appsv1.Deployment{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespacedName.Namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: replicas,
				Strategy: appsv1.DeploymentStrategy{
					Type: appsv1.RecreateDeploymentStrategyType,
				},
				Selector: &metav1.LabelSelector{
					MatchLabels: labels,
				},
			},
		}
	}

	currentDeployment.Labels = labels
	common.ApplyAnnotations(&currentDeployment.ObjectMeta, annotations)

	currentDeployment.Spec.Template = *pods.MakePodTemplateSpec(&currentDeployment.Spec.Template, namespacedName, labels, nil)

	return currentDeployment
}
