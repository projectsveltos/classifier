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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/gdexlab/go-render/render"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	"github.com/projectsveltos/classifier/controllers/keymanager"
	"github.com/projectsveltos/classifier/pkg/agent"
	"github.com/projectsveltos/classifier/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/crd"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/eventreasons"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/patcher"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

type getCurrentHash func(classifier *libsveltosv1beta1.Classifier) []byte

type feature struct {
	id          string
	currentHash getCurrentHash
	deploy      deployer.RequestHandler
	undeploy    deployer.RequestHandler
}

const (
	sveltosApplier = "sveltos-applier"

	sveltosAgent                      = "sveltos-agent"
	sveltosAgentFeatureLabelKey       = "feature"
	sveltosAgentClusterNamespaceLabel = "cluster-namespace"
	sveltosAgentClusterNameLabel      = "cluster-name"
	sveltosAgentClusterTypeLabel      = "cluster-type"
)

const (
	namespaceKind          = "Namespace"
	clusterRoleBindingKind = "ClusterRoleBinding"
	deploymentKind         = "Deployment"
	appsGroup              = "apps"
)

const (
	accessRequestClassifierLabelValue = "ok"
	applyPatchFieldManager            = "application/apply-patch"
	agentNamespaceFieldManager        = "sveltos/agent-namespace"
	deployedBySveltos                 = "true"
)

const (
	// This optional annotation enables **per-cluster configuration overrides** for Sveltos sveltos-agent,
	// addressing the limitation of the global configuration.
	// The value must be a reference to a ConfigMap and supports the following formats:
	// <namespace>/<name>: Explicitly specifies the ConfigMap namespace and name.
	// <name> (or /<name>): Assumes the ConfigMap is in the same namespace as the Cluster instance being annotated.
	//
	// The referenced ConfigMap contains the configuration data which Sveltos will use to override
	// the default or globally set configuration parameters (e.g., environment variables, settings)
	// for components deployed within this managed cluster (such as the sveltos-agent).
	//
	// **The configuration data within the ConfigMap must be a patch of one of the following types:**
	// * **Strategic Merge Patch**
	// * **JSON Patch (RFC6902)**
	sveltosAgentOverrideAnnotation = "sveltosagent.projectsveltos.io/config-override-ref"

	// This optional annotation enables **per-cluster configuration overrides** for Sveltos sveltos-applier,
	// addressing the limitation of the global configuration.
	// The value must be a reference to a ConfigMap and supports the following formats:
	// <namespace>/<name>: Explicitly specifies the ConfigMap namespace and name.
	// <name> (or /<name>): Assumes the ConfigMap is in the same namespace as the Cluster instance being annotated.
	//
	// The referenced ConfigMap contains the configuration data which Sveltos will use to override
	// the default or globally set configuration parameters (e.g., environment variables, settings)
	// for components deployed within this managed cluster (such as the sveltos-agent).
	//
	// **The configuration data within the ConfigMap must be a patch of one of the following types:**
	// * **Strategic Merge Patch**
	// * **JSON Patch (RFC6902)**
	sveltosApplierOverrideAnnotation = "sveltosapplier.projectsveltos.io/config-override-ref"

	// This optional annotation restricts sveltos-agent's namespace-scoped watch mode (agentless
	// mode only, requires a Sveltos Enterprise license granting NamespaceScopedAgents -- see
	// sveltos-agent's own VerifyNamespaceScopeLicense) to the comma-separated namespaces it
	// names. Same annotation key addon-controller's drift-detection-manager deploy path already
	// uses, so one annotation on the Cluster/SveltosCluster controls both agents.
	agentWatchNamespacesAnnotation = "agent.projectsveltos.io/watch-namespaces"
)

func getSveltosAgentNamespace(sveltosNamespace string) string {
	return sveltosNamespace
}

func (r *ClassifierReconciler) deployClassifier(ctx context.Context, classifierScope *scope.ClassifierScope,
	f feature, logger logr.Logger) error {

	logger = logger.WithValues("classifier", classifierScope.Classifier.Name)
	logger.V(logs.LogDebug).Info("request to deploy")

	reports, err := listClassifierReportsForClassifier(ctx, r.Client, classifierScope.Classifier.Name)
	if err != nil {
		return fmt.Errorf("failed to list ClassifierReports: %w", err)
	}

	var errorSeen error
	allProcessed := true

	for i := range reports {
		report := &reports[i]
		// Skip clusters whose removal has already completed.
		if report.Status.DeploymentStatus != nil &&
			*report.Status.DeploymentStatus == libsveltosv1beta1.SveltosStatusRemoved {

			continue
		}

		cluster, err := getClusterRefFromClassifierReport(report)
		if err != nil {
			logger.V(logs.LogInfo).Info(err.Error())
			continue
		}
		l := logger.WithValues("cluster", fmt.Sprintf("%s:%s/%s",
			cluster.Kind, cluster.Namespace, cluster.Name))

		// Cluster may have been deleted since this ClassifierReport was created. Skip it rather
		// than treating it as a failure; removeStaleClassifierReports removes the stale report
		// separately, regardless of the report's Spec.Match value.
		if _, err := clusterproxy.GetCluster(ctx, r.Client, cluster.Namespace, cluster.Name,
			clusterproxy.GetClusterType(cluster)); err != nil {
			if apierrors.IsNotFound(err) {
				l.V(logs.LogDebug).Info("cluster no longer exists, skipping")
				continue
			}
			errorSeen = err
			continue
		}

		clusterInfo, err := r.processClassifier(ctx, classifierScope, r.ControlPlaneEndpoint, cluster, f, l)
		if err != nil {
			errorSeen = keepFailure(errorSeen, err)
		}
		if clusterInfo != nil {
			if updateErr := updateClassifierReportDeploymentStatus(ctx, r.Client,
				classifierScope.Classifier.Name, cluster, clusterInfo); updateErr != nil {
				l.V(logs.LogInfo).Error(updateErr, "failed to update ClassifierReport deployment status")
				errorSeen = updateErr
			} else {
				trackClassifierOutcome(classifierScope.Classifier.Name, cluster, clusterInfo, l)
				r.recordDeploymentFailure(classifierScope.Classifier, cluster, clusterInfo)
			}
			if clusterInfo.Status != libsveltosv1beta1.SveltosStatusProvisioned {
				allProcessed = false
			}
		}
	}

	if errorSeen != nil {
		return errorSeen
	}
	if !allProcessed {
		return errors.New(msgStillQueued)
	}
	return nil
}

// recordDeploymentFailure records a Warning event on the Classifier when the deployment in a cluster
// failed. Only terminal failures are recorded: a deployment that is still in progress, or a cluster
// that is paused or not ready yet, is an expected state and not something the user must act on.
func (r *ClassifierReconciler) recordDeploymentFailure(classifier *libsveltosv1beta1.Classifier,
	cluster *corev1.ObjectReference, clusterInfo *libsveltosv1beta1.ClusterInfo) {

	if clusterInfo.FailureMessage == nil || *clusterInfo.FailureMessage == "" {
		return
	}

	switch clusterInfo.Status {
	case libsveltosv1beta1.SveltosStatusFailed:
		recordWarningf(r.EventRecorder, classifier, eventreasons.ClassifierFailed, eventreasons.ActionDeploying,
			"cluster %s/%s: %s", cluster.Namespace, cluster.Name, *clusterInfo.FailureMessage)
	case libsveltosv1beta1.SveltosStatusFailedNonRetriable:
		// The only non retriable failure is the agent of a cluster in pull mode not reporting. That is a
		// problem of the cluster, not of this Classifier: it is not reported here, once per Classifier, but
		// once per cluster by sveltoscluster-manager.
	case libsveltosv1beta1.SveltosStatusProvisioning, libsveltosv1beta1.SveltosStatusProvisioned,
		libsveltosv1beta1.SveltosStatusRemoving, libsveltosv1beta1.SveltosStatusRemoved:
		// Not a failure: nothing to report
	}
}

func (r *ClassifierReconciler) undeployClassifier(ctx context.Context, classifierScope *scope.ClassifierScope,
	f feature, logger logr.Logger) error {

	classifier := classifierScope.Classifier
	logger.V(logs.LogDebug).Info("request to undeploy")

	reports, err := listClassifierReportsForClassifier(ctx, r.Client, classifier.Name)
	if err != nil {
		return fmt.Errorf("failed to list ClassifierReports: %w", err)
	}

	clusters := make([]*corev1.ObjectReference, 0)
	for i := range reports {
		report := &reports[i]
		// Skip clusters whose removal has already completed. The result of a removal is consumed when read, so
		// the ClassifierReport is what remembers the removal is done: without it, a cluster done in an earlier
		// pass would be removed again, and the removal would never complete in all the clusters at once.
		if report.Status.DeploymentStatus != nil &&
			*report.Status.DeploymentStatus == libsveltosv1beta1.SveltosStatusRemoved {

			continue
		}
		c, err := getClusterRefFromClassifierReport(report)
		if err != nil {
			logger.V(logs.LogInfo).Info(err.Error())
			continue
		}

		r.Deployer.CleanupEntries(c.Namespace, c.Name, classifier.Name, f.id, clusterproxy.GetClusterType(c), false)

		if r.Deployer.IsInProgress(c.Namespace, c.Name, classifier.Name, f.id, clusterproxy.GetClusterType(c), false) {
			logger.V(logs.LogDebug).Info("provisioning is in progress")
			return errors.New(msgDeployInProgress)
		}

		_, err = clusterproxy.GetCluster(ctx, r.Client, c.Namespace, c.Name, clusterproxy.GetClusterType(c))
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("cluster %s/%s does not exist", c.Namespace, c.Name))
				continue
			}
			logger.V(logs.LogInfo).Error(err, "failed to get cluster")
			return err
		}

		hasInstance, err := r.hasClassifierInstance(ctx, c, logger)
		if err != nil {
			return err
		}
		if !hasInstance {
			logger.V(logs.LogDebug).Info(fmt.Sprintf("cluster %s/%s has no Classifier instance", c.Namespace, c.Name))
			continue
		}
		clusters = append(clusters, c)
	}

	var failedCount int
	for i := range clusters {
		c := clusters[i]
		removed, err := r.removeClassifier(ctx, classifierScope, c, f, logger)
		if err != nil {
			failureMessage := err.Error()
			if updateErr := updateClassifierReportDeploymentStatus(ctx, r.Client, classifier.Name, c,
				&libsveltosv1beta1.ClusterInfo{
					Cluster:        *c,
					Status:         libsveltosv1beta1.SveltosStatusRemoving,
					FailureMessage: &failureMessage,
				}); updateErr != nil {
				logger.V(logs.LogInfo).Error(updateErr, "failed to update ClassifierReport undeploy status")
			}
			failedCount++
			continue
		}

		if removed {
			if updateErr := updateClassifierReportDeploymentStatus(ctx, r.Client, classifier.Name, c,
				&libsveltosv1beta1.ClusterInfo{
					Cluster: *c,
					Status:  libsveltosv1beta1.SveltosStatusRemoved,
				}); updateErr != nil {
				logger.V(logs.LogInfo).Error(updateErr, "failed to record Classifier removal in ClassifierReport")
				failedCount++
			}
		}
	}

	if failedCount > 0 {
		return fmt.Errorf("still in the process of removing Classifier from %d clusters", failedCount)
	}

	return nil
}

