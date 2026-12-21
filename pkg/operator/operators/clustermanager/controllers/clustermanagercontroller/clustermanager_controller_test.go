package clustermanagercontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ghodss/yaml"
	"github.com/openshift/library-go/pkg/assets"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	fakeapiextensions "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	fakemigrationclient "sigs.k8s.io/kube-storage-version-migrator/pkg/clients/clientset/fake"
	migrationclient "sigs.k8s.io/kube-storage-version-migrator/pkg/clients/clientset/typed/migration/v1alpha1"

	fakeoperatorlient "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	operatorinformers "open-cluster-management.io/api/client/operator/informers/externalversions"
	ocmfeature "open-cluster-management.io/api/feature"
	operatorapiv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	"open-cluster-management.io/ocm/manifests"
	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

var (
	createVerb = "create"
)

type testController struct {
	clusterManagerController *clusterManagerController
	managementKubeClient     *fakekube.Clientset
	hubKubeClient            *fakekube.Clientset
	apiExtensionClient       *fakeapiextensions.Clientset
	operatorClient           *fakeoperatorlient.Clientset
}

func newClusterManager(name string) *operatorapiv1.ClusterManager {
	featureGate := operatorapiv1.FeatureGate{
		Feature: "ManifestWorkReplicaSet",
		Mode:    operatorapiv1.FeatureGateModeTypeEnable,
	}

	return &operatorapiv1.ClusterManager{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Finalizers: []string{clusterManagerFinalizer},
		},
		Spec: operatorapiv1.ClusterManagerSpec{
			RegistrationImagePullSpec: "testregistration",
			DeployOption: operatorapiv1.ClusterManagerDeployOption{
				Mode: operatorapiv1.InstallModeDefault,
			},
			AddOnManagerConfiguration: &operatorapiv1.AddOnManagerConfiguration{
				FeatureGates: []operatorapiv1.FeatureGate{
					{Feature: "AddonManagement", Mode: operatorapiv1.FeatureGateModeTypeEnable},
				},
			},
			WorkConfiguration: &operatorapiv1.WorkConfiguration{
				FeatureGates: []operatorapiv1.FeatureGate{featureGate},
				WorkDriver:   operatorapiv1.WorkDriverTypeKube,
			},
		},
	}
}

// newCaBundleConfigMap creates the CA bundle ConfigMap that the cert rotation controller creates.
// This is required for the cluster manager controller to proceed with deploying CRDs.
func newCaBundleConfigMap(namespace string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      helpers.CaBundleConfigmap,
			Namespace: namespace,
		},
		Data: map[string]string{
			"ca-bundle.crt": "-----BEGIN CERTIFICATE-----\ntest-ca-bundle\n-----END CERTIFICATE-----",
		},
	}
}

// newTestControllerWithoutCaBundle creates a test controller without the CA bundle ConfigMap
// to test the behavior when the cert rotation controller hasn't created it yet.
func newTestControllerWithoutCaBundle(t *testing.T, clustermanager *operatorapiv1.ClusterManager) *testController {
	kubeClient := fakekube.NewSimpleClientset()
	kubeInfomers := kubeinformers.NewSharedInformerFactory(kubeClient, 5*time.Minute)
	fakeOperatorClient := fakeoperatorlient.NewSimpleClientset(clustermanager)
	operatorInformers := operatorinformers.NewSharedInformerFactory(fakeOperatorClient, 5*time.Minute)

	clusterManagerController := &clusterManagerController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.ClusterManager, operatorapiv1.ClusterManagerSpec, operatorapiv1.ClusterManagerStatus](
			fakeOperatorClient.OperatorV1().ClusterManagers()),
		clusterManagerLister: operatorInformers.Operator().V1().ClusterManagers().Lister(),
		configMapLister:      kubeInfomers.Core().V1().ConfigMaps().Lister(),
		cache:                resourceapply.NewResourceCache(),
		imagePullSecretName:  helpers.ImagePullSecret,
	}

	store := operatorInformers.Operator().V1().ClusterManagers().Informer().GetStore()
	if err := store.Add(clustermanager); err != nil {
		t.Fatal(err)
	}

	return &testController{
		clusterManagerController: clusterManagerController,
		operatorClient:           fakeOperatorClient,
	}
}

// newTestController creates a test controller with all required dependencies including
// the CA bundle ConfigMap. This simulates the normal state where the cert rotation
// controller has already created the CA bundle ConfigMap.
func newTestController(t *testing.T, clustermanager *operatorapiv1.ClusterManager) *testController {
	clusterManagerNamespace := helpers.ClusterManagerNamespace(clustermanager.Name, clustermanager.Spec.DeployOption.Mode)
	caBundleConfigMap := newCaBundleConfigMap(clusterManagerNamespace)

	kubeClient := fakekube.NewSimpleClientset(caBundleConfigMap)
	kubeInfomers := kubeinformers.NewSharedInformerFactory(kubeClient, 5*time.Minute)
	fakeOperatorClient := fakeoperatorlient.NewSimpleClientset(clustermanager)
	operatorInformers := operatorinformers.NewSharedInformerFactory(fakeOperatorClient, 5*time.Minute)

	clusterManagerController := &clusterManagerController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.ClusterManager, operatorapiv1.ClusterManagerSpec, operatorapiv1.ClusterManagerStatus](
			fakeOperatorClient.OperatorV1().ClusterManagers()),
		clusterManagerLister: operatorInformers.Operator().V1().ClusterManagers().Lister(),
		configMapLister:      kubeInfomers.Core().V1().ConfigMaps().Lister(),
		cache:                resourceapply.NewResourceCache(),
		imagePullSecretName:  helpers.ImagePullSecret,
	}

	store := operatorInformers.Operator().V1().ClusterManagers().Informer().GetStore()
	if err := store.Add(clustermanager); err != nil {
		t.Fatal(err)
	}

	// Add the CA bundle ConfigMap to the informer store
	configMapStore := kubeInfomers.Core().V1().ConfigMaps().Informer().GetStore()
	if err := configMapStore.Add(caBundleConfigMap); err != nil {
		t.Fatal(err)
	}

	return &testController{
		clusterManagerController: clusterManagerController,
		operatorClient:           fakeOperatorClient,
	}
}

func setDeployment(clusterManagerName, clusterManagerNamespace string) []runtime.Object {
	var replicas = int32(1)

	return []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-registration-webhook",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: clusterManagerName + "-webhook",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-registration-controller",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "hub-registration-controller",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-work-webhook",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: clusterManagerName + "-webhook",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-placement-controller",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "clustermanager-placement-controller",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-addon-manager-controller",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "addon-manager-controller",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-work-controller",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: clusterManagerName + "-work-controller",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-addon-webhook",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: clusterManagerName + "-addon-webhook",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:       clusterManagerName + "-grpc-server",
				Namespace:  clusterManagerNamespace,
				Generation: 1,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: clusterManagerName + "-grpc-server",
							},
						},
					},
				},
				Replicas: &replicas,
			},
			Status: appsv1.DeploymentStatus{
				ReadyReplicas:      replicas,
				ObservedGeneration: 1,
			},
		},
	}
}

