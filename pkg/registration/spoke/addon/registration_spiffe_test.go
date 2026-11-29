package addon

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"

	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	addonfake "open-cluster-management.io/api/client/addon/clientset/versioned/fake"
	addoninformers "open-cluster-management.io/api/client/addon/informers/externalversions"
	"open-cluster-management.io/sdk-go/pkg/patcher"

	commonspiffe "open-cluster-management.io/ocm/pkg/common/spiffe"
	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/registration/register"
)

func TestSPIFFEAddOnRegistration(t *testing.T) {
	const cluster = "cluster1"
	cases := []struct {
		name        string
		regType     addonv1beta1.RegistrationType
		supported   bool
		kubeClients int
		wantReason  string
		wantCM      bool
	}{
		{"kubeClient, support declared: ConfigMap written", addonv1beta1.KubeClient, true, 0,
			addonv1alpha1.SPIFFEConfigAppliedReasonApplied, true},
		{"kubeClient, support not declared: nothing written", addonv1beta1.KubeClient, false, 0,
			addonv1alpha1.SPIFFEConfigAppliedReasonAddOnNotSPIFFEReady, false},
		{"customSigner", addonv1beta1.CustomSigner, true, 0,
			addonv1alpha1.SPIFFEConfigAppliedReasonCustomSignerNotSupported, false},
		{"two kubeClient registrations: neither writes the shared ConfigMap", addonv1beta1.KubeClient, true, 2,
			addonv1alpha1.SPIFFEConfigAppliedReasonConfigFailed, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// RegistrationApplied is the add-on manager's: the registration agent leaves it alone.
			addOn := &addonv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Name: "my-addon", Namespace: cluster},
				Status: addonv1beta1.ManagedClusterAddOnStatus{Conditions: []metav1.Condition{{
					Type: addonv1beta1.ManagedClusterAddOnRegistrationApplied, Status: metav1.ConditionTrue, Reason: "SetPermissionApplied"}}}}
			addonClient := addonfake.NewSimpleClientset(addOn)
			informers := addoninformers.NewSharedInformerFactory(addonClient, 0)
			if err := informers.Addon().V1beta1().ManagedClusterAddOns().Informer().GetStore().Add(addOn); err != nil {
				t.Fatal(err)
			}
			// A hub kubeconfig left by the csr driver before the switch to spiffe.
			legacy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "my-addon-hub-kubeconfig", Namespace: "my-addon-ns"}}
			kubeClient := kubefake.NewSimpleClientset([]runtime.Object{legacy}...)
			controller := &addOnRegistrationController{
				clusterName:     cluster,
				spokeKubeClient: kubeClient,
				hubAddOnLister:  informers.Addon().V1beta1().ManagedClusterAddOns().Lister(),
				patcher: patcher.NewPatcher[
					*addonv1beta1.ManagedClusterAddOn, addonv1beta1.ManagedClusterAddOnSpec, addonv1beta1.ManagedClusterAddOnStatus](
					addonClient.AddonV1beta1().ManagedClusterAddOns(cluster)),
				addonDriverFactory: &testDriverFactory{},
				addonAuthConfig:    spiffeAuthConfig{},
			}
			config := registrationConfig{
				addOnName: "my-addon",
				registration: addonv1beta1.RegistrationConfig{Type: c.regType, KubeClient: &addonv1beta1.KubeClientConfig{
					Subject: addonv1beta1.KubeClientSubject{BaseSubject: addonv1beta1.BaseSubject{
						User: "system:open-cluster-management:cluster:cluster1:addon:my-addon:agent:my-agent"}}}},
				addonInstallOption: addonInstallOption{InstallationNamespace: "my-addon-ns", SPIFFESupported: c.supported,
					SPIFFEKubeClients: c.kubeClients},
			}
			stop, err := controller.startRegistration(context.TODO(), config)
			if err != nil {
				t.Fatal(err)
			}

			for _, a := range kubeClient.Actions() {
				if a.GetVerb() == "create" && a.GetResource().Resource != "configmaps" {
					t.Errorf("created %s on the spoke; the spiffe driver creates no credential", a.GetResource().Resource)
				}
			}
			cm, cmErr := kubeClient.CoreV1().ConfigMaps("my-addon-ns").Get(context.TODO(), SPIFFEConfigMapName("my-addon"), metav1.GetOptions{})
			if c.wantCM {
				if cmErr != nil {
					t.Fatalf("no SPIFFE ConfigMap: %v", cmErr)
				}
				want := map[string]string{
					SPIFFEConfigHubEndpoint:       "hub:443",
					SPIFFEConfigHubSPIFFEID:       "spiffe://ocm-hub.example.org/ocm/hub/grpc-server",
					SPIFFEConfigAgentSPIFFEID:     "spiffe://ocm-hub.example.org/ocm/cluster/cluster1/addon/my-addon/agent/my-agent",
					SPIFFEConfigWorkloadAPISocket: "unix:///spiffe-workload-api/spire-agent.sock",
				}
				for k, v := range want {
					if cm.Data[k] != v {
						t.Errorf("ConfigMap %s = %q, want %q", k, cm.Data[k], v)
					}
				}
				if _, err := kubeClient.CoreV1().Secrets("my-addon-ns").Get(context.TODO(), "my-addon-hub-kubeconfig", metav1.GetOptions{}); err == nil {
					t.Error("the add-on's hub kubeconfig from the previous driver is still there")
				}
				stop()
				if _, err := kubeClient.CoreV1().ConfigMaps("my-addon-ns").Get(context.TODO(), SPIFFEConfigMapName("my-addon"), metav1.GetOptions{}); err == nil {
					t.Error("the ConfigMap stays after the registration stops")
				}
			} else if cmErr == nil {
				t.Errorf("wrote a SPIFFE ConfigMap for a refused registration")
			}

			got, err := addonClient.AddonV1beta1().ManagedClusterAddOns(cluster).Get(context.TODO(), "my-addon", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, addonv1alpha1.ManagedClusterAddOnConditionSPIFFEConfigApplied)
			if cond == nil || cond.Reason != c.wantReason {
				t.Errorf("SPIFFEConfigApplied %+v, want reason %s", cond, c.wantReason)
			}
			if ra := meta.FindStatusCondition(got.Status.Conditions, addonv1beta1.ManagedClusterAddOnRegistrationApplied); ra == nil ||
				ra.Reason != "SetPermissionApplied" {
				t.Errorf("RegistrationApplied was changed: %+v", ra)
			}
		})
	}
}