// hasClassifierInstance returns true if a Classifier instance is deployed to the cluster. When sveltos-agent runs in
// the management cluster, instances are deployed only to clusters in pull mode.
func (r *ClassifierReconciler) hasClassifierInstance(ctx context.Context, cluster *corev1.ObjectReference,
	logger logr.Logger) (bool, error) {

	if !r.AgentInMgmtCluster {
		return true, nil
	}

	return clusterproxy.IsClusterInPullMode(ctx, r.Client, cluster.Namespace, cluster.Name,
		clusterproxy.GetClusterType(cluster), logger)
}

// classifierHash returns the Classifier hash
func classifierHash(classifier *libsveltosv1beta1.Classifier) []byte {
	h := sha256.New()
	var config string
	config += getVersion() // Use the version. This will cause Classifier, Sveltos CRDs and agent to be redeployed on upgrade
	config += render.AsCode(classifier.Spec)

	h.Write([]byte(config))
	return h.Sum(nil)
}

// getClassifierAndClusterClient gets Classifier and the client to access the associated
// Sveltos/CAPI Cluster.
// Returns an err if Classifier or associated Sveltos/CAPI Cluster are marked for deletion, or if an
// error occurs while getting resources.
func getClassifierAndClusterClient(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, c client.Client, logger logr.Logger,
) (*libsveltosv1beta1.Classifier, client.Client, error) {

	// Get Classifier that requested this
	classifier := &libsveltosv1beta1.Classifier{}
	if err := c.Get(ctx,
		types.NamespacedName{Name: classifierName}, classifier); err != nil {
		return nil, nil, err
	}

	if !classifier.DeletionTimestamp.IsZero() {
		logger.V(logs.LogDebug).Info("Classifier is marked for deletion. Nothing to do.")
		// if classifier is marked for deletion, there is nothing to deploy
		return nil, nil, fmt.Errorf("classifier is marked for deletion")
	}

	// Get Cluster
	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		return nil, nil, err
	}

	if !cluster.GetDeletionTimestamp().IsZero() {
		logger.V(logs.LogDebug).Info("cluster is marked for deletion. Nothing to do.")
		// if cluster is marked for deletion, there is nothing to deploy
		return nil, nil, fmt.Errorf("cluster is marked for deletion")
	}

	// In pull mode there is no direct connection to the managed cluster.
	if isPullMode {
		return classifier, nil, nil
	}

	clusterClient, err := clustercache.GetManager().GetKubernetesClient(ctx, c, clusterNamespace, clusterName,
		"", "", clusterType, logger)
	if err != nil {
		return nil, nil, err
	}

	return classifier, clusterClient, nil
}

func getAccessRequestName(clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	return fmt.Sprintf("%s-%s", strings.ToLower(string(clusterType)), clusterName)
}

func createAccessRequest(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	options deployer.Options) error {

	// Currently there is one AccessRequest per cluster for all classifier-agents
	// deployed in such cluster

	missingControlPlaneMessage := "controlplane endpoint is missing"
	if options.HandlerOptions == nil {
		return fmt.Errorf("%s", missingControlPlaneMessage)
	}
	cpEndpoint, ok := options.HandlerOptions[controlplaneendpoint]
	if !ok {
		return fmt.Errorf("%s", missingControlPlaneMessage)
	}

	// the format of this is already validated in main.
	// Format is ^https://[0-9a-zA-Z][0-9a-zA-Z-.]+[0-9a-zA-Z]:\d+$`
	info := strings.Split(cpEndpoint.(string), ":")
	port, _ := strconv.ParseInt(info[2], 10, 32)

	accessRequest := &libsveltosv1beta1.AccessRequest{}
	err := c.Get(ctx,
		types.NamespacedName{Namespace: clusterNamespace, Name: getAccessRequestName(clusterName, clusterType)}, accessRequest)
	if err != nil {
		if apierrors.IsNotFound(err) {
			accessRequest.Namespace = clusterNamespace
			accessRequest.Name = getAccessRequestName(clusterName, clusterType)
			accessRequest.Labels = map[string]string{
				accessRequestClassifierLabel: accessRequestClassifierLabelValue,
			}
			accessRequest.Spec = libsveltosv1beta1.AccessRequestSpec{
				Namespace: clusterNamespace,
				Name:      clusterName,
				Type:      libsveltosv1beta1.SveltosAgentRequest,
				ControlPlaneEndpoint: clusterv1.APIEndpoint{
					Host: fmt.Sprintf("%s:%s", info[0], info[1]),
					Port: int32(port),
				},
			}
			return c.Create(ctx, accessRequest)
		}
		return err
	}

	return nil
}

// getKubeconfigFromAccessRequest gets the Kubeconfig from AccessRequest
func getKubeconfigFromAccessRequest(ctx context.Context, c client.Client, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) ([]byte, error) {

	accessRequest := &libsveltosv1beta1.AccessRequest{}
	err := c.Get(ctx,
		types.NamespacedName{Namespace: clusterNamespace, Name: getAccessRequestName(clusterName, clusterType)}, accessRequest)
	if err != nil {
		return nil, err
	}

	if accessRequest.Status.SecretRef == nil {
		logger.V(logs.LogDebug).Info("accessRequest.Status.SecretRef still not set")
		return nil, nil
	}

	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: accessRequest.Status.SecretRef.Namespace,
		Name:      accessRequest.Status.SecretRef.Name,
	}

	if err := c.Get(ctx, key, secret); err != nil {
		return nil, err
	}

	for _, contents := range secret.Data {
		return contents, nil
	}

	logger.V(logs.LogDebug).Info("secret does not contain kubeconfig yet")
	return nil, nil
}

func createSecretNamespace(ctx context.Context, c client.Client) error {
	ns := &corev1.Namespace{}
	err := c.Get(ctx, types.NamespacedName{Name: getSveltosNamespace()}, ns)
	if err != nil {
		if apierrors.IsNotFound(err) {
			ns.Name = getSveltosNamespace()
			return c.Create(ctx, ns)
		}
		return err
	}
	return nil
}

// updateSecretWithAccessManagementKubeconfig creates (or updates) secret in the managed cluster
// containing the Kubeconfig for classifier-agent to access management cluster
func updateSecretWithAccessManagementKubeconfig(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant string, clusterType libsveltosv1beta1.ClusterType,
	kubeconfig []byte, logger logr.Logger) error {

	// This flow (send-reports mode) deploys sveltos-agent with a pushed kubeconfig and is not
	// used for pull-mode clusters, which already have Sveltos-applier pre-installed.
	const isPullMode = false

	// Get Classifier that requested this
	_, remoteClient, err := getClassifierAndClusterClient(ctx, clusterNamespace, clusterName, applicant,
		clusterType, isPullMode, c, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get classifier and cluster client")
		return err
	}

	err = createSecretNamespace(ctx, remoteClient)
	if err != nil {
		return err
	}

	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: getSveltosNamespace(),
		Name:      libsveltosv1beta1.ClassifierSecretName,
	}

	dataKey := "kubeconfig"
	err = remoteClient.Get(ctx, key, secret)
	if err != nil {
		secret.Namespace = getSveltosNamespace()
		secret.Name = libsveltosv1beta1.ClassifierSecretName
		secret.Data = map[string][]byte{
			dataKey: kubeconfig,
		}
		return remoteClient.Create(ctx, secret)
	}

	currentKubeconfig, ok := secret.Data[dataKey]
	if ok && reflect.DeepEqual(currentKubeconfig, kubeconfig) {
		return nil
	}

	secret.Data[dataKey] = kubeconfig
	return remoteClient.Update(ctx, secret)
}

// deployCRDs deploys all Sveltos CRDs needed by sveltos-agent
func deployCRDs(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	if getAgentInMgmtCluster() && !isPullMode {
		// CRDs must be deployed alongside the agent. Since the management cluster already contains these CRDs,
		// this operation is a no-op if the agent is deployed there.
		return nil
	}

	if getSveltosAgentDisabled() {
		return deployCRDsNotConsumedBySveltosAgent(ctx, clusterNamespace, clusterName, classifierName,
			clusterType, isPullMode, logger)
	}

	logger.V(logs.LogDebug).Info("deploy classifier CRD")
	err := deployClassifierCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy classifierReport CRD")
	err = deployClassifierReportCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy healthCheck CRD")
	err = deployHealthCheckCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy healthCheckReport CRD")
	err = deployHealthCheckReportCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode,
		logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy eventsource CRD")
	err = deployEventSourceCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy eventReport CRD")
	err = deployEventReportCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy debuggingConfiguration CRD")
	err = deployDebuggingConfigurationCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode,
		logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy reloader CRD")
	err = deployReloaderCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy reloaderReport CRD")
	err = deployReloaderReportCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	return nil
}

// deployCRDsNotConsumedBySveltosAgent deploys the only CRDs needed when sveltos-agent is not deployed:
// the ones consumed by other components (ResourceSummary by drift-detection-manager,
// DebuggingConfiguration by all of them). All other CRDs (Classifier, EventSource, HealthCheck,
// Reloader and their reports) are consumed only by sveltos-agent.
func deployCRDsNotConsumedBySveltosAgent(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("sveltos-agent is disabled. Deploy only debuggingConfiguration and resourceSummary CRDs")

	err := deployDebuggingConfigurationCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType,
		isPullMode, logger)
	if err != nil {
		return err
	}

	return deployResourceSummaryCRD(ctx, clusterNamespace, clusterName, classifierName, clusterType,
		isPullMode, logger)
}

