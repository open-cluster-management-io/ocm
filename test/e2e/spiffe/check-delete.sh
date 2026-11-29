#!/usr/bin/env bash
# Cluster delete, in the documented order: remove the cluster's SPIRE entries, then delete the
# ManagedCluster. The work agent still holds its last SVID, and the hub lets it clean up: what the
# cluster's ManifestWorks applied is removed from the managed cluster and the ManifestWorks go
# away. The hub records the deletion and the cluster is gone at once, without waiting for its SVIDs
# to expire; SVIDs issued before the deletion can't create it again. Leaves the cluster deleted and
# its SPIRE entries saved in $ENTRIES_FILE.
set -euo pipefail
source "$(dirname "$0")/env.sh"
CLUSTER="${CLUSTER:-cluster1}"
ENTRIES_FILE="${ENTRIES_FILE:-$SPIFFE_E2E_DIR/../../../_output/${CLUSTER}-entries.yaml}"

uid=$(kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" -o jsonpath='{.metadata.uid}')

# Start from fresh agents: a new connection and a new SVID. Otherwise, after short SVIDs (for
# example check-rotation's), the hub may close the connection at the old SVID's expiry just as the
# entries go, and the agent's reconnect backoff can outlast its last SVID, so it can't clean up.
kubectl --context "$SPOKE_CTX" -n open-cluster-management-agent delete pods --all | cat
kubectl --context "$SPOKE_CTX" -n open-cluster-management-agent rollout status deployment --timeout 5m | cat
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

entries=$(kubectl --context "$SPOKE_CTX" get clusterspiffeid -o name | grep "/ocm-${CLUSTER}-" || true)
# shellcheck disable=SC2086
kubectl --context "$SPOKE_CTX" get $entries -o yaml >"$ENTRIES_FILE"
# shellcheck disable=SC2086
kubectl --context "$SPOKE_CTX" delete $entries | cat
start=$(date +%s)
kubectl --context "$HUB_CTX" delete managedcluster "$CLUSTER" --wait=false | cat

fail=0
# gone_at is when the cluster was first seen gone, watched from the delete on, also while the
# work agent cleans up, so an early release is caught however long the cleanup takes.
gone_at=""
note_gone() {
  [[ -n "$gone_at" ]] && return 0
  kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" >/dev/null 2>&1 || gone_at=$(date +%s)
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
if kubectl --context "$HUB_CTX" -n open-cluster-management-hub get configmap "$record" -o jsonpath='{.data}' 2>/dev/null |
  jq -e --arg c "$CLUSTER" '.cluster == $c and (.deletedAt | length) > 0' >/dev/null; then
  echo "OK: the deletion is on record in ConfigMap open-cluster-management-hub/$record"
else echo "FAIL: no deletion record $record"; fail=1; fi

sleep 60
if kubectl --context "$HUB_CTX" get managedcluster "$CLUSTER" >/dev/null 2>&1; then
  echo "FAIL: the cluster was created again"; fail=1
else echo "OK: not created again 60s later"; fi
echo "the agent's refusals during the delete:"
kubectl --context "$SPOKE_CTX" -n "${AGENT_NAMESPACE:-open-cluster-management-agent}" logs deploy/"${AGENT_DEPLOYMENT:-klusterlet-agent}" \
  --since=$(( $(date +%s) - start + 10 ))s 2>/dev/null | grep -o "access denied: cluster ${CLUSTER} is being deleted[^\"]*" |
  sed -E 's/ from spiffe:[^ ]*//' | sort | uniq -c | cut -c1-200 || true
exit $fail
