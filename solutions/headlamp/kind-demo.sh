#!/bin/bash
set -eo pipefail
umask 077
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

state="${XDG_STATE_HOME:-$HOME/.local/state}/ocm-headlamp-demo"
export KUBECONFIG="$state/kubeconfig"
export HUB=headlamp-hub CLUSTER1=headlamp-east CLUSTER2=headlamp-west
clusters=("$HUB" "$CLUSTER1" "$CLUSTER2")
node="$HUB-control-plane"

# Only remove single-node clusters whose original container we still own.
if [ "${1:-}" = down ]; then
    [ -d "$state" ] || exit 0
    [ -f "$state/demo" ] || { echo "Unrecognized state directory: $state" >&2; exit 1; }
    docker info >/dev/null
    for name in "${clusters[@]}"; do
        [ -s "$state/$name.id" ] || continue
        if docker inspect "$(cat "$state/$name.id")" >/dev/null 2>&1; then
            if [ "$(kind get nodes --name "$name")" != "$name-control-plane" ] ||
                [ "$(docker inspect -f '{{.Id}}' "$name-control-plane")" != "$(cat "$state/$name.id")" ]; then
                echo "Refusing to delete a changed cluster: $name" >&2
                exit 1
            fi
            kind delete cluster --name "$name"
        fi
    done
    if [ -s "$state/dex.id" ] && docker inspect "$(cat "$state/dex.id")" >/dev/null 2>&1; then
        docker rm -f "$(cat "$state/dex.id")"
    fi
    rm -rf "$state"
    exit 0
fi
if [ "${1:-}" != up ]; then
    echo "Usage: $0 up|down" >&2
    exit 1
fi
for tool in kind docker clusteradm kubectl helm openssl htpasswd; do
    command -v "$tool" >/dev/null || { echo "Missing command: $tool" >&2; exit 1; }
done
export HEADLAMP_OCM_PLUGIN_IMAGE="${HEADLAMP_OCM_PLUGIN_IMAGE:-local/headlamp-ocm:dev}"
docker image inspect "$HEADLAMP_OCM_PLUGIN_IMAGE" >/dev/null
existing=$(kind get clusters)
for name in "${clusters[@]}"; do
    if grep -Fxq "$name" <<< "$existing"; then
        echo "Cluster $name already exists. Refusing to reuse it." >&2
        exit 1
    fi
done
mkdir -p "$(dirname "$state")"
mkdir "$state"
touch "$state/demo"
record_nodes() {
    for name in "${clusters[@]}"; do
        docker inspect -f '{{.Id}}' "$name-control-plane" > "$state/$name.id" 2>/dev/null || true
    done
}
trap record_nodes EXIT
HUB_FEATURE_GATES=ClusterProfile=true ../setup-dev-environment/local-up.sh 2>&1 | awk '!/--hub-token/ { print; fflush() }'
record_nodes
trap - EXIT

hub_kubectl() {
    kubectl --context "kind-$HUB" "$@"
}

# Give the demo clusters their default membership even on older OCM bundles
# whose registration controller cannot assign the default set itself.
hub_kubectl label managedcluster --all cluster.open-cluster-management.io/clusterset=default --overwrite
hub_kubectl wait --for=condition=ManagedClusterConditionAvailable managedcluster --all --timeout=300s
kind load docker-image --name "$HUB" "$HEADLAMP_OCM_PLUGIN_IMAGE"

# One issuer URL for the browser (loopback) and the two containers (kind network).
issuer=https://dex.localhost:5556/dex
mkdir "$state/dex"
openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj "/CN=dex.localhost" \
    -addext "subjectAltName=DNS:dex.localhost" \
    -keyout "$state/dex/tls.key" -out "$state/dex/tls.crt"
openssl rand -hex 32 | tr -d '\n' > "$state/client-secret"
for user in reader guest; do
    openssl rand -hex 12 > "$state/$user.password"
done
password_hash() {
    htpasswd -niB -C 12 "$1" < "$state/$1.password" | cut -d: -f2
}
cat > "$state/dex/config.yaml" <<EOF
issuer: $issuer
storage:
  type: memory
web:
  https: 0.0.0.0:5556
  tlsCert: /demo/tls.crt
  tlsKey: /demo/tls.key
staticClients:
  - id: headlamp
    name: Headlamp
    secret: "$(cat "$state/client-secret")"
    redirectURIs: ["http://127.0.0.1:8080/oidc-callback"]