// deploySveltosAgentWithKubeconfigInCluster does following things in order:
// - create (if one does not exist already) AccessRequest
// - get Kubeconfig to access management cluster from AccessRequest
// - create/update secret in the managed cluster with kubeconfig to access management cluster
// - deploy sveltos-agent
func deploySveltosAgentWithKubeconfigInCluster(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, options deployer.Options, logger logr.Logger) error {

	logger = logger.WithValues("classifier", applicant)
	logger.V(logs.LogDebug).Info("deploy classifier: send reports mode")

	if err := createAccessRequest(ctx, c, clusterNamespace, clusterName, clusterType, options); err != nil {
		return err
	}

	kubeconfig, err := getKubeconfigFromAccessRequest(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	if kubeconfig == nil {
		return fmt.Errorf("accessRequest kubeconfig not present yet")
	}

	err = updateSecretWithAccessManagementKubeconfig(ctx, c, clusterNamespace, clusterName, applicant, clusterType,
		kubeconfig, logger)
	if err != nil {
		return err
	}

	err = deployCRDs(ctx, clusterNamespace, clusterName, applicant, clusterType, false, logger)
	if err != nil {
		return err
	}

	remoteRestConfig, err := clustercache.GetManager().GetKubernetesRestConfig(ctx, c, clusterNamespace, clusterName,
		"", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
		return err
	}

	patches, err := getSveltosAgentPatches(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get patches")
		return err
	}

	watchNamespaces, err := getAgentWatchNamespaces(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("Deploying sveltos agent")
	// Deploy SveltosAgent
	err = deploySveltosAgentInManagedCluster(ctx, remoteRestConfig, clusterNamespace, clusterName, applicant,
		"send-reports", clusterType, patches, false, watchNamespaces, logger)
	if err != nil {
		return err
	}

	// Get Classifier that requested this. This flow (send-reports mode) is not used for
	// pull-mode clusters, which already have Sveltos-applier pre-installed.
	classifier, remoteClient, err := getClassifierAndClusterClient(ctx, clusterNamespace, clusterName, applicant, clusterType,
		false, c, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get classifier and cluster client")
		return err
	}

	// Deploy Classifier instance
	err = deployClassifierInstance(ctx, remoteClient, clusterNamespace, clusterName, classifier, false, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("successuflly deployed classifier CRD and instance")
	return nil
}

func deployClassifierInCluster(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, options deployer.Options, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("deploy CRDs: do not send reports mode")

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	if isPullMode {
		// If SveltosCluster is in pull mode, discard all previous staged resources. Those will be regenerated now.
		err = pullmode.DiscardStagedResourcesForDeployment(ctx, c, clusterNamespace,
			clusterName, libsveltosv1beta1.ClassifierKind, applicant, featureID, logger)
		if err != nil {
			return err
		}

		// Initially, a user needs to manually deploy SveltosApplier in a managed cluster. After this initial
		// deployment, the classifier will automatically handle any necessary upgrades. The SveltosApplier
		// resources are passed to the SveltosApplier running in the managed cluster via ConfigurationGroups.
		// The SveltosApplier then applies these resources, effectively upgrading itself.
		err = upgradeSveltosApplierInManagedCluster(ctx, clusterNamespace, clusterName, applicant,
			clusterType, logger)
		if err != nil {
			return err
		}
	}

	err = deployCRDs(ctx, clusterNamespace, clusterName, applicant, clusterType, isPullMode, logger)
	if err != nil {
		return err
	}

	if !getSveltosAgentDisabled() {
		logger.V(logs.LogDebug).Info("deploy sveltos-agent: do not send reports mode")
		err = deploySveltosAgent(ctx, c, clusterNamespace, clusterName, applicant, clusterType,
			isPullMode, options, logger)
		if err != nil {
			return err
		}
	}

	if (getAgentInMgmtCluster() || getSveltosAgentDisabled()) && !isPullMode {
		// If sveltos-agent is deployed in the management cluster, Classifier instance
		// does not need to be deployed in the managed cluster. If sveltos-agent is disabled,
		// there is nothing to evaluate the Classifier instance. So return here
		return nil
	}

	// Get Classifier that requested this
	classifier, remoteClient, err := getClassifierAndClusterClient(ctx, clusterNamespace, clusterName, applicant, clusterType,
		isPullMode, c, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get classifier and cluster client")
		return err
	}

	// Deploy Classifier instance. When sveltos-agent is disabled, there is nothing to evaluate it.
	if !getSveltosAgentDisabled() {
		err = deployClassifierInstance(ctx, remoteClient, clusterNamespace, clusterName, classifier, isPullMode, logger)
		if err != nil {
			return err
		}
	}

	if isPullMode {
		configurationHash, _ := options.HandlerOptions[configurationHash].([]byte)
		setters := prepareSetters(classifier, configurationHash)
		err = pullmode.CommitStagedResourcesForDeployment(ctx, c, clusterNamespace, clusterName,
			libsveltosv1beta1.ClassifierKind, applicant, libsveltosv1beta1.FeatureClassifier, logger, setters...)
		if err != nil {
			return err
		}
	}

	logger.V(logs.LogDebug).Info("successuflly deployed classifier CRD and instance")
	return nil
}

// undeployClassifierFromCluster deletes Classifier instance from cluster
func undeployClassifierFromCluster(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, options deployer.Options, logger logr.Logger) error {

	logger = logger.WithValues("classifier", applicant)
	logger = logger.WithValues("cluster", fmt.Sprintf("%s:%s/%s", clusterType, clusterNamespace, clusterName))
	logger.V(logs.LogDebug).Info("Undeploy classifier")

	// Get Cluster
	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogDebug).Info("cluster not found. nothing to clean up")
			return nil
		}
		return err
	}

	if !cluster.GetDeletionTimestamp().IsZero() {
		logger.V(logs.LogDebug).Info("cluster is marked for deletion. Nothing to do.")
		return nil
	}

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName,
		clusterType, logger)
	if err != nil {
		msg := fmt.Sprintf("failed to verify if Cluster is in pull mode: %v", err)
		logger.V(logs.LogDebug).Info(msg)
		return err
	}

	if isPullMode {
		return undeployClassifierInPullMode(ctx, c, clusterNamespace, clusterName, applicant, logger)
	}

	if getSveltosAgentDisabled() {
		// The Classifier CRD is not deployed in the managed cluster, so there is no instance to remove
		logger.V(logs.LogDebug).Info("sveltos-agent is disabled. Nothing to undeploy")
		return nil
	}

	remoteClient, err := clustercache.GetManager().GetKubernetesClient(ctx, c, clusterNamespace, clusterName,
		"", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogDebug).Error(err, "failed to get cluster client")
		return err
	}

	logger.V(logs.LogDebug).Info("Undeploy classifier from cluster")

	currentClassifier := &libsveltosv1beta1.Classifier{}
	err = remoteClient.Get(ctx, types.NamespacedName{Name: applicant}, currentClassifier)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogDebug).Info("classifier not found")
			return nil
		}
		logger.V(logs.LogInfo).Error(err, "failed to get classifier")
		return err
	}

	return removeClassifierInstance(ctx, c, remoteClient, currentClassifier, logger)
}

// removeClassifierInstance deletes the Classifier instance found in a managed cluster.
//
// When the cluster is the management cluster itself (registered as a managed cluster), the instance
// found is the Classifier being reconciled, not a copy. It must be left alone: removing its
// finalizer or deleting it from here would bypass the cleanup of all the other clusters.
func removeClassifierInstance(ctx context.Context, managementClient, remoteClient client.Client,
	instance *libsveltosv1beta1.Classifier, logger logr.Logger) error {

	classifier := &libsveltosv1beta1.Classifier{}
	err := managementClient.Get(ctx, types.NamespacedName{Name: instance.Name}, classifier)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && classifier.UID == instance.UID {
		logger.V(logs.LogDebug).Info("classifier instance is the classifier itself. Nothing to remove")
		return nil
	}

	// Instances deployed by older versions of sveltos-agent carry the finalizer owned by classifier-manager.
	// sveltos-agent now uses its own finalizer and ignores this one, which would block the removal of the instance.
	if controllerutil.ContainsFinalizer(instance, libsveltosv1beta1.ClassifierFinalizer) {
		logger.V(logs.LogDebug).Info("remove legacy finalizer from classifier instance")
		patch := client.MergeFromWithOptions(instance.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.RemoveFinalizer(instance, libsveltosv1beta1.ClassifierFinalizer)
		if err := remoteClient.Patch(ctx, instance, patch); err != nil {
			return err
		}
	}

	logger.V(logs.LogDebug).Info("remove classifier instance")
	return remoteClient.Delete(ctx, instance)
}

func undeployClassifierInPullMode(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, classifierName string, logger logr.Logger) error {

	// Classifier follows a strict state machine for resource removal:
	//
	// 1. Create ConfigurationGroup with action=Remove
	// 2. Monitor ConfigurationGroup status:
	//    - Missing ConfigurationGroup = resources successfully removed
	//    - ConfigurationGroup.Status = Removed = resources successfully removed
	var retError error
	agentStatus, err := pullmode.GetRemoveStatus(ctx, c, clusterNamespace, clusterName,
		libsveltosv1beta1.ClassifierKind, classifierName, libsveltosv1beta1.FeatureClassifier, logger)
	if err != nil {
		retError = err
	} else if agentStatus != nil {
		if agentStatus.DeploymentStatus != nil && *agentStatus.DeploymentStatus == libsveltosv1beta1.FeatureStatusRemoved {
			logger.V(logs.LogDebug).Info("agent removed content")
			err = pullmode.TerminateDeploymentTracking(ctx, c, clusterNamespace, clusterName,
				libsveltosv1beta1.ClassifierKind, classifierName, libsveltosv1beta1.FeatureClassifier, logger)
			if err != nil {
				return err
			}
			return nil
		} else if agentStatus.FailureMessage != nil {
			retError = errors.New(*agentStatus.FailureMessage)
		} else {
			return errors.New(msgAgentRemoving)
		}
	}

	classifier := &libsveltosv1beta1.Classifier{}
	err = c.Get(ctx, types.NamespacedName{Name: classifierName}, classifier)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	logger.V(logs.LogDebug).Info("queueing request to un-deploy")
	setters := prepareSetters(classifier, nil)
	err = pullmode.RemoveDeployedResources(ctx, c, clusterNamespace, clusterName, libsveltosv1beta1.ClassifierKind, classifierName,
		libsveltosv1beta1.FeatureClassifier, logger, setters...)
	if err != nil {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("removeDeployedResources failed: %v", err))
		return err
	}

	if retError != nil {
		return retError
	}

	return errors.New(msgAgentCleanupQueued)
}

func (r *ClassifierReconciler) convertResultStatus(result deployer.Result) *libsveltosv1beta1.SveltosFeatureStatus {
	switch result.ResultStatus {
	case deployer.Deployed:
		s := libsveltosv1beta1.SveltosStatusProvisioned
		return &s
	case deployer.Failed:
		s := libsveltosv1beta1.SveltosStatusFailed
		return &s
	case deployer.InProgress:
		s := libsveltosv1beta1.SveltosStatusProvisioning
		return &s
	case deployer.Removed:
		s := libsveltosv1beta1.SveltosStatusRemoved
		return &s
	case deployer.Unavailable:
		return nil
	}

	return nil
}

