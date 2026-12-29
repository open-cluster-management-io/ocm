package importer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openshift/api"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourcehelper"
	"github.com/openshift/library-go/pkg/operator/resource/resourcemerge"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	clusterclientset "open-cluster-management.io/api/client/cluster/clientset/versioned"
	clusterinformerv1 "open-cluster-management.io/api/client/cluster/informers/externalversions/cluster/v1"
	clusterlisterv1 "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	operatorclient "open-cluster-management.io/api/client/operator/clientset/versioned"
	v1 "open-cluster-management.io/api/cluster/v1"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	"open-cluster-management.io/ocm/pkg/common/helpers"
	"open-cluster-management.io/ocm/pkg/common/queue"
	commonrecorder "open-cluster-management.io/ocm/pkg/common/recorder"
	"open-cluster-management.io/ocm/pkg/operator/helpers/chart"
	cloudproviders "open-cluster-management.io/ocm/pkg/registration/hub/importer/providers"
)

const (
	klusterletNamespace             = "open-cluster-management-agent"
	ManagedClusterConditionImported = "ManagedClusterImportSucceeded"

	// KlusterletConfigHashAnnotation is set on a managed cluster. Its value is the hash of the klusterlet
	// chart config applied to the cluster. The klusterlet is applied again when the hash of the current
	// config differs from it.
	KlusterletConfigHashAnnotation = "open-cluster-management.io/klusterlet-config-hash"
	// klusterletConfigHashPending is the value of KlusterletConfigHashAnnotation from just before the
	// klusterlet is applied until the apply succeeds. A failure in between then never leaves the hash of
	// a config that differs from the one on the cluster.
	klusterletConfigHashPending = "pending"

	// clusterImportConfigSecret is the name of the secret containing cluster import configuration
	clusterImportConfigSecret = "cluster-import-config"
	// valuesYamlKey is the key for the values.yaml data in the cluster import config secret
	valuesYamlKey = "values.yaml"
)

var (
	genericScheme = runtime.NewScheme()
	genericCodecs = serializer.NewCodecFactory(genericScheme)
	genericCodec  = genericCodecs.UniversalDeserializer()
)

func init() {
	utilruntime.Must(api.InstallKube(genericScheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(genericScheme))
	utilruntime.Must(operatorv1.Install(genericScheme))
}

// KlusterletConfigRenderer renders config for the klusterlet chart.
// Contract:
// - Overlay onto the provided config and return it; do not replace it with a fresh struct.
// - Preserve fields already populated by the caller unless explicitly overridden.
// - Must return a non-nil config if err is nil.
type KlusterletConfigRenderer func(
	ctx context.Context, cluster *v1.ManagedCluster, config *chart.KlusterletChartConfig) (*chart.KlusterletChartConfig, error)

type Importer struct {
	providers     []cloudproviders.Interface
	clusterClient clusterclientset.Interface
	clusterLister clusterlisterv1.ManagedClusterLister
	renders       []KlusterletConfigRenderer
	patcher       patcher.Patcher[*v1.ManagedCluster, v1.ManagedClusterSpec, v1.ManagedClusterStatus]
}

// NewImporter creates an auto import controller
func NewImporter(
	renders []KlusterletConfigRenderer,
	clusterClient clusterclientset.Interface,
	clusterInformer clusterinformerv1.ManagedClusterInformer,
	providers []cloudproviders.Interface) factory.Controller {
	controllerName := "managed-cluster-importer"
	syncCtx := factory.NewSyncContext(controllerName)

	i := &Importer{
		providers:     providers,
		clusterClient: clusterClient,
		clusterLister: clusterInformer.Lister(),
		renders:       renders,
		patcher: patcher.NewPatcher[
			*v1.ManagedCluster, v1.ManagedClusterSpec, v1.ManagedClusterStatus](
			clusterClient.ClusterV1().ManagedClusters()),
	}

	for _, provider := range providers {
		provider.Register(syncCtx)
	}

	return factory.New().WithInformersQueueKeysFunc(queue.QueueKeyByMetaName, clusterInformer.Informer()).
		WithSyncContext(syncCtx).WithSync(i.sync).ToController(controllerName)
}

func (i *Importer) sync(ctx context.Context, syncCtx factory.SyncContext, clusterName string) error {
	logger := klog.FromContext(ctx).WithValues("managedClusterName", clusterName)
	logger.V(4).Info("Reconciling key")

	cluster, err := i.clusterLister.Get(clusterName)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return err
	}

	// If the cluster is in terminating state, skip the reconcile
	if !cluster.DeletionTimestamp.IsZero() {
		return nil
	}

	// get provider from the provider list
	var provider cloudproviders.Interface
	for _, p := range i.providers {
		if p.IsManagedClusterOwner(cluster) {
			provider = p
			break
		}
	}
	if provider == nil {
		logger.V(2).Info("provider not found for cluster", "cluster", cluster.Name)
		return nil
	}

	newCluster := cluster.DeepCopy()
	newCluster, err = i.reconcile(ctx, logger, syncCtx.Recorder(), provider, newCluster)
	updated, updatedErr := i.patcher.PatchStatus(ctx, newCluster, newCluster.Status, cluster.Status)
	if updatedErr != nil {
		return updatedErr
	}
	if updated {
		syncCtx.Recorder().Eventf(ctx,
			"ManagedClusterImported", "managed cluster %s is imported", clusterName)
	}
	// reconcile changes either the status or the annotation, never both, so the resourceVersion read
	// from the cache is still the current one here.
	if _, updatedErr = i.patcher.PatchLabelAnnotations(
		ctx, newCluster, newCluster.ObjectMeta, cluster.ObjectMeta); updatedErr != nil {
		return updatedErr
	}
	var rqe helpers.RequeueError
	if err != nil && errors.As(err, &rqe) {
		syncCtx.Queue().AddAfter(clusterName, rqe.RequeueTime)
		return nil
	}

	return err
}

