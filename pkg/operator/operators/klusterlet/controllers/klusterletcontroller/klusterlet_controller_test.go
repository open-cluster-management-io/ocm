package klusterletcontroller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ghodss/yaml"
	"github.com/openshift/library-go/pkg/assets"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	fakeapiextensions "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/version"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"
	"k8s.io/klog/v2"

	fakeoperatorclient "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	operatorinformers "open-cluster-management.io/api/client/operator/informers/externalversions"
	fakeworkclient "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	ocmfeature "open-cluster-management.io/api/feature"
	operatorapiv1 "open-cluster-management.io/api/operator/v1"
	workapiv1 "open-cluster-management.io/api/work/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/events"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"
	sdktls "open-cluster-management.io/sdk-go/pkg/tls"

	"open-cluster-management.io/ocm/manifests"
	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
	testinghelper "open-cluster-management.io/ocm/pkg/operator/helpers/testing"
)

const (
	createVerb                   = "create"
	deleteVerb                   = "delete"
	crdResourceName              = "customresourcedefinitions"
	hostedKubeconfigCreationTime = "2021-01-02T15:04:05Z"
	hubClusterNameArgPrefix      = "--hub-cluster-name="
)

type testController struct {
	controller         *klusterletController
	cleanupController  *klusterletCleanupController
	kubeClient         *fakekube.Clientset
	apiExtensionClient *fakeapiextensions.Clientset
	operatorClient     *fakeoperatorclient.Clientset
	workClient         *fakeworkclient.Clientset
	operatorStore      cache.Store

	managedKubeClient         *fakekube.Clientset
	managedApiExtensionClient *fakeapiextensions.Clientset
	managedWorkClient         *fakeworkclient.Clientset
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

func newServiceAccountSecret(name, namespace string) *corev1.Secret {
	secret := newSecret(name, namespace)
	secret.Data["token"] = []byte("test-token")
	secret.Type = corev1.SecretTypeServiceAccountToken
	return secret
}

func removeKlusterletFinalizer(k *operatorapiv1.Klusterlet, f string) *operatorapiv1.Klusterlet {
	finalizers := make([]string, 0)
	for _, finalizer := range k.Finalizers {
		if finalizer == f {
			continue
		}
		finalizers = append(finalizers, finalizer)
	}
	k.SetFinalizers(finalizers)
	return k
}

func newKlusterlet(name, namespace, clustername string) *operatorapiv1.Klusterlet {
	return &operatorapiv1.Klusterlet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Finalizers: []string{klusterletFinalizer},
		},
		Spec: operatorapiv1.KlusterletSpec{
			RegistrationImagePullSpec: "testregistration",
			WorkImagePullSpec:         "testwork",
			ImagePullSpec:             "testagent",
			ClusterName:               clustername,
			Namespace:                 namespace,
			ExternalServerURLs:        []operatorapiv1.ServerURL{},
			RegistrationConfiguration: &operatorapiv1.RegistrationConfiguration{
				FeatureGates: []operatorapiv1.FeatureGate{
					{
						Feature: "AddonManagement",
						Mode:    "Enable",
					},
				},
				KubeAPIQPS:   10,
				KubeAPIBurst: 60,
			},
			WorkConfiguration: &operatorapiv1.WorkAgentConfiguration{
				KubeAPIQPS:      20,
				KubeAPIBurst:    50,
				HubKubeAPIQPS:   40,
				HubKubeAPIBurst: 80,
			},
			HubApiServerHostAlias: &operatorapiv1.HubApiServerHostAlias{
				IP:       "11.22.33.44",
				Hostname: "open-cluster-management.io",
			},
		},
	}
}

func newKlusterletHosted(name, namespace, clustername string) *operatorapiv1.Klusterlet {
	klusterlet := newKlusterlet(name, namespace, clustername)
	klusterlet.Spec.RegistrationConfiguration.RegistrationDriver = operatorapiv1.RegistrationDriver{}
	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeHosted
	klusterlet.Finalizers = append(klusterlet.Finalizers, klusterletHostedFinalizer)
	return klusterlet
}

func newNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
}

func newNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"node-role.kubernetes.io/master": "",
			},
		},
	}
}

func newServiceAccount(name, namespace string, referenceSecret string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Secrets: []corev1.ObjectReference{
			{
				Name:      referenceSecret,
				Namespace: namespace,
			},
		},
	}
}

func newTestController(t *testing.T, klusterlet *operatorapiv1.Klusterlet, recorder events.Recorder,
	appliedManifestWorks []runtime.Object, enableSyncLabels bool, objects ...runtime.Object) *testController {
	fakeKubeClient := fakekube.NewSimpleClientset(objects...)
	fakeAPIExtensionClient := fakeapiextensions.NewSimpleClientset()
	fakeOperatorClient := fakeoperatorclient.NewSimpleClientset(klusterlet)
	fakeWorkClient := fakeworkclient.NewSimpleClientset(appliedManifestWorks...)
	operatorInformers := operatorinformers.NewSharedInformerFactory(fakeOperatorClient, 5*time.Minute)
	kubeVersion, _ := version.ParseGeneric("v1.18.0")

	hubController := &klusterletController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.Klusterlet, operatorapiv1.KlusterletSpec, operatorapiv1.KlusterletStatus](fakeOperatorClient.OperatorV1().Klusterlets()),
		kubeClient:        fakeKubeClient,
		klusterletLister:  operatorInformers.Operator().V1().Klusterlets().Lister(),
		kubeVersion:       kubeVersion,
		operatorNamespace: "open-cluster-management",
		cache:             resourceapply.NewResourceCache(),
		managedClusterClientsBuilder: newManagedClusterClientsBuilder(fakeKubeClient, fakeAPIExtensionClient,
			fakeWorkClient.WorkV1().AppliedManifestWorks()),
		enableSyncLabels: enableSyncLabels,
	}

	cleanupController := &klusterletCleanupController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.Klusterlet, operatorapiv1.KlusterletSpec, operatorapiv1.KlusterletStatus](fakeOperatorClient.OperatorV1().Klusterlets()),
		kubeClient:        fakeKubeClient,
		klusterletLister:  operatorInformers.Operator().V1().Klusterlets().Lister(),
		kubeVersion:       kubeVersion,
		operatorNamespace: "open-cluster-management",
		managedClusterClientsBuilder: newManagedClusterClientsBuilder(fakeKubeClient, fakeAPIExtensionClient,
			fakeWorkClient.WorkV1().AppliedManifestWorks()),
	}

	store := operatorInformers.Operator().V1().Klusterlets().Informer().GetStore()
	if err := store.Add(klusterlet); err != nil {
		t.Fatal(err)
	}

	return &testController{
		controller:         hubController,
		cleanupController:  cleanupController,
		kubeClient:         fakeKubeClient,
		apiExtensionClient: fakeAPIExtensionClient,
		operatorClient:     fakeOperatorClient,
		workClient:         fakeWorkClient,
		operatorStore:      store,
	}
}

func newTestControllerHosted(
	t *testing.T, klusterlet *operatorapiv1.Klusterlet,
	appliedManifestWorks []runtime.Object,
	objects ...runtime.Object) *testController {
	fakeKubeClient := fakekube.NewSimpleClientset(objects...)
	fakeAPIExtensionClient := fakeapiextensions.NewSimpleClientset()
	fakeOperatorClient := fakeoperatorclient.NewSimpleClientset(klusterlet)
	fakeWorkClient := fakeworkclient.NewSimpleClientset()
	operatorInformers := operatorinformers.NewSharedInformerFactory(fakeOperatorClient, 5*time.Minute)
	kubeVersion, _ := version.ParseGeneric("v1.18.0")

	klusterletNamespace := helpers.KlusterletNamespace(klusterlet)
	saRegistrationSecret := newServiceAccountSecret(fmt.Sprintf("%s-token", serviceAccountName("registration-sa", klusterlet)), klusterlet.Name)
	saWorkSecret := newServiceAccountSecret(fmt.Sprintf("%s-token", serviceAccountName("work-sa", klusterlet)), klusterlet.Name)
	fakeManagedKubeClient := fakekube.NewSimpleClientset()
	getRegistrationServiceAccountCount := 0
	getWorkServiceAccountCount := 0
	// fake the get serviceaccount, since there is no kubernetes controller to create service account related secret.
	// count the number of getting serviceaccount:
	// - the first call will return empty(Apply service account will invoke GetServiceAccount firstly),return empty will let the Apply service account to creation.
	// - After the first one, we will return a service account with secrets.
	fakeManagedKubeClient.PrependReactor("get", "serviceaccounts", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(clienttesting.GetAction).GetName()
		namespace := action.(clienttesting.GetAction).GetNamespace()
		if namespace == klusterletNamespace && name == serviceAccountName("registration-sa", klusterlet) {
			getRegistrationServiceAccountCount++
			if getRegistrationServiceAccountCount > 1 {
				sa := newServiceAccount(name, klusterletNamespace, saRegistrationSecret.Name)
				return true, sa, nil
			}
		}

		if namespace == klusterletNamespace && name == serviceAccountName("work-sa", klusterlet) {
			getWorkServiceAccountCount++
			if getWorkServiceAccountCount > 1 {
				sa := newServiceAccount(name, klusterletNamespace, saWorkSecret.Name)
				return true, sa, nil
			}
		}
		return false, nil, nil
	})
	fakeManagedKubeClient.PrependReactor("get", "secrets", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		name := action.(clienttesting.GetAction).GetName()
		namespace := action.(clienttesting.GetAction).GetNamespace()
		if namespace == klusterletNamespace && name == saRegistrationSecret.Name {
			return true, saRegistrationSecret, nil
		}
		if namespace == klusterletNamespace && name == saWorkSecret.Name {
			return true, saWorkSecret, nil
		}
		return false, nil, nil
	})

	fakeManagedAPIExtensionClient := fakeapiextensions.NewSimpleClientset()
	fakeManagedWorkClient := fakeworkclient.NewSimpleClientset(appliedManifestWorks...)
	hubController := &klusterletController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.Klusterlet, operatorapiv1.KlusterletSpec, operatorapiv1.KlusterletStatus](fakeOperatorClient.OperatorV1().Klusterlets()),
		kubeClient:        fakeKubeClient,
		klusterletLister:  operatorInformers.Operator().V1().Klusterlets().Lister(),
		kubeVersion:       kubeVersion,
		operatorNamespace: "open-cluster-management",
		cache:             resourceapply.NewResourceCache(),
		managedClusterClientsBuilder: &fakeManagedClusterBuilder{
			fakeWorkClient:         fakeManagedWorkClient,
			fakeAPIExtensionClient: fakeManagedAPIExtensionClient,
			fakeKubeClient:         fakeManagedKubeClient,
		},
	}
	cleanupController := &klusterletCleanupController{
		patcher: patcher.NewPatcher[
			*operatorapiv1.Klusterlet, operatorapiv1.KlusterletSpec, operatorapiv1.KlusterletStatus](fakeOperatorClient.OperatorV1().Klusterlets()),
		kubeClient:        fakeKubeClient,
		klusterletLister:  operatorInformers.Operator().V1().Klusterlets().Lister(),
		kubeVersion:       kubeVersion,
		operatorNamespace: "open-cluster-management",
		managedClusterClientsBuilder: &fakeManagedClusterBuilder{
			fakeWorkClient:         fakeManagedWorkClient,
			fakeAPIExtensionClient: fakeManagedAPIExtensionClient,
			fakeKubeClient:         fakeManagedKubeClient,
		},
	}

	store := operatorInformers.Operator().V1().Klusterlets().Informer().GetStore()
	if err := store.Add(klusterlet); err != nil {
		t.Fatal(err)
	}

	return &testController{
		controller:         hubController,
		cleanupController:  cleanupController,
		kubeClient:         fakeKubeClient,
		apiExtensionClient: fakeAPIExtensionClient,
		operatorClient:     fakeOperatorClient,
		workClient:         fakeWorkClient,
		operatorStore:      store,

		managedKubeClient:         fakeManagedKubeClient,
		managedApiExtensionClient: fakeManagedAPIExtensionClient,
		managedWorkClient:         fakeManagedWorkClient,
	}
}

