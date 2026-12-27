package ssarcontroller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	corev1informers "k8s.io/client-go/informers/core/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"
	"k8s.io/client-go/util/workqueue"

	fakeoperatorclient "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	operatorinformers "open-cluster-management.io/api/client/operator/informers/externalversions"
	operatorapiv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
	testinghelper "open-cluster-management.io/ocm/pkg/operator/helpers/testing"
)

type testController struct {
	controller     *ssarController
	operatorClient *fakeoperatorclient.Clientset
}

type serverResponse struct {
	allowToOperateManagedClusters      bool
	allowToOperateManagedClusterStatus bool
	allowToOperateManifestWorks        bool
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

func newKubeConfig(host string) []byte {
	configData, _ := runtime.Encode(clientcmdlatest.Codec, &clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{"default-cluster": {
			Server:                host,
			InsecureSkipTLSVerify: true,
		}},
		Contexts: map[string]*clientcmdapi.Context{"default-context": {
			Cluster: "default-cluster",
		}},
		CurrentContext: "default-context",
	})
	return configData
}

func newSecretWithKubeConfig(name, namespace string, kubeConfig []byte) *corev1.Secret {
	secret := newSecret(name, namespace)
	secret.Data["kubeconfig"] = kubeConfig
	return secret
}

func newKlusterlet(name, namespace, clustername string) *operatorapiv1.Klusterlet {
	return &operatorapiv1.Klusterlet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: operatorapiv1.KlusterletSpec{
			RegistrationImagePullSpec: "testregistration",
			WorkImagePullSpec:         "testwork",
			ClusterName:               clustername,
			Namespace:                 namespace,
			ExternalServerURLs:        []operatorapiv1.ServerURL{},
		},
	}
}

func newTestController(t *testing.T, klusterlet *operatorapiv1.Klusterlet, objects ...runtime.Object) *testController {
	fakeKubeClient := fakekube.NewSimpleClientset(objects...)
	fakeOperatorClient := fakeoperatorclient.NewSimpleClientset(klusterlet)
	operatorInformers := operatorinformers.NewSharedInformerFactory(fakeOperatorClient, 5*time.Minute)

	newOnTermInformer := func(name string) kubeinformers.SharedInformerFactory {
		return kubeinformers.NewSharedInformerFactoryWithOptions(fakeKubeClient, 5*time.Minute,
			kubeinformers.WithTweakListOptions(func(options *metav1.ListOptions) {
				options.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
			}))
	}

	secretInformers := map[string]corev1informers.SecretInformer{
		helpers.HubKubeConfig:             newOnTermInformer(helpers.HubKubeConfig).Core().V1().Secrets(),
		helpers.BootstrapHubKubeConfig:    newOnTermInformer(helpers.BootstrapHubKubeConfig).Core().V1().Secrets(),
		helpers.ExternalManagedKubeConfig: newOnTermInformer(helpers.ExternalManagedKubeConfig).Core().V1().Secrets(),
	}
	klusterletController := &ssarController{
		kubeClient: fakeKubeClient,
		patcher: patcher.NewPatcher[
			*operatorapiv1.Klusterlet, operatorapiv1.KlusterletSpec, operatorapiv1.KlusterletStatus](fakeOperatorClient.OperatorV1().Klusterlets()),
		secretInformers:  secretInformers,
		klusterletLister: operatorInformers.Operator().V1().Klusterlets().Lister(),
		klusterletLocker: &klusterletLocker{
			klusterletInChecking: make(map[string]struct{}),
		},
	}

	store := operatorInformers.Operator().V1().Klusterlets().Informer().GetStore()
	if err := store.Add(klusterlet); err != nil {
		t.Fatal(err)
	}

	return &testController{
		controller:     klusterletController,
		operatorClient: fakeOperatorClient,
	}
}

func TestSSARInformerEvents(t *testing.T) {
	t.Run("unset interval", func(t *testing.T) {
		testSSARInformerEvents(t, 0, 5*time.Minute)
	})
	t.Run("custom interval", func(t *testing.T) {
		testSSARInformerEvents(t, 2*time.Minute, 2*time.Minute)
	})
}

