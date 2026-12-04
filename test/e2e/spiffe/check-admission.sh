#!/usr/bin/env bash
# The klusterlet operator's spiffe-role label policy on the managed cluster, after install-ocm.sh:
# - on 1.30 or later: the ValidatingAdmissionPolicy and binding ocm-spiffe-agent-roles-<klusterlet>
#   are in place and owned by the Klusterlet, SPIFFEAgentRolePolicyApplied is True, a Pod with an
#   agent ServiceAccount and the wrong spiffe-role label is refused, and the agents run;
# - on older clusters: nothing is installed, the condition is False with reason NotServed, and the
#   agents run all the same.
# Everything else that keeps other workloads from the agents' SVIDs is the managed cluster's RBAC,
# and whatever policies the platform adds.
set -euo pipefail
source "$(dirname "$0")/env.sh"
KLUSTERLET="${KLUSTERLET:-klusterlet}"
AGENT_NAMESPACE="${AGENT_NAMESPACE:-open-cluster-management-agent}"
k() { kubectl --context "$SPOKE_CTX" "$@"; }
cond() { k get klusterlet "$KLUSTERLET" -o jsonpath="{.status.conditions[?(@.type==\"$1\")].$2}"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
policy="ocm-spiffe-agent-roles-$KLUSTERLET"

for _ in $(seq 60); do [[ -n "$(cond SPIFFEAgentRolePolicyApplied status)" ]] && break; sleep 5; done
status=$(cond SPIFFEAgentRolePolicyApplied status) reason=$(cond SPIFFEAgentRolePolicyApplied reason)
echo "SPIFFEAgentRolePolicyApplied: $status $reason"

if k get --raw /apis/admissionregistration.k8s.io/v1 | jq -e '.resources[] | select(.name=="validatingadmissionpolicies")' >/dev/null; then
  [[ "$status" == True ]] || fail "the policy isn't applied: $(cond SPIFFEAgentRolePolicyApplied message)"
  for kind in validatingadmissionpolicy validatingadmissionpolicybinding; do
    owner=$(k get "$kind" "$policy" -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}')
    [[ "$owner" == "Klusterlet/$KLUSTERLET" ]] || fail "$kind $policy is owned by '$owner'"
  done
  # The work agent's ServiceAccount, in both modes; its role is work, or klusterlet in Singleton.
  sa="${KLUSTERLET}-work-sa"
  out=$(cat <<YAML | k create --dry-run=server -f - 2>&1 || true
apiVersion: v1
kind: Pod
metadata:
  name: spiffe-role-check
  namespace: $AGENT_NAMESPACE
  labels: {open-cluster-management.io/spiffe-role: not-a-role}
spec:
  serviceAccountName: $sa
  containers: [{name: c, image: busybox}]
YAML
)
  grep -q "$policy" <<<"$out" || fail "a Pod with $sa and a wrong spiffe-role label was not refused: $out"
  echo "OK: a Pod with $sa and a wrong spiffe-role label is refused by $policy"
else
  [[ "$status/$reason" == False/NotServed ]] || fail "want False/NotServed on a cluster without the v1 API, got $status/$reason"
  k get validatingadmissionpolicy "$policy" >/dev/null 2>&1 && fail "a policy was installed on a cluster that doesn't serve it"
  echo "OK: no v1 ValidatingAdmissionPolicy API: nothing installed, reported NotServed"
fi

k -n "$AGENT_NAMESPACE" rollout status deployment --timeout 5m | cat
[[ "$(cond Applied status)" == True ]] || fail "the Klusterlet isn't Applied: $(cond Applied message)"
echo "OK: the agents run and the Klusterlet is Applied"
