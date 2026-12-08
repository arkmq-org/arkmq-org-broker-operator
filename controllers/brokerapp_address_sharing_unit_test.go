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

	v1beta2 "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

var _ = Describe("brokerapp address sharing validation", Label(unitLabel), func() {

	Context("addressRef to non-existent or invalid app", func() {

		It("rejects consumer referencing non-existent app", Label(unitLabel), func() {
			ns := "default"
			svcName := "my-svc"

			svc := NewBrokerService(svcName, ns).Build()

			consumerApp := NewBrokerApp("consumer", ns).
				WithConsumerOf(NewAddressRef("orders").WithAppRef(ns, "does-not-exist").Build()).
				Build()

			env := NewTestEnvironment(ns, svc, consumerApp)
			r := env.Reconciler
			cl := env.Client

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "consumer", Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).To(HaveOccurred())

			updatedApp := &v1beta2.BrokerApp{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedApp)).To(Succeed())

			validCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCond).NotTo(BeNil())
			Expect(validCond.Status).To(Equal(v1.ConditionTrue))

			deployedCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCond).NotTo(BeNil())
			Expect(deployedCond.Status).To(Equal(v1.ConditionFalse))
			Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNoServiceCapacityReason))
			Expect(deployedCond.Message).To(ContainSubstring("not found"))
		})

		It("rejects consumer referencing address not declared by owner", Label(unitLabel), func() {
			ns := "default"
			svcName := "my-svc"

			svc := NewBrokerService(svcName, ns).Build()

			ownerApp := NewBrokerApp("owner", ns).
				WithAddresses(NewAddressType("events").
					WithConsumerOfAppSelector("true").Build()).
				WithServiceBinding(svcName, ns, "", 0).
				Build()

			consumerApp := NewBrokerApp("consumer", ns).
				WithConsumerOf(NewAddressRef("orders").WithAppRef(ns, "owner").Build()).
				Build()

			env := NewTestEnvironment(ns, svc, ownerApp, consumerApp)
			r := env.Reconciler
			cl := env.Client

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "consumer", Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).To(HaveOccurred())

			updatedApp := &v1beta2.BrokerApp{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedApp)).To(Succeed())

			validCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.ValidConditionType)
			Expect(validCond).NotTo(BeNil())
			Expect(validCond.Status).To(Equal(v1.ConditionTrue))

			deployedCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCond).NotTo(BeNil())
			Expect(deployedCond.Status).To(Equal(v1.ConditionFalse))
			Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNoServiceCapacityReason))
			Expect(deployedCond.Message).To(ContainSubstring("does not share address"))
		})

		It("rejects consumer referencing private address without sharing selector", Label(unitLabel), func() {
			ns := "default"
			svcName := "my-svc"

			svc := NewBrokerService(svcName, ns).Build()

			ownerApp := NewBrokerApp("owner", ns).
				WithAddresses(NewAddressType("private-data").Build()).
				WithServiceBinding(svcName, ns, "", 0).
				Build()

			consumerApp := NewBrokerApp("consumer", ns).
				WithConsumerOf(NewAddressRef("private-data").WithAppRef(ns, "owner").Build()).
				Build()

			env := NewTestEnvironment(ns, svc, ownerApp, consumerApp)
			r := env.Reconciler
			cl := env.Client

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "consumer", Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).To(HaveOccurred())

			updatedApp := &v1beta2.BrokerApp{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedApp)).To(Succeed())

			deployedCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCond).NotTo(BeNil())
			Expect(deployedCond.Status).To(Equal(v1.ConditionFalse))
			Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNoServiceCapacityReason))
			Expect(deployedCond.Message).To(ContainSubstring("does not share address"))
			Expect(deployedCond.Message).To(ContainSubstring("consumerOfAppSelector"))
		})

		It("rejects producer referencing private address without sharing selector", Label(unitLabel), func() {
			ns := "default"
			svcName := "my-svc"

			svc := NewBrokerService(svcName, ns).Build()

			ownerApp := NewBrokerApp("owner", ns).
				WithAddresses(NewAddressType("private-data").Build()).
				WithServiceBinding(svcName, ns, "", 0).
				Build()

			producerApp := NewBrokerApp("producer", ns).
				WithProducerOf(NewAddressRef("private-data").WithAppRef(ns, "owner").Build()).
				Build()

			env := NewTestEnvironment(ns, svc, ownerApp, producerApp)
			r := env.Reconciler
			cl := env.Client

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "producer", Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).To(HaveOccurred())

			updatedApp := &v1beta2.BrokerApp{}
			Expect(cl.Get(context.TODO(), req.NamespacedName, updatedApp)).To(Succeed())

			deployedCond := meta.FindStatusCondition(updatedApp.Status.Conditions, v1beta2.DeployedConditionType)
			Expect(deployedCond).NotTo(BeNil())
			Expect(deployedCond.Status).To(Equal(v1.ConditionFalse))
			Expect(deployedCond.Reason).To(Equal(v1beta2.DeployedConditionNoServiceCapacityReason))
			Expect(deployedCond.Message).To(ContainSubstring("does not share address"))
			Expect(deployedCond.Message).To(ContainSubstring("producerOfAppSelector"))
		})

		It("accepts consumer when owner shares address via selector", Label(unitLabel), func() {
			ns := "default"
			svcName := "my-svc"

			svc := NewBrokerService(svcName, ns).Build()

			ownerApp := NewBrokerApp("owner", ns).
				WithAddresses(NewAddressType("events").
					WithConsumerOfAppSelector("true").Build()).
				WithServiceBinding(svcName, ns, "", 0).
				Build()

			consumerApp := NewBrokerApp("consumer", ns).
				WithConsumerOf(NewAddressRef("events").WithAppRef(ns, "owner").Build()).
				Build()

			env := NewTestEnvironment(ns, svc, ownerApp, consumerApp)
			r := env.Reconciler

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "consumer", Namespace: ns}}
			_, err := r.Reconcile(context.TODO(), req)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
