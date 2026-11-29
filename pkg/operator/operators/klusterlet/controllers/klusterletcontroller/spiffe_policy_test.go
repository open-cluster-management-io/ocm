package klusterletcontroller

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"

	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

func spiffeKlusterlet() *operatorapiv1.Klusterlet {
	k := newKlusterlet("klusterlet", "open-cluster-management-agent", "cluster1")
	k.UID = "klusterlet-uid"
	k.Spec.RegistrationConfiguration.RegistrationDriver = operatorapiv1.RegistrationDriver{
		AuthType: operatorapiv1.SPIFFEAuthType,
		SPIFFE:   &operatorapiv1.KlusterletSPIFFEConfig{HubEndpoint: "hub:443", HubSPIFFEID: testSPIFFEHubID},
	}
	return k
}

func spiffeConfig(k *operatorapiv1.Klusterlet) klusterletConfig {
	return klusterletConfig{
		KlusterletName:             k.Name,
		KlusterletNamespace:        helpers.KlusterletNamespace(k),
		AgentNamespace:             helpers.AgentNamespace(k),
		InstallMode:                k.Spec.DeployOption.Mode,
		RegistrationServiceAccount: serviceAccountName("registration-sa", k),
		WorkServiceAccount:         serviceAccountName("work-sa", k),
		RegistrationDriver:         RegistrationDriver{AuthType: operatorapiv1.SPIFFEAuthType},
	}
}

// servePolicyAPI makes the fake cluster serve, or not serve, the v1 ValidatingAdmissionPolicy API.
func servePolicyAPI(kube *fakekube.Clientset, served bool) {
	d := kube.Discovery().(*fakediscovery.FakeDiscovery)
	d.Resources = nil
	if served {
		d.Resources = []*metav1.APIResourceList{{GroupVersion: admissionv1.SchemeGroupVersion.String(),
			APIResources: []metav1.APIResource{{Name: "validatingadmissionpolicies"}, {Name: "validatingadmissionpolicybindings"}}}}
	}
}

func policyReconcile(kube *fakekube.Clientset) *spiffeAgentRolePolicyReconcile {
	return &spiffeAgentRolePolicyReconcile{managedClusterClients: &managedClusterClients{kubeClient: kube},
		persistCondition: func(context.Context, *operatorapiv1.Klusterlet) error { return nil }}
}

func admissionActions(kube *fakekube.Clientset) []clienttesting.Action {
	var out []clienttesting.Action
	for _, a := range kube.Actions() {
		if a.GetResource().Group == admissionv1.GroupName {
			out = append(out, a)
		}
	}
	return out
}

func verbs(actions []clienttesting.Action) string {
	var v []string
	for _, a := range actions {
		v = append(v, a.GetVerb()+" "+a.GetResource().Resource)
	}
	return strings.Join(v, ", ")
}

func policyCondition(t *testing.T, k *operatorapiv1.Klusterlet) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(k.Status.Conditions, operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied)
}