func (i *Importer) reconcile(
	ctx context.Context,
	logger klog.Logger,
	recorder events.Recorder,
	provider cloudproviders.Interface,
	cluster *v1.ManagedCluster) (*v1.ManagedCluster, error) {
	recorderWrapper := commonrecorder.NewEventsRecorderWrapper(ctx, recorder)

	appliedHash, recorded := cluster.Annotations[KlusterletConfigHashAnnotation]
	if appliedHash != klusterletConfigHashPending {
		imported := meta.IsStatusConditionTrue(cluster.Status.Conditions, ManagedClusterConditionImported)
		if recorded || imported {
			// The klusterlet was applied before. It is applied again only when its config changes, so
			// render the config before connecting to the cluster.
			_, configHash, err := i.renderConfig(ctx, cluster)
			switch {
			case apierrors.IsNotFound(err):
				// The config was removed after the import, e.g. the cluster-import-config secret was
				// deleted. There is nothing to apply.
				return cluster, nil
			case err != nil:
				// Keep the condition. The klusterlet on the cluster is not affected by this failure.
				return cluster, err
			}
			if !recorded {
				// The cluster was imported by a version that did not record the hash. Take the current
				// config as the applied one without touching the cluster, so that upgrading the hub does
				// not re-apply the klusterlet to every cluster.
				metav1.SetMetaDataAnnotation(&cluster.ObjectMeta, KlusterletConfigHashAnnotation, configHash)
				return cluster, nil
			}
			if appliedHash == configHash {
				meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
					Type:   ManagedClusterConditionImported,
					Status: metav1.ConditionTrue,
					Reason: "ImportSucceed",
				})
				return cluster, nil
			}
		}
		// The klusterlet is going to be applied. Record that first; the sync triggered by this change
		// applies it.
		metav1.SetMetaDataAnnotation(
			&cluster.ObjectMeta, KlusterletConfigHashAnnotation, klusterletConfigHashPending)
		return cluster, nil
	}

	clients, err := provider.Clients(ctx, cluster)
	if err != nil {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   ManagedClusterConditionImported,
			Status: metav1.ConditionFalse,
			Reason: "KubeConfigGetFailed",
			Message: fmt.Sprintf("failed to get kubeconfig. See errors:\n%s",
				err.Error()),
		})
		return cluster, err
	}

	if clients == nil {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:    ManagedClusterConditionImported,
			Status:  metav1.ConditionFalse,
			Reason:  "KubeConfigNotFound",
			Message: "Secret for kubeconfig is not found.",
		})
		return cluster, nil
	}

	klusterletChartConfig, configHash, err := i.renderConfig(ctx, cluster)
	if err != nil {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   ManagedClusterConditionImported,
			Status: metav1.ConditionFalse,
			Reason: "ConfigRendererFailed",
			Message: fmt.Sprintf("failed to render config. See errors:\n%s",
				err.Error()),
		})
		return cluster, err
	}
	crdObjs, rawObjs, err := chart.RenderKlusterletChart(ctx, klusterletChartConfig, klusterletNamespace)
	if err != nil {
		return cluster, err
	}
	rawManifests := append(crdObjs, rawObjs...) //nolint:gocritic

	clientHolder := resourceapply.NewKubeClientHolder(clients.KubeClient).
		WithAPIExtensionsClient(clients.APIExtClient).WithDynamicClient(clients.DynamicClient)
	cache := resourceapply.NewResourceCache()
	var results []resourceapply.ApplyResult
	for _, manifest := range rawManifests {
		requiredObj, _, err := genericCodec.Decode(manifest, nil, nil)
		if err != nil {
			logger.Error(err, "failed to decode manifest", "manifest", manifest)
			return cluster, err
		}
		result := resourceapply.ApplyResult{}
		switch t := requiredObj.(type) {
		case *appsv1.Deployment:
			result.Result, result.Changed, result.Error = resourceapply.ApplyDeployment(
				ctx, clients.KubeClient.AppsV1(), recorderWrapper, t, 0)
			results = append(results, result)
		case *operatorv1.Klusterlet:
			result.Result, result.Changed, result.Error = ApplyKlusterlet(
				ctx, clients.OperatorClient, recorder, t)
			results = append(results, result)
		default:
			tempResults := resourceapply.ApplyDirectly(ctx, clientHolder, recorderWrapper, cache,
				func(name string) ([]byte, error) {
					return manifest, nil
				},
				"manifest")
			results = append(results, tempResults...)
		}
	}

	var errs []error
	for _, result := range results {
		if result.Error != nil {
			errs = append(errs, result.Error)
		}
	}
	if len(errs) > 0 {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:   ManagedClusterConditionImported,
			Status: metav1.ConditionFalse,
			Reason: "ImportFailed",
			Message: fmt.Sprintf("failed to import the klusterlet. See errors:\n%s",
				utilerrors.NewAggregate(errs).Error()),
		})
	} else {
		// The condition turns true in the sync triggered by this change, which finds the hash recorded.
		metav1.SetMetaDataAnnotation(&cluster.ObjectMeta, KlusterletConfigHashAnnotation, configHash)
	}

	return cluster, utilerrors.NewAggregate(errs)
}

