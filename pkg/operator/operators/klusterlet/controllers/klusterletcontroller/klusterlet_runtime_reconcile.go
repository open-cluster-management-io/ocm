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

	// Set by refreshExternalManagedKubeconfigs, which sync runs before the reconcilers in hosted mode.
	externalManagedKubeconfigsRefreshed bool
	pendingExternalManagedKubeconfigs   []externalManagedKubeconfig
}

const externalManagedKubeconfigPath = "/spoke/config/kubeconfig"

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
		if err := r.syncPendingExternalManagedKubeconfigs(ctx, klusterlet, runtimeConfig); err != nil {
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
	switch {
	case runtimeConfig.RegistrationDriver.AuthType == operatorapiv1.SPIFFEAuthType:
		// The work agent has its own SVID and waits for it by itself; there is no hub kubeconfig
		// Secret to wait for.
	case hubConnectionDegradedCondition == nil:
		workConfig.Replica = 0
	case hubConnectionDegradedCondition.Status == metav1.ConditionTrue &&
		strings.Contains(hubConnectionDegradedCondition.Reason, operatorapiv1.ReasonHubKubeConfigSecretMissing):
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
		if err := r.syncPendingExternalManagedKubeconfigs(ctx, klusterlet, config); err != nil {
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
// stop renewal and let the agent tokens expire. Secrets that are missing, or whose service account is missing on
// the managed cluster, are left pending for the runtime step, because managedReconcile applies the service
// accounts.
func (r *runtimeReconcile) refreshExternalManagedKubeconfigs(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) error {
	r.externalManagedKubeconfigsRefreshed = true
	r.pendingExternalManagedKubeconfigs = nil
	var errs []error
	for _, kc := range externalManagedKubeconfigs(config) {
		secret, err := r.kubeClient.CoreV1().Secrets(config.AgentNamespace).Get(ctx, kc.secretName, metav1.GetOptions{})
		switch {
		case errors.IsNotFound(err):
			r.pendingExternalManagedKubeconfigs = append(r.pendingExternalManagedKubeconfigs, kc)
			continue
		case err == nil:
			err = helpers.SyncExistingKubeConfigSecret(ctx, secret, externalManagedKubeconfigPath, r.managedClusterClients.kubeconfig,
				r.kubeClient.CoreV1(), r.tokenGetter(ctx, config, kc), r.recorder,
				helpers.GetKlusterletAgentLabels(klusterlet, r.enableSyncLabels))
			if errors.IsNotFound(err) {
				// The service account is gone, for example because the klusterlet namespace was deleted on the
				// managed cluster. managedReconcile recreates it, and the runtime step then renews the token.
				r.pendingExternalManagedKubeconfigs = append(r.pendingExternalManagedKubeconfigs, kc)
				continue
			}
		}
		if err != nil {
			errs = append(errs, externalManagedKubeconfigFailed(klusterlet, kc.secretName, err))
		}
	}
	return utilerrors.NewAggregate(errs)
}

// syncPendingExternalManagedKubeconfigs creates or renews the secrets that refreshExternalManagedKubeconfigs left
// pending in this sync. The others were already renewed there; syncing them again would mint a second token
// per secret.
func (r *runtimeReconcile) syncPendingExternalManagedKubeconfigs(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) error {
	pending := r.pendingExternalManagedKubeconfigs
	if !r.externalManagedKubeconfigsRefreshed {
		// Nothing was renewed or found missing in this sync, so sync every secret rather than none: a missing
		// secret would otherwise never be created, and the agents would wait for it without any error.
		pending = externalManagedKubeconfigs(config)
	}
	for _, kc := range pending {
		err := helpers.SyncKubeConfigSecret(ctx, kc.secretName, config.AgentNamespace, externalManagedKubeconfigPath,
			r.managedClusterClients.kubeconfig, r.kubeClient.CoreV1(), r.tokenGetter(ctx, config, kc), r.recorder,
			helpers.GetKlusterletAgentLabels(klusterlet, r.enableSyncLabels))
		if err != nil {
			return externalManagedKubeconfigFailed(klusterlet, kc.secretName, err)
		}
	}
	return nil
}

func (r *runtimeReconcile) tokenGetter(ctx context.Context, config klusterletConfig, kc externalManagedKubeconfig) helpers.TokenGetterFunc {
	return helpers.SATokenGetter(ctx, kc.serviceAccount, config.KlusterletNamespace, r.managedClusterClients.kubeClient)
}

// externalManagedKubeconfigFailed records err in the Applied condition and returns it wrapped with the secret
// name, so that an aggregate of several failures still says which secret each one belongs to.
func externalManagedKubeconfigFailed(klusterlet *operatorapiv1.Klusterlet, secretName string, err error) error {
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionKlusterletApplied, Status: metav1.ConditionFalse, Reason: operatorapiv1.ReasonKlusterletApplyFailed,
		Message: fmt.Sprintf("Failed to sync managed kubeconfig secret %s: %v", secretName, err),
	})
	return fmt.Errorf("failed to sync managed kubeconfig secret %s: %w", secretName, err)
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
