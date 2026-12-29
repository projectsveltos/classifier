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
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// GroupClassifierReportsByCluster is the test-facing wrapper around groupClassifierReportsByCluster.
// It accepts a plain cluster list (instead of the internal shard map) and returns a map from
// cluster ref to its reports so tests don't need to know about internal types.
func GroupClassifierReportsByCluster(
	reports []libsveltosv1beta1.ClassifierReport,
	clusterList []corev1.ObjectReference,
) map[corev1.ObjectReference][]*libsveltosv1beta1.ClassifierReport {

	groups := groupClassifierReportsByCluster(reports, buildShardClustersMap(clusterList))
	result := make(map[corev1.ObjectReference][]*libsveltosv1beta1.ClassifierReport, len(groups))
	for _, g := range groups {
		result[g.ref] = g.items
	}
	return result
}

var (
	DeployClassifierCRD                               = deployClassifierCRD
	DeployClassifierReportCRD                         = deployClassifierReportCRD
	DeployHealthCheckCRD                              = deployHealthCheckCRD
	DeployHealthCheckReportCRD                        = deployHealthCheckReportCRD
	DeployEventSourceCRD                              = deployEventSourceCRD
	DeployEventReportCRD                              = deployEventReportCRD
	DeployReloaderCRD                                 = deployReloaderCRD
	DeployReloaderReportCRD                           = deployReloaderReportCRD
	DeployDebuggingConfigurationCRD                   = deployDebuggingConfigurationCRD
	DeployResourceSummaryCRD                          = deployResourceSummaryCRD
	DeployClassifierInstance                          = deployClassifierInstance
	DeploySveltosAgentInManagedCluster                = deploySveltosAgentInManagedCluster
	DeploySveltosAgentPatchedResources                = deploySveltosAgentPatchedResources
	GetAgentFieldManager                              = getAgentFieldManager
	PrepareSveltosApplierYAML                         = prepareSveltosApplierYAML
	ClassifierHash                                    = classifierHash
	AddAgentSettingsToHash                            = addAgentSettingsToHash
	DeployClassifierInCluster                         = deployClassifierInCluster
	UndeployClassifierFromCluster                     = undeployClassifierFromCluster
	RemoveClassifierInstance                          = removeClassifierInstance
	RemoveClassifierReports                           = removeClassifierReports
	RemoveClusterClassifierReports                    = removeClusterClassifierReports
	PruneClassifierReportsForDeletedClusters          = pruneClassifierReportsForDeletedClusters
	IsValidClassifierReport                           = isValidClassifierReport
	SyncAndGetMatchingClusters                        = (*ClassifierReconciler).syncAndGetMatchingClusters
	CollectClassifierReportsFromCluster               = collectClassifierReportsFromCluster
	ProcessClassifierReportsForClusterInAgentlessMode = processClassifierReportsForClusterInAgentlessMode
	DeploySveltosAgentInManagementCluster             = deploySveltosAgentInManagementCluster
	RemoveSveltosAgentFromManagementCluster           = removeSveltosAgentFromManagementCluster
	GetSveltosAgentLabels                             = getSveltosAgentLabels
	GetSveltosAgentNamespace                          = getSveltosAgentNamespace
	GetSveltosAgentPatches                            = getSveltosAgentPatches
	GetPatchTracker                                   = getPatchTracker
	TrackPatchConfigMaps                              = trackPatchConfigMaps
	GetClusterRef                                     = getClusterRef
	GetSveltosAgentPatchesForDeployment               = getSveltosAgentPatchesForDeployment
	DeploySveltosAgentInGroup                         = deploySveltosAgentInGroup
	DeploySveltosAgentOfCluster                       = deploySveltosAgentOfCluster
	RemoveClusterFromSveltosAgentGroups               = removeClusterFromSveltosAgentGroups
	PrepareSveltosAgentGroupYAML                      = prepareSveltosAgentGroupYAML
	IsSveltosAgentGroupingEnabled                     = isSveltosAgentGroupingEnabled
	IsSveltosAgentGroupDeployment                     = isSveltosAgentGroupDeployment
	RemoveStaleGroupMembers                           = removeStaleGroupMembers
	GetAgentWatchNamespaces                           = getAgentWatchNamespaces
	GetSveltosApplierPatches                          = getSveltosApplierPatches

	CreateAccessRequest                        = createAccessRequest
	GetAccessRequestName                       = getAccessRequestName
	GetKubeconfigFromAccessRequest             = getKubeconfigFromAccessRequest
	UpdateSecretWithAccessManagementKubeconfig = updateSecretWithAccessManagementKubeconfig

	GetHandlersForFeature = getHandlersForFeature

	ProcessClassifier                      = (*ClassifierReconciler).processClassifier
	GetCurrentHash                         = (*ClassifierReconciler).getCurrentHash
	IsAgentHealthy                         = (*ClassifierReconciler).isAgentHealthy
	RemoveClassifier                       = (*ClassifierReconciler).removeClassifier
	RequeueClassifierForCluster            = (*ClassifierReconciler).requeueClassifierForCluster
	RequeueClassifierForSecret             = (*ClassifierReconciler).requeueClassifierForSecret
	RequeueClassifierForClassifierReport   = (*ClassifierReconciler).requeueClassifierForClassifierReport
	UpdateMatchingClustersAndRegistrations = (*ClassifierReconciler).updateMatchingClustersAndRegistrations
	UpdateLabelsOnMatchingClusters         = (*ClassifierReconciler).updateLabelsOnMatchingClusters
	RegisterMatchingClusters               = (*ClassifierReconciler).registerMatchingClusters
	UndeployClassifier                     = (*ClassifierReconciler).undeployClassifier
	RemoveAllRegistrations                 = (*ClassifierReconciler).removeAllRegistrations
	ClassifyLabels                         = (*ClassifierReconciler).classifyLabels
	CleanUpNonMatchingClusters             = (*ClassifierReconciler).cleanUpNonMatchingClusters
	RemoveStaleLabelsFromMatchingClusters  = (*ClassifierReconciler).removeStaleLabelsFromMatchingClusters
	CleanUpManagedResources                = (*ClassifierReconciler).cleanUpManagedResources
	RecordDeploymentFailure                = (*ClassifierReconciler).recordDeploymentFailure
	RecordReconcileFailure                 = (*ClassifierReconciler).recordReconcileFailure
)