func (c *testController) setDefaultManagedClusterClientsBuilder() *testController {
	c.controller.managedClusterClientsBuilder = newManagedClusterClientsBuilder(
		c.kubeClient,
		c.apiExtensionClient,
		c.workClient.WorkV1().AppliedManifestWorks(),
	)
	c.cleanupController.managedClusterClientsBuilder = newManagedClusterClientsBuilder(
		c.kubeClient,
		c.apiExtensionClient,
		c.workClient.WorkV1().AppliedManifestWorks(),
	)
	return c
}

func getDeployments(actions []clienttesting.Action, verb, suffix string) *appsv1.Deployment {

	var deployments []*appsv1.Deployment
	for _, action := range actions {
		if action.GetVerb() != verb || action.GetResource().Resource != "deployments" {
			continue
		}

		if verb == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			deployments = append(deployments, object.(*appsv1.Deployment))
		}

		if verb == "update" {
			object := action.(clienttesting.UpdateActionImpl).Object
			deployments = append(deployments, object.(*appsv1.Deployment))
		}
	}

	for _, deployment := range deployments {
		if strings.HasSuffix(deployment.Name, suffix) {
			return deployment
		}
	}

	return nil
}

func assertKlusterletDeployment(t *testing.T, registrationAuthType string, actions []clienttesting.Action, verb, serverURL, clusterName string,
	claimConfig *operatorapiv1.ClusterClaimConfiguration) {
	deployment := getDeployments(actions, verb, "agent")
	if deployment == nil {
		t.Errorf("klusterlet deployment not found")
		return
	}
	if len(deployment.Spec.Template.Spec.Containers) != 1 {
		t.Errorf("Expect 1 containers in deployment spec, actual %d", len(deployment.Spec.Template.Spec.Containers))
		return
	}

	args := deployment.Spec.Template.Spec.Containers[0].Args
	volumeMounts := deployment.Spec.Template.Spec.Containers[0].VolumeMounts
	volumes := deployment.Spec.Template.Spec.Volumes

	expectedArgs := []string{
		"/registration-operator",
		"agent",
		fmt.Sprintf("--spoke-cluster-name=%s", clusterName),
		"--bootstrap-kubeconfig=/spoke/bootstrap/kubeconfig",
	}

	// --hub-cluster-name is rendered from the hub kubeconfig in hub-kubeconfig-secret, which every
	// fixture here builds with newKubeConfig.
	expectedArgs = append(expectedArgs, "--agent-id=", "--hub-cluster-name=test-cluster",
		"--workload-source-driver=kube", "--workload-source-config=/spoke/hub-kubeconfig/kubeconfig",
		"--status-sync-interval=60s", "--kube-api-qps=20", "--kube-api-burst=60", "--hub-kube-api-qps=40", "--hub-kube-api-burst=80")

	if serverURL != "" {
		expectedArgs = append(expectedArgs, fmt.Sprintf("--spoke-external-server-urls=%s", serverURL))
	}

	if claimConfig != nil {
		if claimConfig.MaxCustomClusterClaims > 0 {
			expectedArgs = append(expectedArgs, fmt.Sprintf("--max-custom-cluster-claims=%d", claimConfig.MaxCustomClusterClaims))
		}
		if len(claimConfig.ReservedClusterClaimSuffixes) > 0 {
			expectedArgs = append(expectedArgs, fmt.Sprintf("--reserved-cluster-claim-suffixes=%s",
				strings.Join(claimConfig.ReservedClusterClaimSuffixes, ",")))
		}
	}
	if registrationAuthType == "awsirsa" {
		expectedArgs = append(expectedArgs,
			"--registration-auth=awsirsa",
			"--hub-cluster-arn=arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			"--managed-cluster-arn=arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
			"--managed-cluster-role-suffix=7f8141296c75f2871e3d030f85c35692")
	}

	if !equality.Semantic.DeepEqual(args, expectedArgs) {
		t.Errorf("Expect args %v, but got %v", expectedArgs, args)
		return
	}

	if registrationAuthType == "awsirsa" {
		assert.True(t, isDotAwsMounted(volumeMounts))
		assert.True(t, isDotAwsVolumePresent(volumes))
	}

}

func isDotAwsVolumePresent(volumes []corev1.Volume) bool {
	for _, volume := range volumes {
		if volume.Name == "dot-aws" {
			return true
		}
	}
	return false
}

func isDotAwsMounted(mounts []corev1.VolumeMount) bool {
	for _, mount := range mounts {
		if mount.Name == "dot-aws" && mount.MountPath == "/.aws" {
			return true
		}
	}
	return false
}

func assertRegistrationDeployment(t *testing.T, actions []clienttesting.Action, verb, serverURL, clusterName string, replica int32, awsAuth bool) {
	deployment := getDeployments(actions, verb, "registration-agent")
	if deployment == nil {
		t.Errorf("registration deployment not found")
		return
	}
	if len(deployment.Spec.Template.Spec.Containers) != 1 {
		t.Errorf("Expect 1 containers in deployment spec, actual %d", len(deployment.Spec.Template.Spec.Containers))
		return
	}

	args := deployment.Spec.Template.Spec.Containers[0].Args
	expectedArgs := []string{
		"/registration",
		"agent",
		fmt.Sprintf("--spoke-cluster-name=%s", clusterName),
		"--bootstrap-kubeconfig=/spoke/bootstrap/kubeconfig",
	}

	if serverURL != "" {
		expectedArgs = append(expectedArgs, fmt.Sprintf("--spoke-external-server-urls=%s", serverURL))
	}

	expectedArgs = append(expectedArgs, "--kube-api-qps=10", "--kube-api-burst=60")
	if awsAuth {
		expectedArgs = append(expectedArgs, "--registration-auth=awsirsa",
			"--hub-cluster-arn=arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			"--managed-cluster-arn=arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
			"--managed-cluster-role-suffix=7f8141296c75f2871e3d030f85c35692")
	}
	if !equality.Semantic.DeepEqual(args, expectedArgs) {
		t.Errorf("Expect args %v, but got %v", expectedArgs, args)
		return
	}

	if *deployment.Spec.Replicas != replica {
		t.Errorf("Unexpected registration replica, expect %d, got %d", replica, *deployment.Spec.Replicas)
		return
	}
}

func assertWorkDeployment(t *testing.T, actions []clienttesting.Action, verb, clusterName string,
	mode operatorapiv1.InstallMode, replica int32,
	workStatusSyncInterval, appliedManifestWorkEvictionGracePeriod string) {
	deployment := getDeployments(actions, verb, "work-agent")
	if deployment == nil {
		t.Errorf("work deployment not found")
		return
	}
	if len(deployment.Spec.Template.Spec.Containers) != 1 {
		t.Errorf("Expect 1 containers in deployment spec, actual %d", len(deployment.Spec.Template.Spec.Containers))
		return
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	expectArgs := []string{
		"/work",
		"agent",
		fmt.Sprintf("--spoke-cluster-name=%s", clusterName),
		"--workload-source-driver=kube",
		"--workload-source-config=/spoke/hub-kubeconfig/kubeconfig",
		"--agent-id=",
		// Rendered from the hub kubeconfig in hub-kubeconfig-secret, which every fixture here
		// builds with newKubeConfig.
		"--hub-cluster-name=test-cluster",
	}

	if helpers.IsHosted(mode) {
		expectArgs = append(expectArgs,
			"--spoke-kubeconfig=/spoke/config/kubeconfig",
			"--terminate-on-files=/spoke/config/kubeconfig")
	}
	expectArgs = append(expectArgs, "--terminate-on-files=/spoke/hub-kubeconfig/kubeconfig")

	if workStatusSyncInterval != "" {
		expectArgs = append(expectArgs, fmt.Sprintf("--status-sync-interval=%s", workStatusSyncInterval))
	}

	expectArgs = append(expectArgs, "--kube-api-qps=20", "--kube-api-burst=50", "--hub-kube-api-qps=40", "--hub-kube-api-burst=80")
	if appliedManifestWorkEvictionGracePeriod != "" {
		expectArgs = append(expectArgs, fmt.Sprintf("--appliedmanifestwork-eviction-grace-period=%s", appliedManifestWorkEvictionGracePeriod))
	}

	if !equality.Semantic.DeepEqual(args, expectArgs) {
		t.Errorf("Expect args %v, but got %v", expectArgs, args)
		return
	}
	if *deployment.Spec.Replicas != replica {
		t.Errorf("Unexpected registration replica, expect %d, got %d", replica, *deployment.Spec.Replicas)
		return
	}
}

func ensureObject(t *testing.T, object runtime.Object, klusterlet *operatorapiv1.Klusterlet, enableSyncLabels bool) {
	access, err := meta.Accessor(object)
	if err != nil {
		t.Errorf("Unable to access objectmeta: %v", err)
		return
	}

	if enableSyncLabels && !helpers.MapCompare(helpers.GetKlusterletAgentLabels(klusterlet, enableSyncLabels), access.GetLabels()) {
		t.Errorf("the labels of klusterlet are not synced to %v", access.GetName())
		return
	}

	namespace := helpers.AgentNamespace(klusterlet)
	switch o := object.(type) { //nolint:gocritic
	case *appsv1.Deployment:
		if strings.Contains(access.GetName(), "registration") { //nolint:gocritic
			testingcommon.AssertEqualNameNamespace(
				t, access.GetName(), access.GetNamespace(),
				fmt.Sprintf("%s-registration-agent", klusterlet.Name), namespace)
			if klusterlet.Spec.RegistrationImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
				t.Errorf("Image does not match to the expected.")
				return
			}
		} else if strings.Contains(access.GetName(), "work") {
			testingcommon.AssertEqualNameNamespace(
				t, access.GetName(), access.GetNamespace(),
				fmt.Sprintf("%s-work-agent", klusterlet.Name), namespace)
			if klusterlet.Spec.WorkImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
				t.Errorf("Image does not match to the expected.")
				return
			}
		} else if strings.Contains(access.GetName(), "agent") {
			testingcommon.AssertEqualNameNamespace(
				t, access.GetName(), access.GetNamespace(),
				fmt.Sprintf("%s-agent", klusterlet.Name), namespace)
			if klusterlet.Spec.ImagePullSpec != o.Spec.Template.Spec.Containers[0].Image {
				t.Errorf("Image does not match to the expected.")
				return
			}
		} else {
			t.Errorf("unexpected deployment")
			return
		}
	}
}

