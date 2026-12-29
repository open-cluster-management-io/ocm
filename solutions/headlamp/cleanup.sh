#!/bin/bash

cd -- "$(dirname -- "${BASH_SOURCE[0]}")" || exit 1
set -e

hubctx="${1:-kind-hub}"
shift || true
clusters=("$@")
namespace=headlamp

if [ ${#clusters[@]} -eq 0 ]; then
    found=$(kubectl --context "$hubctx" get manifestwork --all-namespaces \
        -o jsonpath='{range .items[?(@.metadata.name=="headlamp-rbac")]}{.metadata.namespace}{"\n"}{end}')
    while IFS= read -r ns; do
        [ -n "$ns" ] && clusters+=("$ns")
    done <<< "$found"
fi

helm uninstall headlamp -n "$namespace" --kube-context "$hubctx" --ignore-not-found
for cluster in "${clusters[@]}"; do
    kubectl --context "$hubctx" delete manifestwork headlamp-rbac -n "$cluster" --ignore-not-found
done

# The namespace and OIDC Secret belong to the operator. Other consumers can
# still depend on the shared proxy, the ClusterProfile CRD and its controller.
kubectl --context "$hubctx" delete -f manifests/clusterset.yaml --ignore-not-found