// The policy and binding are created once, owned by the Klusterlet, and left alone when they
// are as rendered; one that was changed is put back, and one that was deleted is created again.
func TestAgentRolePolicyApplied(t *testing.T) {
	k := spiffeKlusterlet()
	kube := fakekube.NewSimpleClientset()
	servePolicyAPI(kube, true)
	r := policyReconcile(kube)

	k, state, err := r.reconcile(context.TODO(), k, spiffeConfig(k))
	if err != nil || state != reconcileContinue {
		t.Fatalf("reconcile: %v, %v", state, err)
	}
	if got := verbs(admissionActions(kube)); got !=
		"get validatingadmissionpolicies, create validatingadmissionpolicies, get validatingadmissionpolicybindings, create validatingadmissionpolicybindings" {
		t.Errorf("actions: %s", got)
	}
	if c := policyCondition(t, k); c == nil || c.Status != metav1.ConditionTrue || c.Reason != operatorapiv1.ReasonSPIFFEAgentRolePolicyApplied {
		t.Errorf("condition %+v", c)
	}
	name := agentRolePolicyName(k.Name)
	policy, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.OwnerReferences) != 1 || policy.OwnerReferences[0].UID != k.UID || policy.OwnerReferences[0].Kind != "Klusterlet" {
		t.Errorf("owner %+v", policy.OwnerReferences)
	}
	binding, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if binding.Spec.MatchResources.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "open-cluster-management-agent" {
		t.Errorf("binding selects %+v", binding.Spec.MatchResources.NamespaceSelector)
	}

	// Unchanged: no write.
	kube.ClearActions()
	if _, _, err := r.reconcile(context.TODO(), k, spiffeConfig(k)); err != nil {
		t.Fatal(err)
	}
	if got := verbs(admissionActions(kube)); got != "get validatingadmissionpolicies, get validatingadmissionpolicybindings" {
		t.Errorf("an unchanged policy was written: %s", got)
	}

	// Changed: put back.
	policy.Spec.Validations = nil
	if _, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(context.TODO(), policy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	kube.ClearActions()
	if _, _, err := r.reconcile(context.TODO(), k, spiffeConfig(k)); err != nil {
		t.Fatal(err)
	}
	if got := verbs(admissionActions(kube)); !strings.Contains(got, "update validatingadmissionpolicies") {
		t.Errorf("a changed policy wasn't put back: %s", got)
	}

	// Deleted: created again.
	if err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(context.TODO(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	kube.ClearActions()
	if _, _, err := r.reconcile(context.TODO(), k, spiffeConfig(k)); err != nil {
		t.Fatal(err)
	}
	if got := verbs(admissionActions(kube)); !strings.Contains(got, "create validatingadmissionpolicybindings") {
		t.Errorf("a deleted binding wasn't created again: %s", got)
	}
}

// The rendered rules pair each agent ServiceAccount with its role, for the install mode.
func TestAgentRolePolicyRules(t *testing.T) {
	for _, c := range []struct {
		mode operatorapiv1.InstallMode
		want []string
		not  []string
	}{
		{operatorapiv1.InstallModeDefault,
			[]string{"'klusterlet-registration-sa' || variables.role == 'registration'", "'klusterlet-work-sa' || variables.role == 'work'"},
			[]string{"'klusterlet'"}},
		{operatorapiv1.InstallModeSingleton,
			[]string{"'klusterlet-work-sa' || variables.role == 'klusterlet'"},
			[]string{"registration-sa", "== 'work'"}},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			k := spiffeKlusterlet()
			k.Spec.DeployOption.Mode = c.mode
			policy, _ := renderAgentRolePolicy(k, spiffeConfig(k))
			var all []string
			for _, v := range policy.Spec.Validations {
				all = append(all, v.Expression)
			}
			all = append(all, policy.Spec.MatchConditions[0].Expression)
			joined := strings.Join(all, "\n")
			for _, w := range c.want {
				if !strings.Contains(joined, w) {
					t.Errorf("no %q in\n%s", w, joined)
				}
			}
			for _, n := range c.not {
				if strings.Contains(joined, n) {
					t.Errorf("%q in\n%s", n, joined)
				}
			}
			if !strings.Contains(joined, "request.operation != 'UPDATE' || variables.role == variables.oldRole") {
				t.Error("no rule keeps the label from changing")
			}
		})
	}
}

// Without the v1 API, or without permission, nothing is installed, the condition says why, and
// the pass goes on: the agents are deployed either way.
func TestAgentRolePolicyNotInstalled(t *testing.T) {
	t.Run("not served", func(t *testing.T) {
		k := spiffeKlusterlet()
		kube := fakekube.NewSimpleClientset()
		servePolicyAPI(kube, false)
		k, state, err := policyReconcile(kube).reconcile(context.TODO(), k, spiffeConfig(k))
		if err != nil || state != reconcileContinue {
			t.Fatalf("reconcile: %v, %v", state, err)
		}
		if got := admissionActions(kube); len(got) != 0 {
			t.Errorf("admission API used although not served: %s", verbs(got))
		}
		if c := policyCondition(t, k); c == nil || c.Status != metav1.ConditionFalse ||
			c.Reason != operatorapiv1.ReasonSPIFFEAgentRolePolicyNotServed {
			t.Errorf("condition %+v", c)
		}
	})
	t.Run("permissions missing", func(t *testing.T) {
		k := spiffeKlusterlet()
		kube := fakekube.NewSimpleClientset()
		servePolicyAPI(kube, true)
		kube.PrependReactor("*", "validatingadmissionpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(admissionv1.Resource("validatingadmissionpolicies"), "x", nil)
		})
		k, state, err := policyReconcile(kube).reconcile(context.TODO(), k, spiffeConfig(k))
		if err != nil || state != reconcileContinue {
			t.Fatalf("reconcile: %v, %v", state, err)
		}
		if c := policyCondition(t, k); c == nil || c.Status != metav1.ConditionFalse ||
			c.Reason != operatorapiv1.ReasonSPIFFEAgentRolePolicyPermissionsMissing {
			t.Errorf("condition %+v", c)
		}
	})
	t.Run("another error", func(t *testing.T) {
		k := spiffeKlusterlet()
		kube := fakekube.NewSimpleClientset()
		servePolicyAPI(kube, true)
		kube.PrependReactor("get", "validatingadmissionpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("down")
		})
		if _, state, err := policyReconcile(kube).reconcile(context.TODO(), k, spiffeConfig(k)); err == nil || state != reconcileContinue {
			t.Errorf("reconcile: %v, %v; want an error and the pass going on", state, err)
		}
	})
}

