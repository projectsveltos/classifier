/*
Copyright 2026. projectsveltos.io. All rights reserved.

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

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/projectsveltos/classifier/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	agentOverrideAnnotation   = "sveltosagent.projectsveltos.io/config-override-ref"
	applierOverrideAnnotation = "sveltosapplier.projectsveltos.io/config-override-ref"
)

var _ = Describe("Tracking of per-cluster override ConfigMaps", func() {
	var namespace string

	BeforeEach(func() {
		namespace = randomString()
	})

	isTracked := func(name string) bool {
		return controllers.GetPatchTracker().IsPatchConfigMap(types.NamespacedName{Namespace: namespace, Name: name})
	}

	newClusterRef := func() *corev1.ObjectReference {
		return controllers.GetClusterRef(namespace, randomString(), libsveltosv1beta1.ClusterTypeSveltos)
	}

	It("tracks the ConfigMaps referenced by the sveltos-agent and the sveltos-applier annotations", func() {
		agentConfigMap := randomString()
		applierConfigMap := randomString()
		otherNamespace := randomString()

		controllers.TrackPatchConfigMaps(newClusterRef(), map[string]string{
			agentOverrideAnnotation:   agentConfigMap,
			applierOverrideAnnotation: otherNamespace + "/" + applierConfigMap,
		})

		Expect(isTracked(agentConfigMap)).To(BeTrue())
		Expect(controllers.GetPatchTracker().IsPatchConfigMap(
			types.NamespacedName{Namespace: otherNamespace, Name: applierConfigMap})).To(BeTrue())
		Expect(isTracked(randomString())).To(BeFalse())
	})

	It("ignores an invalid annotation value", func() {
		controllers.TrackPatchConfigMaps(newClusterRef(), map[string]string{
			agentOverrideAnnotation: "too/many/slashes",
		})

		Expect(isTracked("too")).To(BeFalse())
		Expect(isTracked("many")).To(BeFalse())
	})

	It("stops tracking a ConfigMap when the annotation points to another ConfigMap", func() {
		oldConfigMap := randomString()
		newConfigMap := randomString()
		clusterRef := newClusterRef()

		controllers.TrackPatchConfigMaps(clusterRef, map[string]string{agentOverrideAnnotation: oldConfigMap})
		Expect(isTracked(oldConfigMap)).To(BeTrue())

		controllers.TrackPatchConfigMaps(clusterRef, map[string]string{agentOverrideAnnotation: newConfigMap})
		Expect(isTracked(oldConfigMap)).To(BeFalse())
		Expect(isTracked(newConfigMap)).To(BeTrue())
	})

	It("stops tracking the ConfigMaps when the annotations are removed", func() {
		agentConfigMap := randomString()
		applierConfigMap := randomString()
		clusterRef := newClusterRef()

		controllers.TrackPatchConfigMaps(clusterRef, map[string]string{
			agentOverrideAnnotation:   agentConfigMap,
			applierOverrideAnnotation: applierConfigMap,
		})

		// Only the sveltos-applier annotation is removed
		controllers.TrackPatchConfigMaps(clusterRef, map[string]string{agentOverrideAnnotation: agentConfigMap})
		Expect(isTracked(agentConfigMap)).To(BeTrue())
		Expect(isTracked(applierConfigMap)).To(BeFalse())

		// The cluster has no annotation at all
		controllers.TrackPatchConfigMaps(clusterRef, nil)
		Expect(isTracked(agentConfigMap)).To(BeFalse())
	})

	It("keeps tracking a ConfigMap while another cluster references it", func() {
		configMap := randomString()
		firstCluster := newClusterRef()
		secondCluster := newClusterRef()

		controllers.TrackPatchConfigMaps(firstCluster, map[string]string{agentOverrideAnnotation: configMap})
		controllers.TrackPatchConfigMaps(secondCluster, map[string]string{agentOverrideAnnotation: configMap})

		controllers.TrackPatchConfigMaps(firstCluster, nil)
		Expect(isTracked(configMap)).To(BeTrue())

		controllers.TrackPatchConfigMaps(secondCluster, nil)
		Expect(isTracked(configMap)).To(BeFalse())
	})

	It("stops tracking the ConfigMaps of a deleted cluster, for both cluster types", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig())
		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		for _, clusterType := range []libsveltosv1beta1.ClusterType{
			libsveltosv1beta1.ClusterTypeSveltos, libsveltosv1beta1.ClusterTypeCapi} {

			configMap := randomString()
			clusterName := randomString()
			clusterRef := controllers.GetClusterRef(namespace, clusterName, clusterType)

			controllers.TrackPatchConfigMaps(clusterRef, map[string]string{agentOverrideAnnotation: configMap})
			Expect(isTracked(configMap)).To(BeTrue())

			_, err := controllers.CleanClusterStaleResources(context.TODO(), c, namespace, clusterName, clusterType, logger)
			Expect(err).To(BeNil())
			Expect(isTracked(configMap)).To(BeFalse())
		}
	})

	It("SveltosCluster reconciler follows annotation changes and deletion", func() {
		cluster := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: randomString(),
				Annotations: map[string]string{agentOverrideAnnotation: randomString()},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		reconciler := &controllers.SveltosClusterReconciler{Client: c, Scheme: scheme}
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

		_, err := reconciler.Reconcile(context.TODO(), request)
		Expect(err).To(BeNil())
		Expect(isTracked(cluster.Annotations[agentOverrideAnnotation])).To(BeTrue())

		oldConfigMap := cluster.Annotations[agentOverrideAnnotation]
		newConfigMap := randomString()
		Expect(c.Get(context.TODO(), request.NamespacedName, cluster)).To(Succeed())
		cluster.Annotations[agentOverrideAnnotation] = newConfigMap
		Expect(c.Update(context.TODO(), cluster)).To(Succeed())
		_, err = reconciler.Reconcile(context.TODO(), request)
		Expect(err).To(BeNil())
		Expect(isTracked(oldConfigMap)).To(BeFalse())
		Expect(isTracked(newConfigMap)).To(BeTrue())

		Expect(c.Delete(context.TODO(), cluster)).To(Succeed())
		_, err = reconciler.Reconcile(context.TODO(), request)
		Expect(err).To(BeNil())
		Expect(isTracked(newConfigMap)).To(BeFalse())
	})

	It("Cluster reconciler follows annotation changes and deletion", func() {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: randomString(),
				Annotations: map[string]string{applierOverrideAnnotation: randomString()},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		reconciler := &controllers.ClusterReconciler{Client: c, Scheme: scheme}
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}

		_, err := reconciler.Reconcile(context.TODO(), request)
		Expect(err).To(BeNil())
		configMap := cluster.Annotations[applierOverrideAnnotation]
		Expect(isTracked(configMap)).To(BeTrue())

		Expect(c.Get(context.TODO(), request.NamespacedName, cluster)).To(Succeed())
		delete(cluster.Annotations, applierOverrideAnnotation)
		Expect(c.Update(context.TODO(), cluster)).To(Succeed())
		_, err = reconciler.Reconcile(context.TODO(), request)
		Expect(err).To(BeNil())
		Expect(isTracked(configMap)).To(BeFalse())
	})
})
