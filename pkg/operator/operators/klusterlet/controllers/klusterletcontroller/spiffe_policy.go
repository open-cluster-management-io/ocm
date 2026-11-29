package klusterletcontroller

import (
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	operatorapiv1 "open-cluster-management.io/api/operator/v1"

	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

const (
	// agentRolePolicyPrefix names a Klusterlet's agent role policy and its binding.
	agentRolePolicyPrefix = "ocm-spiffe-agent-roles-"
	// spiffeRoleLabel tells SPIRE which agent a pod is. The platform's registration entries select
	// on the namespace, the ServiceAccount and this label together.
	spiffeRoleLabel = "open-cluster-management.io/spiffe-role"
	// spiffePolicyLabel marks the objects the klusterlet operator creates for the spiffe driver.
	spiffePolicyLabel = "open-cluster-management.io/spiffe-klusterlet"

	// reasonAgentRolePolicyApplying is the condition's reason while the policy is being created.
	reasonAgentRolePolicyApplying = "Applying"
	// reasonAgentRolePolicyCleanupFailed is the condition's reason when the operator could not
	// remove the policy of a Klusterlet that stopped using spiffe; it retries.
	reasonAgentRolePolicyCleanupFailed = "CleanupFailed"
)

func agentRolePolicyName(klusterlet string) string { return agentRolePolicyPrefix + klusterlet }

// spiffeAgentRolePolicyReconcile installs, for a spiffe Klusterlet, one ValidatingAdmissionPolicy
// and its binding for the agent namespace: a Pod that uses one of the Klusterlet's agent
// ServiceAccounts must carry the matching spiffe-role label, which may not change. SPIRE tells
// the singleton agent and the work agent apart by that label alone, since both use the work
// ServiceAccount. It is not a security boundary: whoever may create Pods in the agent namespace
// is trusted already, as with the other drivers; the managed cluster's RBAC keeps everyone else
// out. It makes a wrong label fail when the Pod is created, instead of as an SVID that never
// arrives.
//
// The agents are deployed in every case: on a cluster that doesn't serve the v1
// ValidatingAdmissionPolicy API (before Kubernetes 1.30), and when the operator may not manage
// the policy, the SPIFFEAgentRolePolicyApplied condition says why. The admission APIs are used
// only for spiffe Klusterlets, and to remove the policy of one that stopped using spiffe.
type spiffeAgentRolePolicyReconcile struct {
	managedClusterClients *managedClusterClients
	// persistCondition stores the Klusterlet's SPIFFEAgentRolePolicyApplied condition before the
	// policy is created, so a later switch away from spiffe still removes the policy even if the
	// pass ends before its status is written. It updates the Klusterlet's resource version. Nil
	// only where no policy is created.
	persistCondition func(ctx context.Context, klusterlet *operatorapiv1.Klusterlet) error
}

func (r *spiffeAgentRolePolicyReconcile) reconcile(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	config klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	if !usesSPIFFE(klusterlet) {
		return r.clean(ctx, klusterlet, config)
	}
	client := r.managedClusterClients.kubeClient
	served, err := policyAPIServed(client)
	if err != nil {
		return klusterlet, reconcileContinue, fmt.Errorf("checking the ValidatingAdmissionPolicy API: %w", err)
	}
	if !served {
		setAgentRolePolicyCondition(klusterlet, metav1.ConditionFalse, operatorapiv1.ReasonSPIFFEAgentRolePolicyNotServed,
			"the cluster doesn't serve admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy (Kubernetes 1.30 or "+
				"later); the agents are deployed without the spiffe-role label check")
		return klusterlet, reconcileContinue, nil
	}
	policy, binding := renderAgentRolePolicy(klusterlet, config)
	if meta.FindStatusCondition(klusterlet.Status.Conditions, operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied) == nil {
		// Record the intent first: clean looks at the condition to know there is something to remove.
		setAgentRolePolicyCondition(klusterlet, metav1.ConditionUnknown, reasonAgentRolePolicyApplying,
			fmt.Sprintf("creating ValidatingAdmissionPolicy %s", policy.Name))
		if r.persistCondition == nil {
			return klusterlet, reconcileContinue, fmt.Errorf("no way to store the condition before creating %s", policy.Name)
		}
		if err := r.persistCondition(ctx, klusterlet); err != nil {
			return klusterlet, reconcileContinue, fmt.Errorf("storing the %s condition: %w",
				operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied, err)
		}
	}
	if err := applyAgentRolePolicy(ctx, client, policy, binding); err != nil {
		if apierrors.IsForbidden(err) {
			setAgentRolePolicyCondition(klusterlet, metav1.ConditionFalse, operatorapiv1.ReasonSPIFFEAgentRolePolicyPermissionsMissing,
				fmt.Sprintf("the operator may not manage ValidatingAdmissionPolicy %s: install the klusterlet-spiffe "+
					"ClusterRole; the agents are deployed without the spiffe-role label check: %v", policy.Name, err))
			return klusterlet, reconcileContinue, nil
		}
		return klusterlet, reconcileContinue, err
	}
	setAgentRolePolicyCondition(klusterlet, metav1.ConditionTrue, operatorapiv1.ReasonSPIFFEAgentRolePolicyApplied,
		fmt.Sprintf("ValidatingAdmissionPolicy %s checks the spiffe-role label of the agent pods", policy.Name))
	return klusterlet, reconcileContinue, nil
}

// clean removes the policy and its binding of a Klusterlet that used spiffe. The condition says
// that it did; a Klusterlet that never used spiffe isn't looked at, so an operator without spiffe
// Klusterlets needs no permission on the admission APIs. A deleted Klusterlet's objects are also
// removed by the garbage collector, as the Klusterlet owns them.
//
// If the operator may not delete them, the condition stays, says why, and the removal is retried:
// a policy left behind would refuse the pods of the other drivers' agents, which lack the
// spiffe-role label. Only for a Klusterlet being deleted is Forbidden accepted, since the garbage
// collector removes its objects.
func (r *spiffeAgentRolePolicyReconcile) clean(ctx context.Context, klusterlet *operatorapiv1.Klusterlet,
	_ klusterletConfig) (*operatorapiv1.Klusterlet, reconcileState, error) {
	if meta.FindStatusCondition(klusterlet.Status.Conditions, operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied) == nil {
		return klusterlet, reconcileContinue, nil
	}
	client := r.managedClusterClients.kubeClient
	name := agentRolePolicyName(klusterlet.Name)
	err := client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, name, metav1.DeleteOptions{})
	if err == nil || apierrors.IsNotFound(err) {
		err = client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, name, metav1.DeleteOptions{})
	}
	// Gone, or not served (a typed client gets NotFound then): nothing left to remove.
	if apierrors.IsForbidden(err) && klusterlet.DeletionTimestamp != nil {
		err = nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		setAgentRolePolicyCondition(klusterlet, metav1.ConditionFalse, reasonAgentRolePolicyCleanupFailed,
			fmt.Sprintf("unable to remove ValidatingAdmissionPolicy %s, which refuses agent pods without the "+
				"spiffe-role label; retrying: %v", name, err))
		// Stop the pass: the agents of the other driver would be deployed with the policy still
		// refusing their pods.
		return klusterlet, reconcileStop, fmt.Errorf("removing ValidatingAdmissionPolicy %s: %w", name, err)
	}
	meta.RemoveStatusCondition(&klusterlet.Status.Conditions, operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied)
	return klusterlet, reconcileContinue, nil
}