func setup(t *testing.T, tc *testController, cd []runtime.Object, crds ...runtime.Object) {
	fakeHubKubeClient := fakekube.NewSimpleClientset()
	fakeManagementKubeClient := fakekube.NewSimpleClientset(cd...)
	fakeAPIExtensionClient := fakeapiextensions.NewSimpleClientset(crds...)
	fakeMigrationClient := fakemigrationclient.NewSimpleClientset()

	// set clients in test controller
	tc.apiExtensionClient = fakeAPIExtensionClient
	tc.hubKubeClient = fakeHubKubeClient
	tc.managementKubeClient = fakeManagementKubeClient

	// set clients in clustermanager controller
	tc.clusterManagerController.operatorKubeClient = fakeManagementKubeClient
	tc.clusterManagerController.generateHubClusterClients = func(hubKubeConfig *rest.Config) (
		kubernetes.Interface, apiextensionsclient.Interface, migrationclient.StorageVersionMigrationsGetter, error) {
		return fakeHubKubeClient, fakeAPIExtensionClient, fakeMigrationClient.MigrationV1alpha1(), nil
	}
	tc.clusterManagerController.ensureSAKubeconfigs = func(ctx context.Context,
		clusterManagerName, clusterManagerNamespace string, hubConfig *rest.Config,
		hubClient, managementClient kubernetes.Interface, recorder events.Recorder,
		mwctrEnabled, addonManagerEnabled, grpcAuthEnabled bool) error {
		return nil
	}
}

func ensureObject(t *testing.T, object runtime.Object, hubCore *operatorapiv1.ClusterManager, enableSyncLabels bool) {
	access, err := meta.Accessor(object)
	if err != nil {
		t.Errorf("Unable to access objectmeta: %v", err)
	}

	labels := helpers.GetClusterManagerHubLabels(hubCore, enableSyncLabels)
	if enableSyncLabels && !helpers.MapCompare(access.GetLabels(), labels) {
		t.Errorf("the labels of the clustermanager are not synced to %v %v %v", access.GetName(), hubCore.GetLabels(), access.GetLabels())
		return
	}

	switch o := object.(type) { //nolint:gocritic
	case *corev1.Namespace:
		testingcommon.AssertEqualNameNamespace(t, access.GetName(), "", helpers.ClusterManagerNamespace(hubCore.Name, hubCore.Spec.DeployOption.Mode), "")
	case *appsv1.Deployment:
		if strings.Contains(o.Name, "registration") && hubCore.Spec.RegistrationImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
			t.Errorf("Registration image does not match to the expected.")
		}
		if strings.Contains(o.Name, "placement") && hubCore.Spec.PlacementImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
			t.Errorf("Placement image does not match to the expected.")
		}
		if strings.Contains(o.Name, "addon-manager") && hubCore.Spec.AddOnManagerImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
			t.Errorf("AddOnManager image does not match to the expected.")
		}
		if strings.Contains(o.Name, "grpc-server") && hubCore.Spec.RegistrationImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
			t.Errorf("GRPCServer image does not match to the expected.")
		}
	}
}

func assertDeployments(t *testing.T, clusterManager *operatorapiv1.ClusterManager, expectedCreatedKubeObjects, expectedCreatedCRDs int) {
	ctx := t.Context()
	tc := newTestController(t, clusterManager)
	clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
	cd := setDeployment(clusterManager.Name, clusterManagerNamespace)
	setup(t, tc, cd)

	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")

	err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	if err != nil {
		t.Fatalf("Expected no error when sync, %v", err)
	}

	var createKubeObjects []runtime.Object
	kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...) // record objects from both hub and management cluster
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createKubeObjects = append(createKubeObjects, object)
		}
	}

	// Check if resources are created as expected
	// We expect create the namespace twice respectively in the management cluster and the hub cluster.
	testingcommon.AssertEqualNumber(t, len(createKubeObjects), expectedCreatedKubeObjects)
	for _, object := range createKubeObjects {
		ensureObject(t, object, clusterManager, true)
	}

	var createCRDObjects []runtime.Object
	crdActions := tc.apiExtensionClient.Actions()
	for _, action := range crdActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createCRDObjects = append(createCRDObjects, object)
		}
	}
	// Check if resources are created as expected
	testingcommon.AssertEqualNumber(t, len(createCRDObjects), expectedCreatedCRDs)
}

func assertDeletion(t *testing.T, clusterManager *operatorapiv1.ClusterManager, expectedDeleteActions, expectedDeleteCRDs int) {
	ctx := t.Context()
	tc := newTestController(t, clusterManager)
	setup(t, tc, nil)

	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")
	clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)

	err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	if err != nil {
		t.Fatalf("Expected non error when sync, %v", err)
	}

	var deleteKubeActions []clienttesting.DeleteActionImpl
	kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
	for _, action := range kubeActions {
		if action.GetVerb() == "delete" {
			deleteKubeAction := action.(clienttesting.DeleteActionImpl)
			deleteKubeActions = append(deleteKubeActions, deleteKubeAction)
		}
	}
	testingcommon.AssertEqualNumber(t, len(deleteKubeActions), expectedDeleteActions) // delete namespace both from the hub cluster and the mangement cluster

	var deleteCRDActions []clienttesting.DeleteActionImpl
	crdActions := tc.apiExtensionClient.Actions()
	for _, action := range crdActions {
		if action.GetVerb() == "delete" {
			deleteCRDAction := action.(clienttesting.DeleteActionImpl)
			deleteCRDActions = append(deleteCRDActions, deleteCRDAction)
		}
	}
	// Check if resources are created as expected
	testingcommon.AssertEqualNumber(t, len(deleteCRDActions), expectedDeleteCRDs)

	for _, action := range deleteKubeActions {
		switch action.Resource.Resource { //nolint:gocritic
		case "namespaces":
			testingcommon.AssertEqualNameNamespace(t, action.Name, "", clusterManagerNamespace, "")
		}
	}
}