enablePasswordDB: true
staticPasswords:
  - email: reader@example.com
    username: reader
    userID: reader
    hash: '$(password_hash reader)'
    groups: ["headlamp-readers"]
  - email: guest@example.com
    username: guest
    userID: guest
    hash: '$(password_hash guest)'
EOF
docker run -d --network kind --user "$(id -u):$(id -g)" \
    -p 127.0.0.1:5556:5556 -v "$state/dex:/demo:ro" \
    --entrypoint /usr/local/bin/dex ghcr.io/dexidp/dex:v2.46.1 serve /demo/config.yaml > "$state/dex.id"
dex_ip=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "$(cat "$state/dex.id")")

docker cp "$state/dex/tls.crt" "$node:/etc/kubernetes/pki/headlamp-dex.crt"
docker exec -i "$node" sed -i -f - /etc/kubernetes/manifests/kube-apiserver.yaml <<EOF
    /^spec:$/a\\  hostAliases: [{ip: '$dex_ip', hostnames: ['dex.localhost']}]
    /^    - kube-apiserver$/a\\
    - --oidc-issuer-url=$issuer\\
    - --oidc-client-id=headlamp\\
    - --oidc-ca-file=/etc/kubernetes/pki/headlamp-dex.crt\\
    - --oidc-username-claim=email\\
    - "--oidc-username-prefix=oidc:"\\
    - --oidc-groups-claim=groups\\
    - "--oidc-groups-prefix=oidc:"
EOF

# The previous API server may still be ready while kubelet replaces its static Pod.
for _ in $(seq 1 90); do
    flags=$(hub_kubectl -n kube-system get pod "kube-apiserver-$node" --request-timeout=4s \
        -o jsonpath='{.spec.containers[0].command}' 2>/dev/null) || flags=""
    if [[ "$flags" == *"--oidc-issuer-url=$issuer"* ]]; then
        break
    fi
    sleep 2
done
if [[ "$flags" != *"--oidc-issuer-url=$issuer"* ]]; then
    echo "The demo hub did not start with Dex authentication." >&2
    exit 1
fi
hub_kubectl -n kube-system wait --for=condition=Ready "pod/kube-apiserver-$node" --timeout=90s

hub_kubectl create namespace headlamp
hub_kubectl label namespace headlamp pod-security.kubernetes.io/enforce=restricted
hub_kubectl -n headlamp create secret generic headlamp-oidc \
    --from-literal=OIDC_CLIENT_ID=headlamp --from-file=OIDC_CLIENT_SECRET="$state/client-secret" \
    --from-literal=OIDC_ISSUER_URL="$issuer" --from-literal=OIDC_SCOPES=profile,email,groups,offline_access \
    --from-file=ca.crt="$state/dex/tls.crt"
hub_kubectl apply -f demo/hub-reader.yaml
for spoke in "$CLUSTER1" "$CLUSTER2"; do
    kubectl --context "kind-$spoke" create clusterrole headlamp-demo-applied-work \
        --verb=get,list,watch --resource=appliedmanifestworks.work.open-cluster-management.io
    kubectl --context "kind-$spoke" create clusterrolebinding headlamp-demo-applied-work \
        --clusterrole=headlamp-demo-applied-work --group=oidc:headlamp-readers
done

# The registration webhook also needs its in-cluster API route back after the restart.
for _ in $(seq 1 60); do
    if hub_kubectl apply --dry-run=server -f manifests/clusterset.yaml >/dev/null 2>&1; then
        break
    fi
    sleep 2
done
hub_ip=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "$node")
cat > "$state/values.yaml" <<EOF
hostAliases:
  - ip: "$dex_ip"
    hostnames: [dex.localhost]
  - ip: "$hub_ip"
    hostnames: ["$node"]
config:
  extraArgs:
    - -oidc-ca-file=/etc/headlamp/oidc/ca.crt
EOF
HEADLAMP_READER_GROUP=oidc:headlamp-readers HEADLAMP_VALUES="$state/values.yaml" ./deploy.sh "kind-$HUB"
# The Work agent identifies the hub by hashing its exact API URL.
hub_kubectl -n headlamp set env deployment/headlamp --containers=headlamp \
    KUBERNETES_SERVICE_HOST="$node" KUBERNETES_SERVICE_PORT=6443
hub_kubectl -n headlamp rollout status deployment/headlamp --timeout=180s
echo "kubectl --kubeconfig '$KUBECONFIG' --context kind-$HUB -n headlamp port-forward deploy/headlamp 8080:4466"
echo "Passwords for reader@example.com and guest@example.com: $state/{reader,guest}.password"
