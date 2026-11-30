/*
Copyright The Kubernetes NMState Authors.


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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/nmstate/kubernetes-nmstate/api/shared"
	nmstatev1 "github.com/nmstate/kubernetes-nmstate/api/v1"
)

var _ = DescribeTable("NMState watch updates",
	func(update func(*nmstatev1.NMState), shouldReconcile bool) {
		before := &nmstatev1.NMState{
			ObjectMeta: metav1.ObjectMeta{Generation: 1, ResourceVersion: "10"},
		}
		before.Status.Conditions.Set(shared.NmstateConditionAvailable, corev1.ConditionTrue,
			shared.NmstateSuccessfullyDeployed, "All components are ready")
		after := before.DeepCopy()
		after.ResourceVersion = "11"
		update(after)

		Expect(nmstateWatchPredicate().Update(event.UpdateEvent{
			ObjectOld: before,
			ObjectNew: after,
		})).To(Equal(shouldReconcile))
	},
	Entry("skips heartbeat-only updates", func(obj *nmstatev1.NMState) {
		heartbeat := obj.Status.Conditions[0].LastHeartbeatTime
		obj.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(heartbeat.AddDate(0, 0, 1))
	}, false),
	Entry("accepts generation changes", func(obj *nmstatev1.NMState) {
		obj.Generation++
	}, true),
	Entry("accepts annotation changes", func(obj *nmstatev1.NMState) {
		obj.Annotations = map[string]string{"test": "changed"}
	}, true),
	Entry("accepts label changes", func(obj *nmstatev1.NMState) {
		obj.Labels = map[string]string{"test": "changed"}
	}, true),
)