func TestSyncSecret(t *testing.T) {
	ctx := t.Context()
	operatorNamespace := helpers.DefaultComponentNamespace
	tests := []struct {
		name                                    string
		clusterManager                          func() *operatorapiv1.ClusterManager
		imagePullSecretName                     string
		imagePullSecret, workDriverConfigSecret *corev1.Secret
	}{
		{
			name: "sync imagePullSecret, workDriverConfigSecret",
			clusterManager: func() *operatorapiv1.ClusterManager {
				clusterManager := newClusterManager("testhub")
				clusterManager.Spec.WorkConfiguration.FeatureGates = append(clusterManager.Spec.WorkConfiguration.FeatureGates,
					operatorapiv1.FeatureGate{
						Feature: string(ocmfeature.CloudEventsDrivers),
						Mode:    operatorapiv1.FeatureGateModeTypeEnable,
					})
				clusterManager.Spec.WorkConfiguration.WorkDriver = operatorapiv1.WorkDriverTypeGrpc
				return clusterManager
			},
			imagePullSecret: newSecret(helpers.ImagePullSecret, operatorNamespace),
			workDriverConfigSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: helpers.WorkDriverConfigSecret,
				},
				Data: map[string][]byte{
					"config.yaml": []byte("url: grpc.example.com:8443"),
				},
			},
		},
		{
			name: "sync imagePullSecret",
			clusterManager: func() *operatorapiv1.ClusterManager {
				return newClusterManager("testhub")
			},
			imagePullSecret: newSecret(helpers.ImagePullSecret, operatorNamespace),
		},
		{
			name: "sync custom imagePullSecret",
			clusterManager: func() *operatorapiv1.ClusterManager {
				return newClusterManager("testhub")
			},
			imagePullSecretName: "my-registry-secret",
			imagePullSecret:     newSecret("my-registry-secret", operatorNamespace),
		},
		{
			name: "sync workDriverConfigSecret",
			clusterManager: func() *operatorapiv1.ClusterManager {
				clusterManager := newClusterManager("testhub")
				clusterManager.Spec.WorkConfiguration.FeatureGates = append(clusterManager.Spec.WorkConfiguration.FeatureGates,
					operatorapiv1.FeatureGate{
						Feature: string(ocmfeature.CloudEventsDrivers),
						Mode:    operatorapiv1.FeatureGateModeTypeEnable,
					})
				clusterManager.Spec.WorkConfiguration.WorkDriver = operatorapiv1.WorkDriverTypeGrpc
				return clusterManager
			},
			workDriverConfigSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: helpers.WorkDriverConfigSecret,
				},
				Data: map[string][]byte{
					"config.yaml": []byte("url: grpc.example.com:8443"),
				},
			},
		},
	}
	for _, c := range tests {
		cm := c.clusterManager()
		tc := newTestController(t, cm)
		tc.clusterManagerController.operatorNamespace = operatorNamespace
		if c.imagePullSecretName != "" {
			tc.clusterManagerController.imagePullSecretName = c.imagePullSecretName
		}
		expectedImagePullSecretName := tc.clusterManagerController.imagePullSecretName
		clusterManagerNamespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)
		setup(t, tc, nil)

		syncContext := testingcommon.NewFakeSyncContext(t, "testhub")

		if c.imagePullSecret != nil {
			if _, err := tc.managementKubeClient.CoreV1().Secrets(operatorNamespace).Create(ctx, c.imagePullSecret, metav1.CreateOptions{}); err != nil {
				t.Fatalf("Failed to create image pull secret: %v", err)
			}
		}

		if c.workDriverConfigSecret != nil {
			if _, err := tc.managementKubeClient.CoreV1().Secrets(operatorNamespace).Create(ctx, c.workDriverConfigSecret, metav1.CreateOptions{}); err != nil {
				t.Fatalf("Failed to create work driver config secret: %v", err)
			}
		}

		err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
		if err != nil {
			t.Fatalf("Expected no error when sync, %v", err)
		}

		syncedSecret, err := tc.hubKubeClient.CoreV1().Secrets(clusterManagerNamespace).Get(ctx, helpers.WorkDriverConfigSecret, metav1.GetOptions{})
		if c.workDriverConfigSecret == nil && !errors.IsNotFound(err) {
			t.Fatalf("excpected no secret %v but got: %v", helpers.WorkDriverConfigSecret, err)
		}
		if c.workDriverConfigSecret != nil {
			if err != nil {
				t.Fatalf("Failed to get synced work driver config secret: %v", err)
			}

			if string(syncedSecret.Data["config.yaml"]) != "url: grpc.example.com:8443" {
				t.Fatalf("Expected secret data to be url: grpc.example.com:8443")
			}
		}

		_, err = tc.hubKubeClient.CoreV1().Secrets(clusterManagerNamespace).Get(ctx, expectedImagePullSecretName, metav1.GetOptions{})
		if c.imagePullSecret == nil && !errors.IsNotFound(err) {
			t.Fatalf("excpected no secret %v but got: %v", expectedImagePullSecretName, err)
		}
		if c.imagePullSecret != nil && err != nil {
			t.Fatalf("Failed to get synced image pull secret: %v", err)
		}

		deploymentList, err := tc.hubKubeClient.AppsV1().Deployments(clusterManagerNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("Failed to list deployment: %v", err)
		}
		for _, deployment := range deploymentList.Items {
			if c.imagePullSecret == nil && len(deployment.Spec.Template.Spec.ImagePullSecrets) != 0 {
				t.Fatalf("Expected no image pull secret in deployment. %v", deployment.Name)
			}

			if c.imagePullSecret != nil && len(deployment.Spec.Template.Spec.ImagePullSecrets) == 0 {
				t.Fatalf("Expected image pull secret in deployment. %v", deployment.Name)
			}

			if c.imagePullSecret != nil && deployment.Spec.Template.Spec.ImagePullSecrets[0].Name != expectedImagePullSecretName {
				t.Fatalf("Expected correct image pull secret name in deployment. %v", deployment.Name)
			}
		}
	}
}

// TestSyncDeploy tests sync manifests of hub component
func TestSyncDeploy(t *testing.T) {
	labels := map[string]string{"app": "test", helpers.HubLabelKey: "testhub", "abc": "abc",
		"open-cluster-management.io/cluster-name": "test"}
	clusterManager := newClusterManager("testhub")
	clusterManager.SetLabels(labels)
	assertDeployments(t, clusterManager, 30, 12)
}

func TestSyncDeployWithGRPCAuthEnabled(t *testing.T) {
	labels := map[string]string{"app": "test", helpers.HubLabelKey: "testhub", "abc": "abc",
		"open-cluster-management.io/cluster-name": "test"}
	clusterManager := newClusterManager("testhub")
	clusterManager.SetLabels(labels)
	clusterManager.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
		RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
			{
				AuthType: operatorapiv1.CSRAuthType,
			},
			{
				AuthType: operatorapiv1.GRPCAuthType,
			},
		},
	}
	assertDeployments(t, clusterManager, 34, 12)
}

func TestSyncDeployNoWebhook(t *testing.T) {
	ctx := t.Context()
	clusterManager := newClusterManager("testhub")
	tc := newTestController(t, clusterManager)
	setup(t, tc, nil)

	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")

	err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	if err != nil {
		t.Fatalf("Expected no error when sync, %v", err)
	}

	var createKubeObjects []runtime.Object
	kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...) // record objects from both hub and management cluster
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createKubeObjects = append(createKubeObjects, object)
		}
	}

	// Check if resources are created as expected
	// We expect create the namespace twice respectively in the management cluster and the hub cluster.
	testingcommon.AssertEqualNumber(t, len(createKubeObjects), 33)
	for _, object := range createKubeObjects {
		ensureObject(t, object, clusterManager, false)
	}

	var createCRDObjects []runtime.Object
	crdActions := tc.apiExtensionClient.Actions()
	for _, action := range crdActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createCRDObjects = append(createCRDObjects, object)
		}
	}
	// Check if resources are created as expected
	testingcommon.AssertEqualNumber(t, len(createCRDObjects), 12)
}

// TestSyncDeployWithoutCaBundle tests that sync requeues when the CA bundle ConfigMap
// doesn't exist. This ensures the controller waits for the cert rotation controller to create
// the ConfigMap before proceeding, preventing CRDs from being created with invalid "placeholder"
// CA bundles that would cause webhook conversion to fail.
func TestSyncDeployWithoutCaBundle(t *testing.T) {
	ctx := t.Context()
	clusterManager := newClusterManager("testhub")
	tc := newTestControllerWithoutCaBundle(t, clusterManager)
	clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
	cd := setDeployment(clusterManager.Name, clusterManagerNamespace)
	setup(t, tc, cd)

	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")

	err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	// sync should return nil (requeue via AddAfter) instead of an error
	if err != nil {
		t.Fatalf("Expected no error when CA bundle ConfigMap is missing (should requeue via AddAfter), but got: %v", err)
	}

	// Note: We can't easily verify the requeue here because AddAfter adds items with a delay.
	// The important thing is that sync returns nil (indicating graceful requeue) instead of
	// proceeding with an invalid CA bundle or returning an error.
}

// TestSyncDelete test cleanup hub deploy
func TestSyncDelete(t *testing.T) {
	clusterManager := newClusterManager("testhub")
	now := metav1.Now()
	clusterManager.SetDeletionTimestamp(&now)

	assertDeletion(t, clusterManager, 32, 16)
}

func TestSyncDeleteWithGRPCAuthEnabled(t *testing.T) {
	clusterManager := newClusterManager("testhub")
	clusterManager.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
		RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
			{
				AuthType: operatorapiv1.CSRAuthType,
			},
			{
				AuthType: operatorapiv1.GRPCAuthType,
			},
		},
	}
	now := metav1.Now()
	clusterManager.SetDeletionTimestamp(&now)
	assertDeletion(t, clusterManager, 36, 16)
}