// TestSyncDeploy test deployment of klusterlet components
func TestSyncDeploy(t *testing.T) {
	cases := []struct {
		name             string
		enableSyncLabels bool
	}{
		{
			name:             "disable sync labels",
			enableSyncLabels: false,
		},
		{
			name:             "enable sync labels",
			enableSyncLabels: true,
		},
	}

	for _, c := range cases {
		klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
		bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
		hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
		hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
		namespace := newNamespace("testns")
		syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

		t.Run(c.name, func(t *testing.T) {
			controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, c.enableSyncLabels,
				bootStrapSecret, hubKubeConfigSecret, namespace)

			err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
			if err != nil {
				t.Errorf("Expected non error when sync, %v", err)
			}

			var createObjects []runtime.Object
			kubeActions := controller.kubeClient.Actions()
			for _, action := range kubeActions {
				if action.GetVerb() == createVerb {
					object := action.(clienttesting.CreateActionImpl).Object
					createObjects = append(createObjects, object)
				}
			}

			// Check if resources are created as expected
			// 11 managed static manifests + 12 management static manifests - 2 duplicated service account manifests + 1 addon namespace + 2 deployments
			if len(createObjects) != 24 {
				t.Errorf("Expect 24 objects created in the sync loop, actual %d", len(createObjects))
			}
			for _, object := range createObjects {
				ensureObject(t, object, klusterlet, false)
			}

			apiExtenstionAction := controller.apiExtensionClient.Actions()
			var createCRDObjects []runtime.Object
			for _, action := range apiExtenstionAction {
				if action.GetVerb() == createVerb && action.GetResource().Resource == crdResourceName {
					object := action.(clienttesting.CreateActionImpl).Object
					createCRDObjects = append(createCRDObjects, object)
				}
			}
			if len(createCRDObjects) != 2 {
				t.Errorf("Expect 2 objects created in the sync loop, actual %d", len(createCRDObjects))
			}

			operatorAction := controller.operatorClient.Actions()
			testingcommon.AssertActions(t, operatorAction, "patch")
			klusterlet = &operatorapiv1.Klusterlet{}
			patchData := operatorAction[0].(clienttesting.PatchActionImpl).Patch
			err = json.Unmarshal(patchData, klusterlet)
			if err != nil {
				t.Fatal(err)
			}
			testinghelper.AssertOnlyConditions(
				t, klusterlet,
				testinghelper.NamedCondition(operatorapiv1.ConditionKlusterletApplied, "KlusterletApplied", metav1.ConditionTrue),
				testinghelper.NamedCondition(helpers.FeatureGatesTypeValid, helpers.FeatureGatesReasonAllValid, metav1.ConditionTrue),
			)
		})
	}
}

func TestSyncDeployWithNetworkPolicies(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	klusterlet.Spec.RegistrationConfiguration.FeatureGates = append(
		klusterlet.Spec.RegistrationConfiguration.FeatureGates,
		operatorapiv1.FeatureGate{Feature: string(helpers.NetworkPolicies), Mode: operatorapiv1.FeatureGateModeTypeEnable},
	)
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var createObjects []runtime.Object
	kubeActions := controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createObjects = append(createObjects, object)
		}
	}

	// 11 managed static manifests + 12 management static manifests + 4 network policies
	// - 2 duplicated service account manifests + 1 addon namespace + 2 deployments
	if len(createObjects) != 28 {
		t.Errorf("Expect 28 objects created in the sync loop, actual %d", len(createObjects))
	}
}

func TestSyncDeploySingleton(t *testing.T) {
	cases := []struct {
		name             string
		enableSyncLabels bool
	}{
		{
			name:             "disable sync labels",
			enableSyncLabels: false,
		},
		{
			name:             "enable sync labels",
			enableSyncLabels: true,
		},
	}

	for _, c := range cases {
		klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
		klusterlet.SetLabels(map[string]string{"test": "123", "abc": "abc", "123": "213"})
		klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
		bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
		hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
		hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
		namespace := newNamespace("testns")
		syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

		t.Run(c.name, func(t *testing.T) {
			controller := newTestController(t, klusterlet, syncContext.Recorder(), nil,
				c.enableSyncLabels, bootStrapSecret, hubKubeConfigSecret, namespace)

			err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
			if err != nil {
				t.Errorf("Expected non error when sync, %v", err)
			}

			var createObjects []runtime.Object
			kubeActions := controller.kubeClient.Actions()
			for _, action := range kubeActions {
				if action.GetVerb() == createVerb {
					object := action.(clienttesting.CreateActionImpl).Object
					createObjects = append(createObjects, object)

				}
			}

			// Check if resources are created as expected
			// 10 managed static manifests + 11 management static manifests - 1 service account manifests + 1 addon namespace + 1 deployments
			if len(createObjects) != 22 {
				t.Errorf("Expect 21 objects created in the sync loop, actual %d", len(createObjects))
			}
			for _, object := range createObjects {
				ensureObject(t, object, klusterlet, false)
			}

			apiExtenstionAction := controller.apiExtensionClient.Actions()
			var createCRDObjects []runtime.Object
			for _, action := range apiExtenstionAction {
				if action.GetVerb() == createVerb && action.GetResource().Resource == crdResourceName {
					object := action.(clienttesting.CreateActionImpl).Object
					createCRDObjects = append(createCRDObjects, object)
				}
			}
			if len(createCRDObjects) != 2 {
				t.Errorf("Expect 2 objects created in the sync loop, actual %d", len(createCRDObjects))
			}

			operatorAction := controller.operatorClient.Actions()
			testingcommon.AssertActions(t, operatorAction, "patch")
			klusterlet = &operatorapiv1.Klusterlet{}
			patchData := operatorAction[0].(clienttesting.PatchActionImpl).Patch
			err = json.Unmarshal(patchData, klusterlet)
			if err != nil {
				t.Fatal(err)
			}
			testinghelper.AssertOnlyConditions(
				t, klusterlet,
				testinghelper.NamedCondition(operatorapiv1.ConditionKlusterletApplied, "KlusterletApplied", metav1.ConditionTrue),
				testinghelper.NamedCondition(helpers.FeatureGatesTypeValid, helpers.FeatureGatesReasonAllValid, metav1.ConditionTrue),
			)
		})
	}
}

// TestSyncDeployHosted test deployment of klusterlet components in hosted mode
func TestSyncDeployHosted(t *testing.T) {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionReadyToApply, Status: metav1.ConditionTrue, Reason: "KlusterletPrepared",
		Message: "Klusterlet is ready to apply, the external managed kubeconfig secret was created at: " +
			hostedKubeconfigCreationTime,
	})
	agentNamespace := helpers.AgentNamespace(klusterlet)
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, agentNamespace)
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, agentNamespace)
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	// externalManagedSecret := newSecret(helpers.ExternalManagedKubeConfig, agentNamespace)
	// externalManagedSecret.Data["kubeconfig"] = []byte("dummuykubeconnfig")
	namespace := newNamespace(agentNamespace)
	pullSecret := newSecret(helpers.ImagePullSecret, "open-cluster-management")

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestControllerHosted(t, klusterlet, nil, bootStrapSecret,
		hubKubeConfigSecret, namespace, pullSecret /*externalManagedSecret*/)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var createObjectsManagement []runtime.Object
	kubeActions := controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			createObjectsManagement = append(createObjectsManagement, object)
		}
	}
	// Check if resources are created as expected on the management cluster
	// 11 static manifests + 2 secrets(external-managed-kubeconfig-registration,external-managed-kubeconfig-work) +
	// 2 deployments(registration-agent,work-agent) + 1 pull secret
	if len(createObjectsManagement) != 16 {
		t.Errorf("Expect 16 objects created in the sync loop, actual %d", len(createObjectsManagement))
	}
	for _, object := range createObjectsManagement {
		ensureObject(t, object, klusterlet, false)
	}

	var createObjectsManaged []runtime.Object
	for _, action := range controller.managedKubeClient.Actions() {
		if action.GetVerb() == createVerb {

			object := action.(clienttesting.CreateActionImpl).Object
			createObjectsManaged = append(createObjectsManaged, object)
		}
	}
	// Check if resources are created as expected on the managed cluster
	// 12 static manifests + 2 namespaces + 1 pull secret in the addon namespace
	if len(createObjectsManaged) != 15 {
		t.Errorf("Expect 15 objects created in the sync loop, actual %d", len(createObjectsManaged))
	}
	for _, object := range createObjectsManaged {
		ensureObject(t, object, klusterlet, false)
	}

	apiExtenstionAction := controller.apiExtensionClient.Actions()
	var createCRDObjects []runtime.Object
	for _, action := range apiExtenstionAction {
		if action.GetVerb() == createVerb && action.GetResource().Resource == crdResourceName {
			object := action.(clienttesting.CreateActionImpl).Object
			createCRDObjects = append(createCRDObjects, object)
		}
	}
	if len(createCRDObjects) != 0 {
		t.Errorf("Expect 0 objects created in the sync loop, actual %d", len(createCRDObjects))
	}

	var createCRDObjectsManaged []runtime.Object
	for _, action := range controller.managedApiExtensionClient.Actions() {
		if action.GetVerb() == createVerb && action.GetResource().Resource == crdResourceName {
			object := action.(clienttesting.CreateActionImpl).Object
			createCRDObjectsManaged = append(createCRDObjectsManaged, object)
		}
	}
	if len(createCRDObjectsManaged) != 2 {
		t.Errorf("Expect 2 objects created in the sync loop, actual %d", len(createCRDObjectsManaged))
	}

	operatorAction := controller.operatorClient.Actions()
	for _, action := range operatorAction {
		klog.Infof("operator actions, verb:%v \t resource:%v \t namespace:%v", action.GetVerb(), action.GetResource(), action.GetNamespace())
	}

	conditionReady := testinghelper.NamedCondition(operatorapiv1.ConditionReadyToApply, "KlusterletPrepared", metav1.ConditionTrue)
	conditionApplied := testinghelper.NamedCondition(operatorapiv1.ConditionKlusterletApplied, "KlusterletApplied", metav1.ConditionTrue)
	conditionFeaturesValid := testinghelper.NamedCondition(
		helpers.FeatureGatesTypeValid, helpers.FeatureGatesReasonAllValid, metav1.ConditionTrue)
	testingcommon.AssertActions(t, operatorAction, "patch")
	klusterlet = &operatorapiv1.Klusterlet{}
	patchData := operatorAction[0].(clienttesting.PatchActionImpl).Patch
	err = json.Unmarshal(patchData, klusterlet)
	if err != nil {
		t.Fatal(err)
	}
	testinghelper.AssertOnlyConditions(
		t, klusterlet, conditionReady, conditionApplied,
		conditionFeaturesValid)
}

func TestSyncDeployHostedCreateAgentNamespace(t *testing.T) {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionReadyToApply, Status: metav1.ConditionFalse, Reason: "KlusterletPrepareFailed",
		Message: "Failed to build managed cluster clients: secrets \"external-managed-kubeconfig\" not found",
	})
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestControllerHosted(t, klusterlet, nil).setDefaultManagedClusterClientsBuilder()

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if !errors.IsNotFound(err) {
		t.Errorf("Expected not found error when sync, but got %v", err)
	}

	kubeActions := controller.kubeClient.Actions()
	testingcommon.AssertGet(t, kubeActions[0], "", "v1", "configmaps") //sync now reads ocm-tls-profile ConfigMap before namespace operations
	testingcommon.AssertGet(t, kubeActions[1], "", "v1", "namespaces")
	testingcommon.AssertAction(t, kubeActions[2], createVerb)
	if kubeActions[2].GetResource().Resource != "namespaces" {
		t.Errorf("expect object namespaces, but got %v", kubeActions[2].GetResource().Resource)
	}
}

