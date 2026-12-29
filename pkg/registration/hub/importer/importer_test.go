package importer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	fakeapiextensions "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	fakeclusterclient "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	fakeoperatorclient "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	"open-cluster-management.io/ocm/pkg/common/helpers"
	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers/chart"
	"open-cluster-management.io/ocm/pkg/registration/hub/importer/providers"
)

func TestSync(t *testing.T) {
	now := metav1.Now()
	_, configHash, err := (&Importer{}).renderConfig(
		t.Context(), &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}})
	if err != nil {
		t.Fatal(err)
	}
	// patchedCluster returns the content of the only patch.
	patchedCluster := func(t *testing.T, actions []clienttesting.Action) *clusterv1.ManagedCluster {
		testingcommon.AssertActions(t, actions, "patch")
		managedCluster := &clusterv1.ManagedCluster{}
		if err := json.Unmarshal(actions[0].(clienttesting.PatchAction).GetPatch(), managedCluster); err != nil {
			t.Fatal(err)
		}
		return managedCluster
	}
	// assertHashPatched asserts that the only patch sets the config hash and leaves the conditions.
	assertHashPatched := func(t *testing.T, actions []clienttesting.Action, hash string) {
		managedCluster := patchedCluster(t, actions)
		if managedCluster.Annotations[KlusterletConfigHashAnnotation] != hash {
			t.Errorf("expected config hash %q but got %v", hash, managedCluster.Annotations)
		}
		if len(managedCluster.Status.Conditions) != 0 {
			t.Errorf("expected conditions unchanged but got %v", managedCluster.Status.Conditions)
		}
	}
	// assertNotImported asserts that the only patch turns the condition to false and leaves the config hash.
	assertNotImported := func(t *testing.T, actions []clienttesting.Action) {
		managedCluster := patchedCluster(t, actions)
		if !meta.IsStatusConditionFalse(managedCluster.Status.Conditions, ManagedClusterConditionImported) {
			t.Errorf("expected managed cluster to be not imported")
		}
		if _, ok := managedCluster.Annotations[KlusterletConfigHashAnnotation]; ok {
			t.Errorf("expected config hash unchanged but got %v", managedCluster.Annotations)
		}
	}

	// noClients in the cases below would turn the condition to false if the importer connected to the
	// cluster.
	cases := []struct {
		name     string
		provider *fakeProvider
		renders  []KlusterletConfigRenderer
		key      string
		cluster  *clusterv1.ManagedCluster
		wantErr  bool
		validate func(t *testing.T, actions []clienttesting.Action)
	}{
		{
			name:     "mark the config hash pending before the import",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", "", false),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				assertHashPatched(t, actions, klusterletConfigHashPending)
			},
		},
		{
			name:     "import succeed",
			provider: &fakeProvider{isOwned: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", klusterletConfigHashPending, false),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				assertHashPatched(t, actions, configHash)
			},
		},
		{
			name:     "imported once the config hash is recorded",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", configHash, false),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				managedCluster := patchedCluster(t, actions)
				if !meta.IsStatusConditionTrue(managedCluster.Status.Conditions, ManagedClusterConditionImported) {
					t.Errorf("expected managed cluster to be imported")
				}
			},
		},
		{
			name:     "no cluster",
			provider: &fakeProvider{isOwned: true},
			key:      "cluster1",
			cluster:  &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster2"}},
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name:     "cluster in terminating state",
			provider: &fakeProvider{isOwned: true},
			key:      "cluster1",
			cluster:  &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1", DeletionTimestamp: &now}},
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name:     "not owned by the provider",
			provider: &fakeProvider{isOwned: false},
			key:      "cluster1",
			cluster:  &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1"}},
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name:     "clients for remote cluster is not generated with requeue error",
			provider: &fakeProvider{isOwned: true, noClients: true, kubeConfigErr: helpers.NewRequeueError("test", 1*time.Minute)},
			key:      "cluster1",
			cluster:  newCluster("cluster1", klusterletConfigHashPending, false),
			validate: assertNotImported,
		},
		{
			name:     "clients for remote cluster is not generated",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", klusterletConfigHashPending, false),
			validate: assertNotImported,
		},
		{
			name:     "imported cluster without config hash",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", "", true),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				assertHashPatched(t, actions, configHash)
			},
		},
		{
			name:     "imported cluster with unchanged config",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", configHash, true),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name:     "imported cluster with changed config",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", "old", true),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				assertHashPatched(t, actions, klusterletConfigHashPending)
			},
		},
		{
			name:     "imported cluster with changed config is applied again",
			provider: &fakeProvider{isOwned: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", klusterletConfigHashPending, true),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				assertHashPatched(t, actions, configHash)
			},
		},
		{
			name:     "imported cluster with changed config but clients are not generated",
			provider: &fakeProvider{isOwned: true, noClients: true},
			key:      "cluster1",
			cluster:  newCluster("cluster1", klusterletConfigHashPending, true),
			validate: assertNotImported,
		},
		{
			name:     "imported cluster whose config is removed",
			provider: &fakeProvider{isOwned: true, noClients: true},
			renders: []KlusterletConfigRenderer{
				func(context.Context, *clusterv1.ManagedCluster, *chart.KlusterletChartConfig) (
					*chart.KlusterletChartConfig, error) {
					return nil, apierrors.NewNotFound(corev1.Resource("secrets"), "cluster-import-config")
				},
			},
			key:     "cluster1",
			cluster: newCluster("cluster1", configHash, true),
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name:     "imported cluster whose config fails to render",
			provider: &fakeProvider{isOwned: true, noClients: true},
			renders: []KlusterletConfigRenderer{
				func(context.Context, *clusterv1.ManagedCluster, *chart.KlusterletChartConfig) (
					*chart.KlusterletChartConfig, error) {
					return nil, errors.New("failed to render")
				},
			},
			key:     "cluster1",
			cluster: newCluster("cluster1", configHash, true),
			wantErr: true,
			validate: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clusterClient := fakeclusterclient.NewSimpleClientset(c.cluster)
			clusterInformer := clusterinformers.NewSharedInformerFactory(
				clusterClient, 10*time.Minute).Cluster().V1().ManagedClusters()
			clusterStore := clusterInformer.Informer().GetStore()
			if err := clusterStore.Add(c.cluster); err != nil {
				t.Fatal(err)
			}
			importer := &Importer{
				providers:     []providers.Interface{c.provider},
				renders:       c.renders,
				clusterClient: clusterClient,
				clusterLister: clusterInformer.Lister(),
				patcher: patcher.NewPatcher[
					*clusterv1.ManagedCluster, clusterv1.ManagedClusterSpec, clusterv1.ManagedClusterStatus](
					clusterClient.ClusterV1().ManagedClusters()),
			}
			err := importer.sync(t.Context(), testingcommon.NewFakeSyncContext(t, c.key), c.key)
			if (err != nil) != c.wantErr {
				t.Fatalf("expected error %t but got %v", c.wantErr, err)
			}
			c.validate(t, clusterClient.Actions())
		})
	}
}