// TestDeleteCRD test delete crds
func TestDeleteCRD(t *testing.T) {
	ctx := t.Context()
	clusterManager := newClusterManager("testhub")
	now := metav1.Now()
	clusterManager.SetDeletionTimestamp(&now)
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: "clustermanagementaddons.addon.open-cluster-management.io",
		},
	}

	tc := newTestController(t, clusterManager)
	setup(t, tc, nil, crd)

	// Return crd with the first get, and return not found with the 2nd get
	getCount := 0
	tc.apiExtensionClient.PrependReactor("get", "customresourcedefinitions", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		if getCount == 0 {
			getCount++
			return true, crd, nil
		}
		return true, &apiextensionsv1.CustomResourceDefinition{}, errors.NewNotFound(
			apiextensionsv1.Resource("customresourcedefinitions"), "clustermanagementaddons.addon.open-cluster-management.io")

	})
	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")
	err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	if err == nil {
		t.Fatalf("Expected error when sync at first time")
	}

	err = tc.clusterManagerController.sync(ctx, syncContext, "testhub")
	if err != nil {
		t.Fatalf("Expected no error when sync at second time: %v", err)
	}
}

func TestIsIPFormat(t *testing.T) {
	cases := []struct {
		address    string
		isIPFormat bool
	}{
		{
			address:    "127.0.0.1",
			isIPFormat: true,
		},
		{
			address:    "localhost",
			isIPFormat: false,
		},
	}
	for _, c := range cases {
		if isIPFormat(c.address) != c.isIPFormat {
			t.Fatalf("expected %v, got %v", c.isIPFormat, isIPFormat(c.address))
		}
	}
}

func TestRenderingResourceRequirements(t *testing.T) {
	defaultResource := &operatorapiv1.ResourceRequirement{
		Type: operatorapiv1.ResourceQosClassDefault,
		ResourceRequirements: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2m"),
				corev1.ResourceMemory: resource.MustParse("16Mi"),
			},
		},
	}
	bestEffort := &operatorapiv1.ResourceRequirement{
		Type:                 operatorapiv1.ResourceQosClassBestEffort,
		ResourceRequirements: &corev1.ResourceRequirements{},
	}
	burstable := &operatorapiv1.ResourceRequirement{
		Type: operatorapiv1.ResourceQosClassResourceRequirement,
		ResourceRequirements: &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
			},
		},
	}
	tests := []struct {
		name     string
		resource *operatorapiv1.ResourceRequirement
	}{
		{
			name:     "DefaultResourceRequirements",
			resource: defaultResource,
		},
		{
			name:     "BestEffortResourceRequirements",
			resource: bestEffort,
		},
		{
			name:     "SpecificResourceRequirements",
			resource: burstable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := newFakeHubConfigWithResourceRequirement(t, tt.resource)
			for _, file := range getManifestFiles() {
				manifest, err := manifests.ClusterManagerManifestFiles.ReadFile(file)
				if err != nil {
					t.Errorf("Failed to read file %s", file)
				}
				objData := assets.MustCreateAssetFromTemplate(file, manifest, config).Data
				deploy := &appsv1.Deployment{}
				if err = yaml.Unmarshal(objData, deploy); err != nil {
					t.Errorf("Failed to unmarshal deployment: %v", err)
				}
				actual := deploy.Spec.Template.Spec.Containers[0].Resources
				actualString := actual.String()
				expectedStr := tt.resource.ResourceRequirements.String()
				if actualString != expectedStr {
					t.Errorf("expect:\n%s\nbut got:\n%s", expectedStr, actualString)
				}
			}
		})
	}
}

func newFakeHubConfigWithResourceRequirement(t *testing.T, r *operatorapiv1.ResourceRequirement) manifests.HubConfig {
	clusterManager := &operatorapiv1.ClusterManager{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-cluster-manager",
		},
		Spec: operatorapiv1.ClusterManagerSpec{
			RegistrationImagePullSpec: "fake-registration-image",
			WorkImagePullSpec:         "fake-work-image",
			PlacementImagePullSpec:    "fake-placement-image",
			AddOnManagerImagePullSpec: "fake-addon-manager-image",
			ResourceRequirement:       r,
		},
	}

	resourceRequirements, err := helpers.ResourceRequirements(t.Context(), clusterManager)
	if err != nil {
		t.Errorf("Failed to parse resource requirements: %v", err)
	}

	hubConfig := manifests.HubConfig{
		ClusterManagerName:      clusterManager.Name,
		ClusterManagerNamespace: helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode),
		RegistrationImage:       clusterManager.Spec.RegistrationImagePullSpec,
		WorkImage:               clusterManager.Spec.WorkImagePullSpec,
		PlacementImage:          clusterManager.Spec.PlacementImagePullSpec,
		AddOnManagerImage:       clusterManager.Spec.AddOnManagerImagePullSpec,
		Replica:                 1,
		HostedMode:              false,
		RegistrationWebhook: manifests.Webhook{
			Port: defaultWebhookPort,
		},
		WorkWebhook: manifests.Webhook{
			Port: defaultWebhookPort,
		},
		ResourceRequirementResourceType: helpers.ResourceType(clusterManager),
		ResourceRequirements:            resourceRequirements,
	}
	return hubConfig
}

func getManifestFiles() []string {
	return []string{
		"cluster-manager/management/addon-manager/deployment.yaml",
		"cluster-manager/management/addon-manager/webhook-deployment.yaml",
		"cluster-manager/management/work/deployment.yaml",
		"cluster-manager/management/placement/deployment.yaml",
		"cluster-manager/management/registration/deployment.yaml",
		"cluster-manager/management/registration/webhook-deployment.yaml",
		"cluster-manager/management/work/webhook-deployment.yaml",
	}
}

func newSecret(name, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string][]byte{},
	}
}