func testSSARInformerEvents(t *testing.T, interval, wantDelay time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		klusterlet := newKlusterlet("klusterlet", "test", "cluster1")
		secret := newSecret(helpers.HubKubeConfig, "test")
		kube := fakekube.NewSimpleClientset(secret)
		operator := fakeoperatorclient.NewSimpleClientset(klusterlet)
		kubeFactory := kubeinformers.NewSharedInformerFactory(kube, 5*time.Minute)
		operatorFactory := operatorinformers.NewSharedInformerFactory(operator, 5*time.Minute)
		secrets := kubeFactory.Core().V1().Secrets()
		klusterlets := operatorFactory.Operator().V1().Klusterlets()
		controller := NewKlusterletSSARController(kube, operator.OperatorV1().Klusterlets(), klusterlets,
			map[string]corev1informers.SecretInformer{
				helpers.HubKubeConfig:             secrets,
				helpers.BootstrapHubKubeConfig:    secrets,
				helpers.ExternalManagedKubeConfig: secrets,
			}, interval)
		queue := controller.SyncContext().Queue()
		defer queue.ShutDown()

		// Other controllers still receive periodic updates from both informers.
		var resyncs atomic.Int32
		for _, informer := range []cache.SharedInformer{klusterlets.Informer(), secrets.Informer()} {
			if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
				UpdateFunc: func(_, _ any) { resyncs.Add(1) },
			}); err != nil {
				t.Fatal(err)
			}
		}
		operatorFactory.Start(ctx.Done())
		kubeFactory.Start(ctx.Done())
		expectQueued := func() {
			t.Helper()
			synctest.Wait()
			if queue.Len() != 1 {
				t.Fatalf("expected one queued Klusterlet, got %d", queue.Len())
			}
			key, _ := queue.Get()
			queue.Done(key)
			if key != klusterlet.Name {
				t.Fatalf("unexpected queue key %q", key)
			}
		}
		expectQueued()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if resyncs.Load() != 2 || queue.Len() != 0 {
			t.Fatalf("got %d resyncs and %d queued checks, want 2 and 0", resyncs.Load(), queue.Len())
		}
		secret.ResourceVersion = "2"
		if _, err := kube.CoreV1().Secrets("test").Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		expectQueued()
		klusterlet.ResourceVersion = "2"
		if _, err := operator.OperatorV1().Klusterlets().Update(ctx, klusterlet, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		expectQueued()

		// Callers that bypass the CLI leave the interval unset. A zero delay
		// would continuously requeue the key while the kubeconfig is missing.
		recorder := &requeueRecorder{}
		if err := controller.Sync(ctx, recorder, klusterlet.Name); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if recorder.delay != wantDelay {
			t.Errorf("requeue delay = %v, want %v", recorder.delay, wantDelay)
		}
	})
}

type requeueRecorder struct {
	factory.SyncContext
	workqueue.TypedRateLimitingInterface[string]
	delay time.Duration
}

func (r *requeueRecorder) Queue() workqueue.TypedRateLimitingInterface[string] { return r }

func (r *requeueRecorder) AddAfter(_ string, delay time.Duration) {
	if r.delay == 0 || delay < r.delay {
		r.delay = delay
	}
}

