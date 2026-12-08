/*
 * Copyright 2022 Contributors to the Open Cluster Management project
 */

package klusterletcontroller

import (
	"context"
	"fmt"
	"strings"

	"github.com/openshift/library-go/pkg/assets"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"

	"open-cluster-management.io/ocm/manifests"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

// runtimeReconcile ensure all runtime of klusterlet is applied
type runtimeReconcile struct {
	managedClusterClients *managedClusterClients
	kubeClient            kubernetes.Interface
	recorder              events.Recorder
	cache                 resourceapply.ResourceCache
	enableSyncLabels      bool
}

func (r *runtimeReconcile) reconcile(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	if helpers.IsSingleton(config.InstallMode) {
		return r.installSingletonAgent(ctx, klusterlet, config)
	}

	return r.installAgent(ctx, klusterlet, config)
}

func (r *runtimeReconcile) installAgent(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	runtimeConfig klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	if helpers.IsHosted(runtimeConfig.InstallMode) {
		if err := r.createMissingExternalManagedKubeconfigs(ctx, klusterlet, runtimeConfig); err != nil {
			return klusterlet, reconcileStop, err
		}
	}
	// Deploy registration agent
	_, generationStatus, err := helpers.ApplyDeployment(
		ctx,
		r.kubeClient,
		klusterlet.Status.Generations,
		klusterlet.Spec.NodePlacement,
		func(name string) ([]byte, error) {
			template, err := manifests.KlusterletManifestFiles.ReadFile(name)
			if err != nil {
				return nil, err
			}
			objData := assets.MustCreateAssetFromTemplate(name, template, runtimeConfig).Data
			helpers.SetRelatedResourcesStatusesWithObj(ctx, &klusterlet.Status.RelatedResources, objData)
			return objData, nil
		},
		r.recorder,
		"klusterlet/management/klusterlet-registration-deployment.yaml")

	if err != nil {
		// TODO update condition
		return klusterlet, reconcileStop, err
	}

	helpers.SetGenerationStatuses(&klusterlet.Status.Generations, generationStatus)

	// If cluster name is empty, read cluster name from hub config secret.
	// registration-agent generated the cluster name and set it into hub config secret.
	workConfig := runtimeConfig
	if workConfig.ClusterName == "" {
		workConfig.ClusterName, err = r.getClusterNameFromHubKubeConfigSecret(ctx, runtimeConfig.AgentNamespace, klusterlet)
		if err != nil {
			return klusterlet, reconcileStop, err
		}
	}

	// The secret is absent until registration completes; the agent picks the name up on a later reconcile.
	workConfig.HubClusterName, _ = r.getHubClusterNameFromSecret(ctx, runtimeConfig.AgentNamespace)

	// Deploy work agent.
	// * work agent is scaled to 0 only when degrade is true with the reason is HubKubeConfigSecretMissing.
	//   It is to ensure a fast startup of work agent when the klusterlet is bootstrapped at the first time.
	// * The work agent should not be scaled to 0 in degraded condition with other reasons,
	//   because we still need work agent running even though the hub kubconfig is missing some certain permission.
	//   It can ensure work agent to clean up the resources defined in manifestworks when cluster is detaching from the hub.
	hubConnectionDegradedCondition := meta.FindStatusCondition(klusterlet.Status.Conditions, operatorapiv1.ConditionHubConnectionDegraded)
	if hubConnectionDegradedCondition == nil {
		workConfig.Replica = 0
	} else if hubConnectionDegradedCondition.Status == metav1.ConditionTrue &&
		strings.Contains(hubConnectionDegradedCondition.Reason, operatorapiv1.ReasonHubKubeConfigSecretMissing) {
		workConfig.Replica = 0
	}

	// Deploy work agent
	_, generationStatus, err = helpers.ApplyDeployment(
		ctx,
		r.kubeClient,
		klusterlet.Status.Generations,
		klusterlet.Spec.NodePlacement,
		func(name string) ([]byte, error) {
			template, err := manifests.KlusterletManifestFiles.ReadFile(name)
			if err != nil {
				return nil, err
			}
			objData := assets.MustCreateAssetFromTemplate(name, template, workConfig).Data
			helpers.SetRelatedResourcesStatusesWithObj(ctx, &klusterlet.Status.RelatedResources, objData)
			return objData, nil
		},
		r.recorder,
		"klusterlet/management/klusterlet-work-deployment.yaml")

	if err != nil {
		// TODO update condition
		return klusterlet, reconcileStop, err
	}

	// clean singleton agent if there is any
	deployments := []string{fmt.Sprintf("%s-agent", runtimeConfig.KlusterletName)}
	for _, deployment := range deployments {
		err := r.kubeClient.AppsV1().Deployments(runtimeConfig.AgentNamespace).Delete(ctx, deployment, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			return klusterlet, reconcileStop, err
		}
	}

	helpers.SetGenerationStatuses(&klusterlet.Status.Generations, generationStatus)

	// TODO check progressing condition

	return klusterlet, reconcileContinue, nil
}

func (r *runtimeReconcile) installSingletonAgent(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	if helpers.IsHosted(config.InstallMode) {
		if err := r.createMissingExternalManagedKubeconfigs(ctx, klusterlet, config); err != nil {
			return klusterlet, reconcileStop, err
		}
	}

	config.HubClusterName, _ = r.getHubClusterNameFromSecret(ctx, config.AgentNamespace)

	// Deploy singleton agent
	_, generationStatus, err := helpers.ApplyDeployment(
		ctx,
		r.kubeClient,
		klusterlet.Status.Generations,
		klusterlet.Spec.NodePlacement,
		func(name string) ([]byte, error) {
			template, err := manifests.KlusterletManifestFiles.ReadFile(name)
			if err != nil {
				return nil, err
			}
			objData := assets.MustCreateAssetFromTemplate(name, template, config).Data
			helpers.SetRelatedResourcesStatusesWithObj(ctx, &klusterlet.Status.RelatedResources, objData)
			return objData, nil
		},
		r.recorder,
		"klusterlet/management/klusterlet-agent-deployment.yaml")

	if err != nil {
		// TODO update condition
		return klusterlet, reconcileStop, err
	}

	// clean registration/work if there is any
	deployments := []string{
		fmt.Sprintf("%s-registration-agent", config.KlusterletName),
		fmt.Sprintf("%s-work-agent", config.KlusterletName),
	}
	for _, deployment := range deployments {
		err := r.kubeClient.AppsV1().Deployments(config.AgentNamespace).Delete(ctx, deployment, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			return klusterlet, reconcileStop, err
		}
	}

	helpers.SetGenerationStatuses(&klusterlet.Status.Generations, generationStatus)
	return klusterlet, reconcileContinue, nil
}

// externalManagedKubeconfig is a kubeconfig secret in the agent namespace that the operator writes in hosted mode.
// It holds a token of the service account on the managed cluster.
type externalManagedKubeconfig struct {
	secretName     string
	serviceAccount string
}

func externalManagedKubeconfigs(config klusterletConfig) []externalManagedKubeconfig {
	if helpers.IsSingleton(config.InstallMode) {
		// The registration and work service accounts are the same one in SingletonHosted mode.
		return []externalManagedKubeconfig{
			{secretName: config.ExternalManagedKubeConfigAgentSecret, serviceAccount: config.WorkServiceAccount},
		}
	}
	return []externalManagedKubeconfig{
		{secretName: config.ExternalManagedKubeConfigRegistrationSecret, serviceAccount: config.RegistrationServiceAccount},
		{secretName: config.ExternalManagedKubeConfigWorkSecret, serviceAccount: config.WorkServiceAccount},
	}
}

// refreshExternalManagedKubeconfigs renews the external managed kubeconfig secrets that already exist.
// sync calls it in hosted mode before the other reconcile steps, so that a step that keeps failing cannot
// stop renewal and let the agent tokens expire. Missing secrets are left to the runtime step, because the
// service accounts they need are only applied by managedReconcile.
func (r *runtimeReconcile) refreshExternalManagedKubeconfigs(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) error {
	var errs []error
	for _, kc := range externalManagedKubeconfigs(config) {
		exists, err := r.externalManagedKubeconfigExists(ctx, klusterlet, config.AgentNamespace, kc.secretName)
		if err == nil && exists {
			err = r.createManagedClusterKubeconfig(ctx, klusterlet, config.KlusterletNamespace, config.AgentNamespace,
				kc.serviceAccount, kc.secretName, r.recorder)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.NewAggregate(errs)
}

// createMissingExternalManagedKubeconfigs creates the external managed kubeconfig secrets that do not exist yet.
// Existing secrets were already renewed by refreshExternalManagedKubeconfigs in this sync; renewing them again
// would mint a second token per secret.
func (r *runtimeReconcile) createMissingExternalManagedKubeconfigs(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) error {
	for _, kc := range externalManagedKubeconfigs(config) {
		exists, err := r.externalManagedKubeconfigExists(ctx, klusterlet, config.AgentNamespace, kc.secretName)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := r.createManagedClusterKubeconfig(ctx, klusterlet, config.KlusterletNamespace, config.AgentNamespace,
			kc.serviceAccount, kc.secretName, r.recorder); err != nil {
			return err
		}
	}
	return nil
}

func (r *runtimeReconcile) externalManagedKubeconfigExists(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	namespace, secretName string) (bool, error) {
	_, err := r.kubeClient.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	switch {
	case err == nil:
		return true, nil
	case errors.IsNotFound(err):
		return false, nil
	}
	setManagedKubeconfigFailedCondition(klusterlet, secretName, err)
	return false, err
}

func (r *runtimeReconcile) createManagedClusterKubeconfig(
	ctx context.Context,
	klusterlet *operatorapiv1.Klusterlet,
	klusterletNamespace, agentNamespace, saName, secretName string,
	recorder events.Recorder) error {
	labels := helpers.GetKlusterletAgentLabels(klusterlet, r.enableSyncLabels)

	tokenGetter := helpers.SATokenGetter(ctx, saName, klusterletNamespace, r.managedClusterClients.kubeClient)
	err := helpers.SyncKubeConfigSecret(ctx, secretName, agentNamespace, "/spoke/config/kubeconfig",
		r.managedClusterClients.kubeconfig, r.kubeClient.CoreV1(), tokenGetter, recorder, labels)
	if err != nil {
		setManagedKubeconfigFailedCondition(klusterlet, secretName, err)
	}
	return err
}

func setManagedKubeconfigFailedCondition(klusterlet *operatorapiv1.Klusterlet, secretName string, err error) {
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionKlusterletApplied, Status: metav1.ConditionFalse, Reason: operatorapiv1.ReasonKlusterletApplyFailed,
		Message: fmt.Sprintf("Failed to create managed kubeconfig secret %s with error %v", secretName, err),
	})
}

func (r *runtimeReconcile) getClusterNameFromHubKubeConfigSecret(ctx context.Context, namespace string, klusterlet *operatorapiv1.Klusterlet) (string, error) {
	hubSecret, err := r.kubeClient.CoreV1().Secrets(namespace).Get(ctx, helpers.HubKubeConfig, metav1.GetOptions{})
	if err != nil {
		meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
			Type: operatorapiv1.ConditionKlusterletApplied, Status: metav1.ConditionFalse, Reason: operatorapiv1.ReasonKlusterletApplyFailed,
			Message: fmt.Sprintf("Failed to get cluster name from hub kubeconfig secret with error %v", err),
		})
		return "", err
	}

	clusterName := hubSecret.Data["cluster-name"]
	if len(clusterName) == 0 {
		meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
			Type: operatorapiv1.ConditionKlusterletApplied, Status: metav1.ConditionFalse, Reason: operatorapiv1.ReasonKlusterletApplyFailed,
			Message: fmt.Sprintf("Failed to get cluster name from hub kubeconfig secret with error: %v", fmt.Errorf("the cluster name in the secret is empty")),
		})
		return "", fmt.Errorf("the cluster name in the secret is empty")
	}
	return string(clusterName), nil
}