// TestGRPCServiceLoadBalancerType tests that the GRPC service is of LoadBalancer type when configured
func TestGRPCServiceLoadBalancerType(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name                string
		clusterManager      *operatorapiv1.ClusterManager
		expectedServiceType corev1.ServiceType
		expectedPort        int32
		description         string
	}{
		{
			name: "GRPC service with LoadBalancer type",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
						{
							AuthType: operatorapiv1.GRPCAuthType,
						},
					},
				}
				cm.Spec.ServerConfiguration = &operatorapiv1.ServerConfiguration{
					EndpointsExposure: []operatorapiv1.EndpointExposure{
						{
							Protocol: "grpc",
							GRPC: &operatorapiv1.Endpoint{
								Type: operatorapiv1.EndpointTypeLoadBalancer,
							},
						},
					},
				}
				return cm
			}(),
			expectedServiceType: corev1.ServiceTypeLoadBalancer,
			expectedPort:        443,
			description:         "GRPC service should be LoadBalancer type when endpoint type is loadBalancer",
		},
		{
			name: "GRPC service with ClusterIP type (hostname endpoint)",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
						{
							AuthType: operatorapiv1.GRPCAuthType,
						},
					},
				}
				cm.Spec.ServerConfiguration = &operatorapiv1.ServerConfiguration{
					EndpointsExposure: []operatorapiv1.EndpointExposure{
						{
							Protocol: "grpc",
							GRPC: &operatorapiv1.Endpoint{
								Type: operatorapiv1.EndpointTypeHostname,
								Hostname: &operatorapiv1.HostnameConfig{
									Host: "grpc.example.com",
								},
							},
						},
					},
				}
				return cm
			}(),
			expectedServiceType: corev1.ServiceTypeClusterIP,
			expectedPort:        8090,
			description:         "GRPC service should be ClusterIP type when endpoint type is hostname",
		},
		{
			name: "GRPC service with default ClusterIP type (no server configuration)",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
						{
							AuthType: operatorapiv1.GRPCAuthType,
						},
					},
				}
				return cm
			}(),
			expectedServiceType: corev1.ServiceTypeClusterIP,
			expectedPort:        8090,
			description:         "GRPC service should be ClusterIP type when no server configuration is specified",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tc := newTestController(t, test.clusterManager)
			clusterManagerNamespace := helpers.ClusterManagerNamespace(test.clusterManager.Name, test.clusterManager.Spec.DeployOption.Mode)
			cd := setDeployment(test.clusterManager.Name, clusterManagerNamespace)
			setup(t, tc, cd)

			syncContext := testingcommon.NewFakeSyncContext(t, test.clusterManager.Name)

			// Call sync to create resources
			err := tc.clusterManagerController.sync(ctx, syncContext, "testhub")
			if err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			// Find the GRPC service in the created objects
			grpcServiceName := test.clusterManager.Name + "-grpc-server"
			var grpcServiceFound bool
			var actualServiceType corev1.ServiceType
			var actualServicePort int32

			kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
			for _, action := range kubeActions {
				if action.GetVerb() == createVerb {
					object := action.(clienttesting.CreateActionImpl).Object
					if service, ok := object.(*corev1.Service); ok {
						if service.Name == grpcServiceName && service.Namespace == clusterManagerNamespace {
							grpcServiceFound = true
							actualServiceType = service.Spec.Type
							actualServicePort = service.Spec.Ports[0].Port
							break
						}
					}
				}
			}

			if !grpcServiceFound {
				t.Fatalf("Test %q failed: GRPC service %s not found in namespace %s", test.name, grpcServiceName, clusterManagerNamespace)
			}

			if actualServiceType != test.expectedServiceType {
				t.Errorf("Test %q failed: %s. Expected service type %q, but got %q", test.name, test.description, test.expectedServiceType, actualServiceType)
			}
			if actualServicePort != test.expectedPort {
				t.Errorf("Test %q failed: Expected service port %d, but got %d", test.name, test.expectedPort, actualServicePort)
			}
		})
	}
}

func TestImagePullSecretNameOnHubResources(t *testing.T) {
	ctx := t.Context()
	clusterManager := newClusterManager("testhub")
	clusterManager.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
		FeatureGates: []operatorapiv1.FeatureGate{
			{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeEnable},
		},
	}

	tc := newTestController(t, clusterManager)
	tc.clusterManagerController.operatorNamespace = helpers.DefaultComponentNamespace
	tc.clusterManagerController.imagePullSecretName = "my-registry-secret"
	clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
	setup(t, tc, setDeployment(clusterManager.Name, clusterManagerNamespace))

	if _, err := tc.managementKubeClient.CoreV1().Secrets(helpers.DefaultComponentNamespace).Create(
		ctx, newSecret("my-registry-secret", helpers.DefaultComponentNamespace), metav1.CreateOptions{},
	); err != nil {
		t.Fatalf("failed to create image pull secret: %v", err)
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "testhub")
	if err := tc.clusterManagerController.sync(ctx, syncContext, "testhub"); err != nil {
		t.Fatalf("expected no error when sync, %v", err)
	}

	clusterRoleName := "open-cluster-management:testhub-registration:controller"
	clusterRole, err := tc.hubKubeClient.RbacV1().ClusterRoles().Get(ctx, clusterRoleName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get registration clusterrole: %v", err)
	}

	registrationDeploymentName := clusterManager.Name + "-registration-controller"
	var imagePullSecretNameArg string
	kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
	for _, action := range kubeActions {
		if action.GetVerb() != createVerb && action.GetVerb() != "update" {
			continue
		}
		var deployment *appsv1.Deployment
		if action.GetVerb() == createVerb {
			deployment, _ = action.(clienttesting.CreateActionImpl).Object.(*appsv1.Deployment)
		} else {
			deployment, _ = action.(clienttesting.UpdateActionImpl).Object.(*appsv1.Deployment)
		}
		if deployment == nil || deployment.Name != registrationDeploymentName || deployment.Namespace != clusterManagerNamespace {
			continue
		}
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			if after, ok := strings.CutPrefix(arg, "--image-pull-secret-name="); ok {
				imagePullSecretNameArg = after
				break
			}
		}
		break
	}
	if imagePullSecretNameArg != "my-registry-secret" {
		t.Fatalf("expected registration deployment to pass --image-pull-secret-name=my-registry-secret, got %q", imagePullSecretNameArg)
	}

	for _, rule := range clusterRole.Rules {
		for _, resourceName := range rule.ResourceNames {
			if resourceName == "my-registry-secret" {
				return
			}
		}
	}

	t.Fatalf("expected registration clusterrole %q to reference my-registry-secret", clusterRoleName)
}

// TestImporterRenderersConfiguration tests that importer renderers are correctly rendered in the registration deployment
func TestImporterRenderersConfiguration(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name              string
		clusterManager    *operatorapiv1.ClusterManager
		expectedRenderers string
		description       string
	}{
		{
			name: "ImporterRenderers with single renderer",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					FeatureGates: []operatorapiv1.FeatureGate{
						{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeEnable},
					},
					ImporterConfiguration: &operatorapiv1.ImporterConfiguration{
						Renderers: []string{"render-auto"},
					},
				}
				return cm
			}(),
			expectedRenderers: "render-auto",
			description:       "Single renderer should be passed correctly",
		},
		{
			name: "ImporterRenderers with multiple renderers",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					FeatureGates: []operatorapiv1.FeatureGate{
						{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeEnable},
					},
					ImporterConfiguration: &operatorapiv1.ImporterConfiguration{
						Renderers: []string{"render-auto", "render-from-config-secret"},
					},
				}
				return cm
			}(),
			expectedRenderers: "render-auto,render-from-config-secret",
			description:       "Multiple renderers should be comma-separated",
		},
		{
			name: "ImporterRenderers with empty renderers",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					FeatureGates: []operatorapiv1.FeatureGate{
						{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeEnable},
					},
					ImporterConfiguration: &operatorapiv1.ImporterConfiguration{
						Renderers: []string{},
					},
				}
				return cm
			}(),
			expectedRenderers: "",
			description:       "Empty renderers should result in no argument",
		},
		{
			name: "ImporterRenderers with nil ImporterConfiguration",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					FeatureGates: []operatorapiv1.FeatureGate{
						{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeEnable},
					},
					// ImporterConfiguration is nil
				}
				return cm
			}(),
			expectedRenderers: "",
			description:       "Nil ImporterConfiguration should result in no argument",
		},
		{
			name: "ImporterRenderers with ClusterImporter feature gate disabled",
			clusterManager: func() *operatorapiv1.ClusterManager {
				cm := newClusterManager("testhub")
				cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
					FeatureGates: []operatorapiv1.FeatureGate{
						{Feature: string(ocmfeature.ClusterImporter), Mode: operatorapiv1.FeatureGateModeTypeDisable},
					},
					ImporterConfiguration: &operatorapiv1.ImporterConfiguration{
						Renderers: []string{"render-auto"},
					},
				}
				return cm
			}(),
			expectedRenderers: "",
			description:       "Disabled ClusterImporter feature gate should result in no argument",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tc := newTestController(t, test.clusterManager)
			clusterManagerNamespace := helpers.ClusterManagerNamespace(test.clusterManager.Name, test.clusterManager.Spec.DeployOption.Mode)
			cd := setDeployment(test.clusterManager.Name, clusterManagerNamespace)
			setup(t, tc, cd)

			syncContext := testingcommon.NewFakeSyncContext(t, test.clusterManager.Name)

			err := tc.clusterManagerController.sync(ctx, syncContext, test.clusterManager.Name)
			if err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			// Find the registration deployment and check for --import-renderers argument
			registrationDeploymentName := test.clusterManager.Name + "-registration-controller"
			var registrationDeploymentFound bool
			var importRenderersArg string

			kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
			for _, action := range kubeActions {
				verb := action.GetVerb()
				if verb == createVerb || verb == "update" {
					var deployment *appsv1.Deployment
					if verb == createVerb {
						object := action.(clienttesting.CreateActionImpl).Object
						deployment, _ = object.(*appsv1.Deployment)
					} else {
						object := action.(clienttesting.UpdateActionImpl).Object
						deployment, _ = object.(*appsv1.Deployment)
					}

					if deployment != nil && deployment.Name == registrationDeploymentName && deployment.Namespace == clusterManagerNamespace {
						registrationDeploymentFound = true
						for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
							if after, ok := strings.CutPrefix(arg, "--import-renderers="); ok {
								importRenderersArg = after
								break
							}
						}
						break
					}
				}
			}

			if !registrationDeploymentFound {
				t.Fatalf("Registration deployment %s not found in namespace %s", registrationDeploymentName, clusterManagerNamespace)
			}

			if importRenderersArg != test.expectedRenderers {
				t.Errorf("Test %q failed: %s. Expected import-renderers %q, but got %q",
					test.name, test.description, test.expectedRenderers, importRenderersArg)
			}
		})
	}
}