func setAgentRolePolicyCondition(k *operatorapiv1.Klusterlet, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&k.Status.Conditions, metav1.Condition{
		Type: operatorapiv1.ConditionSPIFFEAgentRolePolicyApplied, Status: status, Reason: reason, Message: message})
}

// policyAPIServed reports whether the cluster serves the v1 ValidatingAdmissionPolicy API.
func policyAPIServed(c kubernetes.Interface) (bool, error) {
	resources, err := c.Discovery().ServerResourcesForGroupVersion(admissionv1.SchemeGroupVersion.String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range resources.APIResources {
		if r.Name == "validatingadmissionpolicies" {
			return true, nil
		}
	}
	return false, nil
}

// The policy and binding set every field the API server would default, so the stored objects
// equal the rendered ones and an unchanged policy is never updated.
var (
	allScopes        = admissionv1.AllScopes
	equivalentPolicy = admissionv1.Equivalent
	failClosed       = admissionv1.Fail
)

// agentRole is one ServiceAccount and the spiffe-role its pods must carry.
type agentRole struct{ serviceAccount, role string }

// agentRoles are the Klusterlet's agent ServiceAccounts and their roles for its install mode.
func agentRoles(klusterlet *operatorapiv1.Klusterlet) []agentRole {
	if helpers.IsSingleton(klusterlet.Spec.DeployOption.Mode) {
		return []agentRole{{serviceAccountName("work-sa", klusterlet), "klusterlet"}}
	}
	return []agentRole{
		{serviceAccountName("registration-sa", klusterlet), "registration"},
		{serviceAccountName("work-sa", klusterlet), "work"},
	}
}

func renderAgentRolePolicy(klusterlet *operatorapiv1.Klusterlet, config klusterletConfig) (
	*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	name := agentRolePolicyName(klusterlet.Name)
	roles := agentRoles(klusterlet)
	sas := ""
	for i, r := range roles {
		if i > 0 {
			sas += ", "
		}
		sas += fmt.Sprintf("'%s'", r.serviceAccount)
	}
	labelOf := func(obj string) string {
		return fmt.Sprintf("has(%[1]s.metadata.labels) && '%[2]s' in %[1]s.metadata.labels ? %[1]s.metadata.labels['%[2]s'] : ''",
			obj, spiffeRoleLabel)
	}
	validations := make([]admissionv1.Validation, 0, len(roles)+1)
	for _, r := range roles {
		validations = append(validations, admissionv1.Validation{
			Expression: fmt.Sprintf("object.spec.serviceAccountName != '%s' || variables.role == '%s'", r.serviceAccount, r.role),
			Message: fmt.Sprintf("a Pod with ServiceAccount %s must have the label %s: %s, which SPIRE uses to "+
				"give it the %s agent's SVID", r.serviceAccount, spiffeRoleLabel, r.role, r.role),
		})
	}
	validations = append(validations, admissionv1.Validation{
		Expression: "request.operation != 'UPDATE' || variables.role == variables.oldRole",
		Message:    fmt.Sprintf("the %s label of an agent Pod can't change", spiffeRoleLabel),
	})
	owner := metav1.NewControllerRef(klusterlet, schema.GroupVersion(operatorapiv1.GroupVersion).WithKind("Klusterlet"))
	objectMeta := metav1.ObjectMeta{Name: name, Labels: map[string]string{spiffePolicyLabel: klusterlet.Name},
		OwnerReferences: []metav1.OwnerReference{*owner}}
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: objectMeta,
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failClosed,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
					Rule: admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
						Resources: []string{"pods"}, Scope: &allScopes},
				}}},
				MatchPolicy:       &equivalentPolicy,
				NamespaceSelector: &metav1.LabelSelector{},
				ObjectSelector:    &metav1.LabelSelector{},
			},
			// Only the Pods of this Klusterlet's agent ServiceAccounts: those of another
			// Klusterlet, or of an add-on, in the same namespace are not refused.
			MatchConditions: []admissionv1.MatchCondition{{
				Name:       "agent-service-accounts",
				Expression: fmt.Sprintf("object.spec.serviceAccountName in [%s]", sas),
			}},
			Variables: []admissionv1.Variable{
				{Name: "role", Expression: labelOf("object")},
				{Name: "oldRole", Expression: fmt.Sprintf("request.operation == 'UPDATE' ? (%s) : ''", labelOf("oldObject"))},
			},
			Validations: validations,
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: *objectMeta.DeepCopy(),
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
			MatchResources: &admissionv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
					"kubernetes.io/metadata.name": config.AgentNamespace}},
				MatchPolicy:    &equivalentPolicy,
				ObjectSelector: &metav1.LabelSelector{},
			},
		},
	}
	return policy, binding
}