// A sync of an unchanged registration puts back a SPIFFE ConfigMap that was deleted or changed.
func TestSPIFFEConfigMapRestored(t *testing.T) {
	const cluster = "cluster1"
	addOn := &addonv1beta1.ManagedClusterAddOn{
		ObjectMeta: metav1.ObjectMeta{Name: "my-addon", Namespace: cluster,
			Annotations: map[string]string{addonv1alpha1.SPIFFESupportedAnnotationKey: "true"}},
		Status: addonv1beta1.ManagedClusterAddOnStatus{
			Namespace: "my-addon-ns",
			Registrations: []addonv1beta1.RegistrationConfig{{Type: addonv1beta1.KubeClient,
				KubeClient: &addonv1beta1.KubeClientConfig{Driver: SPIFFEDriver}}}}}
	addonClient := addonfake.NewSimpleClientset(addOn)
	informers := addoninformers.NewSharedInformerFactory(addonClient, 0)
	_ = informers.Addon().V1beta1().ManagedClusterAddOns().Informer().GetStore().Add(addOn)
	kubeClient := kubefake.NewSimpleClientset()
	controller := &addOnRegistrationController{
		clusterName:     cluster,
		spokeKubeClient: kubeClient,
		hubAddOnLister:  informers.Addon().V1beta1().ManagedClusterAddOns().Lister(),
		patcher: patcher.NewPatcher[
			*addonv1beta1.ManagedClusterAddOn, addonv1beta1.ManagedClusterAddOnSpec, addonv1beta1.ManagedClusterAddOnStatus](
			addonClient.AddonV1beta1().ManagedClusterAddOns(cluster)),
		addonDriverFactory:       &testDriverFactory{},
		addonAuthConfig:          spiffeAuthConfig{},
		addOnRegistrationConfigs: map[string]map[string]registrationConfig{},
	}
	controller.startRegistrationFunc = controller.startRegistration
	syncCtx := testingcommon.NewFakeSyncContext(t, "my-addon")
	if err := controller.syncAddOn(context.TODO(), syncCtx, "my-addon"); err != nil {
		t.Fatal(err)
	}
	cms := kubeClient.CoreV1().ConfigMaps("my-addon-ns")
	if err := cms.Delete(context.TODO(), SPIFFEConfigMapName("my-addon"), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := controller.syncAddOn(context.TODO(), syncCtx, "my-addon"); err != nil {
		t.Fatal(err)
	}
	cm, err := cms.Get(context.TODO(), SPIFFEConfigMapName("my-addon"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the deleted ConfigMap wasn't put back: %v", err)
	}
	cm.Data[SPIFFEConfigHubEndpoint] = "evil:443"
	if _, err := cms.Update(context.TODO(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := controller.syncAddOn(context.TODO(), syncCtx, "my-addon"); err != nil {
		t.Fatal(err)
	}
	if cm, _ := cms.Get(context.TODO(), SPIFFEConfigMapName("my-addon"), metav1.GetOptions{}); cm.Data[SPIFFEConfigHubEndpoint] != "hub:443" {
		t.Errorf("the changed ConfigMap wasn't put back: %v", cm.Data)
	}
}

// spiffeAuthConfig is the agent's add-on auth config with the spiffe driver and its settings.
type spiffeAuthConfig struct{}

func (spiffeAuthConfig) GetKubeClientAuth() string                          { return SPIFFEDriver }
func (spiffeAuthConfig) GetCSRConfiguration() register.CSRConfiguration     { return nil }
func (spiffeAuthConfig) GetTokenConfiguration() register.TokenConfiguration { return nil }
func (spiffeAuthConfig) GetSPIFFEOption() *commonspiffe.Option {
	o := commonspiffe.NewOption()
	o.HubEndpoint, o.HubSPIFFEID = "hub:443", "spiffe://ocm-hub.example.org/ocm/hub/grpc-server"
	return o
}

// The number of kubeClient registrations is set only when it is more than one, so the hashes of
// add-ons with one don't change.
func TestCountKubeClientRegistrations(t *testing.T) {
	kc := addonv1beta1.RegistrationConfig{Type: addonv1beta1.KubeClient, KubeClient: &addonv1beta1.KubeClientConfig{}}
	unset := addonv1beta1.RegistrationConfig{Type: addonv1beta1.KubeClient}
	signer := addonv1beta1.RegistrationConfig{Type: addonv1beta1.CustomSigner}
	if n := countKubeClientRegistrations([]addonv1beta1.RegistrationConfig{kc, unset, signer}); n != 1 {
		t.Errorf("counted %d, want 1", n)
	}
	if n := countKubeClientRegistrations([]addonv1beta1.RegistrationConfig{kc, kc}); n != 2 {
		t.Errorf("counted %d, want 2", n)
	}
	one, _ := getConfigHash(kc, addonInstallOption{InstallationNamespace: "ns"})
	same, _ := getConfigHash(kc, addonInstallOption{InstallationNamespace: "ns", SPIFFEKubeClients: 0})
	two, _ := getConfigHash(kc, addonInstallOption{InstallationNamespace: "ns", SPIFFEKubeClients: 2})
	if one != same || one == two {
		t.Errorf("hashes: one %s, same %s, two %s", one, same, two)
	}
}
