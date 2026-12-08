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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/projectsveltos/classifier/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// The ClassifierReport status is updated for every cluster on every reconcile. These specs check
// that an update which changes nothing does not reach the API server.
var _ = Describe("ClassifierReport status updates", func() {
	var (
		classifierName   string
		clusterNamespace string
		clusterName      string
		cluster          *corev1.ObjectReference
		report           *libsveltosv1beta1.ClassifierReport
		statusPatches    int
		c                client.Client
	)

	BeforeEach(func() {
		classifierName = randomString()
		clusterNamespace = randomString()
		clusterName = randomString()
		cluster = &corev1.ObjectReference{
			Namespace:  clusterNamespace,
			Name:       clusterName,
			Kind:       libsveltosv1beta1.SveltosClusterKind,
			APIVersion: libsveltosv1beta1.GroupVersion.String(),
		}

		clusterType := libsveltosv1beta1.ClusterTypeSveltos
		report = getClassifierReport(classifierName, clusterNamespace, clusterName)
		report.Namespace = clusterNamespace
		report.Name = libsveltosv1beta1.GetClassifierReportName(classifierName, clusterName, &clusterType)
		report.Spec.ClusterType = clusterType

		statusPatches = 0
		c = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(report).
			WithObjects(report).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string,
					obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {

					statusPatches++
					return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
	})

	getReport := func() *libsveltosv1beta1.ClassifierReport {
		current := &libsveltosv1beta1.ClassifierReport{}
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: report.Namespace, Name: report.Name}, current)).To(Succeed())
		return current
	}

	It("updateClassifierReportLabelStatus does not patch when nothing changed", func() {
		managed := []string{randomString()}

		Expect(controllers.UpdateClassifierReportLabelStatus(context.TODO(), c, classifierName, cluster,
			managed, nil)).To(Succeed())
		Expect(statusPatches).To(Equal(1))
		current := getReport()
		Expect(current.Status.ManagedLabels).To(Equal(managed))
		Expect(current.Status.Phase).ToNot(BeNil())
		Expect(*current.Status.Phase).To(Equal(libsveltosv1beta1.ReportProcessed))

		// Same state, with an empty slice where there is a nil one: still nothing to change
		Expect(controllers.UpdateClassifierReportLabelStatus(context.TODO(), c, classifierName, cluster,
			managed, []libsveltosv1beta1.UnManagedLabel{})).To(Succeed())
		Expect(statusPatches).To(Equal(1))

		changed := []string{randomString()}
		Expect(controllers.UpdateClassifierReportLabelStatus(context.TODO(), c, classifierName, cluster,
			changed, nil)).To(Succeed())
		Expect(statusPatches).To(Equal(2))
		Expect(getReport().Status.ManagedLabels).To(Equal(changed))
	})

	It("updateClassifierReportLabelStatus still marks the report Processed when it is not", func() {
		managed := []string{randomString()}
		Expect(controllers.UpdateClassifierReportLabelStatus(context.TODO(), c, classifierName, cluster,
			managed, nil)).To(Succeed())
		Expect(statusPatches).To(Equal(1))

		// Something moves the report out of Processed
		current := getReport()
		waiting := libsveltosv1beta1.ReportWaitingForDelivery
		current.Status.Phase = &waiting
		Expect(c.Status().Update(context.TODO(), current)).To(Succeed())

		Expect(controllers.UpdateClassifierReportLabelStatus(context.TODO(), c, classifierName, cluster,
			managed, nil)).To(Succeed())
		Expect(statusPatches).To(Equal(2))
		Expect(*getReport().Status.Phase).To(Equal(libsveltosv1beta1.ReportProcessed))
	})

	It("updateClassifierReportDeploymentStatus does not patch when nothing changed", func() {
		failureMessage := ""
		clusterInfo := &libsveltosv1beta1.ClusterInfo{
			Cluster:        *cluster,
			Hash:           []byte(randomString()),
			Status:         libsveltosv1beta1.SveltosStatusProvisioned,
			FailureMessage: &failureMessage,
		}

		Expect(controllers.UpdateClassifierReportDeploymentStatus(context.TODO(), c, classifierName, cluster,
			clusterInfo)).To(Succeed())
		Expect(statusPatches).To(Equal(1))
		current := getReport()
		Expect(current.Status.DeploymentStatus).ToNot(BeNil())
		Expect(*current.Status.DeploymentStatus).To(Equal(libsveltosv1beta1.SveltosStatusProvisioned))
		Expect(current.Status.Hash).To(Equal(clusterInfo.Hash))

		Expect(controllers.UpdateClassifierReportDeploymentStatus(context.TODO(), c, classifierName, cluster,
			clusterInfo)).To(Succeed())
		Expect(statusPatches).To(Equal(1))

		message := randomString()
		clusterInfo.Status = libsveltosv1beta1.SveltosStatusFailed
		clusterInfo.FailureMessage = &message
		Expect(controllers.UpdateClassifierReportDeploymentStatus(context.TODO(), c, classifierName, cluster,
			clusterInfo)).To(Succeed())
		Expect(statusPatches).To(Equal(2))
		current = getReport()
		Expect(*current.Status.DeploymentStatus).To(Equal(libsveltosv1beta1.SveltosStatusFailed))
		Expect(*current.Status.FailureMessage).To(Equal(message))
	})

	It("updateMgmtClassifierReportStatus does not patch when nothing changed", func() {
		mgmtScheme := mgmtTestScheme()
		mgmtReport := reportWithLabel(classifierName, clusterNamespace, randomString(), clusterName,
			libsveltosv1beta1.ClusterTypeSveltos)
		mgmtReport.ObjectMeta = metav1.ObjectMeta{
			Namespace: mgmtReport.Namespace, Name: mgmtReport.Name, Labels: mgmtReport.Labels,
		}

		mgmtPatches := 0
		mc := fake.NewClientBuilder().WithScheme(mgmtScheme).WithStatusSubresource(mgmtReport).
			WithObjects(mgmtReport).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string,
					obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {

					mgmtPatches++
					return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		current := &libsveltosv1beta1.ManagementClusterClassifierReport{}
		key := types.NamespacedName{Namespace: mgmtReport.Namespace, Name: mgmtReport.Name}
		Expect(mc.Get(context.TODO(), key, current)).To(Succeed())

		managed := []string{randomString()}
		Expect(controllers.UpdateMgmtClassifierReportStatus(context.TODO(), mc, current, managed, nil)).To(Succeed())
		Expect(mgmtPatches).To(Equal(1))

		Expect(mc.Get(context.TODO(), key, current)).To(Succeed())
		Expect(controllers.UpdateMgmtClassifierReportStatus(context.TODO(), mc, current, managed, nil)).To(Succeed())
		Expect(mgmtPatches).To(Equal(1))

		Expect(mc.Get(context.TODO(), key, current)).To(Succeed())
		Expect(current.Status.ManagedLabels).To(Equal(managed))
	})
})
