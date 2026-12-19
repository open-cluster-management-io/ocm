#!/usr/bin/env bash
# Cluster delete, with the manual steps of the KEP in their order:
#   1. delete the ManagedCluster and wait until it is gone. The work agent still gets SVIDs, and
#      the hub lets it clean up: what the cluster's ManifestWorks applied is removed from the
#      managed cluster and the ManifestWorks go away. The hub records the deletion and the cluster
#      is gone at once, without waiting for its SVIDs to expire;
#   2. delete the Klusterlet, so no agent is left to register again;
#   3. remove the cluster's SPIRE entries;
#   4. delete the ManagedCluster again if an agent created it between steps 1 and 2, with an SVID
#      issued after the deletion. Such a cluster is not accepted.
# Then checks that the cluster is not created again. Leaves the cluster deleted, its Klusterlet
# removed and its SPIRE entries saved in $ENTRIES_FILE.
set -euo pipefail
source "$(dirname "$0")/env.sh"
CLUSTER="${CLUSTER:-cluster1}"
KLUSTERLET="${KLUSTERLET:-klusterlet}"
AGENT_NAMESPACE="${AGENT_NAMESPACE:-open-cluster-management-agent}"
ENTRIES_FILE="${ENTRIES_FILE:-$SPIFFE_E2E_DIR/../../../_output/${CLUSTER}-entries.yaml}"

