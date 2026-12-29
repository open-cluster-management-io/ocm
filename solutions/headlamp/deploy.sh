#!/bin/bash

cd -- "$(dirname -- "${BASH_SOURCE[0]}")" || exit 1

set -eo pipefail

hubctx="${1:-kind-hub}"
shift || true
clusters=("$@")
namespace=headlamp
clusterset=headlamp
cluster_proxy_version=0.12.0
headlamp_version=0.47.0

hub_kubectl() {
    kubectl --context "$hubctx" "$@"
}

: "${HEADLAMP_READER_GROUP:?Set HEADLAMP_READER_GROUP to the OIDC group as recognized by the hub}"
if [[ "$HEADLAMP_READER_GROUP" == system:* || "$HEADLAMP_READER_GROUP" == *,* ]]; then
    echo "Specify a single non-system OIDC reader group." >&2
    exit 1
fi
# Check the inputs before changing the hub. Print only missing key names.
missing=$(hub_kubectl -n "$namespace" get secret headlamp-oidc -o go-template='
{{- if not .data.OIDC_CLIENT_ID}} OIDC_CLIENT_ID{{end}}
{{- if not .data.OIDC_CLIENT_SECRET}} OIDC_CLIENT_SECRET{{end}}
{{- if not .data.OIDC_ISSUER_URL}} OIDC_ISSUER_URL{{end}}
{{- if not .data.OIDC_SCOPES}} OIDC_SCOPES{{end}}')
if [ -n "$missing" ]; then
    echo "Missing keys in $namespace/headlamp-oidc:$missing" >&2
    exit 1
fi

echo "Enabling the ClusterProfile feature gate on the hub"
mode=$(hub_kubectl get clustermanager cluster-manager \
    -o jsonpath='{.spec.registrationConfiguration.featureGates[?(@.feature=="ClusterProfile")].mode}')
if [ "$mode" = Disable ]; then
    echo "ClusterProfile is explicitly disabled on $hubctx." >&2
    exit 1
elif [ "$mode" = Enable ]; then
    echo "  already enabled"
elif [ -n "$(hub_kubectl get clustermanager cluster-manager \
    -o jsonpath='{.spec.registrationConfiguration.featureGates}')" ]; then
    # Append, so gates the hub already has stay put.
    hub_kubectl patch clustermanager cluster-manager --type=json \
        -p='[{"op":"add","path":"/spec/registrationConfiguration/featureGates/-","value":{"feature":"ClusterProfile","mode":"Enable"}}]'
else
    # No featureGates array to append to -- a JSON patch would fail with "doc is
    # missing path". A merge patch creates the array, and registrationConfiguration
    # with it, leaving that object's other fields alone.
    hub_kubectl patch clustermanager cluster-manager --type=merge \
        -p='{"spec":{"registrationConfiguration":{"featureGates":[{"feature":"ClusterProfile","mode":"Enable"}]}}}'
fi

echo "Waiting for the ClusterProfile CRD (the operator has to roll the registration controller first)"
for _ in $(seq 1 60); do
    if hub_kubectl get crd clusterprofiles.multicluster.x-k8s.io >/dev/null 2>&1; then
        break
    fi
    sleep 5
done
hub_kubectl wait --for=condition=Established crd/clusterprofiles.multicluster.x-k8s.io --timeout=60s

echo "Creating the ManagedClusterSet and binding"
hub_kubectl apply -f manifests/clusterset.yaml

# By default, wait for every selected profile before granting access.
if [ ${#clusters[@]} -eq 0 ]; then
    # Resolve the set's membership the way the registration controller does:
    # either the exclusive clusterset label, or the set's own label selector
    # rendered into kubectl selector syntax.
    # shellcheck disable=SC2016 # $first/$k/$v belong to the Go template, not the shell
    selector=$(hub_kubectl get managedclusterset "${clusterset}" -o go-template='
{{- if eq .spec.clusterSelector.selectorType "ExclusiveClusterSetLabel" -}}
cluster.open-cluster-management.io/clusterset={{.metadata.name}}
{{- else if .spec.clusterSelector.labelSelector -}}
{{- $first := true -}}
{{- range $k, $v := .spec.clusterSelector.labelSelector.matchLabels -}}
{{- if not $first}},{{end}}{{$k}}={{$v}}{{$first = false}}
{{- end -}}
{{- range .spec.clusterSelector.labelSelector.matchExpressions -}}
{{- if not $first}},{{end}}{{$first = false}}
{{- if eq .operator "Exists"}}{{.key}}
{{- else if eq .operator "DoesNotExist"}}!{{.key}}
{{- else}}{{.key}} {{if eq .operator "NotIn"}}notin{{else}}in{{end}} ({{range $i, $v := .values}}{{if $i}},{{end}}{{$v}}{{end}})
{{- end -}}
{{- end -}}
{{- end -}}')

    if ! expected=$(hub_kubectl get managedclusters -l "${selector}" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); then
        echo "Failed to list managed clusters with selector '${selector}'," \
            "derived from the ${clusterset} ManagedClusterSet." >&2
        exit 1
    fi
    expected=$(printf '%s' "${expected}" | sort)
    if [ -z "${expected}" ]; then
        echo "The ${clusterset} ManagedClusterSet selects no managed clusters." >&2
        echo "Widen its selector, or pass cluster names: $0 ${hubctx} cluster1 cluster2" >&2
        exit 1
    fi
    echo "Waiting for a ClusterProfile in ${namespace} for each of:" \
        "$(tr '\n' ' ' <<<"${expected}")"

    # One profile is created at a time, so a non-empty -- or even an unchanged --
    # read can still be a partial list. Wait until every selected cluster has one
    # instead of waiting for the list to settle.
    missing="${expected}"
    for _ in $(seq 1 60); do
        # A transient API error must not abort the script under set -e; treat it
        # as an empty read and let the loop try again.
        profiles=$(hub_kubectl -n "${namespace}" get clusterprofiles \
            -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null | sort) || profiles=""
        missing=$(comm -23 <(echo "${expected}") <(echo "${profiles}"))
        [ -z "${missing}" ] && break
        sleep 2
    done
    if [ -n "${missing}" ]; then
        echo "Timed out waiting for ClusterProfiles in ${namespace} for:" \
            "$(tr '\n' ' ' <<<"${missing}")" >&2
        exit 1
    fi

    while IFS= read -r profile; do
        [ -n "${profile}" ] && clusters+=("${profile}")
    done <<<"${expected}"
fi

echo "Clusters: ${clusters[*]}"

echo "Installing the cluster-proxy addon (${cluster_proxy_version})"
helm upgrade --install cluster-proxy cluster-proxy \
    --repo https://open-cluster-management.io/helm-charts --version "$cluster_proxy_version" \
    -n open-cluster-management-addon --create-namespace \
    --set userServer.enabled=true --set enableServiceProxy=true \
    --set enableImpersonation=true --set featureGates.clusterProfile=true \
    --kube-context "$hubctx"

# Generate the two bindings with kubectl so group names are encoded as YAML data.
rbac=$(mktemp -d)
trap 'rm -rf "$rbac"' EXIT
cp manifests/spoke-rbac/rbac.yaml "$rbac/reader.yaml"
for role in headlamp-cluster-reader view; do
    binding="$role"
    [ "$role" != view ] || binding=headlamp-view
    hub_kubectl create clusterrolebinding "$binding" --clusterrole="$role" \
        --group="$HEADLAMP_READER_GROUP" --dry-run=client -o yaml > "$rbac/$binding.yaml"
done

for cluster in "${clusters[@]}"; do
    echo "Waiting for the proxy endpoint of $cluster"
    hub_kubectl -n "$cluster" wait --for=create managedclusteraddon/cluster-proxy --timeout=300s
    hub_kubectl -n "$cluster" wait --for=condition=Available managedclusteraddon/cluster-proxy --timeout=300s
    hub_kubectl -n "$namespace" wait --for=create "clusterprofile/$cluster" --timeout=300s
    hub_kubectl -n "$namespace" wait "clusterprofile/$cluster" --timeout=300s \
        --for='jsonpath={.status.accessProviders[?(@.name=="open-cluster-management")].cluster.server}'

    # A self-managed cluster shares its RBAC with the hub.
    local_cluster=$(hub_kubectl get managedcluster "$cluster" -o jsonpath='{.metadata.labels.local-cluster}')
    if [[ "$local_cluster" == [Tt][Rr][Uu][Ee] ]]; then
        continue
    fi
    clusteradm create work headlamp-rbac -f "$rbac" --cluster "$cluster" \
        --context "$hubctx" --overwrite
    hub_kubectl -n "$cluster" wait --for=condition=Applied manifestwork/headlamp-rbac --timeout=180s
done

echo "Installing Headlamp ($headlamp_version)"
values=(-f headlamp-values.yaml)
if [ -n "${HEADLAMP_OCM_PLUGIN_IMAGE:-}" ]; then
    values+=(-f plugin-values.yaml --set-string "initContainers[0].image=$HEADLAMP_OCM_PLUGIN_IMAGE")
fi
if [ -n "${HEADLAMP_VALUES:-}" ]; then
    values+=(-f "$HEADLAMP_VALUES")
fi
helm upgrade --install headlamp headlamp --repo https://kubernetes-sigs.github.io/headlamp/ \
    --version "$headlamp_version" -n "$namespace" --reset-values "${values[@]}" \
    --kube-context "$hubctx"
hub_kubectl -n "$namespace" rollout status deployment/headlamp --timeout=300s

echo "For an OIDC client registered at http://127.0.0.1:8080/oidc-callback, run:"
echo "  kubectl --context $hubctx -n $namespace port-forward deploy/headlamp 8080:4466"
echo "Open http://127.0.0.1:8080 and sign in with your OIDC account."
