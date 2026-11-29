package klusterletcontroller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

// Settings the CRD checks, or can't check, are checked again before anything is rendered.
func TestFillSPIFFEConfigErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(k *operatorapiv1.Klusterlet)
		want   string
	}{
		{"no spiffe settings", func(k *operatorapiv1.Klusterlet) {
			k.Spec.RegistrationConfiguration.RegistrationDriver.SPIFFE = nil
		}, "spiffe is required"},
		{"no cluster name", func(k *operatorapiv1.Klusterlet) { k.Spec.ClusterName = "" }, "clusterName is required"},
		{"bad hub ID", func(k *operatorapiv1.Klusterlet) {
			k.Spec.RegistrationConfiguration.RegistrationDriver.SPIFFE.HubSPIFFEID = "https://hub"
		}, "hubSPIFFEID"},
		{"bad add-on template", func(k *operatorapiv1.Klusterlet) {
			k.Spec.RegistrationConfiguration.RegistrationDriver.SPIFFE.AddOnAgentIDTemplate = "spiffe://{trustDomain}/ocm/{cluster}/{addon}"
		}, "{agent}"},
		{"templates that overlap", func(k *operatorapiv1.Klusterlet) {
			s := k.Spec.RegistrationConfiguration.RegistrationDriver.SPIFFE
			s.AgentIDTemplate = "spiffe://{trustDomain}/ocm/{cluster}/{role}/x/y"
			s.AddOnAgentIDTemplate = "spiffe://{trustDomain}/ocm/{cluster}/{addon}/{agent}/y"
		}, "can match the same SPIFFE ID"},
		{"a cluster name that is no SPIFFE ID segment", func(k *operatorapiv1.Klusterlet) {
			k.Spec.ClusterName = "bad name"
		}, "path segment"},
		{"bootstrap kubeconfigs from local Secrets (MultipleHubs), under an older CRD", func(k *operatorapiv1.Klusterlet) {
			k.Spec.RegistrationConfiguration.BootstrapKubeConfigs.Type = operatorapiv1.LocalSecrets
		}, "bootstrapKubeConfigs.type must be None"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := spiffeKlusterlet()
			c.mutate(k)
			config := spiffeConfig(k)
			_, err := fillSPIFFEConfig(&config, k)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
		})
	}
}

// With another driver, the work agent waits for the hub kubeconfig Secret as before.
func TestWorkAgentWaitsForHubKubeconfigSecret(t *testing.T) {
	k := newKlusterlet("klusterlet", "open-cluster-management-agent", "cluster1")
	meta.SetStatusCondition(&k.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionHubConnectionDegraded, Status: metav1.ConditionTrue,
		Reason: operatorapiv1.ReasonHubKubeConfigSecretMissing})
	syncContext := testingcommon.NewFakeSyncContext(t, k.Name)
	controller := newTestController(t, k, syncContext.Recorder(), nil, false,
		newNamespace("open-cluster-management-agent"), newSecret(helpers.BootstrapHubKubeConfig, "open-cluster-management-agent"))
	if err := controller.controller.sync(context.TODO(), syncContext, k.Name); err != nil {
		t.Fatal(err)
	}
	d := getDeployments(controller.kubeClient.Actions(), createVerb, "work-agent")
	if d == nil || d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
		t.Errorf("work agent %+v, want 0 replicas", d)
	}
}