var (
	RecordWarningf     = recordWarningf
	UnmanagedLabelKeys = unmanagedLabelKeys
	IsWaiting          = isWaiting
	KeepFailure        = keepFailure
)

var (
	CreatFeatureHandlerMaps    = creatFeatureHandlerMaps
	CleanClusterStaleResources = cleanClusterStaleResources
)

const (
	Controlplaneendpoint = controlplaneendpoint
)

// ManagementClusterClassifier exports for unit tests.
var (
	DoesMatchLabelFilters      = doesMatchLabelFilters
	RunClassificationLua       = runClassificationLua
	ClusterTypeFromKind        = clusterTypeFromKind
	MgmtClassifierAsClassifier = mgmtClassifierAsClassifier
	EnsureMgmtClassifierReport = ensureMgmtClassifierReport
	ClassifierLabelKeys        = classifierLabelKeys
	FetchResourcesForSelector  = fetchResourcesForSelector
	ListMgmtClassifierReports  = listMgmtClassifierReports
	GetMgmtClassifierReport    = getMgmtClassifierReport
	DeleteMgmtClassifierReport = deleteMgmtClassifierReport

	UpdateMgmtClassifierReportStatus       = updateMgmtClassifierReportStatus
	UpdateClassifierReportLabelStatus      = updateClassifierReportLabelStatus
	UpdateClassifierReportDeploymentStatus = updateClassifierReportDeploymentStatus
	ApplyLabelsToCluster                   = applyLabelsToCluster
	RemoveLabelsFromCluster                = removeLabelsFromCluster
)

// Metrics exports for unit tests.
var (
	ProgramDuration        = programDuration
	TrackClassifierOutcome = trackClassifierOutcome
)

// CountClusterMetricSeries returns how many per-cluster series exist for a cluster.
func CountClusterMetricSeries(clusterNamespace, clusterName string) int {
	names := map[string]bool{
		metricNamespace + "_reconcile_duration_seconds":               true,
		metricNamespace + "_reconcile_outcome_total":                  true,
		metricNamespace + "_reconcile_last_success_timestamp_seconds": true,
	}

	families, err := metrics.Registry.Gather()
	if err != nil {
		return -1
	}

	count := 0
	for _, f := range families {
		if !names[f.GetName()] {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels[metricClusterNamespaceLabel] == clusterNamespace &&
				labels[metricClusterNameLabel] == clusterName {

				count++
			}
		}
	}
	return count
}