func TestRemoveOldNamespace(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	oldNamespace := newNamespace("oldns")
	oldNamespace.Labels = map[string]string{
		klusterletNamespaceLabelKey: "klusterlet",
	}
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace, oldNamespace)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var deleteNamespaces []string
	kubeActions := controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == deleteVerb && action.GetResource().Resource == "namespaces" {
			ns := action.(clienttesting.DeleteActionImpl).Name
			deleteNamespaces = append(deleteNamespaces, ns)
		}
	}
	if len(deleteNamespaces) != 0 {
		t.Errorf("expect no namespace deleted before applied")
	}

	controller.kubeClient.ClearActions()
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type:   operatorapiv1.ConditionKlusterletApplied,
		Status: metav1.ConditionTrue,
	})
	if err := controller.operatorStore.Update(klusterlet); err != nil {
		t.Fatal(err)
	}
	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	kubeActions = controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == deleteVerb && action.GetResource().Resource == "namespaces" {
			ns := action.(clienttesting.DeleteActionImpl).Name
			deleteNamespaces = append(deleteNamespaces, ns)
		}
	}

	expectedSet := sets.New[string]("oldns")
	actualSet := sets.New[string](deleteNamespaces...)
	if !expectedSet.Equal(actualSet) {
		t.Errorf("ns deletion not correct, got %v", actualSet)
	}
}

// TestSyncDeploy test deployment of klusterlet components
func TestSyncDisableAddonNamespace(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace)
	controller.controller.disableAddonNamespace = true

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var ns []runtime.Object
	kubeActions := controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb {
			object := action.(clienttesting.CreateActionImpl).Object
			if object.GetObjectKind().GroupVersionKind().Kind == "Namespace" {
				ns = append(ns, object)
			}
		}
	}

	// Check if resources are created as expected, only 0 ns is created
	if len(ns) != 0 {
		t.Errorf("Expect 0 ns created in the sync loop, actual %d", len(ns))
	}

	operatorAction := controller.operatorClient.Actions()
	testingcommon.AssertActions(t, operatorAction, "patch")
	klusterlet = &operatorapiv1.Klusterlet{}
	patchData := operatorAction[0].(clienttesting.PatchActionImpl).Patch
	err = json.Unmarshal(patchData, klusterlet)
	if err != nil {
		t.Fatal(err)
	}
	testinghelper.AssertOnlyConditions(
		t, klusterlet,
		testinghelper.NamedCondition(operatorapiv1.ConditionKlusterletApplied, "KlusterletApplied", metav1.ConditionTrue),
		testinghelper.NamedCondition(helpers.FeatureGatesTypeValid, helpers.FeatureGatesReasonAllValid, metav1.ConditionTrue),
	)
}

// TestGetServersFromKlusterlet tests getServersFromKlusterlet func
func TestGetServersFromKlusterlet(t *testing.T) {
	cases := []struct {
		name     string
		servers  []string
		expected string
	}{
		{
			name:     "Null",
			servers:  nil,
			expected: "",
		},
		{
			name:     "Empty string",
			servers:  []string{},
			expected: "",
		},
		{
			name:     "Single server",
			servers:  []string{"https://server1"},
			expected: "https://server1",
		},
		{
			name:     "Multiple servers",
			servers:  []string{"https://server1", "https://server2"},
			expected: "https://server1,https://server2",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			klusterlet := newKlusterlet("klusterlet", "testns", "")
			for _, server := range c.servers {
				klusterlet.Spec.ExternalServerURLs = append(klusterlet.Spec.ExternalServerURLs,
					operatorapiv1.ServerURL{URL: server})
			}
			actual := getServersFromKlusterlet(klusterlet)
			if actual != c.expected {
				t.Errorf("Expected to be same, actual %q, expected %q", actual, c.expected)
			}
		})
	}
}

func TestAWSIrsaAuthInSingletonModeWithInvalidClusterArns(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	awsIrsaRegistrationDriver := operatorapiv1.RegistrationDriver{
		AuthType: operatorapiv1.AwsIrsaAuthType,
		AwsIrsa: &operatorapiv1.AwsIrsa{
			HubClusterArn:     "arn:aws:bks:us-west-2:123456789012:cluster/hub-cluster1",
			ManagedClusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
		},
	}
	klusterlet.Spec.RegistrationConfiguration.RegistrationDriver = awsIrsaRegistrationDriver
	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err == nil {
		t.Fatal("expected an error for a hub ARN that is not an EKS cluster")
	}
	assert.Contains(t, err.Error(), "HubClusterArn")

}

func TestAWSIrsaAuthInSingletonMode(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	awsIrsaRegistrationDriver := operatorapiv1.RegistrationDriver{
		AuthType: operatorapiv1.AwsIrsaAuthType,
		AwsIrsa: &operatorapiv1.AwsIrsa{
			HubClusterArn:     "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			ManagedClusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
		},
	}
	klusterlet.Spec.RegistrationConfiguration.RegistrationDriver = awsIrsaRegistrationDriver
	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	assertKlusterletDeployment(t, operatorapiv1.AwsIrsaAuthType, controller.kubeClient.Actions(), createVerb, "", "cluster1", nil)
}

func TestAWSIrsaAuthInNonSingletonMode(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	awsIrsaRegistrationDriver := operatorapiv1.RegistrationDriver{
		AuthType: operatorapiv1.AwsIrsaAuthType,
		AwsIrsa: &operatorapiv1.AwsIrsa{
			HubClusterArn:     "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			ManagedClusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
		},
	}
	klusterlet.Spec.RegistrationConfiguration.RegistrationDriver = awsIrsaRegistrationDriver
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	assertRegistrationDeployment(t, controller.kubeClient.Actions(), createVerb, "", "cluster1", 1, true)
}

func TestAWSIrsaCredentialSource(t *testing.T) {
	const (
		roleArnAnnotation          = "eks.amazonaws.com/role-arn"
		credentialSourceAnnotation = "open-cluster-management.io/aws-credential-source"
	)
	cases := []struct {
		name             string
		mode             operatorapiv1.InstallMode
		credentialSource operatorapiv1.AwsCredentialSource
		existingRoleArn  bool
		expectRoleArn    bool
		deployments      []string
	}{
		{
			name:          "default credential source annotates service accounts",
			mode:          operatorapiv1.InstallModeDefault,
			expectRoleArn: true,
			deployments:   []string{"registration-agent", "work-agent"},
		},
		{
			name:             "IRSA annotates service accounts",
			mode:             operatorapiv1.InstallModeDefault,
			credentialSource: operatorapiv1.AwsCredentialSourceIRSA,
			expectRoleArn:    true,
			deployments:      []string{"registration-agent", "work-agent"},
		},
		{
			name:             "PodIdentity removes a previously applied annotation",
			mode:             operatorapiv1.InstallModeDefault,
			credentialSource: operatorapiv1.AwsCredentialSourcePodIdentity,
			existingRoleArn:  true,
			deployments:      []string{"registration-agent", "work-agent"},
		},
		{
			name:             "PodIdentity in singleton mode",
			mode:             operatorapiv1.InstallModeSingleton,
			credentialSource: operatorapiv1.AwsCredentialSourcePodIdentity,
			existingRoleArn:  true,
			deployments:      []string{"agent"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
			klusterlet.Spec.DeployOption.Mode = c.mode
			klusterlet.Spec.RegistrationConfiguration.RegistrationDriver = operatorapiv1.RegistrationDriver{
				AuthType: operatorapiv1.AwsIrsaAuthType,
				AwsIrsa: &operatorapiv1.AwsIrsa{
					HubClusterArn:     "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
					ManagedClusterArn: "arn:aws:eks:us-west-2:123456789012:cluster/managed-cluster1",
					CredentialSource:  c.credentialSource,
				},
			}
			hubSecret := newSecret(helpers.HubKubeConfig, "testns")
			hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
			hubSecret.Data["cluster-name"] = []byte("cluster1")
			objects := []runtime.Object{
				newNamespace("testns"),
				newSecret(helpers.BootstrapHubKubeConfig, "testns"),
				hubSecret,
			}
			saNames := sets.New(serviceAccountName("registration-sa", klusterlet), serviceAccountName("work-sa", klusterlet))
			if c.existingRoleArn {
				for _, name := range saNames.UnsortedList() {
					sa := newServiceAccount(name, "testns", "")
					sa.Secrets = nil
					sa.Annotations = map[string]string{roleArnAnnotation: "arn:aws:iam::123456789012:role/stale"}
					objects = append(objects, sa)
				}
			}

			syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
			controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false, objects...)
			if err := controller.controller.sync(context.TODO(), syncContext, "klusterlet"); err != nil {
				t.Fatalf("Expected no error when sync, %v", err)
			}

			for _, name := range saNames.UnsortedList() {
				sa, err := controller.kubeClient.CoreV1().ServiceAccounts("testns").Get(context.TODO(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("failed to get service account %s: %v", name, err)
				}
				roleArn, ok := sa.Annotations[roleArnAnnotation]
				if ok != c.expectRoleArn {
					t.Errorf("service account %s: expected role-arn annotation present=%v, got annotations %v",
						name, c.expectRoleArn, sa.Annotations)
				}
				if c.expectRoleArn && !strings.HasPrefix(roleArn, "arn:aws:iam::123456789012:role/ocm-managed-cluster-") {
					t.Errorf("service account %s: unexpected role-arn %q", name, roleArn)
				}
			}

			for _, suffix := range c.deployments {
				deployment := getDeployments(controller.kubeClient.Actions(), createVerb, suffix)
				if deployment == nil {
					t.Fatalf("deployment with suffix %s not created", suffix)
				}
				_, ok := deployment.Spec.Template.Annotations[credentialSourceAnnotation]
				if ok == c.expectRoleArn {
					t.Errorf("deployment %s: unexpected pod template annotations %v", deployment.Name, deployment.Spec.Template.Annotations)
				}
			}
		})
	}
}

func TestReplica(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	// should have 1 replica for registration deployment and 0 for work
	assertRegistrationDeployment(t, controller.kubeClient.Actions(), createVerb, "", "cluster1", 1, false)
	assertWorkDeployment(t, controller.kubeClient.Actions(), createVerb, "cluster1", operatorapiv1.InstallModeDefault,
		0, "", "")

	klusterlet = newKlusterlet("klusterlet", "testns", "cluster1")
	klusterlet.Status.Conditions = []metav1.Condition{
		{
			Type:   operatorapiv1.ConditionHubConnectionDegraded,
			Status: metav1.ConditionFalse,
		},
	}

	if err := controller.operatorStore.Update(klusterlet); err != nil {
		t.Fatal(err)
	}

	controller.kubeClient.ClearActions()
	controller.operatorClient.ClearActions()

	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	// should have 1 replica for work
	assertWorkDeployment(t, controller.kubeClient.Actions(), "update", "cluster1", operatorapiv1.InstallModeDefault,
		1, "60s", "")

	controller.kubeClient.PrependReactor("list", "nodes", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		if action.GetVerb() != "list" {
			return false, nil, nil
		}

		nodes := &corev1.NodeList{Items: []corev1.Node{*newNode("master1"), *newNode("master2"), *newNode("master3")}}

		return true, nodes, nil
	})

	controller.kubeClient.ClearActions()
	controller.operatorClient.ClearActions()

	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	// should have 3 replicas for clusters with multiple nodes
	assertRegistrationDeployment(t, controller.kubeClient.Actions(), "update", "", "cluster1", 3, false)
	assertWorkDeployment(t, controller.kubeClient.Actions(), "update", "cluster1", operatorapiv1.InstallModeDefault,
		3, "", "")
}

func TestWorkConfig(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	workSyncInterval := metav1.Duration{Duration: 20 * time.Second}
	appliedManifestWorkEvictionGracePeriod := metav1.Duration{Duration: 30 * time.Minute}
	if klusterlet.Spec.WorkConfiguration == nil {
		klusterlet.Spec.WorkConfiguration = &operatorapiv1.WorkAgentConfiguration{
			StatusSyncInterval:                     &workSyncInterval,
			AppliedManifestWorkEvictionGracePeriod: &appliedManifestWorkEvictionGracePeriod,
		}
	} else {
		klusterlet.Spec.WorkConfiguration.StatusSyncInterval = &workSyncInterval
		klusterlet.Spec.WorkConfiguration.AppliedManifestWorkEvictionGracePeriod = &appliedManifestWorkEvictionGracePeriod
	}
	klusterlet.Status.Conditions = []metav1.Condition{
		{
			Type:   operatorapiv1.ConditionHubConnectionDegraded,
			Status: metav1.ConditionFalse,
		},
	}
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	assertRegistrationDeployment(t, controller.kubeClient.Actions(), createVerb, "", "cluster1", 1, false)
	assertWorkDeployment(t, controller.kubeClient.Actions(), createVerb, "cluster1", operatorapiv1.InstallModeDefault,
		1, "20s", "30m0s")

}