// applyAgentRolePolicy creates the policy and binding, or brings them back to what is rendered:
// a policy that was deleted is recreated, and one that was changed is put back.
func applyAgentRolePolicy(ctx context.Context, client kubernetes.Interface,
	policy *admissionv1.ValidatingAdmissionPolicy, binding *admissionv1.ValidatingAdmissionPolicyBinding) error {
	policies := client.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	existing, err := policies.Get(ctx, policy.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if _, err := policies.Create(ctx, policy, metav1.CreateOptions{}); err != nil {
			return err
		}
	case err != nil:
		return err
	case !equality.Semantic.DeepEqual(existing.Spec, policy.Spec) ||
		!equality.Semantic.DeepEqual(existing.Labels, policy.Labels) ||
		!equality.Semantic.DeepEqual(existing.OwnerReferences, policy.OwnerReferences):
		updated := existing.DeepCopy()
		updated.Spec, updated.Labels, updated.OwnerReferences = policy.Spec, policy.Labels, policy.OwnerReferences
		if _, err := policies.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		klog.FromContext(ctx).Info("put the SPIFFE agent role policy back", "policy", policy.Name)
	}

	bindings := client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	existingBinding, err := bindings.Get(ctx, binding.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = bindings.Create(ctx, binding, metav1.CreateOptions{})
		return err
	case err != nil:
		return err
	case !equality.Semantic.DeepEqual(existingBinding.Spec, binding.Spec) ||
		!equality.Semantic.DeepEqual(existingBinding.Labels, binding.Labels) ||
		!equality.Semantic.DeepEqual(existingBinding.OwnerReferences, binding.OwnerReferences):
		updated := existingBinding.DeepCopy()
		updated.Spec, updated.Labels, updated.OwnerReferences = binding.Spec, binding.Labels, binding.OwnerReferences
		_, err = bindings.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	}
	return nil
}