// getClassifierInClusterHashAndStatus returns the hash and deployment status last recorded
// for the Classifier in the given cluster by reading the ClassifierReport.Status.
func (r *ClassifierReconciler) getClassifierInClusterHashAndStatus(ctx context.Context,
	classifierName string, cluster *corev1.ObjectReference,
) ([]byte, *libsveltosv1beta1.SveltosFeatureStatus, error) {

	report, err := getClassifierReportForCluster(ctx, r.Client, classifierName, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return report.Status.Hash, report.Status.DeploymentStatus, nil
}

// isPaused returns true if Sveltos/CAPI Cluster is paused or ClusterSummary has paused annotation.
func (r *ClassifierReconciler) isPaused(ctx context.Context, cluster *corev1.ObjectReference,
	classifier *libsveltosv1beta1.Classifier) (bool, error) {

	isClusterPaused, err := clusterproxy.IsClusterPaused(ctx, r.Client, cluster.Namespace, cluster.Name,
		clusterproxy.GetClusterType(cluster))

	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	if isClusterPaused {
		return true, nil
	}

	return annotations.HasPaused(classifier), nil
}

// removeClassifier removes Classifier instance from cluster.
// It returns true when the instance has been removed. It returns false with no error when there is nothing
// to wait for but nothing was removed either (the cluster is paused).
func (r *ClassifierReconciler) removeClassifier(ctx context.Context, classifierScope *scope.ClassifierScope,
	cluster *corev1.ObjectReference, f feature, logger logr.Logger,
) (bool, error) {

	classifier := classifierScope.Classifier

	paused, err := r.isPaused(ctx, cluster, classifierScope.Classifier)
	if err != nil {
		return false, err
	}
	if paused {
		logger.V(logs.LogDebug).Info("cluster is paused. Do nothing.")
		return false, nil
	}

	// If deploying feature is in progress, wait for it to complete.
	// Otherwise, if we undeploy feature while same feature is still being deployed, if two workers process those request in
	// parallel some resources might end stale.
	if r.Deployer.IsInProgress(cluster.Namespace, cluster.Name, classifier.Name, f.id, clusterproxy.GetClusterType(cluster), false) {
		logger.V(logs.LogDebug).Info("deploy is in progress")
		return false, errors.New(msgDeployInProgress)
	}

	result := r.Deployer.GetResult(ctx, cluster.Namespace, cluster.Name, classifier.Name, f.id, clusterproxy.GetClusterType(cluster), true)
	status := r.convertResultStatus(result)

	if status != nil {
		if *status == libsveltosv1beta1.SveltosStatusProvisioning {
			return false, errors.New(msgStillBeingRemoved)
		}
		if *status == libsveltosv1beta1.SveltosStatusRemoved {
			return true, nil
		}
	} else {
		logger.V(logs.LogDebug).Info("no result is available")
	}

	logger.V(logs.LogDebug).Info("queueing request to un-deploy")
	if err := r.Deployer.Deploy(ctx, cluster.Namespace, cluster.Name, classifier.Name, f.id, clusterproxy.GetClusterType(cluster),
		true, undeployClassifierFromCluster, programDuration, deployer.Options{}); err != nil {
		return false, err
	}

	return false, errors.New(msgCleanupQueued)
}

// canProceed returns true if cluster is ready to be programmed and it is not paused.
func (r *ClassifierReconciler) canProceed(ctx context.Context, classifierScope *scope.ClassifierScope,
	cluster *corev1.ObjectReference, logger logr.Logger) (bool, error) {

	logger = logger.WithValues("clusterNamespace", cluster.Namespace, "clusterName", cluster.Name)

	paused, err := r.isPaused(ctx, cluster, classifierScope.Classifier)
	if err != nil {
		return false, err
	}

	if paused {
		logger.V(logs.LogDebug).Info("Cluster is paused")
		return false, nil
	}

	ready, err := clusterproxy.IsClusterReadyToBeConfigured(ctx, r.Client, cluster, classifierScope.Logger)
	if err != nil {
		return false, err
	}

	if !ready {
		logger.V(logs.LogDebug).Info("Cluster is not ready yet")
		return false, nil
	}

	return true, nil
}

// isAgentHealthy returns true if the cluster is NOT in pull mode,
// OR if it is in pull mode and the heartbeat is current.
func (r *ClassifierReconciler) isAgentHealthy(ctx context.Context,
	clusterRef *corev1.ObjectReference, logger logr.Logger) (bool, error) {

	clusterType := clusterproxy.GetClusterType(clusterRef)
	if clusterType != libsveltosv1beta1.ClusterTypeSveltos {
		return true, nil
	}

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, r.Client, clusterRef.Namespace,
		clusterRef.Name, clusterType, logger)
	if err != nil {
		msg := fmt.Sprintf("failed to verify if Cluster is in pull mode: %v", err)
		logger.V(logs.LogDebug).Info(msg)
		return false, err
	}

	if !isPullMode {
		return true, nil
	}

	sveltosCluster := &libsveltosv1beta1.SveltosCluster{}
	err = r.Get(ctx,
		types.NamespacedName{
			Namespace: clusterRef.Namespace,
			Name:      clusterRef.Name,
		}, sveltosCluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	// Check if the failure message indicates a heartbeat timeout
	if pullmode.IsAgentTimeoutError(sveltosCluster) {
		return false, nil
	}

	return true, nil
}

// getCurrentHash gets current hash.
// It considers Classifier and if mode is ClassifierReportMode == AgentSendReportsNoGateway also
// the kubeconfig to access management cluster
func (r *ClassifierReconciler) getCurrentHash(ctx context.Context, classifierScope *scope.ClassifierScope,
	cpEndpoint string, cluster *corev1.ObjectReference, f feature, logger logr.Logger) ([]byte, error) {

	// Get Classifier Spec hash (at this very precise moment)
	currentHash := f.currentHash(classifierScope.Classifier)

	sveltosAgentPatches, err := getSveltosAgentPatches(ctx, r.Client, cluster.Namespace, cluster.Name,
		clusterproxy.GetClusterType(cluster), logger)
	if err != nil {
		return nil, err
	}
	if len(sveltosAgentPatches) > 0 {
		sortPatches(sveltosAgentPatches)

		patchBytes, err := json.Marshal(sveltosAgentPatches)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal patches for hashing: %w", err)
		}

		// Use the hash interface to avoid linter-unfriendly appends
		h := sha256.New()
		h.Write(currentHash)
		h.Write(patchBytes)

		// currentHash is now the hash of (classifier + patches)
		currentHash = h.Sum(nil)
	}

	sveltosApplierPatches, err := getSveltosApplierPatches(ctx, r.Client, cluster.Namespace, cluster.Name,
		clusterproxy.GetClusterType(cluster), logger)
	if err != nil {
		return nil, err
	}
	if len(sveltosApplierPatches) > 0 {
		sortPatches(sveltosApplierPatches)

		patchBytes, err := json.Marshal(sveltosApplierPatches)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal patches for hashing: %w", err)
		}

		// Use the hash interface to avoid linter-unfriendly appends
		h := sha256.New()
		h.Write(currentHash)
		h.Write(patchBytes)

		// currentHash is now the hash of (classifier + patches)
		currentHash = h.Sum(nil)
	}

	watchNamespaces, err := getAgentWatchNamespaces(ctx, r.Client, cluster.Namespace, cluster.Name,
		clusterproxy.GetClusterType(cluster), logger)
	if err != nil {
		return nil, err
	}
	if len(watchNamespaces) > 0 {
		// Without this, a change to agentWatchNamespacesAnnotation on the Cluster/SveltosCluster
		// still requeues the Classifier (predicates.ClusterPredicate/SveltosClusterPredicates
		// already diff annotations wholesale), but processClassifier's isConfigSame check would
		// find this hash unchanged and skip the redeploy that would actually apply the new value
		// -- see getAgentWatchNamespaces' doc comment.
		h := sha256.New()
		h.Write(currentHash)
		h.Write([]byte(strings.Join(watchNamespaces, ",")))
		currentHash = h.Sum(nil)
	}

	currentHash = addAgentSettingsToHash(currentHash)

	var kubeconfig []byte
	if r.ClassifierReportMode == AgentSendReportsNoGateway {
		h := sha256.New()
		config := string(currentHash)
		kubeconfig, err = getKubeconfigFromAccessRequest(ctx, r.Client, cluster.Namespace, cluster.Name,
			clusterproxy.GetClusterType(cluster), logger)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		if kubeconfig != nil {
			config += string(kubeconfig)
			config += cpEndpoint
		}

		h.Write([]byte(config))
		currentHash = h.Sum(nil)
	}

	return currentHash, nil
}

// addAgentSettingsToHash adds to the hash the classifier-manager settings that shape the
// sveltos-agent/sveltos-applier YAML (registry, NATS watcher, agent disabled). They are process flags, not part
// of the Classifier, patches or cluster annotations: without them a restart with a different value
// leaves the hash unchanged, and processClassifier skips the redeploy.
// A setting is hashed only when it differs from its default (registry set, NATS enabled, agent disabled). With
// default values the hash is returned unchanged, so upgrading classifier-manager does not change
// the hash and does not redeploy the agent on every cluster. Going back to the default value is
// still detected, as the hash goes back to the one without the setting.
func addAgentSettingsToHash(currentHash []byte) []byte {
	registry := getSveltosAgentRegistry()
	natsEnabled := getSveltosAgentEnableNATS()
	agentDisabled := getSveltosAgentDisabled()

	if registry == "" && !natsEnabled && !agentDisabled {
		return currentHash
	}

	h := sha256.New()
	h.Write(currentHash)
	if registry != "" {
		h.Write([]byte("registry:" + registry))
	}
	if natsEnabled {
		h.Write([]byte("nats:enabled"))
	}
	if agentDisabled {
		h.Write([]byte("agent:disabled"))
	}
	return h.Sum(nil)
}

// processClassifier detect whether it is needed to deploy Classifier in current passed cluster.
func (r *ClassifierReconciler) processClassifier(ctx context.Context, classifierScope *scope.ClassifierScope,
	cpEndpoint string, cluster *corev1.ObjectReference, f feature, logger logr.Logger,
) (*libsveltosv1beta1.ClusterInfo, error) {

	// Get Classifier Spec hash (at this very precise moment)
	currentHash, err := r.getCurrentHash(ctx, classifierScope, cpEndpoint, cluster, f, logger)
	if err != nil {
		return r.getCurrentHashFailure(ctx, classifierScope.Classifier.Name, cluster, err), err
	}
	classifier := classifierScope.Classifier

	clusterInfo := &libsveltosv1beta1.ClusterInfo{
		Cluster:        *cluster,
		Hash:           currentHash,
		FailureMessage: stringPtr(""),
		Status:         libsveltosv1beta1.SveltosStatusProvisioning,
	}

	var proceed bool
	proceed, err = r.canProceed(ctx, classifierScope, cluster, logger)
	if err != nil {
		failureMessage := err.Error()
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, err
	} else if !proceed {
		failureMessage := "cannot proceed deploying. Either cluster is paused or not ready."
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, nil
	}
	isHealthy, err := r.isAgentHealthy(ctx, cluster, logger)
	if err != nil {
		failureMessage := err.Error()
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, err
	}
	if !isHealthy {
		failureMessage := "agent in managed cluster is not healthy."
		// Not logged at info level: it is repeated at every reconciliation for as long as the agent is not
		// healthy. The failure message is recorded in the ClassifierReport.
		logger.V(logs.LogDebug).Info(failureMessage)
		clusterInfo.FailureMessage = &failureMessage
		clusterInfo.Status = libsveltosv1beta1.SveltosStatusFailedNonRetriable
		return clusterInfo, nil
	}

	// Remove any queued entry to cleanup
	r.Deployer.CleanupEntries(cluster.Namespace, cluster.Name, classifier.Name, f.id,
		clusterproxy.GetClusterType(cluster), true)

	// If undeploying feature is in progress, wait for it to complete.
	// Otherwise, if we redeploy feature while same feature is still being cleaned up, if two workers process
	// those request in parallel some resources might end up missing.
	if r.Deployer.IsInProgress(cluster.Namespace, cluster.Name, classifier.Name, f.id,
		clusterproxy.GetClusterType(cluster), true) {

		msg := "cleanup is in progress"
		clusterInfo.FailureMessage = &msg
		logger.V(logs.LogDebug).Info(msg)
		return clusterInfo, errors.New(msgCleanupInProgress)
	}

	// Get the Classifier hash when Classifier was last deployed in this cluster (if ever)
	hash, _, err := r.getClassifierInClusterHashAndStatus(ctx, classifier.Name, cluster)
	if err != nil {
		failureMessage := err.Error()
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, err
	}
	isConfigSame := reflect.DeepEqual(hash, currentHash)
	if !isConfigSame {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("Classifier has changed. Current hash %x. Previous hash %x",
			currentHash, hash))
	} else {
		logger.V(logs.LogDebug).Info("Classifier has not changed")
	}

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, r.Client, cluster.Namespace,
		cluster.Name, clusterproxy.GetClusterType(cluster), logger)
	if err != nil {
		msg := fmt.Sprintf("failed to verify if Cluster is in pull mode: %v", err)
		logger.V(logs.LogDebug).Info(msg)
		clusterInfo.FailureMessage = &msg
		return clusterInfo, err
	}

	return r.proceedProcessingClassifier(ctx, classifier, cluster, isPullMode, isConfigSame, currentHash, f, logger)
}

// getCurrentHashFailure returns the ClusterInfo recording that the hash of the Classifier could not be evaluated
// for the cluster, for instance because a ConfigMap with patches referenced by an annotation of the cluster does
// not exist. Without it, the failure would be visible only in the logs: no status and no event.
// The hash of the last deployment is kept: nothing was deployed, so it must not change.
// It returns nil when the hash of the last deployment cannot be read: the failure is then only returned.
func (r *ClassifierReconciler) getCurrentHashFailure(ctx context.Context, classifierName string,
	cluster *corev1.ObjectReference, hashErr error) *libsveltosv1beta1.ClusterInfo {

	hash, _, err := r.getClassifierInClusterHashAndStatus(ctx, classifierName, cluster)
	if err != nil {
		return nil
	}

	failureMessage := hashErr.Error()
	return &libsveltosv1beta1.ClusterInfo{
		Cluster:        *cluster,
		Hash:           hash,
		FailureMessage: &failureMessage,
		Status:         libsveltosv1beta1.SveltosStatusFailed,
	}
}

