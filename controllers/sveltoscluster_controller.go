/*
Copyright 2022. projectsveltos.io. All rights reserved.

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
	"strings"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// SveltosClusterReconciler reconciles a SveltosCluster object
type SveltosClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters/status,verbs=get;list;watch

func (r *SveltosClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling SveltosCluster")

	// Fecth the SveltosCluster instance
	sveltosCluster := &libsveltosv1beta1.SveltosCluster{}
	if err := r.Get(ctx, req.NamespacedName, sveltosCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return cleanClusterStaleResources(ctx, r.Client, req.Namespace, req.Name,
				libsveltosv1beta1.ClusterTypeSveltos, logger)
		}
		logger.Error(err, "Failed to fetch SveltosCluster")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch SveltosCluster %s",
			req.NamespacedName,
		)
	}

	// Handle deleted SveltosCluster
	if !sveltosCluster.DeletionTimestamp.IsZero() {
		clusterproxy.EvictWorkloadIdentityCache(req.Namespace, req.Name)
		return cleanClusterStaleResources(ctx, r.Client, req.Namespace, req.Name,
			libsveltosv1beta1.ClusterTypeSveltos, logger)
	}

	clusterRef := getClusterRef(sveltosCluster.Namespace, sveltosCluster.Name, libsveltosv1beta1.ClusterTypeSveltos)
	trackPatchConfigMaps(clusterRef, sveltosCluster.Annotations)

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *SveltosClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.SveltosCluster{}).
		Complete(r)
}

// cleanClusterStaleResources removes:
// - any per-cluster metric series
// - any classifierReport coming from this cluster
// - if sveltos-agent was deployed in the management cluster, sveltos-agent resources
// created for this cluster are removed from the management cluster
func cleanClusterStaleResources(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) (ctrl.Result, error) {

	clustercache.GetManager().RemoveCluster(clusterNamespace, clusterName, clusterType)
	getPatchTracker().UntrackCluster(getClusterRef(clusterNamespace, clusterName, clusterType))
	deleteClusterMetrics(clusterNamespace, clusterName, clusterType, logger)

	err := removeClusterClassifierReports(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to remove classifier reports from management cluster: %v", err))
		return reconcile.Result{}, err
	}

	// If sveltos-agent was deployed in the management cluster, removes any resource
	// referring to this cluster
	err = removeSveltosAgentFromManagementCluster(ctx, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to remove sveltos-agent resources from management cluster: %v", err))
		return reconcile.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	return reconcile.Result{}, nil
}

// trackPatchConfigMaps records the per-cluster override ConfigMaps (sveltos-agent and sveltos-applier) the cluster
// currently references. It must be called on every reconciliation, also when the cluster has no annotations,
// so a ConfigMap the cluster does not reference anymore is not tracked anymore.
func trackPatchConfigMaps(clusterRef *corev1.ObjectReference, clusterAnnotations map[string]string) {
	configMaps := make([]types.NamespacedName, 0)

	for _, annotation := range []string{sveltosAgentOverrideAnnotation, sveltosApplierOverrideAnnotation} {
		configMapRef, ok := clusterAnnotations[annotation]
		if !ok {
			continue
		}

		cmInfo, err := getConfigMapNamespacedName(configMapRef, clusterRef.Namespace)
		if err == nil {
			configMaps = append(configMaps, cmInfo)
		}
	}

	getPatchTracker().SetClusterConfigMaps(clusterRef, configMaps)
}

// getClusterRef returns the reference tracking uses to identify a cluster
func getClusterRef(clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
) *corev1.ObjectReference {

	if clusterType == libsveltosv1beta1.ClusterTypeSveltos {
		return &corev1.ObjectReference{
			Kind:       libsveltosv1beta1.SveltosClusterKind,
			APIVersion: libsveltosv1beta1.GroupVersion.String(),
			Namespace:  clusterNamespace,
			Name:       clusterName,
		}
	}

	return &corev1.ObjectReference{
		Kind:       clusterv1.ClusterKind,
		APIVersion: clusterv1.GroupVersion.String(),
		Namespace:  clusterNamespace,
		Name:       clusterName,
	}
}

// getConfigMapNamespacedName parses a "namespace/name" or "name" string.
// Returns an error if the format is invalid (e.g., empty or too many slashes).
func getConfigMapNamespacedName(ref, defaultNamespace string) (types.NamespacedName, error) {
	if ref == "" {
		return types.NamespacedName{}, fmt.Errorf("annotation value is empty")
	}

	parts := strings.Split(ref, "/")

	const two = 2 // namespace and name
	switch len(parts) {
	case 1:
		// Case: "my-configmap"
		return types.NamespacedName{
			Namespace: defaultNamespace,
			Name:      parts[0],
		}, nil
	case two:
		// Case: "my-namespace/my-configmap"
		if parts[0] == "" || parts[1] == "" {
			return types.NamespacedName{}, fmt.Errorf("invalid format '%s': namespace or name is empty", ref)
		}
		return types.NamespacedName{
			Namespace: parts[0],
			Name:      parts[1],
		}, nil
	default:
		// Case: "too/many/slashes/here" or other malformed strings
		return types.NamespacedName{}, fmt.Errorf("invalid format '%s': expected 'name' or 'namespace/name'", ref)
	}
}
