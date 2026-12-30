# Production deployment

What to decide and check before running Agent-Sandbox in production, on top of the steps in [install.md](install.md). The `deploy/` manifests are a working example with small Workers; production mostly changes the Worker pool in `workerScaler.json`, the Workerlet settings, and placement.

## 1. Worker size

Workerlet derives a Worker's capacity from its own Pod resources ([03 §4](03-workerlet.md)):

```
allocatable = requests − reserved      (reserved: 1 CPU, 4GiB by default)
maxLimit    = limits − reserved        (no single sandbox may have a larger limit)
```

For example, a 16c/128Gi Worker gives 15 CPU and 124GiB to sandboxes.

- **Set requests equal to limits** (Guaranteed QoS). With requests below limits, the node may evict the whole Worker, and every sandbox on it, when it runs short of memory.
- **Bigger Workers** mean fewer image pulls and less per-Worker overhead, but a lost Worker loses more sandboxes, and each new Worker takes longer to find room on a node. Every Worker needs at least 4c/8Gi with the default reserve.
- `WORKERLET_MAX_SANDBOXES` (default 1000) caps sandboxes per Worker and sizes the sandbox IP pool. It rarely binds before CPU or memory does.
- Sandbox limits may be overcommitted (they do not add up); requests may not. Memory overcommit is the risk: if sandboxes together exceed the Worker's limit, the kernel kills sandbox processes, never the Worker ([03 §4](03-workerlet.md)).

## 2. Disk

A Worker has **no ephemeral-storage limit**: everything below lives on the disk under its emptyDir (`/var/lib/agent-sandbox`), which on an ordinary node is the node's disk, shared with other Pods:

| Use | Bounded by | Default |
|---|---|---|
| Template image cache (unpacked) | env `WORKERLET_IMAGE_CACHE_MAX_GIB` | 200GiB |
| Each sandbox's writable layer | the template's `limits.ephemeralStorage` | 5Gi per sandbox |
| Each sandbox's output log | `SANDBOX_LOG_MAX_MIB` | 4MiB per sandbox |

Size it as:

```
disk  ≥  WORKERLET_IMAGE_CACHE_MAX_GIB  +  (sandboxes per Worker × typical writable-layer use)  +  headroom
```

- **Set `WORKERLET_IMAGE_CACHE_MAX_GIB` below the disk you actually have.** The default of 200 assumes a large node disk. If the cache cap is above the free disk, the cache never evicts before the disk fills; then creates and writes inside sandboxes fail with ENOSPC, and on an ordinary node the kubelet may evict the Worker for disk pressure.
- The cache must hold all template images at once: listed templates are prefetched to every Worker and are never evicted. When the cache is full, new images are skipped and the Worker reports an `image_cache_full` anomaly ([06 §7.3](06-workerscaler.md)).
- Size writable layers for realistic use, not for the worst case (every sandbox filling its 5Gi), but lower `limits.ephemeralStorage` on templates where users write little.
- Check usage with `df -h /var/lib/agent-sandbox` in a Worker ([10 §6](10-operations.md)).

### Setting Workerlet options

Workerlet settings are environment variables of the `workerlet` container in the pool's `podTemplate` ([config/env.md](config/env.md#workerlet-agent-sandbox-worker)); unlisted ones keep their defaults. For example, to cap the image cache:

```json
"env": [{"name": "WORKERLET_IMAGE_CACHE_MAX_GIB", "value": "40"}]
```

Workerlet reads them once at startup. They are part of the `podTemplate`, so a change triggers a template rollover of the pool's Workers ([06 §8](06-workerscaler.md)).

## 3. Placement and scale-up

- Put Workers on nodes with kernel ≥ 4.15 ([07](07-compatibility.md)) using `nodeSelector` / `tolerations` / affinity in the pool's `podTemplate`. A dedicated, tainted node pool keeps sandbox load away from other workloads.
- **Scale-up speed is node provisioning speed.** A burst that outruns it fills the existing Workers, and the excess creates get 503 ([06 §6](06-workerscaler.md)). Keep headroom with `minWorkers`, `minFree`, or a lower `targetUtilization`, and have clients back off and retry on 503.
- `createTimeout` (deploy example: 160s) covers waiting for a new Worker. It must stay below the read timeout of your gateway or Ingress, or clients see a gateway error instead of a 503.
- Keep the PriorityClass and the `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` annotation from the example ([03 §2](03-workerlet.md)). A Worker that disappears takes all its sandboxes with it (there is no checkpoint/restore). Retire Workers through the WorkerScaler (cordon, then delete once empty, [10 §10](10-operations.md)), not with `kubectl drain`.

## 4. TKE serverless nodes (eklet)

Workers run on Tencent Kubernetes Engine serverless nodes (virtual nodes, "eklet") without changes to Agent-Sandbox. Measured in one cluster: a new Worker was Ready in about 40s (the virtual node takes 30–40s to create), against about 130s when a new ordinary node had to be added. That makes eklet a good fit for bursty load.