func TestClusterNameChange(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	namespace := newNamespace("testns")
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubSecret, namespace)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	// Check if deployment has the right cluster name set
	assertRegistrationDeployment(t, controller.kubeClient.Actions(), createVerb, "", "cluster1", 1, false)

	operatorAction := controller.operatorClient.Actions()
	testingcommon.AssertActions(t, operatorAction, "patch")
	klusterlet = &operatorapiv1.Klusterlet{}
	patchData := operatorAction[0].(clienttesting.PatchActionImpl).Patch
	err = json.Unmarshal(patchData, klusterlet)
	if err != nil {
		t.Fatal(err)
	}

	testinghelper.AssertOnlyGenerationStatuses(
		t, klusterlet,
		testinghelper.NamedDeploymentGenerationStatus("klusterlet-registration-agent", "testns", 0),
		testinghelper.NamedDeploymentGenerationStatus("klusterlet-work-agent", "testns", 0),
	)

	// Update klusterlet with unset cluster name and rerun sync
	controller.kubeClient.ClearActions()
	controller.operatorClient.ClearActions()
	klusterlet = newKlusterlet("klusterlet", "testns", "")
	klusterlet.Generation = 1
	if err := controller.operatorStore.Update(klusterlet); err != nil {
		t.Fatal(err)
	}

	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}
	assertRegistrationDeployment(t, controller.kubeClient.Actions(), "update", "", "", 1, false)

	// Update hubconfigsecret and sync again
	hubSecret.Data["cluster-name"] = []byte("cluster2")
	controller.kubeClient.PrependReactor("get", "secrets", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		if action.GetVerb() != "get" {
			return false, nil, nil
		}

		getAction := action.(clienttesting.GetActionImpl)
		if getAction.Name != helpers.HubKubeConfig {
			return false, nil, errors.NewNotFound(
				corev1.Resource("secrets"), helpers.HubKubeConfig)
		}
		return true, hubSecret, nil
	})
	controller.kubeClient.ClearActions()

	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}
	assertWorkDeployment(t, controller.kubeClient.Actions(), "update", "cluster2", "", 0, "", "")

	// Update klusterlet with different cluster name and rerun sync
	klusterlet = newKlusterlet("klusterlet", "testns", "cluster3")
	klusterlet.Generation = 2
	klusterlet.Spec.ExternalServerURLs = []operatorapiv1.ServerURL{{URL: "https://localhost"}}
	controller.kubeClient.ClearActions()
	controller.operatorClient.ClearActions()
	if err := controller.operatorStore.Update(klusterlet); err != nil {
		t.Fatal(err)
	}

	err = controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}
	assertRegistrationDeployment(t, controller.kubeClient.Actions(), "update", "https://localhost", "cluster3", 1, false)
	assertWorkDeployment(t, controller.kubeClient.Actions(), "update", "cluster3", "", 0, "", "")
}

func TestSyncWithPullSecret(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	pullSecret := newSecret(helpers.ImagePullSecret, "open-cluster-management")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace, pullSecret)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var createdSecret *corev1.Secret
	kubeActions := controller.kubeClient.Actions()
	for _, action := range kubeActions {
		if action.GetVerb() == createVerb && action.GetResource().Resource == "secrets" {
			createdSecret = action.(clienttesting.CreateActionImpl).Object.(*corev1.Secret)
			break
		}
	}

	if createdSecret == nil || createdSecret.Name != helpers.ImagePullSecret {
		t.Errorf("Failed to sync pull secret")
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
			name:     "CustomResourceRequirements",
			resource: burstable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := newFakeKlusterletConfigWithResourceRequirement(t, tt.resource)
			for _, file := range getManifestFiles() {
				manifest, err := manifests.KlusterletManifestFiles.ReadFile(file)
				if err != nil {
					t.Errorf("Failed to read file %s", file)
				}
				objData := assets.MustCreateAssetFromTemplate(file, manifest, config).Data
				deploy := &appsv1.Deployment{}
				if err = yaml.Unmarshal(objData, deploy); err != nil {
					t.Errorf("Failed to unmarshal deployment: %v", err)
				}
				actual := deploy.Spec.Template.Spec.Containers[0].Resources
				actualStr := actual.String()
				expectedStr := tt.resource.ResourceRequirements.String()
				if actualStr != expectedStr {
					t.Errorf("expect:\n%s\nbut got:\n%s", expectedStr, actualStr)
				}
			}
		})
	}
}

func TestRenderingAgentBindConfiguration(t *testing.T) {
	const (
		agentFile        = "klusterlet/management/klusterlet-agent-deployment.yaml"
		registrationFile = "klusterlet/management/klusterlet-registration-deployment.yaml"
		workFile         = "klusterlet/management/klusterlet-work-deployment.yaml"
	)
	defaultBind := agentBindConfig{HealthProbePort: defaultAgentHealthProbePort}
	sharedBind := agentBindConfig{HealthProbePort: 9443, HostNetwork: true}
	allFiles := func(bind agentBindConfig) map[string]agentBindConfig {
		return map[string]agentBindConfig{agentFile: bind, registrationFile: bind, workFile: bind}
	}

	tests := []struct {
		name        string
		agentConfig *operatorapiv1.AgentConfiguration
		// want is the expected bind configuration of each rendered deployment.
		want map[string]agentBindConfig
	}{
		{
			name: "agentConfiguration not set",
			want: allFiles(defaultBind),
		},
		{
			name:        "bindConfiguration not set",
			agentConfig: &operatorapiv1.AgentConfiguration{},
			want:        allFiles(defaultBind),
		},
		{
			name: "health probe port not defaulted",
			agentConfig: &operatorapiv1.AgentConfiguration{
				BindConfiguration: &operatorapiv1.AgentBindConfiguration{},
			},
			want: allFiles(defaultBind),
		},
		{
			name: "shared bind configuration applies to all agents",
			agentConfig: &operatorapiv1.AgentConfiguration{
				BindConfiguration: &operatorapiv1.AgentBindConfiguration{
					HealthProbePort: 9443,
					MetricsPort:     9090,
					HostNetwork:     true,
				},
			},
			want: allFiles(sharedBind),
		},
		{
			name: "per-agent bind configuration overrides the shared one",
			agentConfig: &operatorapiv1.AgentConfiguration{
				BindConfiguration: &operatorapiv1.AgentBindConfiguration{HealthProbePort: 9443, HostNetwork: true},
				WorkAgentConfiguration: &operatorapiv1.AgentComponentConfiguration{
					BindConfiguration: &operatorapiv1.AgentBindConfiguration{HealthProbePort: 9444, HostNetwork: true},
				},
			},
			want: map[string]agentBindConfig{
				agentFile:        sharedBind,
				registrationFile: sharedBind,
				workFile:         {HealthProbePort: 9444, HostNetwork: true},
			},
		},
		{
			name: "per-agent bind configuration without a shared one",
			agentConfig: &operatorapiv1.AgentConfiguration{
				RegistrationAgentConfiguration: &operatorapiv1.AgentComponentConfiguration{
					BindConfiguration: &operatorapiv1.AgentBindConfiguration{HealthProbePort: 9445, HostNetwork: true},
				},
				// An agent configuration without a bind configuration falls back to the shared one.
				WorkAgentConfiguration: &operatorapiv1.AgentComponentConfiguration{},
			},
			want: map[string]agentBindConfig{
				agentFile:        defaultBind,
				registrationFile: {HealthProbePort: 9445, HostNetwork: true},
				workFile:         defaultBind,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
			klusterlet.Spec.AgentConfiguration = tt.agentConfig
			config := newFakeKlusterletConfigWithResourceRequirement(t, nil)
			config.populateAgentBindConfiguration(klusterlet)

			for _, file := range getManifestFiles() {
				want, ok := tt.want[file]
				if !ok {
					t.Fatalf("no expected bind configuration for %s", file)
				}
				manifest, err := manifests.KlusterletManifestFiles.ReadFile(file)
				if err != nil {
					t.Fatalf("Failed to read file %s", file)
				}
				objData := assets.MustCreateAssetFromTemplate(file, manifest, config).Data
				deploy := &appsv1.Deployment{}
				if err = yaml.Unmarshal(objData, deploy); err != nil {
					t.Fatalf("Failed to unmarshal deployment %s: %v", file, err)
				}

				container := deploy.Spec.Template.Spec.Containers[0]
				for probeName, probe := range map[string]*corev1.Probe{
					"liveness": container.LivenessProbe, "readiness": container.ReadinessProbe} {
					if got := probe.HTTPGet.Port.IntVal; got != want.HealthProbePort {
						t.Errorf("%s: expected %s probe port %d, got %d", file, probeName, want.HealthProbePort, got)
					}
				}
				// The flag is only passed when the port differs from library-go's default.
				wantArg := fmt.Sprintf("--health-port=%d", want.HealthProbePort)
				hasArg := slices.Contains(container.Args, wantArg)
				if wantFlag := want.HealthProbePort != defaultAgentHealthProbePort; hasArg != wantFlag {
					t.Errorf("%s: expected arg %q present=%v, args: %v", file, wantArg, wantFlag, container.Args)
				}

				podSpec := deploy.Spec.Template.Spec
				if podSpec.HostNetwork != want.HostNetwork {
					t.Errorf("%s: expected hostNetwork %v, got %v", file, want.HostNetwork, podSpec.HostNetwork)
				}
				if !want.HostNetwork {
					if podSpec.DNSPolicy != "" || deploy.Spec.Strategy.RollingUpdate != nil || len(container.Ports) != 0 {
						t.Errorf("%s: expected no dnsPolicy, strategy or ports without host network", file)
					}
					continue
				}
				if podSpec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
					t.Errorf("%s: expected dnsPolicy %s, got %s", file, corev1.DNSClusterFirstWithHostNet, podSpec.DNSPolicy)
				}
				// The host port lets the scheduler keep two replicas off the same node.
				wantPorts := []corev1.ContainerPort{{
					Name:          "healthz",
					ContainerPort: want.HealthProbePort,
					HostPort:      want.HealthProbePort,
					Protocol:      corev1.ProtocolTCP,
				}}
				if !equality.Semantic.DeepEqual(container.Ports, wantPorts) {
					t.Errorf("%s: expected ports %+v, got %+v", file, wantPorts, container.Ports)
				}
				// maxSurge 0 so a new pod never waits for a host port still held by the old one.
				rollingUpdate := deploy.Spec.Strategy.RollingUpdate
				if rollingUpdate == nil || rollingUpdate.MaxSurge.IntValue() != 0 || rollingUpdate.MaxUnavailable.IntValue() != 1 {
					t.Errorf("%s: expected rollingUpdate maxSurge 0 and maxUnavailable 1, got %+v", file, rollingUpdate)
				}
			}
		})
	}
}