func (r *runtimeReconcile) getHubClusterNameFromSecret(ctx context.Context, namespace string) (string, error) {
	hubSecret, err := r.kubeClient.CoreV1().Secrets(namespace).Get(ctx, helpers.HubKubeConfig, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	kubeconfigData := hubSecret.Data["kubeconfig"]
	if len(kubeconfigData) == 0 {
		return "", fmt.Errorf("kubeconfig not found in hub-kubeconfig-secret")
	}
	config, err := clientcmd.Load(kubeconfigData)
	if err != nil {
		return "", err
	}
	ctxObj, ok := config.Contexts[config.CurrentContext]
	if !ok || ctxObj == nil {
		return "", fmt.Errorf("current context not found in hub kubeconfig")
	}
	return ctxObj.Cluster, nil
}

func (r *runtimeReconcile) clean(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	deployments := []string{
		fmt.Sprintf("%s-registration-agent", config.KlusterletName),
		fmt.Sprintf("%s-work-agent", config.KlusterletName),
	}
	if helpers.IsSingleton(klusterlet.Spec.DeployOption.Mode) {
		deployments = []string{fmt.Sprintf("%s-agent", config.KlusterletName)}
	}
	for _, deployment := range deployments {
		err := r.kubeClient.AppsV1().Deployments(config.AgentNamespace).Delete(ctx, deployment, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			return klusterlet, reconcileStop, err
		}
		r.recorder.Eventf(ctx, "DeploymentDeleted", "deployment %s is deleted", deployment)
	}

	return klusterlet, reconcileContinue, nil
}