func (r *ClassifierReconciler) proceedProcessingClassifier(ctx context.Context, classifier *libsveltosv1beta1.Classifier,
	cluster *corev1.ObjectReference, isPullMode, isConfigSame bool, currentHash []byte, f feature, logger logr.Logger,
) (*libsveltosv1beta1.ClusterInfo, error) {

	clusterInfo := &libsveltosv1beta1.ClusterInfo{
		Cluster:        *cluster,
		Hash:           currentHash,
		FailureMessage: stringPtr(""),
		Status:         libsveltosv1beta1.SveltosStatusProvisioning,
	}

	_, currentStatus, err := r.getClassifierInClusterHashAndStatus(ctx, classifier.Name, cluster)
	if err != nil {
		failureMessage := err.Error()
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, err
	}

	var deployerStatus *libsveltosv1beta1.SveltosFeatureStatus
	var result deployer.Result

	if isConfigSame {
		logger.V(logs.LogDebug).Info("classifier and kubeconfig have not changed")
		result = r.Deployer.GetResult(ctx, cluster.Namespace, cluster.Name, classifier.Name, f.id,
			clusterproxy.GetClusterType(cluster), false)
		deployerStatus = r.convertResultStatus(result)
	}

	if deployerStatus != nil {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("result is available %q. updating status.", *deployerStatus))

		clusterInfo.Status = *deployerStatus

		if result.Err != nil {
			errorMessage := result.Err.Error()
			clusterInfo.FailureMessage = &errorMessage

			clustercache.GetManager().InvalidateOnAuthError(cluster.Namespace, cluster.Name,
				clusterproxy.GetClusterType(cluster), result.Err)
		}

		if *deployerStatus == libsveltosv1beta1.SveltosStatusProvisioned {
			if isPullMode {
				// provisioned here means configuration for sveltos-applier has been successufully prepared.
				// In pull mode, verify now agent has deployed the configuration.
				return r.proceedDeployingClassifierInPullMode(ctx, classifier, cluster, f, isConfigSame,
					currentHash, logger)
			}
			return clusterInfo, nil
		}
		if *deployerStatus == libsveltosv1beta1.SveltosStatusProvisioning {
			return clusterInfo, errors.New(msgStillProvisioning)
		}
	} else if isConfigSame && currentStatus != nil && *currentStatus == libsveltosv1beta1.SveltosStatusProvisioned {
		logger.V(logs.LogDebug).Info("already deployed")
		clusterInfo.Status = libsveltosv1beta1.SveltosStatusProvisioned
		clusterInfo.FailureMessage = stringPtr("")
	} else if isPullMode && isConfigSame {
		// In pull mode the deployer result may have already been consumed on a prior reconcile
		// while the agent is still processing the staged ConfigurationGroup. Delegate to the
		// pull-mode path, which checks whether a ConfigurationGroup already exists and waits
		// rather than queuing a new deploy that would call DiscardStagedResourcesForDeployment
		// and wipe the bundle the agent is currently working on.
		return r.proceedDeployingClassifierInPullMode(ctx, classifier, cluster, f, isConfigSame, currentHash, logger)
	} else {
		logger.V(logs.LogDebug).Info("no result is available. queue job and mark status as provisioning")
		clusterInfo.Status = libsveltosv1beta1.SveltosStatusProvisioning

		options := deployer.Options{HandlerOptions: make(map[string]any)}
		options.HandlerOptions[configurationHash] = currentHash
		if r.AgentInMgmtCluster {
			options.HandlerOptions[sveltosAgentInMgtmCluster] = "management"
		}
		var handler deployer.RequestHandler
		handler = deployClassifierInCluster
		if r.ClassifierReportMode == AgentSendReportsNoGateway && !getSveltosAgentDisabled() {
			handler = deploySveltosAgentWithKubeconfigInCluster
			options.HandlerOptions[controlplaneendpoint] = r.ControlPlaneEndpoint
		}
		// Getting here means either Classifier failed to be deployed or Classifier has changed.
		// Classifier must be (re)deployed.
		if err := r.Deployer.Deploy(ctx, cluster.Namespace, cluster.Name,
			classifier.Name, f.id, clusterproxy.GetClusterType(cluster), false, handler,
			programDuration, options); err != nil {
			failureMessage := err.Error()
			clusterInfo.FailureMessage = &failureMessage
			return clusterInfo, err
		}
	}

	if clusterInfo.Hash == nil {
		panic(1)
	}

	return clusterInfo, nil
}

func (r *ClassifierReconciler) proceedDeployingClassifierInPullMode(ctx context.Context,
	classifier *libsveltosv1beta1.Classifier, cluster *corev1.ObjectReference, f feature,
	isConfigSame bool, currentHash []byte, logger logr.Logger) (*libsveltosv1beta1.ClusterInfo, error) {

	var pullmodeStatus *libsveltosv1beta1.FeatureStatus

	clusterInfo := &libsveltosv1beta1.ClusterInfo{
		Cluster:        *cluster,
		Hash:           currentHash,
		FailureMessage: stringPtr(""),
		Status:         libsveltosv1beta1.SveltosStatusProvisioning,
	}

	if isConfigSame {
		pullmodeHash, err := pullmode.GetRequestorHash(ctx, getManagementClusterClient(),
			cluster.Namespace, cluster.Name, libsveltosv1beta1.ClassifierKind, classifier.Name, f.id, logger)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				msg := fmt.Sprintf("failed to get pull mode hash: %v", err)
				logger.V(logs.LogDebug).Info(msg)
				clusterInfo.FailureMessage = &msg
				return clusterInfo, err
			} else {
				isConfigSame = false
			}
		} else {
			isConfigSame = reflect.DeepEqual(pullmodeHash, currentHash)
		}
	}

	if isConfigSame {
		// only if configuration hash matches, check if feature is deployed
		logger.V(logs.LogDebug).Info("hash has not changed")
		var err error
		pullmodeStatus, err = r.proceesAgentDeploymentStatus(ctx, classifier, cluster, f, logger)
		if err != nil {
			failureMessage := err.Error()
			clusterInfo.FailureMessage = &failureMessage
			return clusterInfo, err
		}
	}

	if pullmodeStatus != nil {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("agent result is available. updating status: %v", *pullmodeStatus))

		switch *pullmodeStatus {
		case libsveltosv1beta1.FeatureStatusProvisioned:
			if err := pullmode.TerminateDeploymentTracking(ctx, r.Client, cluster.Namespace,
				cluster.Name, libsveltosv1beta1.ClassifierKind, classifier.Name, f.id, logger); err != nil {
				failureMessage := fmt.Sprintf("failed to terminate tracking: %v", err)
				logger.V(logs.LogDebug).Info(failureMessage)
				clusterInfo.FailureMessage = &failureMessage
				return clusterInfo, err
			}
			// Clear the deployer's cached result so that subsequent reconciles use the
			// "already deployed" path (isConfigSame && currentStatus == Provisioned) rather
			// than re-entering this function and re-queuing because the ConfigurationBundle
			// is now gone.
			r.Deployer.CleanupEntries(cluster.Namespace, cluster.Name, classifier.Name, f.id,
				clusterproxy.GetClusterType(cluster), false)
			clusterInfo.Status = libsveltosv1beta1.SveltosStatusProvisioned
			return clusterInfo, nil
		case libsveltosv1beta1.FeatureStatusProvisioning:
			msg := "agent is provisioning the content"
			logger.V(logs.LogDebug).Info(msg)
			clusterInfo.Status = libsveltosv1beta1.SveltosStatusProvisioning
			return clusterInfo, nil
		case libsveltosv1beta1.FeatureStatusFailed:
			logger.V(logs.LogDebug).Info("agent failed provisioning the content")
			clusterInfo.Status = libsveltosv1beta1.SveltosStatusFailed
		case libsveltosv1beta1.FeatureStatusFailedNonRetriable, libsveltosv1beta1.FeatureStatusRemoving,
			libsveltosv1beta1.FeatureStatusAgentRemoving, libsveltosv1beta1.FeatureStatusRemoved:
			logger.V(logs.LogDebug).Info("proceed deploying")
		case libsveltosv1beta1.FeatureStatusBlocked:
			// Blocked is set by addon-controller while a predecessor ClusterSummary waits on a
			// successor (TransitionFrom) or dependency (DependsOn). Classifier has neither
			// concept and the agent never reports it in a ConfigurationGroup, so this case is
			// unreachable in practice. Listed only to satisfy exhaustive.
			logger.V(logs.LogDebug).Info("proceed deploying")
		}
	} else {
		clusterInfo.Status = libsveltosv1beta1.SveltosStatusProvisioning
		if isConfigSame {
			// The ConfigurationBundle exists with the correct hash; the agent simply hasn't
			// reported a status yet. Wait — do NOT re-queue a new deploy job, which would
			// call DiscardStagedResourcesForDeployment and wipe the bundle the agent is
			// currently working on, causing an infinite treadmill.
			return clusterInfo, nil
		}
	}

	// Getting here means either agent failed to deploy feature or configuration has changed.
	// Either way, feature must be (re)deployed. Queue so new configuration for agent is prepared.
	options := deployer.Options{HandlerOptions: make(map[string]any)}
	options.HandlerOptions[configurationHash] = currentHash

	logger.V(logs.LogDebug).Info("queueing request to deploy")
	if err := r.Deployer.Deploy(ctx, cluster.Namespace, cluster.Name,
		classifier.Name, f.id, clusterproxy.GetClusterType(cluster), false,
		deployClassifierInCluster, programDuration, options); err != nil {
		failureMessage := err.Error()
		clusterInfo.FailureMessage = &failureMessage
		return clusterInfo, err
	}

	return clusterInfo, errors.New(msgDeployQueued)
}

// If SveltosCluster is in pull mode, verify whether agent has pulled and successuffly deployed it.
func (r *ClassifierReconciler) proceesAgentDeploymentStatus(ctx context.Context,
	classifier *libsveltosv1beta1.Classifier, cluster *corev1.ObjectReference, f feature, logger logr.Logger,
) (*libsveltosv1beta1.FeatureStatus, error) {

	logger.V(logs.LogDebug).Info("Verify if agent has deployed content and process it")

	status, err := pullmode.GetDeploymentStatus(ctx, r.Client, cluster.Namespace, cluster.Name,
		libsveltosv1beta1.ClassifierKind, classifier.Name, f.id, logger)

	if err != nil {
		if pullmode.IsProcessingMismatch(err) {
			provisioning := libsveltosv1beta1.FeatureStatusProvisioning
			return &provisioning, nil
		} else if pullmode.IsActionNotSetToDeploy(err) {
			_ = pullmode.TerminateDeploymentTracking(ctx, r.Client, cluster.Namespace,
				cluster.Name, libsveltosv1beta1.ClassifierKind, classifier.Name, f.id, logger)
		}
		return nil, err
	}

	return status.DeploymentStatus, err
}