func TestKlusterletConfigHash(t *testing.T) {
	hash := func(config chart.KlusterletChartConfig) string {
		h, err := klusterletConfigHash(&config)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	kubeconfig := func(server, token string) string {
		data, err := clientcmd.Write(clientcmdapi.Config{
			Clusters:       map[string]*clientcmdapi.Cluster{"hub": {Server: server}},
			AuthInfos:      map[string]*clientcmdapi.AuthInfo{"bootstrap": {Token: token}},
			Contexts:       map[string]*clientcmdapi.Context{"bootstrap": {Cluster: "hub", AuthInfo: "bootstrap"}},
			CurrentContext: "bootstrap",
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	base := hash(chart.KlusterletChartConfig{BootstrapHubKubeConfig: kubeconfig("https://hub", "token1")})
	if hash(chart.KlusterletChartConfig{BootstrapHubKubeConfig: kubeconfig("https://hub", "token2")}) != base {
		t.Errorf("expected the token not to change the hash")
	}
	if hash(chart.KlusterletChartConfig{BootstrapHubKubeConfig: kubeconfig("https://hub2", "token1")}) == base {
		t.Errorf("expected the server to change the hash")
	}
	if hash(chart.KlusterletChartConfig{
		BootstrapHubKubeConfig: kubeconfig("https://hub", "token1"),
		Images:                 chart.ImagesConfig{Overrides: chart.Overrides{OperatorImage: "test"}},
	}) == base {
		t.Errorf("expected the image to change the hash")
	}
	multiHub := func(kubeConfig string) chart.KlusterletChartConfig {
		return chart.KlusterletChartConfig{
			MultiHubBootstrapHubKubeConfigs: []chart.BootStrapKubeConfig{{Name: "hub1", KubeConfig: kubeConfig}},
		}
	}
	config := multiHub(kubeconfig("https://hub", "token1"))
	if hash(config) != hash(multiHub(kubeconfig("https://hub", "token2"))) {
		t.Errorf("expected the token of a multi-hub kubeconfig not to change the hash")
	}
	if hash(config) == hash(multiHub(kubeconfig("https://hub2", "token1"))) {
		t.Errorf("expected the server of a multi-hub kubeconfig to change the hash")
	}
	if config.MultiHubBootstrapHubKubeConfigs[0].KubeConfig != kubeconfig("https://hub", "token1") {
		t.Errorf("expected the hashed config to keep its token")
	}
	// a kubeconfig that cannot be parsed is compared as it is
	if hash(chart.KlusterletChartConfig{BootstrapHubKubeConfig: "abc"}) ==
		hash(chart.KlusterletChartConfig{BootstrapHubKubeConfig: "abd"}) {
		t.Errorf("expected the unparsable kubeconfig to change the hash")
	}
}

// newCluster returns a managed cluster with the config hash annotation, if any, and the import condition.
func newCluster(name, configHash string, imported bool) *clusterv1.ManagedCluster {
	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if len(configHash) > 0 {
		cluster.Annotations = map[string]string{KlusterletConfigHashAnnotation: configHash}
	}
	if imported {
		cluster.Status.Conditions = []metav1.Condition{
			{
				Type:   ManagedClusterConditionImported,
				Status: metav1.ConditionTrue,
				Reason: "ImportSucceed",
			},
		}
	}
	return cluster
}

type fakeProvider struct {
	isOwned       bool
	noClients     bool
	kubeConfigErr error
}

// KubeConfig is to return the config to connect to the target cluster.
func (f *fakeProvider) Clients(_ context.Context, _ *clusterv1.ManagedCluster) (*providers.Clients, error) {
	if f.kubeConfigErr != nil {
		return nil, f.kubeConfigErr
	}
	if f.noClients {
		return nil, nil
	}
	return &providers.Clients{
		KubeClient: kubefake.NewClientset(),
		// due to https://github.com/kubernetes/kubernetes/issues/126850, still need to use NewSimpleClientset
		APIExtClient:   fakeapiextensions.NewSimpleClientset(),
		OperatorClient: fakeoperatorclient.NewSimpleClientset(),
		DynamicClient:  fakedynamic.NewSimpleDynamicClient(runtime.NewScheme()),
	}, nil
}

// IsManagedClusterOwner check if the provider is used to manage this cluster
func (f *fakeProvider) IsManagedClusterOwner(_ *clusterv1.ManagedCluster) bool {
	return f.isOwned
}

// Register registers the provider to the importer. The provider should enqueue the resource
// into the queue with the name of the managed cluster
func (f *fakeProvider) Register(_ factory.SyncContext) {}

// Run starts the provider
func (f *fakeProvider) Run(_ context.Context) {}