// TestWorkControllerEnabledByFeatureGates tests that work controller is enabled when specific feature gates are enabled
func TestWorkControllerEnabledByFeatureGates(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name                   string
		featureGates           []operatorapiv1.FeatureGate
		expectedWorkController bool
		description            string
	}{
		{
			name: "ManifestWorkReplicaSet feature gate enabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when ManifestWorkReplicaSet feature gate is enabled",
		},
		{
			name: "CleanUpCompletedManifestWork feature gate enabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when CleanUpCompletedManifestWork feature gate is enabled",
		},
		{
			name: "Both ManifestWorkReplicaSet and CleanUpCompletedManifestWork enabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeEnable},
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when both feature gates are enabled",
		},
		{
			name: "ManifestWorkReplicaSet disabled, CleanUpCompletedManifestWork enabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeDisable},
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when at least one required feature gate is enabled",
		},
		{
			name: "ManifestWorkReplicaSet enabled, CleanUpCompletedManifestWork disabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeEnable},
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeDisable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when at least one required feature gate is enabled",
		},
		{
			name: "Both ManifestWorkReplicaSet and CleanUpCompletedManifestWork disabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeDisable},
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeDisable},
			},
			expectedWorkController: false,
			description:            "Work controller should be disabled when both feature gates are disabled",
		},
		{
			name: "ManifestWorkReplicaSet disabled only",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeDisable},
			},
			expectedWorkController: false,
			description:            "Work controller should be disabled when ManifestWorkReplicaSet is explicitly disabled and CleanUpCompletedManifestWork is off by default",
		},
		{
			name: "Only other feature gates enabled",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.CloudEventsDrivers), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled because ManifestWorkReplicaSet is enabled by default",
		},
		{
			name:                   "No work feature gates specified",
			featureGates:           []operatorapiv1.FeatureGate{},
			expectedWorkController: true,
			description:            "Work controller should be enabled because ManifestWorkReplicaSet is enabled by default",
		},
		{
			name: "ManifestWorkReplicaSet enabled with other feature gates",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.ManifestWorkReplicaSet), Mode: operatorapiv1.FeatureGateModeTypeEnable},
				{Feature: string(ocmfeature.CloudEventsDrivers), Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when ManifestWorkReplicaSet is enabled regardless of other feature gates",
		},
		{
			name: "CleanUpCompletedManifestWork enabled with other feature gates",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: string(ocmfeature.CleanUpCompletedManifestWork), Mode: operatorapiv1.FeatureGateModeTypeEnable},
				{Feature: string(ocmfeature.CloudEventsDrivers), Mode: operatorapiv1.FeatureGateModeTypeDisable},
			},
			expectedWorkController: true,
			description:            "Work controller should be enabled when CleanUpCompletedManifestWork is enabled regardless of other feature gates",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clusterManager := &operatorapiv1.ClusterManager{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cluster-manager",
					Finalizers: []string{clusterManagerFinalizer},
				},
				Spec: operatorapiv1.ClusterManagerSpec{
					RegistrationImagePullSpec: "testregistration",
					DeployOption: operatorapiv1.ClusterManagerDeployOption{
						Mode: operatorapiv1.InstallModeDefault,
					},
					WorkConfiguration: &operatorapiv1.WorkConfiguration{
						FeatureGates: test.featureGates,
						WorkDriver:   operatorapiv1.WorkDriverTypeKube,
					},
				},
			}

			tc := newTestController(t, clusterManager)
			setup(t, tc, nil)

			syncContext := testingcommon.NewFakeSyncContext(t, "test-cluster-manager")

			// Call sync to trigger the feature gate processing
			err := tc.clusterManagerController.sync(ctx, syncContext, "test-cluster-manager")
			if err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			// Check if work controller deployment is created or not based on feature gates
			clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
			workControllerDeploymentName := clusterManager.Name + "-work-controller"

			var workControllerDeploymentFound bool
			kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
			for _, action := range kubeActions {
				if action.GetVerb() == createVerb {
					object := action.(clienttesting.CreateActionImpl).Object
					if deployment, ok := object.(*appsv1.Deployment); ok {
						if deployment.Name == workControllerDeploymentName && deployment.Namespace == clusterManagerNamespace {
							workControllerDeploymentFound = true
							break
						}
					}
				}
			}

			if test.expectedWorkController && !workControllerDeploymentFound {
				t.Errorf("Test %q failed: %s, but work controller deployment was not created", test.name, test.description)
			}

			if !test.expectedWorkController && workControllerDeploymentFound {
				t.Errorf("Test %q failed: %s, but work controller deployment was created", test.name, test.description)
			}
		})
	}
}