func deployCRDInPullMode(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	u *unstructured.Unstructured, logger logr.Logger) error {

	resources := map[string][]unstructured.Unstructured{}
	resources[u.GetName()] = []unstructured.Unstructured{*u}

	err := pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		libsveltosv1beta1.ClassifierKind, classifierName, libsveltosv1beta1.FeatureClassifier, resources, true, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to stage DebuggingConfiguration CRD")
		return err
	}
	return nil
}

func applyCRD(ctx context.Context, clusterNamespace, clusterName string, u *unstructured.Unstructured,
	clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) error {

	remoteRestConfig, err := clustercache.GetManager().GetKubernetesRestConfig(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, "", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
		return err
	}

	dr, err := k8s_utils.GetDynamicResourceInterface(remoteRestConfig, u.GroupVersionKind(), "")
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get dynamic client")
		return err
	}

	options := metav1.ApplyOptions{
		FieldManager: applyPatchFieldManager,
		Force:        true,
	}
	_, err = dr.Apply(ctx, u.GetName(), u, options)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to apply Classifier CRD")
		return err
	}

	return nil
}

// deployClassifierCRD deploys Classifier CRD in remote cluster
func deployClassifierCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	classifierCRD, err := k8s_utils.GetUnstructured(crd.GetClassifierCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get Classifier CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, classifierCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, classifierCRD, clusterType, logger)
}

// deployClassifierReportCRD deploys ClassifierReport CRD in remote cluster
func deployClassifierReportCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	classifierReportCRD, err := k8s_utils.GetUnstructured(crd.GetClassifierReportCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get ClassifierReport CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, classifierReportCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, classifierReportCRD, clusterType, logger)
}

// deployHealthCheckCRD deploys HealthCheck CRD in remote cluster
func deployHealthCheckCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	healthCheckCRD, err := k8s_utils.GetUnstructured(crd.GetHealthCheckCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get HealthCheck CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, healthCheckCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, healthCheckCRD, clusterType, logger)
}

// deployHealthCheckeportCRD deploys HealthCheckReport CRD in remote cluster
func deployHealthCheckReportCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	healthCheckReportCRD, err := k8s_utils.GetUnstructured(crd.GetHealthCheckReportCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get healthCheckReport CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, healthCheckReportCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, healthCheckReportCRD, clusterType, logger)
}

// deployEventSourceCRD deploys EventSource CRD in remote cluster
func deployEventSourceCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	eventSourceCRD, err := k8s_utils.GetUnstructured(crd.GetEventSourceCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get eventSourceCRD CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, eventSourceCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, eventSourceCRD, clusterType, logger)
}

// deployEventReportCRD deploys EventReport CRD in remote cluster
func deployEventReportCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	eventReportCRD, err := k8s_utils.GetUnstructured(crd.GetEventReportCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get eventReportCRD CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, eventReportCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, eventReportCRD, clusterType, logger)
}

func getClassifierToDeploy(classifier *libsveltosv1beta1.Classifier) *libsveltosv1beta1.Classifier {
	toDeploy := &libsveltosv1beta1.Classifier{
		ObjectMeta: metav1.ObjectMeta{
			Name: classifier.Name,
			Annotations: map[string]string{
				libsveltosv1beta1.DeployedBySveltosAnnotation: deployedBySveltos,
			},
		},
		Spec: classifier.Spec,
	}

	addTypeInformationToObject(getManagementClusterScheme(), toDeploy)
	return toDeploy
}

func deployClassifierInstance(ctx context.Context, remoteClient client.Client,
	clusterNamespace, clusterName string, classifier *libsveltosv1beta1.Classifier, isPullMode bool,
	logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("deploy classifier instance")

	if !isPullMode {
		if getAgentInMgmtCluster() {
			// If sveltos-agent is deployed in the management cluster, Classifier instance
			// does not need to be deployed in the managed cluster. So return here
			return nil
		}

		currentClassifier := &libsveltosv1beta1.Classifier{}
		err := remoteClient.Get(ctx, types.NamespacedName{Name: classifier.Name}, currentClassifier)
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.V(logs.LogDebug).Info("classifier instance not present. creating it.")
				toDeployClassifier := getClassifierToDeploy(classifier)
				return remoteClient.Create(ctx, toDeployClassifier)
			}
			return err
		}

		currentClassifier.Spec = classifier.Spec
		currentClassifier.Annotations = map[string]string{
			libsveltosv1beta1.DeployedBySveltosAnnotation: deployedBySveltos,
		}
		return remoteClient.Update(ctx, currentClassifier)
	}

	toDeployClassifier := getClassifierToDeploy(classifier)
	unstructuredObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&toDeployClassifier)
	if err != nil {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("failed to convert classifier instance to unstructured: %v", err))
	}

	u := &unstructured.Unstructured{}
	u.SetUnstructuredContent(unstructuredObj)

	resources := map[string][]unstructured.Unstructured{}
	resources["classifier-instance"] = []unstructured.Unstructured{*u}
	return pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		libsveltosv1beta1.ClassifierKind, classifier.Name, libsveltosv1beta1.FeatureClassifier, resources, false, logger)
}

// deployDebuggingConfigurationCRD deploys DebuggingConfiguration CRD in remote cluster
func deployDebuggingConfigurationCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	dcCRD, err := k8s_utils.GetUnstructured(crd.GetDebuggingConfigurationCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get DebuggingConfiguration CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, dcCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, dcCRD, clusterType, logger)
}

// deployResourceSummaryCRD deploys ResourceSummary CRD in remote cluster
func deployResourceSummaryCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	rsCRD, err := k8s_utils.GetUnstructured(crd.GetResourceSummaryCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get ResourceSummary CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, rsCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, rsCRD, clusterType, logger)
}

func deployReloaderCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	// Deploy Reloader CRD
	reloaderCRD, err := k8s_utils.GetUnstructured(crd.GetReloaderCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get Reloader CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, reloaderCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, reloaderCRD, clusterType, logger)
}

func deployReloaderReportCRD(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, logger logr.Logger) error {

	// Deploy Reloader CRD
	reloaderReportCRD, err := k8s_utils.GetUnstructured(crd.GetReloaderReportCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get ReloaderReport CRD unstructured")
		return err
	}

	if isPullMode {
		return deployCRDInPullMode(ctx, clusterNamespace, clusterName, classifierName, reloaderReportCRD, logger)
	}

	return applyCRD(ctx, clusterNamespace, clusterName, reloaderReportCRD, clusterType, logger)
}

func prepareSveltosAgentYAML(agentYAML, clusterNamespace, clusterName, mode string,
	clusterType libsveltosv1beta1.ClusterType, watchNamespaces []string) string {

	if mode != "do-not-send-reports" {
		agentYAML = strings.ReplaceAll(agentYAML, "do-not-send-reports", "send-reports")
	}

	agentYAML = strings.ReplaceAll(agentYAML, "cluster-namespace=", fmt.Sprintf("cluster-namespace=%s", clusterNamespace))
	agentYAML = strings.ReplaceAll(agentYAML, "cluster-name=", fmt.Sprintf("cluster-name=%s", clusterName))
	agentYAML = strings.ReplaceAll(agentYAML, "cluster-type=", fmt.Sprintf("cluster-type=%s", clusterType))
	agentYAML = strings.ReplaceAll(agentYAML, "watch-namespaces=", fmt.Sprintf("watch-namespaces=%s", strings.Join(watchNamespaces, ",")))
	agentYAML = strings.ReplaceAll(agentYAML, "v=5", "v=0")

	if getSveltosAgentEnableNATS() {
		agentYAML = strings.ReplaceAll(agentYAML, "enable-nats-watcher=false", "enable-nats-watcher=true")
	}

	registry := getSveltosAgentRegistry()
	if registry != "" {
		agentYAML = replaceRegistry(agentYAML, registry)
	}

	return agentYAML
}

func prepareSveltosApplierYAML(agentYAML, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, watchNamespaces []string) string {

	agentYAML = strings.ReplaceAll(agentYAML, "cluster-namespace=", fmt.Sprintf("cluster-namespace=%s", clusterNamespace))
	agentYAML = strings.ReplaceAll(agentYAML, "cluster-name=", fmt.Sprintf("cluster-name=%s", clusterName))
	agentYAML = strings.ReplaceAll(agentYAML, "cluster-type=", fmt.Sprintf("cluster-type=%s", clusterType))
	agentYAML = strings.ReplaceAll(agentYAML, "secret-with-kubeconfig=", fmt.Sprintf("secret-with-kubeconfig=%s-sveltos-kubeconfig", clusterName))
	agentYAML = strings.ReplaceAll(agentYAML, "watch-namespaces=", fmt.Sprintf("watch-namespaces=%s", strings.Join(watchNamespaces, ",")))

	registry := getSveltosAgentRegistry()
	if registry != "" {
		agentYAML = replaceRegistry(agentYAML, registry)
	}

	return agentYAML
}

// createSveltosAgentNamespaceInManagedCluster creates the namespace where sveltos-agent will
// store all its reports
func createSveltosAgentNamespaceInManagedCluster(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) error {

	// Create the projectsveltos namespace in the remote client
	remoteClient, err := clustercache.GetManager().GetKubernetesClient(ctx, c, clusterNamespace, clusterName,
		"", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
		return err
	}

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: getSveltosAgentNamespace(getSveltosNamespace()),
		},
	}

	err = remoteClient.Create(ctx, ns)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