func TestClusterClaimConfigInSingletonMode(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	claimConfig := &operatorapiv1.ClusterClaimConfiguration{
		MaxCustomClusterClaims:       2,
		ReservedClusterClaimSuffixes: []string{"test1.io", "test2.io"},
	}
	if klusterlet.Spec.RegistrationConfiguration == nil {
		klusterlet.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationConfiguration{}
	}
	klusterlet.Spec.RegistrationConfiguration.ClusterClaimConfiguration = claimConfig

	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
	hubSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	hubSecret.Data["cluster-name"] = []byte("cluster1")
	objects := []runtime.Object{
		newNamespace("testns"),
		newSecret(helpers.BootstrapHubKubeConfig, "testns"),
		hubSecret,
	}

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	assertKlusterletDeployment(t, operatorapiv1.CSRAuthType, controller.kubeClient.Actions(), createVerb,
		"", "cluster1", claimConfig)
}

// TestSyncEnableClusterProperty test enabling clusterproperty
func TestSyncEnableClusterProperty(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	klusterlet.Spec.RegistrationConfiguration = &operatorapiv1.RegistrationConfiguration{
		FeatureGates: []operatorapiv1.FeatureGate{
			{
				Feature: string(ocmfeature.ClusterProperty),
				Mode:    operatorapiv1.FeatureGateModeTypeEnable,
			},
		},
	}

	// The work agent deployment needs the hub cluster name out of this secret, so the reconcile
	// cannot get as far as the CRDs without it.
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	objects := []runtime.Object{hubKubeConfigSecret}
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		objects...)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	var createCnt int
	for _, action := range controller.apiExtensionClient.Actions() {
		if action.GetVerb() == "create" {
			createCnt++
		}
	}

	if createCnt != 3 {
		t.Errorf("Expected 3 actions, got %d", len(controller.apiExtensionClient.Actions()))
	}
}

func newKubeConfig(host string) []byte {
	return newKubeConfigWithClusterName("test-cluster", host)
}

func hubKubeConfigSecret(namespace string, kubeconfig []byte) *corev1.Secret {
	secret := newSecret(helpers.HubKubeConfig, namespace)
	secret.Data["kubeconfig"] = kubeconfig
	return secret
}

// kubeConfigWithCurrentContext builds a kubeconfig whose current-context names a context that the
// file does not define.
func kubeConfigWithCurrentContext(currentContext string) []byte {
	kubeconfig, _ := runtime.Encode(clientcmdlatest.Codec, &clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{"hub-1": {
			Server:                "https://hub-1.example.com",
			InsecureSkipTLSVerify: true,
		}},
		Contexts:       map[string]*clientcmdapi.Context{"test-context": {Cluster: "hub-1"}},
		CurrentContext: currentContext,
	})
	return kubeconfig
}

func findArgWithPrefix(args []string, prefix string) (string, bool) {
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return arg, true
		}
	}
	return "", false
}

// newKubeConfigWithClusterName builds a kubeconfig whose current context points at clusterName.
// The hub cluster name the work agent logs is read out of exactly this shape, so tests that care
// about that value name the cluster explicitly.
func newKubeConfigWithClusterName(clusterName, host string) []byte {
	configData, _ := runtime.Encode(clientcmdlatest.Codec, &clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{clusterName: {
			Server:                host,
			InsecureSkipTLSVerify: true,
		}},
		Contexts: map[string]*clientcmdapi.Context{"test-context": {
			Cluster: clusterName,
		}},
		CurrentContext: "test-context",
	})
	return configData
}

func newAppliedManifestWorks(host string, finalizers []string, terminated bool) *workapiv1.AppliedManifestWork {
	w := &workapiv1.AppliedManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("%s-%s", fmt.Sprintf("%x", sha256.Sum256([]byte(host))), rand.String(6)),
			Finalizers: finalizers,
		},
	}

	if terminated {
		now := metav1.Now()
		w.DeletionTimestamp = &now
	}

	return w
}

func getManifestFiles() []string {
	return []string{
		"klusterlet/management/klusterlet-agent-deployment.yaml",
		"klusterlet/management/klusterlet-registration-deployment.yaml",
		"klusterlet/management/klusterlet-work-deployment.yaml",
	}
}

func newFakeKlusterletConfigWithResourceRequirement(t *testing.T, r *operatorapiv1.ResourceRequirement) klusterletConfig {
	klusterlet := &operatorapiv1.Klusterlet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-name",
		},
		Spec: operatorapiv1.KlusterletSpec{
			Namespace:                 "fake-namespace",
			RegistrationImagePullSpec: "fake-registration-image",
			WorkImagePullSpec:         "fake-work-image",
			ClusterName:               "fake-cluster",
			DeployOption: operatorapiv1.KlusterletDeployOption{
				Mode: operatorapiv1.InstallModeDefault,
			},
			HubApiServerHostAlias: &operatorapiv1.HubApiServerHostAlias{
				IP:       "10.99.199.199",
				Hostname: "fake-hostname",
			},
			ResourceRequirement: r,
		},
	}

	requirements, err := helpers.ResourceRequirements(t.Context(), klusterlet)
	if err != nil {
		t.Errorf("Failed to parse resource requirements: %v", err)
	}

	config := klusterletConfig{
		KlusterletName:                  klusterlet.Name,
		KlusterletNamespace:             helpers.KlusterletNamespace(klusterlet),
		AgentNamespace:                  helpers.AgentNamespace(klusterlet),
		RegistrationImage:               klusterlet.Spec.RegistrationImagePullSpec,
		WorkImage:                       klusterlet.Spec.WorkImagePullSpec,
		ClusterName:                     klusterlet.Spec.ClusterName,
		BootStrapKubeConfigSecret:       helpers.BootstrapHubKubeConfig,
		HubKubeConfigSecret:             helpers.HubKubeConfig,
		ExternalServerURL:               getServersFromKlusterlet(klusterlet),
		OperatorNamespace:               "fake-operator-namespace",
		Replica:                         1,
		ExternalManagedKubeConfigSecret: helpers.ExternalManagedKubeConfig,
		ExternalManagedKubeConfigRegistrationSecret: helpers.ExternalManagedKubeConfigRegistration,
		ExternalManagedKubeConfigWorkSecret:         helpers.ExternalManagedKubeConfigWork,
		InstallMode:                                 klusterlet.Spec.DeployOption.Mode,
		HubApiServerHostAlias:                       klusterlet.Spec.HubApiServerHostAlias,
		RegistrationServiceAccount:                  serviceAccountName("fake-registration-sa", klusterlet),
		WorkServiceAccount:                          serviceAccountName("fake-work-sa", klusterlet),
		ResourceRequirementResourceType:             operatorapiv1.ResourceQosClassResourceRequirement,
		ResourceRequirements:                        requirements,
	}
	config.populateAgentBindConfiguration(klusterlet)
	return config
}

type fakeManagedClusterBuilder struct {
	fakeKubeClient         *fakekube.Clientset
	fakeAPIExtensionClient *fakeapiextensions.Clientset
	fakeWorkClient         *fakeworkclient.Clientset
}

func (f *fakeManagedClusterBuilder) withMode(_ operatorapiv1.InstallMode) managedClusterClientsBuilderInterface {
	return f
}

func (f *fakeManagedClusterBuilder) withKubeConfigSecret(_, _ string) managedClusterClientsBuilderInterface {
	return f
}

func (f *fakeManagedClusterBuilder) build(_ context.Context, _ factory.SyncContext) (*managedClusterClients, error) {
	t, err := time.Parse(time.RFC3339, hostedKubeconfigCreationTime)
	if err != nil {
		return nil, err
	}
	creationTime := metav1.NewTime(t)
	return &managedClusterClients{
		kubeClient:                f.fakeKubeClient,
		apiExtensionClient:        f.fakeAPIExtensionClient,
		appliedManifestWorkClient: f.fakeWorkClient.WorkV1().AppliedManifestWorks(),
		kubeconfig: &rest.Config{
			Host: "testhost",
			TLSClientConfig: rest.TLSClientConfig{
				CAData: []byte("test"),
			},
		},
		kubeconfigSecretCreationTime: creationTime,
	}, nil
}

// TestHasActiveKlusterletAgentNamespaces tests the hasActiveKlusterletAgentNamespaces helper function
func TestHasActiveKlusterletAgentNamespaces(t *testing.T) {
	tests := []struct {
		name                  string
		currentAgentNamespace string
		existingNamespaces    []runtime.Object
		expectedResult        bool
		expectError           bool
	}{
		{
			name:                  "no other klusterlet agent namespaces exist",
			currentAgentNamespace: "open-cluster-management-agent",
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
			},
			expectedResult: false,
			expectError:    false,
		},
		{
			name:                  "other klusterlet agent namespaces exist",
			currentAgentNamespace: "open-cluster-management-agent",
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent-hosted",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet-hosted",
						},
					},
				},
			},
			expectedResult: true,
			expectError:    false,
		},
		{
			name:                  "multiple other klusterlet agent namespaces exist",
			currentAgentNamespace: "open-cluster-management-agent-hosted1",
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent-hosted1",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet-hosted1",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent-hosted2",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet-hosted2",
						},
					},
				},
			},
			expectedResult: true,
			expectError:    false,
		},
		{
			name:                  "no klusterlet namespaces with labels exist",
			currentAgentNamespace: "open-cluster-management-agent",
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "some-other-namespace",
					},
				},
			},
			expectedResult: false,
			expectError:    false,
		},
		{
			name:                  "namespace without klusterlet label should be ignored",
			currentAgentNamespace: "open-cluster-management-agent",
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "some-namespace-without-label",
					},
				},
			},
			expectedResult: false,
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			fakeKubeClient := fakekube.NewSimpleClientset(tt.existingNamespaces...)

			managedClusterClients := &managedClusterClients{
				kubeClient: fakeKubeClient,
			}

			managedReconciler := &managedReconcile{
				managedClusterClients: managedClusterClients,
			}

			hasActive, err := managedReconciler.hasActiveKlusterletAgentNamespaces(ctx, tt.currentAgentNamespace)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected an error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error but got: %v", err)
				}
				if hasActive != tt.expectedResult {
					t.Errorf("Expected hasActiveKlusterletAgentNamespaces to return %t, but got %t", tt.expectedResult, hasActive)
				}
			}
		})
	}
}

// TestCleanWithMultipleKlusterletAgentNamespaces tests the clean function behavior when multiple klusterlet agent namespaces exist
func TestCleanWithMultipleKlusterletAgentNamespaces(t *testing.T) {
	tests := []struct {
		name                       string
		klusterlet                 *operatorapiv1.Klusterlet
		existingNamespaces         []runtime.Object
		shouldDeleteAddonNamespace bool
		description                string
	}{
		{
			name:       "should not delete addon namespace when other klusterlet agents exist",
			klusterlet: newKlusterlet("klusterlet", "open-cluster-management-agent", "cluster1"),
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent-hosted",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet-hosted",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: helpers.DefaultAddonNamespace,
					},
				},
			},
			shouldDeleteAddonNamespace: false,
			description:                "Other klusterlet agents still exist, so addon namespace should be preserved",
		},
		{
			name:       "should delete addon namespace when no other klusterlet agents exist",
			klusterlet: newKlusterlet("klusterlet", "open-cluster-management-agent", "cluster1"),
			existingNamespaces: []runtime.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: "open-cluster-management-agent",
						Labels: map[string]string{
							klusterletNamespaceLabelKey: "klusterlet",
						},
					},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: helpers.DefaultAddonNamespace,
					},
				},
			},
			shouldDeleteAddonNamespace: true,
			description:                "No other klusterlet agents exist, so addon namespace should be deleted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

			// Mark klusterlet for deletion
			now := metav1.Now()
			tt.klusterlet.DeletionTimestamp = &now

			controller := newTestController(t, tt.klusterlet, syncContext.Recorder(), nil, false, tt.existingNamespaces...)

			// Call the clean function through the cleanup controller
			err := controller.cleanupController.sync(ctx, syncContext, "klusterlet")
			if err != nil {
				t.Errorf("Expected no error from cleanup sync, but got: %v", err)
			}

			// Check the namespace deletion actions
			var deletedNamespaces []string
			for _, action := range controller.kubeClient.Actions() {
				if action.GetVerb() == deleteVerb && action.GetResource().Resource == "namespaces" {
					deletedNamespaces = append(deletedNamespaces, action.(clienttesting.DeleteActionImpl).Name)
				}
			}

			// Verify addon namespace deletion behavior
			addonNamespaceDeleted := false
			for _, ns := range deletedNamespaces {
				if ns == helpers.DefaultAddonNamespace {
					addonNamespaceDeleted = true
					break
				}
			}

			if tt.shouldDeleteAddonNamespace {
				if !addonNamespaceDeleted {
					t.Errorf("Expected addon namespace to be deleted but it wasn't. %s", tt.description)
				}
			} else {
				if addonNamespaceDeleted {
					t.Errorf("Expected addon namespace NOT to be deleted but it was. %s", tt.description)
				}
			}

			// The klusterlet's own agent namespace should always be deleted
			agentNamespaceDeleted := false
			for _, ns := range deletedNamespaces {
				if ns == tt.klusterlet.Spec.Namespace {
					agentNamespaceDeleted = true
					break
				}
			}
			if !agentNamespaceDeleted {
				t.Errorf("Expected klusterlet agent namespace %s to be deleted but it wasn't", tt.klusterlet.Spec.Namespace)
			}
		})
	}
}