// renderConfig renders the klusterlet chart config of the cluster, and returns it with its hash.
func (i *Importer) renderConfig(
	ctx context.Context, cluster *v1.ManagedCluster) (*chart.KlusterletChartConfig, string, error) {
	klusterletChartConfig := &chart.KlusterletChartConfig{
		ReplicaCount:    1,
		CreateNamespace: true,
		Klusterlet: chart.KlusterletConfig{
			Create:      true,
			ClusterName: cluster.Name,
			ResourceRequirement: &operatorv1.ResourceRequirement{
				Type: operatorv1.ResourceQosClassDefault,
			},
		},
	}
	var err error
	for _, renderer := range i.renders {
		klusterletChartConfig, err = renderer(ctx, cluster, klusterletChartConfig)
		if err != nil {
			return nil, "", err
		}
	}
	configHash, err := klusterletConfigHash(klusterletChartConfig)
	if err != nil {
		return nil, "", err
	}
	return klusterletChartConfig, configHash, nil
}

// klusterletConfigHash returns the hash that tells whether the klusterlet chart config has changed.
// The tokens in the bootstrap kubeconfigs are left out. render-auto issues a new token on every render,
// and the agent restarts when its bootstrap kubeconfig changes, so counting the token would restart the
// agent on every sync.
func klusterletConfigHash(config *chart.KlusterletChartConfig) (string, error) {
	hashed := *config
	hashed.BootstrapHubKubeConfig = withoutTokens(config.BootstrapHubKubeConfig)
	// copy the slice, the entries of the original one are applied to the cluster
	hashed.MultiHubBootstrapHubKubeConfigs = make(
		[]chart.BootStrapKubeConfig, len(config.MultiHubBootstrapHubKubeConfigs))
	for i, kubeConfig := range config.MultiHubBootstrapHubKubeConfigs {
		kubeConfig.KubeConfig = withoutTokens(kubeConfig.KubeConfig)
		hashed.MultiHubBootstrapHubKubeConfigs[i] = kubeConfig
	}
	data, err := json.Marshal(hashed)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// withoutTokens returns the kubeconfig with the tokens removed. A kubeconfig that cannot be parsed is
// returned as it is.
func withoutTokens(kubeconfig string) string {
	config, err := clientcmd.Load([]byte(kubeconfig))
	if err != nil {
		return kubeconfig
	}
	for _, authInfo := range config.AuthInfos {
		authInfo.Token = ""
	}
	data, err := clientcmd.Write(*config)
	if err != nil {
		return kubeconfig
	}
	return string(data)
}

func ApplyKlusterlet(
	ctx context.Context,
	client operatorclient.Interface,
	recorder events.Recorder,
	required *operatorv1.Klusterlet) (*operatorv1.Klusterlet, bool, error) {
	recorderWrapper := commonrecorder.NewEventsRecorderWrapper(ctx, recorder)
	existing, err := client.OperatorV1().Klusterlets().Get(ctx, required.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		requiredCopy := required.DeepCopy()
		actual, err := client.OperatorV1().Klusterlets().Create(ctx, requiredCopy, metav1.CreateOptions{})
		resourcehelper.ReportCreateEvent(recorderWrapper, required, err)
		return actual, true, err
	}
	if err != nil {
		return nil, false, err
	}

	modified := new(false)
	existingCopy := existing.DeepCopy()
	resourcemerge.EnsureObjectMeta(modified, &existingCopy.ObjectMeta, required.ObjectMeta)

	if !*modified && equality.Semantic.DeepEqual(existingCopy.Spec, required.Spec) {
		return existingCopy, false, nil
	}

	existingCopy.Spec = required.Spec
	actual, err := client.OperatorV1().Klusterlets().Update(ctx, existingCopy, metav1.UpdateOptions{})
	resourcehelper.ReportUpdateEvent(recorderWrapper, required, err)
	return actual, true, err
}