// TestSyncDeployWithTLSConfig verifies that when tlsMinVersion/tlsCipherSuites are
// configured on the controller, the --tls-min-version and --tls-cipher-suites flags
// are injected into the args of every managed hub deployment.
func TestSyncDeployWithTLSConfig(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name            string
		tlsMinVersion   string
		tlsCipherSuites string
		tlsGroups       string
		wantMinVersion  bool
		wantCiphers     bool
		wantGroups      bool
	}{
		{
			name:           "no TLS config — flags absent",
			wantMinVersion: false,
			wantCiphers:    false,
		},
		{
			name:       "tls-groups only",
			tlsGroups:  "x25519,secp256r1",
			wantGroups: true,
		},
		{
			name:            "all three TLS flags",
			tlsMinVersion:   "VersionTLS13",
			tlsCipherSuites: "TLS_AES_256_GCM_SHA384",
			tlsGroups:       "x25519",
			wantMinVersion:  true,
			wantCiphers:     true,
			wantGroups:      true,
		},
		{
			name:           "tls-min-version only",
			tlsMinVersion:  "VersionTLS13",
			wantMinVersion: true,
			wantCiphers:    false,
		},
		{
			name:            "tls-cipher-suites only",
			tlsCipherSuites: "TLS_AES_256_GCM_SHA384",
			wantMinVersion:  false,
			wantCiphers:     true,
		},
		{
			name:            "both tls-min-version and tls-cipher-suites",
			tlsMinVersion:   "VersionTLS13",
			tlsCipherSuites: "TLS_AES_256_GCM_SHA384",
			wantMinVersion:  true,
			wantCiphers:     true,
		},
	}

	// Deployments that always exist in a default cluster manager reconciliation
	// and that we added TLS flag injection to.
	checkDeployments := []string{
		"testhub-registration-controller",
		"testhub-registration-webhook",
		"testhub-placement-controller",
		"testhub-work-webhook",
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clusterManager := newClusterManager("testhub")
			tc := newTestController(t, clusterManager)
			tc.clusterManagerController.tlsMinVersion = c.tlsMinVersion
			tc.clusterManagerController.tlsCipherSuites = c.tlsCipherSuites
			tc.clusterManagerController.tlsGroups = c.tlsGroups

			clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
			cd := setDeployment(clusterManager.Name, clusterManagerNamespace)
			setup(t, tc, cd)

			syncContext := testingcommon.NewFakeSyncContext(t, clusterManager.Name)
			if err := tc.clusterManagerController.sync(ctx, syncContext, clusterManager.Name); err != nil {
				t.Fatalf("unexpected sync error: %v", err)
			}

			// Collect all deployments created or updated by the sync.
			deploymentsByName := map[string]*appsv1.Deployment{}
			kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
			for _, action := range kubeActions {
				verb := action.GetVerb()
				if verb != createVerb && verb != "update" {
					continue
				}
				var d *appsv1.Deployment
				if verb == createVerb {
					d, _ = action.(clienttesting.CreateActionImpl).Object.(*appsv1.Deployment)
				} else {
					d, _ = action.(clienttesting.UpdateActionImpl).Object.(*appsv1.Deployment)
				}
				if d != nil {
					deploymentsByName[d.Name] = d
				}
			}

			for _, name := range checkDeployments {
				d, ok := deploymentsByName[name]
				if !ok {
					t.Errorf("deployment %q not found in sync actions", name)
					continue
				}
				args := d.Spec.Template.Spec.Containers[0].Args
				hasMinVersion := containsArg(args, "--tls-min-version=")
				hasCiphers := containsArg(args, "--tls-cipher-suites=")
				hasGroups := containsArg(args, "--tls-groups=")

				if hasMinVersion != c.wantMinVersion {
					t.Errorf("deployment %q: wantMinVersion=%v but hasMinVersion=%v (args: %v)",
						name, c.wantMinVersion, hasMinVersion, args)
				}
				if hasCiphers != c.wantCiphers {
					t.Errorf("deployment %q: wantCiphers=%v but hasCiphers=%v (args: %v)",
						name, c.wantCiphers, hasCiphers, args)
				}
				if hasGroups != c.wantGroups {
					t.Errorf("deployment %q: wantGroups=%v but hasGroups=%v (args: %v)",
						name, c.wantGroups, hasGroups, args)
				}
			}
		})
	}
}

func TestPlacementFeatureGate(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name                   string
		placementConfiguration *operatorapiv1.PlacementConfiguration
		expectDebugServer      bool
	}{
		{
			name: "PlacementDebugServer feature gate enabled",
			placementConfiguration: &operatorapiv1.PlacementConfiguration{
				FeatureGates: []operatorapiv1.FeatureGate{
					{Feature: string(ocmfeature.PlacementDebugServer), Mode: operatorapiv1.FeatureGateModeTypeEnable},
				},
			},
			expectDebugServer: true,
		},
		{
			name: "PlacementDebugServer feature gate disabled",
			placementConfiguration: &operatorapiv1.PlacementConfiguration{
				FeatureGates: []operatorapiv1.FeatureGate{
					{Feature: string(ocmfeature.PlacementDebugServer), Mode: operatorapiv1.FeatureGateModeTypeDisable},
				},
			},
			expectDebugServer: false,
		},
		{
			name:                   "No placement configuration",
			placementConfiguration: nil,
			expectDebugServer:      false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clusterManager := &operatorapiv1.ClusterManager{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cluster-manager",
					Finalizers: []string{clusterManagerFinalizer},
				},
				Spec: operatorapiv1.ClusterManagerSpec{
					RegistrationImagePullSpec: "testregistration",
					PlacementImagePullSpec:    "testplacement",
					DeployOption: operatorapiv1.ClusterManagerDeployOption{
						Mode: operatorapiv1.InstallModeDefault,
					},
					PlacementConfiguration: test.placementConfiguration,
				},
			}

			tc := newTestController(t, clusterManager)
			clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
			setup(t, tc, nil)

			syncContext := testingcommon.NewFakeSyncContext(t, "test-cluster-manager")

			err := tc.clusterManagerController.sync(ctx, syncContext, "test-cluster-manager")
			if err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
			placementDeploymentName := clusterManager.Name + "-placement-controller"
			placementServiceName := clusterManager.Name + "-placement"

			// Check if debug-server container and placement service exist
			var debugServerContainerFound bool
			var placementServiceFound bool
			for _, action := range kubeActions {
				if action.GetVerb() == createVerb {
					if deployment, ok := action.(clienttesting.CreateActionImpl).Object.(*appsv1.Deployment); ok {
						if deployment.Name == placementDeploymentName && deployment.Namespace == clusterManagerNamespace {
							for _, container := range deployment.Spec.Template.Spec.Containers {
								if container.Name == "debug-server" {
									debugServerContainerFound = true
									break
								}
							}
						}
					}
					if service, ok := action.(clienttesting.CreateActionImpl).Object.(*corev1.Service); ok {
						if service.Name == placementServiceName && service.Namespace == clusterManagerNamespace {
							placementServiceFound = true
						}
					}
				}
			}

			if test.expectDebugServer != debugServerContainerFound {
				t.Errorf("Expected debug-server container: %v, found: %v", test.expectDebugServer, debugServerContainerFound)
			}

			if test.expectDebugServer != placementServiceFound {
				t.Errorf("Expected placement service: %v, found: %v", test.expectDebugServer, placementServiceFound)
			}
		})
	}
}

// TestSyncDeployWithTLSConfigGRPC verifies that TLS flags are injected into the
// gRPC server deployment when gRPC auth is enabled and TLS config is set.
func TestSyncDeployWithTLSConfigGRPC(t *testing.T) {
	ctx := t.Context()
	clusterManager := newClusterManager("testhub")
	clusterManager.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
		RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
			{AuthType: operatorapiv1.GRPCAuthType},
		},
	}

	tc := newTestController(t, clusterManager)
	tc.clusterManagerController.tlsMinVersion = "VersionTLS13"
	tc.clusterManagerController.tlsCipherSuites = "TLS_AES_256_GCM_SHA384"
	tc.clusterManagerController.tlsGroups = "x25519,secp256r1"

	clusterManagerNamespace := helpers.ClusterManagerNamespace(
		clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
	cd := setDeployment(clusterManager.Name, clusterManagerNamespace)
	setup(t, tc, cd)

	syncContext := testingcommon.NewFakeSyncContext(t, clusterManager.Name)
	if err := tc.clusterManagerController.sync(ctx, syncContext, clusterManager.Name); err != nil {
		t.Fatalf("unexpected sync error: %v", err)
	}

	// Find the gRPC server deployment in sync actions.
	kubeActions := append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...)
	var grpcDeploy *appsv1.Deployment
	for _, action := range kubeActions {
		if action.GetVerb() != createVerb && action.GetVerb() != "update" {
			continue
		}
		var d *appsv1.Deployment
		if action.GetVerb() == createVerb {
			d, _ = action.(clienttesting.CreateActionImpl).Object.(*appsv1.Deployment)
		} else {
			d, _ = action.(clienttesting.UpdateActionImpl).Object.(*appsv1.Deployment)
		}
		if d != nil && d.Name == "testhub-grpc-server" {
			grpcDeploy = d
		}
	}

	if grpcDeploy == nil {
		t.Fatal("gRPC server deployment not found in sync actions")
	}

	args := grpcDeploy.Spec.Template.Spec.Containers[0].Args
	if !containsArg(args, "--tls-min-version=VersionTLS13") {
		t.Errorf("gRPC server deployment missing --tls-min-version flag (args: %v)", args)
	}
	if !containsArg(args, "--tls-cipher-suites=TLS_AES_256_GCM_SHA384") {
		t.Errorf("gRPC server deployment missing --tls-cipher-suites flag (args: %v)", args)
	}
	if !containsArg(args, "--tls-groups=x25519,secp256r1") {
		t.Errorf("gRPC server deployment missing --tls-groups flag (args: %v)", args)
	}
}

