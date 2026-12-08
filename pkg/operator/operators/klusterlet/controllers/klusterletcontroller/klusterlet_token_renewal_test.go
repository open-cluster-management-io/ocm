package klusterletcontroller

import (
	"fmt"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	clienttesting "k8s.io/client-go/testing"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

// A failure in an earlier reconcile step must not block renewal of the hosted agent tokens:
// if it did, the tokens would expire while the operator keeps retrying the failing step.
func TestHostedAgentTokenRenewedWhenEarlierStepFails(t *testing.T) {
	cases := []struct {
		mode            operatorapiv1.InstallMode
		serviceAccounts []string
		secrets         []string
	}{
		{
			mode:            operatorapiv1.InstallModeSingletonHosted,
			serviceAccounts: []string{"klusterlet-work-sa"},
			secrets:         []string{helpers.ExternalManagedKubeConfigAgent},
		},
		{
			mode:            operatorapiv1.InstallModeHosted,
			serviceAccounts: []string{"klusterlet-registration-sa", "klusterlet-work-sa"},
			secrets:         []string{helpers.ExternalManagedKubeConfigRegistration, helpers.ExternalManagedKubeConfigWork},
		},
	}

	for _, c := range cases {
		t.Run(string(c.mode), func(t *testing.T) {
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
			tokenRequests := 0
			controller.managedKubeClient.PrependReactor("create", "serviceaccounts",
				func(action clienttesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() != "token" {
						return false, nil, nil
					}
					tokenRequests++
					return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{
						Token:               fmt.Sprintf("minted-token-%d", tokenRequests),
						ExpirationTimestamp: metav1.NewTime(time.Now().Add(8640 * time.Hour)),
					}}, nil
				})

			syncContext := testingcommon.NewFakeSyncContext(t, "klusterlet")
			secretClient := controller.kubeClient.CoreV1().Secrets(agentNamespace)
			sync := func() error {
				return controller.controller.sync(t.Context(), syncContext, "klusterlet")
			}

			// The first healthy sync creates the secrets.
			if err := sync(); err != nil {
				t.Fatalf("Expected no error on healthy sync, got %v", err)
			}
			for _, name := range c.secrets {
				secret, err := secretClient.Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("Expected secret %s to be created, got %v", name, err)
				}
				if len(secret.Data["expiration"]) == 0 {
					t.Fatalf("Expected secret %s to have an expiration", name)
				}
			}

			// Renewing early must not add TokenRequests to a healthy sync.
			tokenRequests = 0
			if err := sync(); err != nil {
				t.Fatalf("Expected no error on healthy sync, got %v", err)
			}
			if tokenRequests > len(c.secrets) {
				t.Errorf("Expected at most %d TokenRequests on a healthy sync, got %d", len(c.secrets), tokenRequests)
			}

			// Put every token inside its renewal window.
			for _, name := range c.secrets {
				secret, err := secretClient.Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				secret.Data["token"] = []byte("old-token")
				secret.Data["expiration"] = []byte(time.Now().Add(10 * 24 * time.Hour).Format(time.RFC3339))
				if _, err := secretClient.Update(t.Context(), secret, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}

			// Every sync now stops at the CRD step.
			controller.managedApiExtensionClient.PrependReactor("*", crdResourceName,
				func(_ clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("injected crd failure")
				})
			tokenRequests = 0
			for i := 0; i < 3; i++ {
				if err := sync(); err == nil {
					t.Fatalf("Expected sync %d to fail at the CRD step", i)
				}
			}

			for _, name := range c.secrets {
				secret, err := secretClient.Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if string(secret.Data["token"]) == "old-token" {
					t.Fatalf("Expected token in %s to be renewed while the CRD step fails, still old-token after 3 syncs "+
						"(%d TokenRequests)", name, tokenRequests)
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