Pin Workers to eklet in the pool's `podTemplate`:

```json
"nodeSelector": {"node.kubernetes.io/instance-type": "eklet"},
"tolerations": [{"key": "eks.tke.cloud.tencent.com/eklet", "operator": "Exists", "effect": "NoSchedule"}]
```

What is different there:

| Topic | On eklet | What to do |
|---|---|---|
| **Disk** | A Pod gets a **20GiB** disk by default; there is no shared node disk. Image cache and writable layers both live on it | Enlarge it with the Pod annotation `eks.tke.cloud.tencent.com/root-cbs-size: "<GiB>"` in the `podTemplate` metadata (100 verified), and set `WORKERLET_IMAGE_CACHE_MAX_GIB` well below it (§2). Check with `df -h /var/lib/agent-sandbox` in a Worker |
| **Size and billing** | Each Worker gets a virtual node sized to its requests; 16c/128Gi verified | Keep requests = limits; size to a spec eklet offers |
| **DNS** | A Service ClusterIP (kube-dns) is translated only for connections the Pod itself opens, not for traffic the Pod forwards | Nothing: sandboxes resolve through Workerlet's DNS relay, which queries from the Pod ([04 §5](04-network.md)). Keep `NET_BIND_SERVICE` in the capabilities (the relay binds port 53) |
| **Anti-spoofing** | The kernel lacks `nft_fib`; Workerlet falls back automatically (`antiSpoofFib: false` in the startup log) | Nothing: sources are still restricted to the sandbox subnet, so a sandbox can only spoof another sandbox's address on the same Worker ([04 §3](04-network.md)) |
| **FUSE (s3fs etc.)** | `/dev/fuse` works | Needs `SANDBOX_SYS_ADMIN=true` ([config/env.md](config/env.md)), off by default |

Verified there: kernel 5.4 (TencentOS), cgroup v1, gVisor release-20261123.0, templates with Python, Node and Chromium, s3fs mounts to COS (read-write and read-only).

## 5. Network

- `SANDBOX_SUBNET` (default `10.250.0.0/16`) is used only inside each Worker Pod. It must not contain the Pod's DNS servers or its own addresses; Workerlet checks this at startup.
- By default sandboxes may reach only the public internet. Private ranges, link-local (cloud metadata) and the node are denied ([04 §3](04-network.md)). Add to `SANDBOX_DENIED_CIDRS` anything else public that sandboxes must not reach, notably **the Kubernetes API endpoint if it has a public address**.
- If all sandboxes on a Worker need a private service, review [private TCP destinations](04-network.md#private-tcp-destinations) before setting `SANDBOX_ALLOWED_PRIVATE_TCP`. An approved IP and port can serve multiple tenants or hostnames. Keep service authentication in place.
- Egress leaves with the Worker Pod's IP, and further on with whatever NAT your VPC applies. Allow-lists on remote services see that address, not a per-sandbox one.
- One host on your gateway carries both the API and sandbox traffic ([install.md §5](install.md)). Sandbox traffic includes long-lived streams (command output, WebSockets): make sure the gateway's idle and read timeouts allow them.

## 6. Images

- Use a registry close to the cluster. Workers pull template images themselves, and a cold pull from a slow remote registry can take minutes ([03 §6.1](03-workerlet.md)). Prefetching hides this for listed templates, but only once a Worker has finished pulling them.
- Publish every change under a **new tag or a digest**, for the Worker image and for template images alike. A rebuilt image under an existing tag is not detected for the Worker image, and for templates is not seen by a Worker that already knows the tag (a tag names one image).
- Private registries: see [install.md](install.md#private-registries).

## 7. ApiServer

- Run 2 replicas (the example does). One is elected leader and runs the WorkerScaler; both serve the API.
- `server.json` is read only at startup: restart the ApiServer after changing it. Changing `internalToken` also requires replacing the Workers. Every other key applies within seconds ([config/README.md](config/README.md)).

## 8. Security

- Replace both `REPLACE_ME` credentials ([install.md §2](install.md)); give each user or application its own API key.
- Worker Pods hold no cluster credentials. The tenant boundary is gVisor: treat a Worker and its sandboxes as one trust domain ([01](01-architecture.md)).
- Leave `SANDBOX_SYS_ADMIN` off unless users need to mount filesystems.
- DNS queries are not filtered and egress is controlled by IP only; domain allow-lists are not supported yet ([04 §8](04-network.md)).

## 9. Before going live

1. Run the acceptance steps of [07 §7](07-compatibility.md) on the node type you will use.
2. Create each production template once and check it works (image pull, startup, ready ports).
3. Check one Worker's startup log line `sandbox network ready` (DNS upstreams, anti-spoofing variant) and `df -h /var/lib/agent-sandbox`.
4. Load-test the burst you expect, and confirm the 503 rate and scale-up time are acceptable.
5. Set up watching of Warning events and Worker anomalies ([10 §1](10-operations.md)).
