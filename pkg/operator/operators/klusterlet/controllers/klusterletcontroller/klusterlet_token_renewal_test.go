package klusterletcontroller

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

type tokenRenewalCase struct {
	mode            operatorapiv1.InstallMode
	serviceAccounts []string
	secrets         []string
	deployments     []string
}

var tokenRenewalCases = []tokenRenewalCase{
	{
		mode:            operatorapiv1.InstallModeSingletonHosted,
		serviceAccounts: []string{"klusterlet-work-sa"},
		secrets:         []string{helpers.ExternalManagedKubeConfigAgent},
		deployments:     []string{"klusterlet-agent"},
	},
	{
		mode:            operatorapiv1.InstallModeHosted,
		serviceAccounts: []string{"klusterlet-registration-sa", "klusterlet-work-sa"},
		secrets:         []string{helpers.ExternalManagedKubeConfigRegistration, helpers.ExternalManagedKubeConfigWork},
		deployments:     []string{"klusterlet-registration-agent", "klusterlet-work-agent"},
	},
}

// fakeTokenRequests serves TokenRequests on the managed cluster and counts them; a non-nil err fails them.
type fakeTokenRequests struct {
	count int
	err   error
}

type tokenRenewalTest struct {
	t          *testing.T
	c          tokenRenewalCase
	controller *testController
	tokens     *fakeTokenRequests
	sync       func() error
	agentNS    string
	// The namespace of the agent SAs on the managed cluster.
	klusterletNS string
}

// newTokenRenewalTest builds a hosted klusterlet whose agent secrets were created by a healthy first sync.
func newTokenRenewalTest(t *testing.T, c tokenRenewalCase) *tokenRenewalTest {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.Mode = c.mode
	meta.SetStatusCondition(&klusterlet.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionReadyToApply, Status: metav1.ConditionTrue, Reason: "KlusterletPrepared",
		Message: "Klusterlet is ready to apply, the external managed kubeconfig secret was created at: " +
			hostedKubeconfigCreationTime,
	})
	agentNamespace := helpers.AgentNamespace(klusterlet)
	klusterletNamespace := helpers.KlusterletNamespace(klusterlet)

	controller := newTestControllerHosted(t, klusterlet, nil,
		newSecret(helpers.BootstrapHubKubeConfig, agentNamespace),
		newNamespace(agentNamespace),
		newSecret(helpers.ImagePullSecret, "open-cluster-management"))

	tracker := controller.managedKubeClient.Tracker()
	serviceAccounts := sets.New(c.serviceAccounts...)
	for _, sa := range c.serviceAccounts {
		if err := tracker.Add(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: klusterletNamespace},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Serve the SAs from the tracker so they have no legacy token secret, which forces TokenRequest.
	// The harness reactor would otherwise attach a legacy secret after the first get.
	controller.managedKubeClient.PrependReactor("get", "serviceaccounts",
		func(action clienttesting.Action) (bool, runtime.Object, error) {
			get := action.(clienttesting.GetAction)
			if get.GetNamespace() != klusterletNamespace || !serviceAccounts.Has(get.GetName()) {
				return false, nil, nil
			}
			obj, err := tracker.Get(corev1.SchemeGroupVersion.WithResource("serviceaccounts"), get.GetNamespace(), get.GetName())
			return true, obj, err
		})
	tokens := &fakeTokenRequests{}
	controller.managedKubeClient.PrependReactor("create", "serviceaccounts",
		func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "token" {
				return false, nil, nil
			}
			if tokens.err != nil {
				return true, nil, tokens.err
			}
			tokens.count++
			return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{
				Token:               fmt.Sprintf("minted-token-%d", tokens.count),
				ExpirationTimestamp: metav1.NewTime(time.Now().Add(8640 * time.Hour)),
			}}, nil
		})

	syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
	rt := &tokenRenewalTest{
		t:            t,
		c:            c,
		controller:   controller,
		tokens:       tokens,
		agentNS:      agentNamespace,
		klusterletNS: klusterletNamespace,
		sync: func() error {
			return controller.controller.sync(t.Context(), syncContext, "klusterlet")
		},
	}

	if err := rt.sync(); err != nil {
		t.Fatalf("Expected no error on healthy sync, got %v", err)
	}
	for _, name := range c.secrets {
		if len(rt.secret(name).Data["expiration"]) == 0 {
			t.Fatalf("Expected secret %s to have an expiration", name)
		}
	}
	return rt
}

func (rt *tokenRenewalTest) secret(name string) *corev1.Secret {
	secret, err := rt.controller.kubeClient.CoreV1().Secrets(rt.agentNS).Get(rt.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		rt.t.Fatalf("Expected secret %s to exist, got %v", name, err)
	}
	return secret
}