uid=$(kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" -o jsonpath='{.metadata.uid}')

# Start from fresh agents: a new connection and a new SVID. Otherwise, after short SVIDs (for
# example check-rotation's), the agent's reconnect backoff after the hub closes a connection at
# the old SVID's expiry can hold up the cleanup.
kubectl --context "$SPOKE_CTX" -n "$AGENT_NAMESPACE" delete pods --all | cat
kubectl --context "$SPOKE_CTX" -n "$AGENT_NAMESPACE" rollout status deployment --timeout 5m | cat
wait_agents_lead

cat <<YAML | kubectl --context "$HUB_CTX" apply -f - >/dev/null
apiVersion: work.open-cluster-management.io/v1
kind: ManifestWork
metadata: {name: delete-cleanup, namespace: ${CLUSTER}}
spec:
  workload:
    manifests:
    - apiVersion: v1
      kind: ConfigMap
      metadata: {name: delete-cleanup, namespace: default}
      data: {v: "1"}
YAML
on_spoke() { kubectl --context "$SPOKE_CTX" -n default get cm delete-cleanup >/dev/null 2>&1; }
# Up to 150s: a reconnect after a restart can wait up to 2 minutes (questions.md Q18).
for _ in $(seq 150); do on_spoke && break; sleep 1; done
on_spoke || { echo "FAIL: the ManifestWork wasn't applied before the test"; exit 1; }

fail=0
cluster_exists() { kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" >/dev/null 2>&1; }

# Step 1: delete the ManagedCluster, with the SPIRE entries still in place.
start=$(date +%s)
kubectl --context "$HUB_CTX" delete managedcluster "$CLUSTER" --wait=false | cat

# gone_at is when the cluster was first seen gone, watched from the delete on, also while the
# work agent cleans up, so an early release is caught however long the cleanup takes.
gone_at=""
note_gone() {
  [[ -n "$gone_at" ]] && return 0
  cluster_exists || gone_at=$(date +%s)
}
for _ in $(seq 120); do note_gone; on_spoke || break; sleep 1; done
if on_spoke; then echo "FAIL: the ManifestWork's ConfigMap is still on the managed cluster"; fail=1
else echo "OK: the work agent removed the ManifestWork's ConfigMap after $(( $(date +%s) - start ))s"; fi

for _ in $(seq 120); do
  note_gone
  [[ -n "$gone_at" ]] && break
  sleep 1
done
took=$(( ${gone_at:-$(date +%s)} - start ))
if [[ -z "$gone_at" ]]; then
  echo "FAIL: the cluster is still there after ${took}s, finalizers:" \
    "$(kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" -o jsonpath='{.metadata.finalizers}')"
  kubectl --context "$HUB_CTX" -n "$CLUSTER" get manifestworks 2>&1 | cat
  exit 1
fi
echo "OK: the cluster is gone after ${took}s, without waiting for its SVIDs to expire"
record="spiffe-deletion-$uid"
record_data=$(kubectl --context "$HUB_CTX" -n open-cluster-management-hub get configmap "$record" -o jsonpath='{.data}' 2>/dev/null || true)
if jq -e --arg c "$CLUSTER" '.cluster == $c and (.deletedAt | length) > 0' <<<"${record_data:-null}" >/dev/null 2>&1; then
  echo "OK: the deletion is on record in ConfigMap open-cluster-management-hub/$record"
else echo "FAIL: no deletion record $record"; fail=1; fi

# The agents' refusals while their SVIDs from before the deletion were still in use. Taken now:
# step 2 removes the agents and their logs.
refusals=$(kubectl --context "$SPOKE_CTX" -n "$AGENT_NAMESPACE" logs deploy/"${AGENT_DEPLOYMENT:-klusterlet-agent}" \
  --since=$(( $(date +%s) - start + 10 ))s 2>/dev/null | grep -o "access denied: cluster ${CLUSTER} is being deleted[^\"]*" |
  sed -E 's/ from spiffe:[^ ]*//' | sort | uniq -c | cut -c1-200 || true)

# Step 2: delete the Klusterlet; the operator removes the agents.
kubectl --context "$SPOKE_CTX" delete klusterlet "$KLUSTERLET" --wait=false | cat
for _ in $(seq 300); do
  kubectl --context "$SPOKE_CTX" get klusterlet "$KLUSTERLET" >/dev/null 2>&1 || break
  sleep 1
done
if kubectl --context "$SPOKE_CTX" get klusterlet "$KLUSTERLET" >/dev/null 2>&1; then
  echo "FAIL: the Klusterlet is still there after 5m"; exit 1
fi
agents=$(kubectl --context "$SPOKE_CTX" -n "$AGENT_NAMESPACE" get deployments -o name 2>/dev/null || true)
if [[ -n "$agents" ]]; then echo "FAIL: agents left after the Klusterlet was deleted: $agents"; fail=1
else echo "OK: the Klusterlet and its agents are gone"; fi

# Step 3: remove the cluster's SPIRE entries, and keep a copy.
entries=$(kubectl --context "$SPOKE_CTX" get clusterspiffeid -o name | grep "/ocm-${CLUSTER}-" || true)
if [[ -n "$entries" ]]; then
  # shellcheck disable=SC2086
  kubectl --context "$SPOKE_CTX" get $entries -o yaml >"$ENTRIES_FILE"
  # shellcheck disable=SC2086
  kubectl --context "$SPOKE_CTX" delete $entries | cat
fi
echo "OK: the cluster's SPIRE entries are removed, saved in $ENTRIES_FILE"

# Step 4: a cluster created again between steps 1 and 2 must come from an SVID issued after the
# deletion's cutoff, and must not be accepted while the record exists. Delete it.
if cluster_exists; then
  mc=$(kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" -o json)
  registered=$(jq -r '.metadata.annotations["open-cluster-management.io/spiffe-registered-at"] // ""' <<<"$mc")
  cutoff=$(jq -r '.refuseBefore // ""' <<<"${record_data:-null}" 2>/dev/null || true)
  if [[ -z "$registered" || -z "$cutoff" ]] || (( $(date -d "$registered" +%s%N) < $(date -d "$cutoff" +%s%N) )); then
    echo "FAIL: created again with an SVID from before the deletion (registered at '$registered', cutoff '$cutoff')"; fail=1
  else echo "OK: created again between steps 1 and 2 only with an SVID from after the deletion ($registered)"; fi
  if [[ "$(jq -r '.spec.hubAcceptsClient' <<<"$mc")" == "true" ]]; then
    echo "FAIL: the cluster created again was accepted while the deletion record exists"; fail=1
  else echo "OK: the cluster created again is not accepted"; fi
  kubectl --context "$HUB_CTX" delete managedcluster "$CLUSTER" --wait=true --timeout 2m | cat
fi

sleep 60
if cluster_exists; then
  echo "FAIL: the cluster was created again after the manual steps"; fail=1
else echo "OK: not created again 60s after the manual steps"; fi
echo "the agent's refusals during the delete:"
[[ -n "$refusals" ]] && echo "$refusals"
exit $fail
