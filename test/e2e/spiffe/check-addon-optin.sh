#!/usr/bin/env bash
# An add-on must declare that its agent is built for the spiffe driver. An add-on with a kubeClient
# registration and no addon.open-cluster-management.io/spiffe-supported annotation gets nothing on
# a spiffe cluster: the registration agent writes no <addon>-spiffe ConfigMap and reports
# SPIFFEConfigApplied=False with reason AddOnNotSPIFFEReady. Once the annotation is set, the
# ConfigMap is written and the condition turns True. The add-on has no manager: the test writes
# the registration an add-on manager would report, and removes the add-on however it ends.
set -euo pipefail
source "$(dirname "$0")/env.sh"
CLUSTER="${CLUSTER:-cluster1}"
ADDON=spiffe-optin-check
NS=open-cluster-management-agent-addon
hub() { kubectl --context "$HUB_CTX" "$@"; }
spoke() { kubectl --context "$SPOKE_CTX" "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
cleanup() {
  local status=$?
  hub -n "$CLUSTER" delete managedclusteraddon "$ADDON" --ignore-not-found --wait=false >/dev/null || true
  hub delete clustermanagementaddon "$ADDON" --ignore-not-found >/dev/null || true
  exit $status
}
trap cleanup EXIT
cond() { hub -n "$CLUSTER" get managedclusteraddon "$ADDON" -o jsonpath="{.status.conditions[?(@.type==\"SPIFFEConfigApplied\")].$1}"; }

cat <<YAML | hub apply -f - >/dev/null
apiVersion: addon.open-cluster-management.io/v1alpha1
kind: ClusterManagementAddOn
metadata: {name: $ADDON}
spec: {addOnMeta: {displayName: $ADDON}}
---
apiVersion: addon.open-cluster-management.io/v1alpha1
kind: ManagedClusterAddOn
metadata: {name: $ADDON, namespace: $CLUSTER}
spec: {installNamespace: $NS}
YAML
user="system:open-cluster-management:cluster:${CLUSTER}:addon:${ADDON}:agent:${ADDON}-agent"
hub -n "$CLUSTER" patch managedclusteraddons.v1beta1.addon.open-cluster-management.io "$ADDON" --subresource=status --type merge \
  -p "{\"status\":{\"namespace\":\"$NS\",\"registrations\":[{\"type\":\"KubeClient\",\"kubeClient\":{\"subject\":{\"user\":\"$user\"}}}]}}" >/dev/null

for _ in $(seq 60); do [[ "$(cond reason)" == AddOnNotSPIFFEReady ]] && break; sleep 2; done
[[ "$(cond status)/$(cond reason)" == False/AddOnNotSPIFFEReady ]] ||
  fail "SPIFFEConfigApplied is '$(cond status)/$(cond reason)', want False/AddOnNotSPIFFEReady"
spoke -n "$NS" get configmap "$ADDON-spiffe" >/dev/null 2>&1 && fail "a ConfigMap was written for an add-on without the annotation"
echo "OK: without the annotation: AddOnNotSPIFFEReady, and no $ADDON-spiffe ConfigMap"

hub -n "$CLUSTER" annotate managedclusteraddon "$ADDON" addon.open-cluster-management.io/spiffe-supported=true --overwrite >/dev/null
for _ in $(seq 60); do [[ "$(cond status)" == True ]] && break; sleep 2; done
[[ "$(cond status)" == True ]] || fail "SPIFFEConfigApplied is '$(cond status)/$(cond reason)' after the annotation: $(cond message)"
spoke -n "$NS" get configmap "$ADDON-spiffe" -o jsonpath='{.data.agent-spiffe-id}' | grep -q "/addon/$ADDON/agent/$ADDON-agent" ||
  fail "no $ADDON-spiffe ConfigMap with the agent's SPIFFE ID"
echo "OK: with the annotation: SPIFFEConfigApplied True, and $ADDON-spiffe written"