// TestBuildClusterAnnotationsString verifies that the annotations flag string has consistent ordering across multiple runs.
func TestBuildClusterAnnotationsString(t *testing.T) {
	const prefix = "agent.open-cluster-management.io"
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{
			name:        "nil map",
			annotations: nil,
			want:        "",
		},
		{
			name:        "empty map",
			annotations: map[string]string{},
			want:        "",
		},
		{
			name:        "single key",
			annotations: map[string]string{prefix + "/foo": "bar"},
			want:        prefix + "/foo=bar",
		},
		{
			name: "keys sorted lexicographically",
			annotations: map[string]string{
				prefix + "/c": "3",
				prefix + "/a": "1",
				prefix + "/b": "2",
			},
			want: prefix + "/a=1," + prefix + "/b=2," + prefix + "/c=3",
		},
		{
			name: "non-prefixed keys are filtered out",
			annotations: map[string]string{
				prefix + "/keep":     "yes",
				"other.example/drop": "no",
			},
			want: prefix + "/keep=yes",
		},
		{
			name: "many keys stable across many invocations",
			annotations: map[string]string{
				prefix + "/a": "1",
				prefix + "/b": "2",
				prefix + "/c": "3",
				prefix + "/d": "4",
				prefix + "/e": "5",
				prefix + "/f": "6",
			},
			want: prefix + "/a=1," + prefix + "/b=2," + prefix + "/c=3," + prefix + "/d=4," + prefix + "/e=5," + prefix + "/f=6",
		},
	}

	const iterations = 1000
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := range iterations {
				got := buildClusterAnnotationsString(tt.annotations)
				if got != tt.want {
					t.Fatalf("iteration %d: got %q, want %q (non-deterministic output regresses cluster-annotations flag)", i, got, tt.want)
				}
			}
		})
	}
}

func TestBuildClusterLabelsString(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name:   "nil map",
			labels: nil,
			want:   "",
		},
		{
			name:   "empty map",
			labels: map[string]string{},
			want:   "",
		},
		{
			name:   "single key",
			labels: map[string]string{"env": "prod"},
			want:   "env=prod",
		},
		{
			name: "keys sorted lexicographically",
			labels: map[string]string{
				"region": "us-west-2",
				"env":    "prod",
				"tier":   "frontend",
			},
			want: "env=prod,region=us-west-2,tier=frontend",
		},
	}

	const iterations = 1000
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := range iterations {
				got := buildClusterLabelsString(tt.labels)
				if got != tt.want {
					t.Fatalf("iteration %d: got %q, want %q (non-deterministic output regresses cluster-labels flag)", i, got, tt.want)
				}
			}
		})
	}
}

// TestReportHostingClusterDisabledByDefault: opt-in unset, no self-report args rendered.
func TestReportHostingClusterDisabledByDefault(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "registration-agent")
	if deployment == nil {
		t.Fatal("registration deployment not found")
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	for _, arg := range args {
		if strings.HasPrefix(arg, "--report-hosting-cluster") || strings.HasPrefix(arg, "--hosting-cluster-name") {
			t.Errorf("expected no self-report args when reportHostingCluster is unset, got %v", args)
		}
	}
}

// TestReportHostingClusterDefaultMode: Default mode reports the klusterlet's own ClusterName.
func TestReportHostingClusterDefaultMode(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.ReportHostingCluster = operatorapiv1.ReportHostingClusterModeEnable
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, "testns")
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, "testns")
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace("testns")
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")

	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		bootStrapSecret, hubKubeConfigSecret, namespace)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "registration-agent")
	if deployment == nil {
		t.Fatal("registration deployment not found")
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	assert.Contains(t, args, "--report-hosting-cluster=true")
	assert.Contains(t, args, "--hosting-cluster-name=cluster1")
}

// TestReportHostingClusterHostedMode: Hosted mode reports Hosted.ManagementClusterName.
func TestReportHostingClusterHostedMode(t *testing.T) {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.ReportHostingCluster = operatorapiv1.ReportHostingClusterModeEnable
	klusterlet.Spec.DeployOption.Hosted = &operatorapiv1.KlusterletHostedConfiguration{
		ManagementClusterName: "hosting-cluster-b",
	}
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionReadyToApply, Status: metav1.ConditionTrue, Reason: "KlusterletPrepared",
		Message: "Klusterlet is ready to apply, the external managed kubeconfig secret was created at: " +
			hostedKubeconfigCreationTime,
	})
	agentNamespace := helpers.AgentNamespace(klusterlet)
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, agentNamespace)
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, agentNamespace)
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace(agentNamespace)
	pullSecret := newSecret(helpers.ImagePullSecret, "open-cluster-management")

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestControllerHosted(t, klusterlet, nil, bootStrapSecret,
		hubKubeConfigSecret, namespace, pullSecret)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	// Hosted mode applies the registration-agent deployment to the management cluster.
	deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "registration-agent")
	if deployment == nil {
		t.Fatal("registration deployment not found")
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	assert.Contains(t, args, "--report-hosting-cluster=true")
	assert.Contains(t, args, "--hosting-cluster-name=hosting-cluster-b")
	for _, arg := range args {
		assert.NotEqual(t, "--hosting-cluster-name=cluster1", arg,
			"self-report must publish the hosting cluster (Hosted.ManagementClusterName), not the target's own ClusterName")
	}
}

// TestReportHostingClusterHostedModeWithoutManagementClusterName: Hosted mode with Hosted unset
// (or ManagementClusterName empty) must report nothing, never fall back to the target's own
// ClusterName.
func TestReportHostingClusterHostedModeWithoutManagementClusterName(t *testing.T) {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.ReportHostingCluster = operatorapiv1.ReportHostingClusterModeEnable
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionReadyToApply, Status: metav1.ConditionTrue, Reason: "KlusterletPrepared",
		Message: "Klusterlet is ready to apply, the external managed kubeconfig secret was created at: " +
			hostedKubeconfigCreationTime,
	})
	agentNamespace := helpers.AgentNamespace(klusterlet)
	bootStrapSecret := newSecret(helpers.BootstrapHubKubeConfig, agentNamespace)
	hubKubeConfigSecret := newSecret(helpers.HubKubeConfig, agentNamespace)
	hubKubeConfigSecret.Data["kubeconfig"] = newKubeConfig("https://localhost")
	namespace := newNamespace(agentNamespace)
	pullSecret := newSecret(helpers.ImagePullSecret, "open-cluster-management")

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestControllerHosted(t, klusterlet, nil, bootStrapSecret,
		hubKubeConfigSecret, namespace, pullSecret)

	err := controller.controller.sync(t.Context(), syncContext, "klusterlet")
	if err != nil {
		t.Errorf("Expected non error when sync, %v", err)
	}

	deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "registration-agent")
	if deployment == nil {
		t.Fatal("registration deployment not found")
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	assert.Contains(t, args, "--hosting-cluster-name=")
	for _, arg := range args {
		assert.NotEqual(t, "--hosting-cluster-name=cluster1", arg,
			"must never self-report the target's own ClusterName as its hosting cluster")
	}
}

// TestGetHubClusterNameFromSecret covers the lookup that turns the hub kubeconfig stored in
// hub-kubeconfig-secret into the hub cluster name the work agent stamps on its apply logs.
func TestGetHubClusterNameFromSecret(t *testing.T) {
	cases := []struct {
		name        string
		secret      *corev1.Secret
		want        string
		wantErr     bool
		errContains string
	}{
		{
			name:   "cluster of the current context",
			secret: hubKubeConfigSecret("testns", newKubeConfigWithClusterName("hub-1", "https://hub-1.example.com")),
			want:   "hub-1",
		},
		{
			name:        "secret is missing",
			secret:      nil,
			wantErr:     true,
			errContains: `secrets "hub-kubeconfig-secret" not found`,
		},
		{
			name:        "secret carries no kubeconfig",
			secret:      newSecret(helpers.HubKubeConfig, "testns"),
			wantErr:     true,
			errContains: "kubeconfig not found in hub-kubeconfig-secret",
		},
		{
			name:        "kubeconfig is empty",
			secret:      hubKubeConfigSecret("testns", []byte{}),
			wantErr:     true,
			errContains: "kubeconfig not found in hub-kubeconfig-secret",
		},
		{
			name:        "kubeconfig does not parse",
			secret:      hubKubeConfigSecret("testns", []byte("not-a-kubeconfig")),
			wantErr:     true,
			errContains: "cannot unmarshal",
		},
		{
			// A kubeconfig whose current-context names a context that is not defined: the cluster
			// cannot be resolved, so the lookup reports it rather than returning an empty name.
			name:        "current context is not defined",
			secret:      hubKubeConfigSecret("testns", kubeConfigWithCurrentContext("missing-context")),
			wantErr:     true,
			errContains: "current context not found in hub kubeconfig",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objects []runtime.Object
			if c.secret != nil {
				objects = append(objects, c.secret)
			}
			r := &runtimeReconcile{kubeClient: fakekube.NewSimpleClientset(objects...)}

			got, err := r.getHubClusterNameFromSecret(t.Context(), "testns")

			switch {
			case c.wantErr && err == nil:
				t.Fatalf("expected an error, got cluster name %q", got)
			case c.wantErr && !strings.Contains(err.Error(), c.errContains):
				t.Fatalf("error %q does not contain %q", err, c.errContains)
			case !c.wantErr && err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Errorf("hub cluster name = %q, want %q", got, c.want)
			}
		})
	}
}

// TestGetHubClusterNameFromSecretReadsAgentNamespace pins which namespace the lookup reads: the
// agent namespace it is given, not whichever namespace happens to hold a hub-kubeconfig-secret.
func TestGetHubClusterNameFromSecretReadsAgentNamespace(t *testing.T) {
	r := &runtimeReconcile{kubeClient: fakekube.NewSimpleClientset(
		hubKubeConfigSecret("agentns", newKubeConfigWithClusterName("hub-agentns", "https://hub.example.com")),
		hubKubeConfigSecret("otherns", newKubeConfigWithClusterName("hub-otherns", "https://hub.example.com")),
	)}

	got, err := r.getHubClusterNameFromSecret(t.Context(), "agentns")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "hub-agentns" {
		t.Errorf("hub cluster name = %q, want hub-agentns", got)
	}
}