// deploySveltosAgent deploys sveltos-agent.
// Sveltos-agent can be deployed in either the managed or the management cluster depending
// on options
func deploySveltosAgent(ctx context.Context, c client.Client, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode bool, options deployer.Options, logger logr.Logger) error {

	startInMgmtCluster := startSveltosAgentInMgmtCluster(options)

	grouped := startInMgmtCluster && !isPullMode && isSveltosAgentGroupingEnabled()
	patches, err := getSveltosAgentPatchesForDeployment(ctx, c, clusterNamespace, clusterName, clusterType,
		grouped, logger)
	if err != nil {
		return err
	}

	watchNamespaces, err := getAgentWatchNamespaces(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	// Deploy SveltosAgent
	if isPullMode {
		// Pull mode itself already requires a valid Sveltos license, so watchNamespaces is
		// relayed unconditionally here: no separate FeatureNamespaceScopedAgents check, unlike
		// agentless mode where sveltos-agent self-verifies against the management cluster's
		// license Secret.
		err = deploySveltosAgentInManagedCluster(ctx, nil, clusterNamespace,
			clusterName, classifierName, "do-not-send-reports", clusterType, patches, true, watchNamespaces, logger)
		if err != nil {
			return err
		}
	} else if startInMgmtCluster {
		// Use management cluster restConfig
		restConfig := getManagementClusterConfig()
		if grouped {
			return deploySveltosAgentInGroup(ctx, c, restConfig, clusterNamespace, clusterName,
				classifierName, doNotSendReportsMode, clusterType, watchNamespaces, patches, logger)
		}
		return deploySveltosAgentOfCluster(ctx, c, restConfig, clusterNamespace, clusterName,
			classifierName, doNotSendReportsMode, clusterType, patches, watchNamespaces, logger)
	} else {
		// Use managed cluster restConfig
		remoteRestConfig, err := clustercache.GetManager().GetKubernetesRestConfig(ctx, c, clusterNamespace, clusterName,
			"", "", clusterType, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
			return err
		}
		// in the managed cluster, create the namespace where sveltos-agent will store all its reports
		err = createSveltosAgentNamespaceInManagedCluster(ctx, c, clusterNamespace, clusterName, clusterType, logger)
		if err != nil {
			return err
		}
		err = deploySveltosAgentInManagedCluster(ctx, remoteRestConfig, clusterNamespace,
			clusterName, classifierName, "do-not-send-reports", clusterType, patches, false, watchNamespaces, logger)
		if err != nil {
			return err
		}
	}
	return nil
}

func replaceRegistry(agentYAML, registry string) string {
	oldRegistry := "docker.io"
	return strings.Replace(agentYAML, oldRegistry, registry, 1)
}

func deploySveltosAgentInManagedCluster(ctx context.Context, remoteRestConfig *rest.Config,
	clusterNamespace, clusterName, classifierName, mode string, clusterType libsveltosv1beta1.ClusterType,
	patches []libsveltosv1beta1.Patch, isPullMode bool, watchNamespaces []string, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("deploy sveltos-agent in the managed cluster")

	agentYAML := string(agent.GetSveltosAgentYAML())
	agentYAML = prepareSveltosAgentYAML(agentYAML, clusterNamespace, clusterName, mode, clusterType, watchNamespaces)

	return deploySveltosAgentResources(ctx, clusterNamespace, clusterName, classifierName,
		remoteRestConfig, agentYAML, nil, patches, isPullMode, logger)
}

func upgradeSveltosApplierInManagedCluster(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("upgrade sveltos-applier in the managed cluster")

	patches, err := getSveltosApplierPatches(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	watchNamespaces, err := getAgentWatchNamespaces(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	agentYAML := string(agent.GetSveltosApplierAML())
	agentYAML = prepareSveltosApplierYAML(agentYAML, clusterNamespace, clusterName, clusterType, watchNamespaces)

	return deploySveltosApplierResources(ctx, clusterNamespace, clusterName, classifierName,
		agentYAML, patches, logger)
}

func deploySveltosAgentInManagementCluster(ctx context.Context, restConfig *rest.Config, c client.Client,
	clusterNamespace, clusterName, classifierName, mode string, clusterType libsveltosv1beta1.ClusterType,
	patches []libsveltosv1beta1.Patch, watchNamespaces []string, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("deploy sveltos-agent in the management cluster")

	agentYAML := string(agent.GetSveltosAgentInMgmtClusterYAML())
	agentYAML = prepareSveltosAgentYAML(agentYAML, clusterNamespace, clusterName, mode, clusterType, watchNamespaces)

	// Following labels are added on the objects representing the drift-detection-manager
	// for this cluster.
	lbls := getSveltosAgentLabels(clusterNamespace, clusterName, clusterType)
	name, err := getSveltosAgentDeploymentName(ctx, restConfig, clusterNamespace, clusterName, clusterType, lbls)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get name for sveltos-agent deployment")
		return err
	}

	agentYAML = strings.ReplaceAll(agentYAML, "$NAME", name)
	return deploySveltosAgentResources(ctx, clusterNamespace, clusterName, classifierName,
		restConfig, agentYAML, lbls, patches, false, logger)
}

// updateResourceNamespace sets the namespace on a resource that requires it.
// For Namespace resources the metadata.name is updated (the namespace is its identity).
// For namespaced resources the object metadata namespace is updated.
// For ClusterRoleBinding the subjects are also patched: the resource is cluster-scoped so
// GetNamespace() returns "" and the plain SetNamespace call would not reach it, but each
// ServiceAccount subject still carries an explicit namespace that must match the actual
// location of the ServiceAccount.
func updateResourceNamespace(policy *unstructured.Unstructured, namespace string) error {
	if policy.GetKind() == namespaceKind {
		policy.SetName(namespace)
		return nil
	}

	if policy.GetNamespace() != "" {
		policy.SetNamespace(namespace)
	}

	if policy.GetKind() != clusterRoleBindingKind {
		return nil
	}

	subjects, found, err := unstructured.NestedSlice(policy.Object, "subjects")
	if err != nil || !found {
		return err
	}

	for i := range subjects {
		subject, ok := subjects[i].(map[string]interface{})
		if !ok {
			continue
		}
		if subject["kind"] == "ServiceAccount" {
			subject["namespace"] = namespace
			subjects[i] = subject
		}
	}

	return unstructured.SetNestedSlice(policy.Object, subjects, "subjects")
}

func deploySveltosAgentResources(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	restConfig *rest.Config, agentYAML string, lbls map[string]string, patches []libsveltosv1beta1.Patch,
	isPullMode bool, logger logr.Logger) error {

	resources := make(map[string][]unstructured.Unstructured)
	index := sveltosAgent
	resources[index] = []unstructured.Unstructured{}

	elements, err := deployer.CustomSplit(agentYAML)
	if err != nil {
		return err
	}
	for i := range elements {
		policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to parse sveltos agent yaml")
			return err
		}

		if lbls != nil {
			// Add extra labels
			currentLabels := policy.GetLabels()
			if currentLabels == nil {
				currentLabels = make(map[string]string)
			}
			for k := range lbls {
				currentLabels[k] = lbls[k]
			}
			policy.SetLabels(currentLabels)

			if policy.GetKind() == deploymentKind {
				policy, err = addTemplateSpecLabels(policy, lbls)
				if err != nil {
					logger.V(logs.LogInfo).Error(err, "failed to set deployment spec.template.labels")
					return err
				}
			}
		}

		if err := updateResourceNamespace(policy, getSveltosNamespace()); err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to update resource namespace")
			return err
		}

		var referencedUnstructured []*unstructured.Unstructured
		if len(patches) > 0 {
			logger.V(logs.LogInfo).Info("Patch sveltos-agent resources")
			p := &patcher.CustomPatchPostRenderer{Patches: patches}
			referencedUnstructured, err = p.RunUnstructured(
				[]*unstructured.Unstructured{policy},
			)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to patch sveltos-agent")
				return err
			}
		} else {
			referencedUnstructured = append(referencedUnstructured, policy)
		}

		if isPullMode {
			resources[index] = append(resources[index], convertPointerSliceToValueSlice(referencedUnstructured)...)
		} else {
			err = deploySveltosAgentPatchedResources(ctx, restConfig, referencedUnstructured, logger)
			if err != nil {
				return err
			}
		}
	}

	// This means SveltosCluster is in pull mode
	if isPullMode {
		err = pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
			libsveltosv1beta1.ClassifierKind, classifierName, libsveltosv1beta1.FeatureClassifier, resources, true, logger)
		if err != nil {
			return err
		}
	}

	return nil
}

func deploySveltosApplierResources(ctx context.Context, clusterNamespace, clusterName, classifierName string,
	agentYAML string, patches []libsveltosv1beta1.Patch, logger logr.Logger) error {

	resources := make(map[string][]unstructured.Unstructured)
	index := sveltosApplier
	resources[index] = []unstructured.Unstructured{}

	elements, err := deployer.CustomSplit(agentYAML)
	if err != nil {
		return err
	}
	for i := range elements {
		policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to parse sveltos applier yaml")
			return err
		}

		if err := updateResourceNamespace(policy, getSveltosNamespace()); err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to update resource namespace")
			return err
		}

		var referencedUnstructured []*unstructured.Unstructured
		if len(patches) > 0 {
			logger.V(logs.LogDebug).Info("Patch sveltos-applier resources")
			p := &patcher.CustomPatchPostRenderer{Patches: patches}
			referencedUnstructured, err = p.RunUnstructured(
				[]*unstructured.Unstructured{policy},
			)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to patch sveltos-applier")
				return err
			}
		} else {
			referencedUnstructured = append(referencedUnstructured, policy)
		}

		resources[index] = append(resources[index], convertPointerSliceToValueSlice(referencedUnstructured)...)
	}

	return pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		libsveltosv1beta1.ClassifierKind, classifierName, libsveltosv1beta1.FeatureClassifier, resources, true, logger)
}

func deploySveltosAgentPatchedResources(ctx context.Context, restConfig *rest.Config,
	referencedUnstructured []*unstructured.Unstructured, logger logr.Logger) error {

	for i := range referencedUnstructured {
		policy := referencedUnstructured[i]
		dr, err := k8s_utils.GetDynamicResourceInterface(restConfig, policy.GroupVersionKind(), policy.GetNamespace())
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get dynamic client")
			return err
		}

		options := metav1.ApplyOptions{
			FieldManager: getAgentFieldManager(policy),
			Force:        true,
		}

		_, err = dr.Apply(ctx, policy.GetName(), policy, options)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to apply policy Kind: %s Name: %s: %v",
				policy.GetKind(), policy.GetName(), err))
			return err
		}
	}

	return nil
}

func getSveltosAgentLabels(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) map[string]string {

	// Following labels are added on the objects representing the
	// sveltos-agent for this cluster.
	lbls := make(map[string]string)
	lbls[sveltosAgentClusterNamespaceLabel] = clusterNamespace
	lbls[sveltosAgentClusterNameLabel] = clusterName
	lbls[sveltosAgentClusterTypeLabel] = strings.ToLower(string(clusterType))
	lbls[sveltosAgentFeatureLabelKey] = sveltosAgent
	return lbls
}

// Generate unique name for sveltos-agent

// getSveltosAgentDeploymentName returns the name for a given sveltos-agent deployment
// started in the management cluster for a given cluster.
func getSveltosAgentDeploymentName(ctx context.Context, restConfig *rest.Config,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, lbls map[string]string,
) (name string, err error) {

	labelSelector := metav1.LabelSelector{
		MatchLabels: lbls,
	}

	// Create a new ListOptions object.
	listOptions := metav1.ListOptions{
		LabelSelector: labels.Set(labelSelector.MatchLabels).String(),
	}

	// Create a new ClientSet using the RESTConfig.
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return "", err
	}

	// using client and a List would require permission at cluster level. So using clientset instead
	deployments, err := clientset.AppsV1().Deployments(getSveltosAgentNamespace(getSveltosNamespace())).
		List(ctx, listOptions)
	if err != nil {
		return "", err
	}

	objects := make([]client.Object, len(deployments.Items))
	for i := range deployments.Items {
		objects[i] = &deployments.Items[i]
	}

	return getInstantiatedObjectName(ctx, objects, clusterNamespace, clusterName, clusterType)
}

func getInstantiatedObjectName(ctx context.Context, objects []client.Object, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) (name string, err error) {

	prefix := "sveltos-agent-"
	switch len(objects) {
	case 0:
		// no cluster exist yet. Return random name.
		const nameLength = 20
		name = prefix + util.RandomString(nameLength)

		manager, tmpErr := keymanager.GetKeyManagerInstance(ctx, getManagementClusterClient())
		if tmpErr != nil {
			return "", tmpErr
		}
		// Register the name with keymanager. This makes sure only one name can be register per
		// managed cluster. If following returns an error, it means from the time this Classifier instance
		// queried for existence of the sveltos-agent deployment, till here, another Classifier instance
		// created the sveltos-agent deployment. In such a case, return an error from here so next reconciliation
		// will use the existing sveltos-agent deployment.
		err = manager.RegisterSveltosAgentDeploymentName(name, clusterNamespace, clusterName, clusterType)
		if err != nil {
			return "", err
		}
		err = nil
	case 1:
		name = objects[0].GetName()
		err = nil
	default:
		err = fmt.Errorf("more than one resource")
	}
	return name, err
}