// A Klusterlet that never used spiffe isn't looked at; one that stopped using it, which the
// condition shows, has its policy and binding removed and the condition dropped.
func TestAgentRolePolicyClean(t *testing.T) {
	plain := newKlusterlet("klusterlet", "open-cluster-management-agent", "cluster1")
	kube := fakekube.NewSimpleClientset()
	servePolicyAPI(kube, true)
	if _, _, err := policyReconcile(kube).reconcile(context.TODO(), plain, spiffeConfig(plain)); err != nil {
		t.Fatal(err)
	}
	if got := kube.Actions(); len(got) != 0 {
		t.Errorf("a non-spiffe Klusterlet used the API: %s", verbs(got))
	}

	k := spiffeKlusterlet()
	k, _, _ = policyReconcile(kube).reconcile(context.TODO(), k, spiffeConfig(k))
	k.Spec.RegistrationConfiguration.RegistrationDriver = operatorapiv1.RegistrationDriver{AuthType: operatorapiv1.CSRAuthType}
	kube.ClearActions()
	k, _, err := policyReconcile(kube).reconcile(context.TODO(), k, spiffeConfig(k))
	if err != nil {
		t.Fatal(err)
	}
	if got := verbs(admissionActions(kube)); got != "delete validatingadmissionpolicybindings, delete validatingadmissionpolicies" {
		t.Errorf("actions: %s", got)
	}
	if policyCondition(t, k) != nil {
		t.Error("the condition wasn't removed")
	}

	// Already gone: the condition goes.
	setAgentRolePolicyCondition(k, metav1.ConditionTrue, "PolicyApplied", "")
	k, _, err = policyReconcile(kube).clean(context.TODO(), k, spiffeConfig(k))
	if err != nil || policyCondition(t, k) != nil {
		t.Errorf("clean of a removed policy: %v, %+v", err, policyCondition(t, k))
	}

	// No permission: the condition stays, says why, and the removal is retried, since a policy
	// left behind would refuse the other drivers' agent pods.
	setAgentRolePolicyCondition(k, metav1.ConditionTrue, "PolicyApplied", "")
	kube.PrependReactor("delete", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(admissionv1.Resource("validatingadmissionpolicybindings"), "x", nil)
	})
	k, _, err = policyReconcile(kube).clean(context.TODO(), k, spiffeConfig(k))
	if c := policyCondition(t, k); err == nil || c == nil || c.Status != metav1.ConditionFalse ||
		c.Reason != reasonAgentRolePolicyCleanupFailed {
		t.Errorf("clean with no permission: %v, %+v", err, c)
	}

	// A Klusterlet being deleted: the garbage collector removes its objects, so no permission is
	// accepted and the condition goes.
	now := metav1.Now()
	k.DeletionTimestamp = &now
	k, _, err = policyReconcile(kube).clean(context.TODO(), k, spiffeConfig(k))
	if err != nil || policyCondition(t, k) != nil {
		t.Errorf("clean of a deleted Klusterlet with no permission: %v, %+v", err, policyCondition(t, k))
	}
}

// The condition is stored before the policy is created, so a switch away from spiffe removes the
// policy even if the pass ends before the status is written. If it can't be stored, nothing is
// created.
func TestAgentRolePolicyConditionStoredFirst(t *testing.T) {
	k := spiffeKlusterlet()
	kube := fakekube.NewSimpleClientset()
	servePolicyAPI(kube, true)
	r := policyReconcile(kube)
	var stored []string
	r.persistCondition = func(_ context.Context, k *operatorapiv1.Klusterlet) error {
		c := policyCondition(t, k)
		stored = append(stored, string(c.Status)+"/"+c.Reason)
		if n := len(admissionActions(kube)); n != 0 {
			t.Errorf("condition stored after %d admission calls", n)
		}
		return nil
	}
	k, _, err := r.reconcile(context.TODO(), k, spiffeConfig(k))
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0] != "Unknown/"+reasonAgentRolePolicyApplying {
		t.Errorf("stored %v", stored)
	}
	// Once the condition is there, it isn't stored again before each pass.
	if _, _, err := r.reconcile(context.TODO(), k, spiffeConfig(k)); err != nil || len(stored) != 1 {
		t.Errorf("second pass: %v, stored %v", err, stored)
	}

	k2 := spiffeKlusterlet()
	kube2 := fakekube.NewSimpleClientset()
	servePolicyAPI(kube2, true)
	r2 := policyReconcile(kube2)
	r2.persistCondition = func(context.Context, *operatorapiv1.Klusterlet) error {
		return apierrors.NewConflict(
			operatorapiv1.Resource("klusterlets"), k2.Name, nil)
	}
	if _, _, err := r2.reconcile(context.TODO(), k2, spiffeConfig(k2)); err == nil {
		t.Error("no error when the condition couldn't be stored")
	}
	if got := admissionActions(kube2); len(got) != 0 {
		t.Errorf("created the policy without storing the condition: %s", verbs(got))
	}
}
