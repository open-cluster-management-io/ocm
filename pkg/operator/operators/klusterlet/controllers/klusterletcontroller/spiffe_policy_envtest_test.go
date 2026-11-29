package klusterletcontroller

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"
)

// The rendered policy, on a real API server: the CEL compiles, a Pod with an agent
// ServiceAccount and the wrong role label is refused, the right one is admitted, its label can't
// change, and Pods of other ServiceAccounts are left alone.
func TestAgentRolePolicyEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	served, err := policyAPIServed(kube)
	if err != nil {
		t.Fatal(err)
	}
	if !served {
		t.Skip("this API server doesn't serve the v1 ValidatingAdmissionPolicy API")
	}
	ctx := context.Background()
	const ns = "open-cluster-management-agent"
	if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, sa := range []string{"klusterlet-registration-sa", "klusterlet-work-sa", "other-sa"} {
		if _, err := kube.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: sa}},
			metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	k := spiffeKlusterlet()
	k.Spec.DeployOption.Mode = operatorapiv1.InstallModeDefault
	policy, binding := renderAgentRolePolicy(k, spiffeConfig(k))
	// No Klusterlet object exists here for the owner reference to point to.
	policy.OwnerReferences, binding.OwnerReferences = nil, nil
	if err := applyAgentRolePolicy(ctx, kube, policy, binding); err != nil {
		t.Fatal(err)
	}

	pod := func(name, sa, role string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.PodSpec{ServiceAccountName: sa, AutomountServiceAccountToken: ptr.To(false),
				Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		if role != "" {
			p.Labels = map[string]string{spiffeRoleLabel: role}
		}
		return p
	}
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	// The API server starts enforcing a new policy a moment after it is created.
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := kube.CoreV1().Pods(ns).Create(ctx, pod("probe", "klusterlet-work-sa", "klusterlet"), dryRun)
		return err != nil && strings.Contains(err.Error(), agentRolePolicyName(k.Name)), nil
	}); err != nil {
		t.Fatalf("the policy is not enforced: %v", err)
	}

	for _, c := range []struct {
		name, sa, role string
		refused        bool
	}{
		{"work agent posing as the singleton agent", "klusterlet-work-sa", "klusterlet", true},
		{"work agent without the label", "klusterlet-work-sa", "", true},
		{"registration agent labeled as the work agent", "klusterlet-registration-sa", "work", true},
		{"work agent", "klusterlet-work-sa", "work", false},
		{"registration agent", "klusterlet-registration-sa", "registration", false},
		{"another ServiceAccount, any label", "other-sa", "klusterlet", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := kube.CoreV1().Pods(ns).Create(ctx, pod("p", c.sa, c.role), dryRun)
			if c.refused != (err != nil) {
				t.Errorf("refused: %v, want %v", err, c.refused)
			}
		})
	}

	// A label can't change once the Pod exists.
	created, err := kube.CoreV1().Pods(ns).Create(ctx, pod("work", "klusterlet-work-sa", "work"), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	created.Labels[spiffeRoleLabel] = "klusterlet"
	if _, err := kube.CoreV1().Pods(ns).Update(ctx, created, metav1.UpdateOptions{}); err == nil {
		t.Error("the role label of an agent Pod was changed")
	}

	// Applied again unchanged, nothing is written.
	before, _ := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, policy.Name, metav1.GetOptions{})
	if err := applyAgentRolePolicy(ctx, kube, policy, binding); err != nil {
		t.Fatal(err)
	}
	after, _ := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, policy.Name, metav1.GetOptions{})
	if before.ResourceVersion != after.ResourceVersion {
		t.Error("an unchanged policy was updated: the rendering misses a field the API server defaults")
	}
}