// expireSoon puts every agent token inside its renewal window.
func (rt *tokenRenewalTest) expireSoon() {
	for _, name := range rt.c.secrets {
		secret := rt.secret(name)
		secret.Data["token"] = []byte("old-token")
		secret.Data["expiration"] = []byte(time.Now().Add(10 * 24 * time.Hour).Format(time.RFC3339))
		if _, err := rt.controller.kubeClient.CoreV1().Secrets(rt.agentNS).Update(
			rt.t.Context(), secret, metav1.UpdateOptions{}); err != nil {
			rt.t.Fatal(err)
		}
	}
}

func (rt *tokenRenewalTest) clearActions() {
	rt.controller.kubeClient.ClearActions()
	rt.controller.managedKubeClient.ClearActions()
	rt.controller.managedApiExtensionClient.ClearActions()
	rt.controller.operatorClient.ClearActions()
}

// A failure in an earlier reconcile step must not block renewal of the hosted agent tokens:
// if it did, the tokens would expire while the operator keeps retrying the failing step.
func TestHostedAgentTokenRenewedWhenEarlierStepFails(t *testing.T) {
	for _, c := range tokenRenewalCases {
		t.Run(string(c.mode), func(t *testing.T) {
			rt := newTokenRenewalTest(t, c)

			// Renewing early must not add TokenRequests or secret reads to a healthy sync.
			rt.clearActions()
			rt.tokens.count = 0
			if err := rt.sync(); err != nil {
				t.Fatalf("Expected no error on healthy sync, got %v", err)
			}
			if rt.tokens.count > len(c.secrets) {
				t.Errorf("Expected at most %d TokenRequests on a healthy sync, got %d", len(c.secrets), rt.tokens.count)
			}
			for _, name := range c.secrets {
				gets := 0
				for _, action := range rt.controller.kubeClient.Actions() {
					if get, ok := action.(clienttesting.GetAction); ok && get.GetVerb() == "get" &&
						get.GetResource().Resource == "secrets" && get.GetName() == name {
						gets++
					}
				}
				if gets != 1 {
					t.Errorf("Expected secret %s to be read once on a healthy sync, got %d", name, gets)
				}
			}

			rt.expireSoon()
			// Every sync now stops at the CRD step.
			rt.controller.managedApiExtensionClient.PrependReactor("*", crdResourceName,
				func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("injected crd failure")
				})
			rt.tokens.count = 0
			for i := 0; i < 3; i++ {
				if err := rt.sync(); err == nil {
					t.Fatalf("Expected sync %d to fail at the CRD step", i)
				}
			}

			for _, name := range c.secrets {
				secret := rt.secret(name)
				if string(secret.Data["token"]) == "old-token" {
					t.Fatalf("Expected token in %s to be renewed while the CRD step fails, still old-token after 3 syncs "+
						"(%d TokenRequests)", name, rt.tokens.count)
				}
				expiration, err := time.Parse(time.RFC3339, string(secret.Data["expiration"]))
				if err != nil {
					t.Fatal(err)
				}
				if time.Until(expiration) < 8640*time.Hour/5 {
					t.Errorf("Expected renewed expiration of %s outside the refresh window, got %s", name, expiration)
				}
			}
		})
	}
}

// A failed renewal is reported, but must not stop the other reconcile steps.
func TestHostedAgentTokenRenewalFailureDoesNotStopReconcile(t *testing.T) {
	for _, c := range tokenRenewalCases {
		t.Run(string(c.mode), func(t *testing.T) {
			rt := newTokenRenewalTest(t, c)
			rt.expireSoon()
			rt.tokens.err = fmt.Errorf("injected token request failure")
			rt.clearActions()

			err := rt.sync()
			if err == nil || !strings.Contains(err.Error(), "injected token request failure") {
				t.Fatalf("Expected sync to return the renewal error, got %v", err)
			}
			for _, name := range c.secrets {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("Expected the sync error to name secret %s, got %v", name, err)
				}
			}

			crdActions := 0
			for _, action := range rt.controller.managedApiExtensionClient.Actions() {
				if action.GetResource().Resource == crdResourceName {
					crdActions++
				}
			}
			if crdActions == 0 {
				t.Errorf("Expected the CRD step to run after a failed renewal")
			}

			applied := sets.New[string]()
			for _, action := range rt.controller.kubeClient.Actions() {
				if get, ok := action.(clienttesting.GetAction); ok && get.GetVerb() == "get" &&
					get.GetResource().Resource == "deployments" && get.GetNamespace() == rt.agentNS {
					applied.Insert(get.GetName())
				}
			}
			for _, name := range c.deployments {
				if !applied.Has(name) {
					t.Errorf("Expected deployment %s to be applied after a failed renewal, applied %v", name, sets.List(applied))
				}
			}

			for _, name := range c.secrets {
				if token := string(rt.secret(name).Data["token"]); token != "old-token" {
					t.Errorf("Expected %s to keep its token when renewal fails, got %s", name, token)
				}
			}

			var patched *operatorapiv1.Klusterlet
			for _, action := range rt.controller.operatorClient.Actions() {
				if patch, ok := action.(clienttesting.PatchActionImpl); ok {
					patched = &operatorapiv1.Klusterlet{}
					if err := json.Unmarshal(patch.Patch, patched); err != nil {
						t.Fatal(err)
					}
				}
			}
			if patched == nil {
				t.Fatalf("Expected the klusterlet status to be patched")
			}
			// With several failing secrets the condition keeps the last message; the returned error has all of them.
			cond := meta.FindStatusCondition(patched.Status.Conditions, operatorapiv1.ConditionKlusterletApplied)
			if cond == nil || cond.Status != metav1.ConditionFalse ||
				!slices.ContainsFunc(c.secrets, func(name string) bool { return strings.Contains(cond.Message, name) }) {
				t.Errorf("Expected Applied=False naming one of %v, got %+v", c.secrets, cond)
			}
		})
	}
}