// TestSyncWorkDeploymentHubClusterName drives a full klusterlet sync and checks the hub cluster
// name reaches the work agent as a flag. It is deliberately a different name from the one
// newKubeConfig defaults to, so a hard-coded value cannot pass.
func TestSyncWorkDeploymentHubClusterName(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	secret := hubKubeConfigSecret("testns", newKubeConfigWithClusterName("hub-east", "https://hub-east.example.com"))
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		newSecret(helpers.BootstrapHubKubeConfig, "testns"), secret, newNamespace("testns"))

	if err := controller.controller.sync(t.Context(), syncContext, "klusterlet"); err != nil {
		t.Fatalf("Expected non error when sync, %v", err)
	}

	workDeployment := getDeployments(controller.kubeClient.Actions(), createVerb, "work-agent")
	if workDeployment == nil {
		t.Fatal("work deployment not found")
	}
	workArgs := workDeployment.Spec.Template.Spec.Containers[0].Args
	if !slices.Contains(workArgs, hubClusterNameArgPrefix+"hub-east") {
		t.Errorf("work agent args %v, want %shub-east", workArgs, hubClusterNameArgPrefix)
	}

	// The flag is only wired into the work agent; the registration agent does not take it.
	registrationDeployment := getDeployments(controller.kubeClient.Actions(), createVerb, "registration-agent")
	if registrationDeployment == nil {
		t.Fatal("registration deployment not found")
	}
	if arg, found := findArgWithPrefix(
		registrationDeployment.Spec.Template.Spec.Containers[0].Args, hubClusterNameArgPrefix); found {
		t.Errorf("registration agent must not carry %s, got %q", hubClusterNameArgPrefix, arg)
	}
}

// TestSyncSingletonAgentHubClusterName is the singleton counterpart: registration and work run in
// one agent, so the name has to reach that deployment instead of a separate work agent.
func TestSyncSingletonAgentHubClusterName(t *testing.T) {
	klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
	secret := hubKubeConfigSecret("testns", newKubeConfigWithClusterName("hub-east", "https://hub-east.example.com"))
	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false,
		newSecret(helpers.BootstrapHubKubeConfig, "testns"), secret, newNamespace("testns"))

	if err := controller.controller.sync(t.Context(), syncContext, "klusterlet"); err != nil {
		t.Fatalf("Expected non error when sync, %v", err)
	}

	deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "klusterlet-agent")
	if deployment == nil {
		t.Fatal("singleton agent deployment not found")
	}
	args := deployment.Spec.Template.Spec.Containers[0].Args
	if !slices.Contains(args, hubClusterNameArgPrefix+"hub-east") {
		t.Errorf("singleton agent args %v, want %shub-east", args, hubClusterNameArgPrefix)
	}
}

// TestSyncSingletonAgentWithoutHubKubeConfig covers the bootstrap state the singleton agent has to
// survive: it is itself the thing that writes hub-kubeconfig-secret, so a missing or unreadable
// secret must leave it deployed without the flag rather than block its deployment.
func TestSyncSingletonAgentWithoutHubKubeConfig(t *testing.T) {
	cases := []struct {
		name    string
		objects []runtime.Object
	}{
		{
			name: "hub-kubeconfig-secret is missing",
			objects: []runtime.Object{
				newSecret(helpers.BootstrapHubKubeConfig, "testns"), newNamespace("testns")},
		},
		{
			name: "hub kubeconfig does not parse",
			objects: []runtime.Object{
				newSecret(helpers.BootstrapHubKubeConfig, "testns"), newNamespace("testns"),
				hubKubeConfigSecret("testns", []byte("not-a-kubeconfig"))},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
			klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingleton
			syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
			controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false, c.objects...)

			if err := controller.controller.sync(t.Context(), syncContext, "klusterlet"); err != nil {
				t.Fatalf("Expected non error when sync, %v", err)
			}

			deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "klusterlet-agent")
			if deployment == nil {
				t.Fatal("singleton agent must be deployed without a hub cluster name")
			}
			if arg, found := findArgWithPrefix(
				deployment.Spec.Template.Spec.Containers[0].Args, hubClusterNameArgPrefix); found {
				t.Errorf("expected no %s when the hub cluster name is unknown, got %q", hubClusterNameArgPrefix, arg)
			}
		})
	}
}

// TestSyncDeploysWorkAgentWithoutHubClusterName: an unreadable hub cluster name omits the flag
// instead of blocking the work agent, which is deployed before hub-kubeconfig-secret exists.
func TestSyncDeploysWorkAgentWithoutHubClusterName(t *testing.T) {
	cases := []struct {
		name    string
		objects []runtime.Object
	}{
		{
			name: "hub-kubeconfig-secret is missing",
			objects: []runtime.Object{
				newSecret(helpers.BootstrapHubKubeConfig, "testns"), newNamespace("testns")},
		},
		{
			name: "hub kubeconfig does not parse",
			objects: []runtime.Object{
				newSecret(helpers.BootstrapHubKubeConfig, "testns"), newNamespace("testns"),
				hubKubeConfigSecret("testns", []byte("not-a-kubeconfig"))},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			klusterlet := newKlusterlet("klusterlet", "testns", "cluster1")
			syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
			controller := newTestController(t, klusterlet, syncContext.Recorder(), nil, false, c.objects...)

			if err := controller.controller.sync(t.Context(), syncContext, "klusterlet"); err != nil {
				t.Fatalf("expected no error when the hub cluster name cannot be read, got %v", err)
			}
			deployment := getDeployments(controller.kubeClient.Actions(), createVerb, "work-agent")
			if deployment == nil {
				t.Fatal("work deployment not found")
			}
			for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, hubClusterNameArgPrefix) {
					t.Errorf("expected no %s arg, got %v", hubClusterNameArgPrefix, arg)
				}
			}
		})
	}
}

func TestManagedClusterIamRoleArn(t *testing.T) {
	cases := []struct {
		name              string
		hubClusterArn     string
		managedClusterArn string
		expectedPrefix    string
	}{
		{
			name:              "commercial partition",
			hubClusterArn:     "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			managedClusterArn: "arn:aws:eks:us-west-2:123456789013:cluster/managed-cluster1",
			expectedPrefix:    "arn:aws:iam::123456789013:role/ocm-managed-cluster-",
		},
		{
			name:              "govcloud partition",
			hubClusterArn:     "arn:aws-us-gov:eks:us-gov-west-1:123456789012:cluster/hub-cluster1",
			managedClusterArn: "arn:aws-us-gov:eks:us-gov-west-1:123456789013:cluster/managed-cluster1",
			expectedPrefix:    "arn:aws-us-gov:iam::123456789013:role/ocm-managed-cluster-",
		},
		{
			name:              "iso partition",
			hubClusterArn:     "arn:aws-iso:eks:us-iso-east-1:123456789012:cluster/hub-cluster1",
			managedClusterArn: "arn:aws-iso:eks:us-iso-east-1:123456789013:cluster/managed-cluster1",
			expectedPrefix:    "arn:aws-iso:iam::123456789013:role/ocm-managed-cluster-",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			managedClusterIamRole := &ManagedClusterIamRole{
				AwsIrsa: &AwsIrsa{
					HubClusterArn:     c.hubClusterArn,
					ManagedClusterArn: c.managedClusterArn,
				},
			}
			roleArn, roleSuffix, err := managedClusterIamRole.arn()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.HasSuffix(roleArn, roleSuffix) {
				t.Errorf("expected role arn %q to end with the role suffix %q", roleArn, roleSuffix)
			}
			if !strings.HasPrefix(roleArn, c.expectedPrefix) {
				t.Errorf("expected role arn to start with %q, but got %q", c.expectedPrefix, roleArn)
			}
		})
	}
}

func TestManagedClusterIamRoleArnRejectsMalformedArns(t *testing.T) {
	cases := []struct {
		name              string
		hubClusterArn     string
		managedClusterArn string
	}{
		{
			name:              "malformed managed cluster arn",
			hubClusterArn:     "arn:aws:eks:us-west-2:123456789012:cluster/hub-cluster1",
			managedClusterArn: "not-an-arn",
		},
		{
			name:              "hub arn that is not an eks cluster",
			hubClusterArn:     "arn:aws:bks:us-west-2:123456789012:cluster/hub-cluster1",
			managedClusterArn: "arn:aws:eks:us-west-2:123456789013:cluster/managed-cluster1",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			managedClusterIamRole := &ManagedClusterIamRole{
				AwsIrsa: &AwsIrsa{
					HubClusterArn:     c.hubClusterArn,
					ManagedClusterArn: c.managedClusterArn,
				},
			}
			if roleArn, roleSuffix, err := managedClusterIamRole.arn(); err == nil {
				t.Errorf("expected an error, got role arn %q and suffix %q", roleArn, roleSuffix)
			}
		})
	}
}

func TestPopulateTLSConfigGroups(t *testing.T) {
	cases := []struct {
		name           string
		configMap      *corev1.ConfigMap
		wantError      bool
		wantGroups     string
		wantMinVersion string
	}{
		{
			name: "groups in the ConfigMap are serialized to the rendering config",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: sdktls.ConfigMapName, Namespace: "open-cluster-management"},
				Data: map[string]string{
					sdktls.ConfigMapKeyMinVersion: "VersionTLS12",
					sdktls.ConfigMapKeyGroups:     "X25519MLKEM768,x25519,secp256r1",
				},
			},
			wantGroups:     "X25519MLKEM768,x25519,secp256r1",
			wantMinVersion: "VersionTLS12",
		},
		{
			name: "no groups key leaves TLSGroups empty",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: sdktls.ConfigMapName, Namespace: "open-cluster-management"},
				Data: map[string]string{
					sdktls.ConfigMapKeyMinVersion: "VersionTLS12",
				},
			},
			wantMinVersion: "VersionTLS12",
		},
		{
			name:           "ConfigMap absent - no error, agent defaults",
			configMap:      nil,
			wantMinVersion: "",
		},
		{
			name: "unsupported group names are skipped",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: sdktls.ConfigMapName, Namespace: "open-cluster-management"},
				Data: map[string]string{
					sdktls.ConfigMapKeyMinVersion: "VersionTLS12",
					sdktls.ConfigMapKeyGroups:     "x25519,FutureGroup",
				},
			},
			wantGroups:     "x25519",
			wantMinVersion: "VersionTLS12",
		},
		{
			name: "all unsupported groups are an error",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: sdktls.ConfigMapName, Namespace: "open-cluster-management"},
				Data: map[string]string{
					sdktls.ConfigMapKeyMinVersion: "VersionTLS12",
					sdktls.ConfigMapKeyGroups:     "FutureGroup1,FutureGroup2",
				},
			},
			wantError: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objects []runtime.Object
			if c.configMap != nil {
				objects = append(objects, c.configMap)
			}
			controller := &klusterletController{
				kubeClient:        fakekube.NewSimpleClientset(objects...),
				operatorNamespace: "open-cluster-management",
			}

			config := &klusterletConfig{}
			err := controller.populateTLSConfig(context.Background(), config)

			if c.wantError {
				if err == nil {
					t.Fatal("expected an error but got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if config.TLSGroups != c.wantGroups {
				t.Errorf("expected TLSGroups %q, got %q", c.wantGroups, config.TLSGroups)
			}
			if config.TLSMinVersion != c.wantMinVersion {
				t.Errorf("expected TLSMinVersion %q, got %q", c.wantMinVersion, config.TLSMinVersion)
			}
		})
	}
}