// removeSveltosAgentFromManagementCluster removes the sveltos-agent resources
// installed in the management cluster for the cluster: clusterType:clusterNamespace/clusterName
func removeSveltosAgentFromManagementCluster(ctx context.Context,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) error {

	// A cluster served by a group leaves it: the group sveltos-agent is removed only when it was
	// the last cluster of the group. Idempotent: a no-op for a cluster not in any group.
	err := removeClusterFromSveltosAgentGroups(ctx, getManagementClusterClient(), getManagementClusterConfig(),
		clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	// Get YAML containing sveltos-agent resources. Only used below to determine the resource
	// identity to delete, not actually deployed, so the substituted arg values (watchNamespaces
	// included) don't matter here -- nil is fine.
	agentYAML := string(agent.GetSveltosAgentInMgmtClusterYAML())
	agentYAML = prepareSveltosAgentYAML(agentYAML, clusterNamespace, clusterName, "", clusterType, nil)

	// Classifier deploys sveltos-agent resources for each cluster.
	lbls := getSveltosAgentLabels(clusterNamespace, clusterName, clusterType)
	name, err := getSveltosAgentDeploymentName(ctx, getManagementClusterConfig(),
		clusterNamespace, clusterName, clusterType, lbls)
	if err != nil {
		logger.V(logs.LogInfo).Error(err,
			"failed to get name for sveltos-agent deployment name")
		return err
	}

	agentYAML = strings.ReplaceAll(agentYAML, "$NAME", name)

	restConfig := getManagementClusterConfig()

	const separator = "---"
	elements := strings.Split(agentYAML, separator)
	for i := range elements {
		policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to parse sveltos-agent yaml")
			return err
		}

		if policy.GetKind() == namespaceKind {
			policy.SetName(getSveltosNamespace())
		} else if policy.GetNamespace() != "" {
			policy.SetNamespace(getSveltosNamespace())
		}

		dr, err := k8s_utils.GetDynamicResourceInterface(restConfig, policy.GroupVersionKind(), policy.GetNamespace())
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get dynamic client")
			return err
		}

		err = dr.Delete(ctx, policy.GetName(), metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to delete resource %s:%s/%s: %v",
				policy.GetKind(), policy.GetNamespace(), policy.GetName(), err))
		}
	}

	if manager, err := keymanager.GetKeyManagerInstance(ctx, getManagementClusterClient()); err != nil {
		return err
	} else {
		manager.RemoveSveltosAgentDeploymentName(clusterNamespace, clusterName, clusterType)
	}

	// Propagate the error here (unlike the deletes in the loop above): cleanClusterStaleResources
	// turns this into a requeue, so it gets retried via the reconciler and the periodic sweep
	// instead of leaving the version ConfigMap behind for good.
	if err := sveltos_upgrade.DeleteSveltosAgentVersion(ctx, getManagementClusterClient(), getSveltosNamespace(),
		clusterNamespace, clusterName, clusterType, true, logger); err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to delete sveltos-agent version configMap: %v", err))
		return err
	}

	return nil
}

// getPatchFromConfigMapEntry parses a single ConfigMap entry into a Patch.
// The entry can either be a structured libsveltosv1beta1.Patch document (with a
// "patch" field and an optional "target"), or a legacy bare patch (the raw
// StrategicMerge/JSON6902 content, with no "patch" wrapper). Each entry is
// evaluated independently so a ConfigMap can mix both formats across its keys.
func getPatchFromConfigMapEntry(key, value string, logger logr.Logger) libsveltosv1beta1.Patch {
	patch := &libsveltosv1beta1.Patch{}
	err := yaml.Unmarshal([]byte(value), patch)
	if err != nil || patch.Patch == "" {
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("key %s is not a structured Patch (%v), "+
				"treating it as a legacy patch", key, err))
		}
		// Not a structured Patch document (or "patch" field is missing/empty). Fall back to
		// treating the whole entry as a legacy, bare patch.
		patch = &libsveltosv1beta1.Patch{
			Patch: value,
		}
	}

	if patch.Target == nil {
		patch.Target = &libsveltosv1beta1.PatchSelector{
			Kind:  deploymentKind,
			Group: appsGroup,
		}
	}

	return *patch
}

func getPatchesFromConfigMap(configMap *corev1.ConfigMap, logger logr.Logger,
) ([]libsveltosv1beta1.Patch, error) {

	patches := make([]libsveltosv1beta1.Patch, 0)
	for k := range configMap.Data {
		patches = append(patches, getPatchFromConfigMapEntry(k, configMap.Data[k], logger))
	}

	return patches, nil
}

func getSveltosAgentPatchesNew(ctx context.Context, c client.Client,
	configMapNamespace, configMapName string, logger logr.Logger,
) ([]libsveltosv1beta1.Patch, error) {

	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: configMapNamespace, Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	return getPatchesFromConfigMap(configMap, logger)
}

func getSveltosApplierPatchesNew(ctx context.Context, c client.Client,
	configMapNamespace, configMapName string, logger logr.Logger,
) ([]libsveltosv1beta1.Patch, error) {

	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: configMapNamespace, Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	return getPatchesFromConfigMap(configMap, logger)
}

func getSveltosAgentPatchesOld(ctx context.Context, c client.Client,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	patches := make([]libsveltosv1beta1.Patch, 0)
	configMapName := getSveltosAgentConfigMap()
	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: getSveltosNamespace(), Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	for k := range configMap.Data {
		// Only Deployment can be patched
		patch := libsveltosv1beta1.Patch{
			Patch: configMap.Data[k],
			Target: &libsveltosv1beta1.PatchSelector{
				Kind:  deploymentKind,
				Group: appsGroup,
			},
		}
		patches = append(patches, patch)
	}

	return patches, nil
}

func getSveltosApplierPatchesOld(ctx context.Context, c client.Client,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	patches := make([]libsveltosv1beta1.Patch, 0)
	configMapName := getSveltosApplierConfigMap()
	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: getSveltosNamespace(), Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	for k := range configMap.Data {
		// Only Deployment can be patched
		patch := libsveltosv1beta1.Patch{
			Patch: configMap.Data[k],
			Target: &libsveltosv1beta1.PatchSelector{
				Kind:  deploymentKind,
				Group: appsGroup,
			},
		}
		patches = append(patches, patch)
	}

	return patches, nil
}

func getSveltosAgentPatches(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	patches, err := getPerClusterPatches(ctx, c, sveltosAgentOverrideAnnotation, clusterNamespace,
		clusterName, clusterType, logger)
	if err != nil {
		return nil, err
	}
	if patches != nil {
		return patches, nil
	}

	return getGlobalSveltosAgentPatches(ctx, c, logger)
}

// getGlobalSveltosAgentPatches returns the patches that apply to every sveltos-agent
func getGlobalSveltosAgentPatches(ctx context.Context, c client.Client,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	configMapName := getSveltosAgentConfigMap()
	patches, err := getSveltosAgentPatchesNew(ctx, c, getSveltosNamespace(), configMapName, logger)
	if err == nil {
		return patches, nil
	}

	return getSveltosAgentPatchesOld(ctx, c, logger)
}

func getSveltosApplierPatches(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	patches, err := getPerClusterPatches(ctx, c, sveltosApplierOverrideAnnotation, clusterNamespace,
		clusterName, clusterType, logger)
	if err != nil {
		return nil, err
	}
	if patches != nil {
		return patches, nil
	}

	configMapName := getSveltosApplierConfigMap()
	patches, err = getSveltosApplierPatchesNew(ctx, c, getSveltosNamespace(), configMapName, logger)
	if err == nil {
		return patches, nil
	}

	return getSveltosApplierPatchesOld(ctx, c, logger)
}

// getAgentWatchNamespaces reads agentWatchNamespacesAnnotation off the Cluster/SveltosCluster
// instance and returns the comma-separated namespace list it names, split and trimmed. Returns
// nil, nil (not an error) when the Cluster, the annotation, or its value is missing, same
// contract as getPerClusterPatches. sveltos-agent itself only honors this outside managed-cluster
// mode (see resolveScopedNamespaces in its own main.go), so callers here don't need to
// special-case agentless vs. managed-cluster mode: passing the value through unconditionally is
// harmless when sveltos-agent is deployed in the managed cluster.
func getAgentWatchNamespaces(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]string, error) {

	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	annos := cluster.GetAnnotations()
	if annos == nil {
		return nil, nil
	}

	value, ok := annos[agentWatchNamespacesAnnotation]
	if !ok || value == "" {
		return nil, nil
	}

	var namespaces []string
	for _, ns := range strings.Split(value, ",") {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			namespaces = append(namespaces, ns)
		}
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("got watch-namespaces %v from annotation %s",
		namespaces, agentWatchNamespacesAnnotation))
	return namespaces, nil
}

func addTemplateSpecLabels(u *unstructured.Unstructured, lbls map[string]string) (*unstructured.Unstructured, error) {
	var deployment appsv1.Deployment
	err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), &deployment)
	if err != nil {
		return nil, err
	}

	if deployment.Spec.Template.Labels == nil {
		deployment.Spec.Template.Labels = map[string]string{}
	}
	for k := range lbls {
		deployment.Spec.Template.Labels[k] = lbls[k]
	}

	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&deployment)
	if err != nil {
		return nil, err
	}

	var uDeployment unstructured.Unstructured
	uDeployment.SetUnstructuredContent(content)
	return &uDeployment, nil
}

func prepareSetters(classifier *libsveltosv1beta1.Classifier, configurationHash []byte) []pullmode.Option {
	setters := make([]pullmode.Option, 0)
	setters = append(setters, pullmode.WithRequestorHash(configurationHash))
	sourceRef := corev1.ObjectReference{
		APIVersion: classifier.APIVersion,
		Kind:       classifier.Kind,
		Name:       classifier.Name,
		UID:        classifier.UID,
	}

	setters = append(setters, pullmode.WithSourceRef(&sourceRef))

	return setters
}

func getPerClusterPatches(ctx context.Context, c client.Client,
	annotationKey, clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	var cluster client.Object
	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	// get annotation
	annos := cluster.GetAnnotations()
	if annos == nil {
		return nil, nil // No annotation, no override
	}

	configMapRef, ok := annos[annotationKey]
	if !ok || configMapRef == "" {
		return nil, nil // Annotation present but empty, or not present
	}

	cmInfo, err := getConfigMapNamespacedName(configMapRef, clusterNamespace)
	if err != nil {
		logger.Error(nil, "invalid configMap reference format in annotation",
			"annotation", annotationKey, "value", configMapRef)
		return nil, fmt.Errorf("invalid configMap reference format: %s. Expected <namespace>/<name> or just <name>",
			configMapRef)
	}

	configMapNamespace := cmInfo.Namespace
	configMapName := cmInfo.Name

	patches, err := getSveltosApplierPatchesNew(ctx, c, configMapNamespace, configMapName, logger)
	if err != nil {
		// The error is not logged here: it is returned with its context, recorded as the failure message of
		// the cluster in the ClassifierReport and reported by the caller. Logging it here as well would
		// repeat it, on every retry.
		return nil, fmt.Errorf("failed to get ConfigMap %s/%s referenced by annotation %s: %w",
			configMapNamespace, configMapName, annotationKey, err)
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("got patches from ConfigMap %s/%s",
		configMapNamespace, configMapName))
	return patches, nil
}

// getAgentFieldManager returns the field manager to use when applying a Sveltos agent manifest.
// A ClusterProfile can manage the Namespace the agents are deployed in (to set Pod Security labels
// for instance). libsveltos applies ClusterProfile resources with the applyPatchFieldManager. If the
// agent manifest, whose Namespace has no labels, were applied with the same manager and force, the
// labels set by the ClusterProfile would be removed. Namespace is the only object that needs a
// distinct manager: other objects are owned by the agent deployment alone, and keeping
// applyPatchFieldManager for them avoids leaving fields owned by a manager that no longer applies them.
func getAgentFieldManager(policy *unstructured.Unstructured) string {
	if policy.GetKind() == namespaceKind {
		return agentNamespaceFieldManager
	}
	return applyPatchFieldManager
}