// Deleting the klusterlet namespace on the managed cluster deletes the agent SAs (#503). managedReconcile recreates
// them with new UIDs, and the tokens must be re-minted in the same sync without an error, as before the early refresh.
func TestHostedAgentTokenRenewedWhenServiceAccountRecreated(t *testing.T) {
	for _, c := range tokenRenewalCases {
		t.Run(string(c.mode), func(t *testing.T) {
			rt := newTokenRenewalTest(t, c)

			saResource := corev1.SchemeGroupVersion.WithResource("serviceaccounts")
			tracker := rt.controller.managedKubeClient.Tracker()
			rt.controller.managedKubeClient.PrependReactor("create", "serviceaccounts",
				func(action clienttesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != "" {
						return false, nil, nil
					}
					sa := action.(clienttesting.CreateAction).GetObject().(*corev1.ServiceAccount).DeepCopy()
					sa.UID = types.UID("recreated-" + sa.Name)
					return true, sa, tracker.Create(saResource, sa, action.GetNamespace())
				})
			oldTokens := map[string]string{}
			for _, name := range c.secrets {
				oldTokens[name] = string(rt.secret(name).Data["token"])
			}
			for _, sa := range c.serviceAccounts {
				if err := tracker.Delete(saResource, rt.klusterletNS, sa); err != nil {
					t.Fatal(err)
				}
			}

			if err := rt.sync(); err != nil {
				t.Fatalf("Expected the sync that recreates the SAs to succeed, got %v", err)
			}
			for i, name := range c.secrets {
				secret := rt.secret(name)
				if string(secret.Data["token"]) == oldTokens[name] {
					t.Errorf("Expected the token in %s to be re-minted for the recreated SA", name)
				}
				if uid, want := string(secret.Data["serviceaccount_uid"]), "recreated-"+c.serviceAccounts[i]; uid != want {
					t.Errorf("Expected %s to belong to SA UID %s, got %q", name, want, uid)
				}
			}
		})
	}
}

// The runtime step must still create the secrets if a future change runs it without the refresh.
func TestSyncPendingExternalManagedKubeconfigsWithoutRefresh(t *testing.T) {
	klusterlet := newKlusterletHosted("klusterlet", "testns", "cluster1")
	klusterlet.Spec.DeployOption.Mode = operatorapiv1.InstallModeSingletonHosted
	config := klusterletConfig{
		InstallMode:                          operatorapiv1.InstallModeSingletonHosted,
		KlusterletNamespace:                  helpers.KlusterletNamespace(klusterlet),
		AgentNamespace:                       helpers.AgentNamespace(klusterlet),
		WorkServiceAccount:                   serviceAccountName("work-sa", klusterlet),
		ExternalManagedKubeConfigAgentSecret: helpers.ExternalManagedKubeConfigAgent,
	}
	tokenSecret := newServiceAccountSecret(config.WorkServiceAccount+"-token", config.KlusterletNamespace)
	kubeClient := fakekube.NewSimpleClientset()
	r := &runtimeReconcile{
		managedClusterClients: &managedClusterClients{
			kubeClient: fakekube.NewSimpleClientset(
				newServiceAccount(config.WorkServiceAccount, config.KlusterletNamespace, tokenSecret.Name), tokenSecret),
			kubeconfig: &rest.Config{Host: "testhost", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("test")}},
		},
		kubeClient: kubeClient,
		recorder:   testingcommon.NewFakeSyncContext(t, "klusterlet").Recorder(),
	}

	if err := r.syncPendingExternalManagedKubeconfigs(t.Context(), klusterlet, config); err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}
	secret, err := kubeClient.CoreV1().Secrets(config.AgentNamespace).Get(
		t.Context(), helpers.ExternalManagedKubeConfigAgent, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected the agent secret to be created without a refresh, got %v", err)
	}
	if string(secret.Data["token"]) != "test-token" {
		t.Errorf("Expected the agent secret to hold the SA token, got %q", secret.Data["token"])
	}
}
