# Installation

Agent-Sandbox v2 installs from one manifest, [deploy/agent-sandbox.yaml](../deploy/agent-sandbox.yaml):

- PriorityClass `agent-sandbox-worker` for the Worker Pods. It is cluster-scoped, so applying the manifest needs cluster-admin.
- Everything in the namespace `agent-sandbox`: ServiceAccount and Role, the ConfigMap `agent-sandbox-apiserver` (configuration and credentials), the ApiServer Deployment and the Service `agent-sandbox`.

Worker Pods are not in the manifests: the WorkerScaler inside the ApiServer creates them from `workerScaler.json` in the ConfigMap.

For a production deployment, also read [production.md](production.md) (Worker size, disk, placement, TKE serverless nodes).

## Requirements

| Item | Requirement | Verified |
|---|---|---|
| Kubernetes | 1.22 or later (1.25 or later on cgroup v2 nodes) | 1.32 |
| Linux kernel on Worker nodes | 4.15 or later | 5.4 (cgroup v1), 5.15 (cgroup v2) |
| CPU architecture | x86_64 | x86_64 |
| Container runtime | containerd or CRI-O | containerd 1.6, 1.7 |
| Virtualization | None: any VM or bare-metal node, no KVM needed (gVisor systrap platform) | Cloud VMs |

Worker Pods also need:

- **No sidecar injection**: a service mesh sidecar rewrites the Pod's traffic rules and breaks sandbox networking. The Worker Pod template already sets `sidecar.istio.io/inject: "false"`.
- **Registry access**: Workers pull template images themselves at run time, so they must reach the template registry (by default `ghcr.io`).

## 1. Namespace

```shell
kubectl create namespace agent-sandbox
```

## 2. Credentials

In `deploy/agent-sandbox.yaml`, replace both `REPLACE_ME` values in the ConfigMap:

| Key | Field | Value |
|---|---|---|
| `server.json` | `internalToken` | Token between the ApiServer and the Workers: `openssl rand -hex 32` |
| `apiKeys.json` | `key` | The E2B API key your clients use, for example `openssl rand -hex 16`. `name` (1-10 chars of `[a-z0-9-]`) starts the IDs of that key's sandboxes; add one entry per user or application |

## 3. Worker size (optional)

The example pool runs 1 to 20 Workers of 8 CPU and 16Gi each (`workerScaler.json`: `minWorkers`, `maxWorkers`, `podTemplate` resources). Size Workers to fit your nodes; keep requests equal to limits. Every field is described in the [configuration reference](config/README.md).

## 4. Apply

```shell
kubectl apply -f deploy/agent-sandbox.yaml
kubectl -n agent-sandbox rollout status deploy/agent-sandbox-apiserver
# Workers appear within seconds (minWorkers):
kubectl -n agent-sandbox get pod -l agent-sandbox.github.io/role=worker
```

Check the API:

```shell
kubectl -n agent-sandbox port-forward svc/agent-sandbox 8080:80 &
curl http://localhost:8080/api/e2b/health    # 200
```

## 5. Expose

Route a host to the Service `agent-sandbox` (port 80), for example with an Ingress. Both the API (`/api/e2b/...`) and sandbox traffic (`/sandboxes/router/...`) go through it, so one path rule `/` is enough. Clients then use:

```shell
export E2B_API_URL=http://<host>/api/e2b
export E2B_DOMAIN=<host>
export E2B_API_KEY=<a key from apiKeys.json>
```

See [Usage](../README.md#usage) for the SDK setup.

## Private registries

- **Template images**: Workers read registry credentials from the Secret `agent-sandbox-registry` (type `kubernetes.io/dockerconfigjson`), if it exists:

  ```shell
  kubectl -n agent-sandbox create secret docker-registry agent-sandbox-registry \
    --docker-server=<registry> --docker-username=<user> --docker-password=<password>
  ```

- **Agent-Sandbox images** (ApiServer and Worker): pulled by the kubelet as usual. Add `imagePullSecrets` to the Deployment and to the Worker `podTemplate` in `workerScaler.json`.

## Upgrade

1. ApiServer: change the image of the Deployment, for example:

   ```shell
   kubectl -n agent-sandbox set image deploy/agent-sandbox-apiserver apiserver=ghcr.io/agent-sandbox/agent-sandbox:<version>
   ```

2. Workers: change `image` in the `podTemplate` of `workerScaler.json` (`kubectl -n agent-sandbox edit configmap agent-sandbox-apiserver`). Use a new tag (or a digest): a changed image under the same tag is not detected. With `enabled: true`, the WorkerScaler then replaces the Workers built from the older template one at a time: it starts a new Worker, cordons the old one (no new sandboxes), and removes it once its sandboxes are deleted or time out. Running sandboxes are not interrupted. To follow the progress:

   ```shell
   kubectl -n agent-sandbox get pod -L agent-sandbox.github.io/template-hash
   ```

Configuration edits (templates, keys, pools) apply the same way, without a restart, except `server.json`, which is read at startup. See the [configuration reference](config/README.md).

## Uninstall

```shell
kubectl delete namespace agent-sandbox      # everything in it, including the Workers and every sandbox on them
kubectl delete priorityclass agent-sandbox-worker
```

Deleting only `deploy/agent-sandbox.yaml` is not enough: Worker Pods are created by the WorkerScaler and have no owner reference, so they stay until the namespace is deleted.
