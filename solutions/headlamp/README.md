# Browse a fleet with Headlamp

Fleet operators can open an OCM-managed cluster in [Headlamp](https://headlamp.dev/)
and inspect its Pods, workloads and nodes using their own identity. The hub publishes
a ClusterProfile for each selected ManagedCluster. Headlamp discovers the connections
without a kubeconfig for each spoke.

With the [OCM plugin](https://github.com/open-cluster-management-io/lab/tree/main/headlamp-plugin),
open **OCM → Clusters → headlamp-east → Go to cluster** to move from the registration
on the hub to the cluster's own Headlamp views. Without the plugin, the same
connections are available on **Home**.

![Headlamp Home with the hub, two spokes and local-cluster](assets/cluster-chooser.png)

## Local kind demo

| Command | Result |
| --- | --- |
| `./kind-demo.sh up` | Creates `headlamp-hub`, `headlamp-east` and `headlamp-west` with the [OCM development environment](../setup-dev-environment), configures Dex on the hub's Docker network and loads the local OCM plugin image. |
| `./kind-demo.sh down` | Removes the demo's three kind clusters, Dex container and local state. It leaves the plugin image available for reuse. |

The demo uses Docker, kind, clusteradm, kubectl, Helm, OpenSSL with `-addext` and
`htpasswd` with bcrypt support. It expects a locally built `local/headlamp-ocm:dev`
image. From the `lab/headlamp-plugin` directory, the build command is
`docker build -f build/Dockerfile.base -t local/headlamp-ocm:dev .`
Set `HEADLAMP_OCM_PLUGIN_IMAGE` to use another local image.

The demo uses its own kubeconfig. The directory below contains the generated
passwords and client credentials. Keep it private.

```sh
state="${XDG_STATE_HOME:-$HOME/.local/state}/ocm-headlamp-demo"
kubectl --kubeconfig "$state/kubeconfig" --context kind-headlamp-hub \
  -n headlamp port-forward deploy/headlamp 8080:4466
```

Open [Headlamp](http://127.0.0.1:8080) and choose **hub**. Each connection has its
own sign-in. Dex listens at `https://dex.localhost:5556/dex` on loopback and uses
the demo's self-signed certificate in `$state/dex/tls.crt`. The browser must
resolve `dex.localhost` to loopback and trust that certificate. The demo does
not change the system trust store.

| Dex user | Password file | Access in the demo |
| --- | --- | --- |
| `reader@example.com` | `$state/reader.password` | Reads the hub's fleet, opens Pods on the spokes and follows an AppliedManifestWork back to its ManifestWork. |
| `guest@example.com` | `$state/guest.password` | Can sign in. The hub denies access to ManagedClusters and the spokes deny access to Pods. |

The demo alone grants the reader group [access on the hub](demo/hub-reader.yaml)
and access to AppliedManifestWorks on the two spokes. Headlamp uses the same hub URL
as the Work agents, `https://headlamp-hub-control-plane:6443`, so the plugin can
verify `spec.hubHash` before linking a Work across clusters.

![The reader can list Pods on headlamp-east](assets/headlamp-east-pods.png)

![The same reader cannot list Secrets](assets/headlamp-east-secrets-denied.png)

## Existing hub

`./deploy.sh <hub-context> [<cluster>...]` configures the ClusterProfile feature,
the [headlamp cluster set and binding](manifests/clusterset.yaml), cluster-proxy
and Headlamp. It uses the specified context without changing the current context.
The default hub context is `kind-hub`.

| Input | Example | Purpose |
| --- | --- | --- |
| `HEADLAMP_READER_GROUP` (required) | `oidc:headlamp-readers` | One group name as the hub authenticates it, including any prefix. Receives [read access](manifests/spoke-rbac/rbac.yaml) and the built-in `view` role on the selected remote spokes. |
| `HEADLAMP_OCM_PLUGIN_IMAGE` | `registry.example.com/fleet/headlamp-ocm:dev` | Optional image from `lab/headlamp-plugin` that the hub can pull. Its init container copies the plugin to a shared volume. |
| `HEADLAMP_VALUES` | `/etc/fleet/headlamp-values.yaml` | Additional Helm values for the deployment. The kind demo uses these for the Dex address and CA. |

The hub API server must accept the ID tokens issued to Headlamp's OIDC client.
Register its browser callback, for example `https://headlamp.example.com/oidc-callback`.
The existing `headlamp` namespace must contain a Secret named `headlamp-oidc`.

| Secret key | Example or source |
| --- | --- |
| `OIDC_CLIENT_ID` | `headlamp` |
| `OIDC_CLIENT_SECRET` | The client secret issued by the identity provider |
| `OIDC_ISSUER_URL` | `https://login.example.com/dex` |
| `OIDC_SCOPES` | `profile,email,groups,offline_access` for Dex. Request the claims the hub uses to identify users and groups. |

[Headlamp chart 0.47.0](https://github.com/kubernetes-sigs/headlamp/tree/v0.47.0/charts/headlamp)
mounts the client credentials as files. The Pod's service account can get, list
and watch ClusterProfiles in `headlamp`. Users need their own hub permissions
to read [OCM resources](https://github.com/open-cluster-management-io/lab/tree/main/headlamp-plugin#api-access),
including the corresponding ClusterProfile for **Go to cluster**.

## How access works

1. The ManagedClusterSet selector controls which profiles the binding publishes
   in `headlamp`. The default selector includes every cluster. Headlamp ignores
   profiles with the `headlamp.dev/ignore` label.
2. The cluster-proxy add-on publishes its HTTPS endpoint and CA in
   `status.accessProviders`. For example, `headlamp-east` is reachable at
   `https://cluster-proxy-addon-user.open-cluster-management-addon:9092/headlamp-east`.
   Headlamp creates one connection per valid provider.
3. Headlamp sends the signed-in user's OIDC ID token to that endpoint.
   [cluster-proxy 0.12.0](https://github.com/open-cluster-management-io/cluster-proxy/blob/v0.12.0/pkg/serviceproxy/readme.md)
   tries the spoke's TokenReview first. If the spoke does not recognize the token,
   the proxy asks the hub to validate it and impersonates the returned user and
   groups on the spoke. Only the hub needs to trust the issuer in this setup.
4. The spoke's RBAC decides what the user can do. The `headlamp-rbac`
   ManifestWork grants the reader group no Secret access or writes. Other RBAC
   grants still apply. A registration labeled `local-cluster=true` shares the
   hub's RBAC and receives no reader bindings from this solution.

The cluster arguments to `deploy.sh` select which clusters receive access checks
and reader bindings. With no arguments after the hub context, it waits for every
member of the set. A newly discovered cluster can appear on Home before its users
have access. A named cluster outside the set needs a corresponding ClusterProfile
in `headlamp`.

`./cleanup.sh <hub-context> [<cluster>...]` uninstalls Headlamp and removes
the set, binding and selected `headlamp-rbac` works. Omitting cluster names includes
all of these works. The namespace, OIDC Secret, shared cluster-proxy installation,
ClusterProfile feature and any previously created ManagedServiceAccounts remain
in place.