func TestSync(t *testing.T) {
	response := &serverResponse{}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		data, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ssar := &authorizationv1.SelfSubjectAccessReview{}

		contentType := req.Header.Get("Content-Type")
		if contentType == "application/vnd.kubernetes.protobuf" {
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(data, nil, ssar); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := json.Unmarshal(data, ssar); err != nil {
				t.Fatal(err)
			}
		}

		switch ssar.Spec.ResourceAttributes.Resource {
		case "managedclusters":
			if ssar.Spec.ResourceAttributes.Subresource == "status" {
				ssar.Status.Allowed = response.allowToOperateManagedClusterStatus
			} else {
				ssar.Status.Allowed = response.allowToOperateManagedClusters
			}
		case "manifestworks":
			ssar.Status.Allowed = response.allowToOperateManifestWorks
		default:
			ssar.Status.Allowed = true
		}

		// set Content-Type as JSON
		w.Header().Set("Content-type", "application/json")
		w.WriteHeader(http.StatusCreated)

		// set TypeMeta
		ssar.TypeMeta = metav1.TypeMeta{
			APIVersion: "authorization.k8s.io/v1",
			Kind:       "SelfSubjectAccessReview",
		}

		if err := json.NewEncoder(w).Encode(ssar); err != nil {
			t.Fatal(err)
		}
	}))
	defer apiServer.Close()

	apiServerHost := apiServer.URL

	cases := []struct {
		name                               string
		object                             []runtime.Object
		klusterlet                         *operatorapiv1.Klusterlet
		allowToOperateManagedClusters      bool
		allowToOperateManagedClusterStatus bool
		allowToOperateManifestWorks        bool
		expectedConditions                 []metav1.Condition
		expectedDelay                      time.Duration
	}{
		{
			name: "No bootstrap secret",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			allowToOperateManagedClusters:      false,
			allowToOperateManagedClusterStatus: false,
			allowToOperateManifestWorks:        false,
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretMissing,HubKubeConfigUnauthorized", metav1.ConditionTrue),
			},
		},
		{
			name: "No hubconfig secret",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			allowToOperateManagedClusters:      true,
			allowToOperateManagedClusterStatus: true,
			allowToOperateManifestWorks:        true,
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretFunctional,HubKubeConfigSecretMissing", metav1.ConditionTrue),
			},
		},
		{
			name: "Bad bootstrap secret",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", []byte("badsecret")),
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			allowToOperateManagedClusters:      false,
			allowToOperateManagedClusterStatus: false,
			allowToOperateManifestWorks:        false,
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretError,HubKubeConfigUnauthorized", metav1.ConditionTrue),
			},
		},
		{
			name: "Bad hub config secret",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", newKubeConfig(apiServerHost)),
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", []byte("badkubeconfig")),
			},
			allowToOperateManagedClusters:      true,
			allowToOperateManagedClusterStatus: true,
			allowToOperateManifestWorks:        true,
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretFunctional,HubKubeConfigError", metav1.ConditionTrue),
			},
		},
		{
			name: "Unauthorized",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", newKubeConfig(apiServerHost)),
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			allowToOperateManagedClusters:      false,
			allowToOperateManagedClusterStatus: false,
			allowToOperateManifestWorks:        false,
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretUnauthorized,HubKubeConfigUnauthorized", metav1.ConditionTrue),
			},
		},
		{
			name: "Hub permissions pending with a functional bootstrap secret",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", newKubeConfig(apiServerHost)),
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			allowToOperateManagedClusters:      true,
			allowToOperateManagedClusterStatus: true,
			allowToOperateManifestWorks:        false,
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "BootstrapSecretFunctional,HubKubeConfigUnauthorized", metav1.ConditionTrue),
			},
			expectedDelay: SSARReSyncTime,
		},
		{
			name: "Operator functional",
			object: []runtime.Object{
				newSecretWithKubeConfig(helpers.BootstrapHubKubeConfig, "test", newKubeConfig(apiServerHost)),
				newSecretWithKubeConfig(helpers.HubKubeConfig, "test", newKubeConfig(apiServerHost)),
			},
			allowToOperateManagedClusters:      true,
			allowToOperateManagedClusterStatus: true,
			allowToOperateManifestWorks:        true,
			klusterlet:                         newKlusterlet("testklusterlet", "test", "cluster1"),
			expectedConditions: []metav1.Condition{
				testinghelper.NamedCondition(operatorapiv1.ConditionHubConnectionDegraded, "HubConnectionFunctional", metav1.ConditionFalse),
			},
			expectedDelay: 30 * time.Minute,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			controller := newTestController(t, c.klusterlet, c.object...)
			controller.controller.checkInterval = 30 * time.Minute
			syncContext := &requeueRecorder{}

			response.allowToOperateManagedClusters = c.allowToOperateManagedClusters
			response.allowToOperateManagedClusterStatus = c.allowToOperateManagedClusterStatus
			response.allowToOperateManifestWorks = c.allowToOperateManifestWorks

			err := controller.controller.sync(t.Context(), syncContext, c.klusterlet.Name)
			if err != nil {
				t.Errorf("Expected no error when update status: %v", err)
			}

			// wait util goroutine is done
			for controller.controller.inSSARChecking(c.klusterlet.Name) {
				time.Sleep(time.Second * 1)
			}

			wantDelay := c.expectedDelay
			if wantDelay == 0 {
				wantDelay = 5 * time.Minute
			}
			if syncContext.delay != wantDelay {
				t.Errorf("got requeue delay %v, want %v", syncContext.delay, wantDelay)
			}

			operatorActions := controller.operatorClient.Actions()
			testingcommon.AssertActions(t, operatorActions, "patch")
			klusterlet := &operatorapiv1.Klusterlet{}
			patchData := operatorActions[0].(clienttesting.PatchActionImpl).Patch
			err = json.Unmarshal(patchData, klusterlet)
			if err != nil {
				t.Fatal(err)
			}
			testinghelper.AssertOnlyConditions(t, klusterlet, c.expectedConditions...)
		})
	}
}

func TestLocker(t *testing.T) {
	locker := &klusterletLocker{
		klusterletInChecking: make(map[string]struct{}),
	}

	cluster1 := "cluster1"
	cluster2 := "cluster2"
	results := make(chan string, 2)

	// first we add cluster1 in processing stage
	c1status := locker.inSSARChecking(cluster1)
	if c1status {
		t.Error("c1 should not be processing yet")
	}

	locker.addSSARChecking(cluster1)

	go func() {
		defer locker.deleteSSARChecking(cluster1)
		// wait for 5 seconds
		time.Sleep(time.Second * 5)
		results <- cluster1
	}()

	// then we add cluster2 in processing stage
	go func() {
		// begin when cluster1 is in processing
		for !locker.inSSARChecking(cluster1) {
			time.Sleep(time.Millisecond * 500)
		}

		// simulate the controller part
		c2status := locker.inSSARChecking(cluster2)
		if c2status {
			t.Error("c2 should not be processing yet")
		}

		locker.addSSARChecking(cluster2)

		go func() {
			defer locker.deleteSSARChecking(cluster2)
			// wait for 2 seconds
			time.Sleep(time.Second * 2)
			results <- cluster2
		}()
	}()

	// wait for c1 and c2 done with their work
	for locker.inSSARChecking(cluster1) || locker.inSSARChecking(cluster2) {
		time.Sleep(time.Second)
	}

	// c1 works for 5 seconds
	// c2 works for 2 seconds
	// If c1 would hang c2, the c2 must return later, the results should be [cluster1, cluster2]
	// Otherwise, the results should be [cluster2, cluster1].(And this result is what we expect)
	r1 := <-results
	r2 := <-results
	if r1 != cluster2 || r2 != cluster1 {
		t.Errorf("results not as expected, [%s, %s]", r1, r2)
	}

}