func containsArg(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func TestNetworkPolicyFeatureGate(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name               string
		featureGates       []operatorapiv1.FeatureGate
		expectBaseNPs      bool
		expectPrometheusNP bool
	}{
		{
			name:               "feature gate disabled — no NPs",
			featureGates:       nil,
			expectBaseNPs:      false,
			expectPrometheusNP: false,
		},
		{
			name: "feature gate enabled — all NPs applied",
			featureGates: []operatorapiv1.FeatureGate{
				{Feature: "NetworkPolicies", Mode: operatorapiv1.FeatureGateModeTypeEnable},
			},
			expectBaseNPs:      true,
			expectPrometheusNP: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clusterManager := newClusterManager("testhub")
			if c.featureGates != nil {
				if clusterManager.Spec.RegistrationConfiguration == nil {
					clusterManager.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{}
				}
				clusterManager.Spec.RegistrationConfiguration.FeatureGates = c.featureGates
			}

			tc := newTestController(t, clusterManager)
			clusterManagerNamespace := helpers.ClusterManagerNamespace(clusterManager.Name, clusterManager.Spec.DeployOption.Mode)
			setup(t, tc, setDeployment(clusterManager.Name, clusterManagerNamespace))

			syncContext := testingcommon.NewFakeSyncContext(t, "testhub")
			if err := tc.clusterManagerController.sync(ctx, syncContext, "testhub"); err != nil {
				t.Fatalf("unexpected sync error: %v", err)
			}

			baseNPNames := []string{"default-deny-all", "allow-egress", "allow-intra-namespace", "allow-hub-ingress"}
			createdNPs := map[string]bool{}
			for _, action := range tc.hubKubeClient.Actions() {
				if action.GetVerb() != createVerb {
					continue
				}
				obj := action.(clienttesting.CreateActionImpl).Object
				if np, ok := obj.(interface{ GetName() string }); ok {
					createdNPs[np.GetName()] = true
				}
			}

			if c.expectBaseNPs {
				for _, name := range baseNPNames {
					if !createdNPs[name] {
						t.Errorf("expectBaseNPs=true but NetworkPolicy %q was not created", name)
					}
				}
			} else {
				for _, name := range baseNPNames {
					if createdNPs[name] {
						t.Errorf("expectBaseNPs=false but NetworkPolicy %q was created", name)
					}
				}
			}
			if hasPrometheus := createdNPs["allow-prometheus-ingress"]; hasPrometheus != c.expectPrometheusNP {
				t.Errorf("expectPrometheusNP=%v but hasPrometheusNP=%v", c.expectPrometheusNP, hasPrometheus)
			}
		})
	}
}

func TestGetIdentityCreatorRoleAndTags(t *testing.T) {
	cases := []struct {
		name             string
		hubClusterArn    string
		credentialSource operatorapiv1.AwsCredentialSource
		expected         string
	}{
		{
			name:          "commercial partition",
			hubClusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			expected:      "arn:aws:iam::123456789012:role/hub-cluster_managed-cluster-identity-creator",
		},
		{
			name:          "govcloud partition",
			hubClusterArn: "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster",
			expected:      "arn:aws-us-gov:iam::123456789012:role/hub-cluster_managed-cluster-identity-creator",
		},
		{
			name:          "iso partition",
			hubClusterArn: "arn:aws-iso:eks:us-iso-east-1:123456789012:cluster/hub-cluster",
			expected:      "arn:aws-iso:iam::123456789012:role/hub-cluster_managed-cluster-identity-creator",
		},
		{
			name:             "explicit IRSA credential source",
			hubClusterArn:    "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			credentialSource: operatorapiv1.AwsCredentialSourceIRSA,
			expected:         "arn:aws:iam::123456789012:role/hub-cluster_managed-cluster-identity-creator",
		},
		{
			name:             "PodIdentity credential source skips the annotation",
			hubClusterArn:    "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
			credentialSource: operatorapiv1.AwsCredentialSourcePodIdentity,
			expected:         "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cm := operatorapiv1.ClusterManager{
				Spec: operatorapiv1.ClusterManagerSpec{
					RegistrationConfiguration: &operatorapiv1.RegistrationHubConfiguration{
						RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{
							{
								AuthType: operatorapiv1.AwsIrsaAuthType,
								AwsIrsa: &operatorapiv1.AwsIrsaConfig{
									HubClusterArn:    c.hubClusterArn,
									CredentialSource: c.credentialSource,
								},
							},
						},
					},
				},
			}
			roleArn, err := getIdentityCreatorRoleAndTags(cm)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if roleArn != c.expected {
				t.Errorf("expected role arn %q, but got %q", c.expected, roleArn)
			}
		})
	}
}

func TestAwsResourceManagementArg(t *testing.T) {
	cases := []struct {
		name               string
		resourceManagement operatorapiv1.AwsResourceManagement
		expectedArg        string
	}{
		{name: "unset"},
		{name: "Managed is the default and is not rendered", resourceManagement: operatorapiv1.AwsResourceManagementManaged},
		{
			name:               "UseExisting",
			resourceManagement: operatorapiv1.AwsResourceManagementUseExisting,
			expectedArg:        "--aws-resource-management=UseExisting",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cm := newClusterManager("testhub")
			cm.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationHubConfiguration{
				RegistrationDrivers: []operatorapiv1.RegistrationDriverHub{{
					AuthType: operatorapiv1.AwsIrsaAuthType,
					AwsIrsa: &operatorapiv1.AwsIrsaConfig{
						HubClusterArn:      "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster",
						ResourceManagement: c.resourceManagement,
					},
				}},
			}
			tc := newTestController(t, cm)
			clusterManagerNamespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)
			setup(t, tc, setDeployment(cm.Name, clusterManagerNamespace))

			if err := tc.clusterManagerController.sync(t.Context(), testingcommon.NewFakeSyncContext(t, cm.Name), cm.Name); err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			var deployment *appsv1.Deployment
			for _, action := range append(tc.hubKubeClient.Actions(), tc.managementKubeClient.Actions()...) {
				var object runtime.Object
				switch a := action.(type) {
				case clienttesting.CreateActionImpl:
					object = a.Object
				case clienttesting.UpdateActionImpl:
					object = a.Object
				}
				if d, ok := object.(*appsv1.Deployment); ok && d.Name == cm.Name+"-registration-controller" {
					deployment = d
				}
			}
			if deployment == nil {
				t.Fatal("registration controller deployment was not created")
			}

			var gotArg string
			for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, "--aws-resource-management") {
					gotArg = arg
				}
			}
			if gotArg != c.expectedArg {
				t.Errorf("expected arg %q, got %q", c.expectedArg, gotArg)
			}
		})
	}
}
