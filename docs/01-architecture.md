# 01 Architecture

> Inspired by [Agent Substrate](https://github.com/agent-substrate/substrate). Built on a gVisor proof of concept first validated on a managed Kubernetes cluster and on [Agent-Sandbox v1](https://github.com/agent-sandbox/agent-sandbox). It runs on Linux kernel 4.15 or later with cgroup v1 or v2.

## 1. Overview

```
                     E2B SDK (patched: path routing)
                        │  control plane /api/e2b/...     data plane /sandboxes/router/{id}/{port}/...
                        ▼
              ┌──────────────────────────┐   watch Pod/Lease    ┌─────────────────┐
              │ ApiServer (N replicas)   │ ───────────────────► │ K8s API (etcd)  │
              │  - E2B API / auth        │ ◄─────────────────── │  Pod / Lease    │
              │  - scheduling + retry    │  write Lease         └─────────────────┘
              │  - sandbox records(Lease)│
              │  - data-plane proxy      │  WorkerScaler runs in the same process
              │  - leader: timeout/idle  │  (acts on the leader only) and creates /
              │  - WorkerScaler          │  deletes Worker Pods via the K8s API
              └────────────┬─────────────┘
                           │ internal HTTP (internal token header)
         ┌─────────────────┼──────────────────┐
         ▼                 ▼                  ▼
  ┌─────────────┐   ┌─────────────┐    ┌─────────────┐
  │ Worker Pod  │   │ Worker Pod  │    │ Worker Pod  │   Worker = a Pod running Workerlet
  │ Workerlet   │   │ Workerlet   │    │ ...         │   (unprivileged, 10 caps, no SA token)
  │ ┌──┐┌──┐┌──┐│   │ ┌──┐┌──┐    │    │             │
  │ │gV││gV││gV││   │ │gV││gV│    │    │             │   gV = gVisor sandbox
  │ └──┘└──┘└──┘│   │ └──┘└──┘    │    │             │   in each: tini → entrypoint.sh → envd :49983 (v1 templates)
  └─────────────┘   └─────────────┘    └─────────────┘
```

## 2. Components

| Component | Responsibilities | K8s API access | Analogy |
|---|---|---|---|
| **ApiServer** | E2B-compatible API and auth; schedules and creates sandboxes with retry; **sandbox lifecycle**: one record (Lease) per sandbox, timeout and idle-timeout (leader scans every minute), detecting lost sandboxes, K8s events ([11](11-sandbox-lifecycle.md)); calls `scaler.ObserveWorker` after each Worker interaction; data-plane reverse proxy | Yes: watches Pods/Leases, writes Leases and Events, leader election | kube-apiserver + scheduler |
| **Workerlet** | Sole authority on Worker resources (admission); creates and deletes gVisor sandboxes (runsc) as ApiServer instructs, **with no timers**; sandbox networking (one IP per sandbox + deny list) and inbound data-plane proxy; sandbox output | **No** (no ServiceAccount token) | kubelet |
| **WorkerScaler** | Keeps the Worker Pod count of each WorkerPool: scale up on utilization, scale down idle Workers, clean up failed Pods. **Runs inside the ApiServer process** (package `pkg/workerscaler`), reuses its Worker view and leader election, acts only on the leader | Through ApiServer's ServiceAccount: reads Leases, creates/deletes/patches Pods | Cluster Autoscaler |

Workerlet never talks to the K8s API or to ApiServer. A Worker Pod holds `SYS_ADMIN`/`NET_ADMIN` and runs multi-tenant code, so it gets no cluster credentials, minimising the blast radius if compromised. As in Agent Substrate's threat model, a Worker and its sandboxes share one trust domain; the tenant boundary is gVisor, not the Worker.

## 3. Deployment

| Object | Form | Notes |
|---|---|---|
| ApiServer (incl. WorkerScaler) | Deployment (≥ 2 replicas) + Service + Ingress | ServiceAccount: pods get/list/watch/create/delete/patch (writes are for WorkerScaler); full access to leases; events create/list; configmaps get/list/watch (hot reload) |
| Worker | **Bare Pods** created by WorkerScaler | Not a Deployment: scale-down must choose exactly which (empty) Pod to delete (§7) |
| Configuration | One ConfigMap with five JSON keys: `server.json`, `runtime.json`, `templates.json`, `workerScaler.json` (incl. WorkerPools), `apiKeys.json` (plain text; [config reference](config/README.md)) | Registry credentials stay in a `kubernetes.io/dockerconfigjson` Secret (required by K8s) |
| Network policy | No NetworkPolicy is shipped; Workerlet port 9090 is protected only by the internal token. For defence in depth, add a NetworkPolicy so Worker Pods accept ingress only from ApiServer | CNI plugins and existing policies vary, so this is left to the operator |

All components live in one namespace (default `agent-sandbox`).

## 4. Key flows

### 4.1 Create a sandbox

```
SDK ─POST /api/e2b/sandboxes─► ApiServer (any replica)
  1. Auth (X-API-Key) → apiKeyHash (owner)
  2. Resolve template → cpu/memory spec
  3. Schedule: pick a Worker from the in-memory Worker view (Pod + Lease + local in-flight reservations)  [02]
  4. sandboxID = <key name>-<Worker name suffix>-<rand>                                                   [sandbox-id]
  5. POST Workerlet /internal/v1/sandboxes
       Workerlet: admission (reserve) → network → bundle → runsc create/start → wait for envd → envd /init → reply
       (afterwards scaler.ObserveWorker: WorkerScaler pulls the Worker's status and anomalies in the
        background and updates the Worker view and Lease, only if newer; 06 §7)
  6a. Success: write the sandbox record (Lease named after the sandboxID), emit the created event, return 201.
      If writing the record fails, delete the sandbox on the Workerlet (rollback).
  6b. reason=InsufficientCapacity: exclude that Worker, back to 3, at most 3 attempts.
  6c. Other errors: best-effort DELETE once (avoid orphans), return the error.
```

See [02](02-scheduling-lease.md) and [sandbox-id](sandbox-id.md).

### 4.2 Data plane (SDK → envd / user ports)

```
SDK ─/sandboxes/router/{id}/{port}/rest─► ApiServer
  1. Parse workerShortID from the id → Worker Pod IP (Pod informer, no lookup table)
  2. Reverse proxy to http://<podIP>:9090/proxy/{id}/{port}/rest (streaming, supports Upgrade)
Workerlet
  3. Connect to the sandbox's IP:{port} and forward                                   [04]
envd validates X-Access-Token itself (delivered via /init at create time).
```

Network details: [04](04-network.md).

### 4.3 Delete, timeout, idle reclaim

Details in [11](11-sandbox-lifecycle.md):

- User delete: ApiServer → Workerlet `DELETE` → delete record → `killed` event (`kill_reason=request`; if Workerlet answers "not found", `lost`, [11 §3.3](11-sandbox-lifecycle.md)).
- Timeout: `endAt` in the record, changed by `set_timeout`/`refresh`/`connect` (E2B semantics); the leader scans every minute and deletes expired sandboxes as above (`kill_reason=timeout`).
- Idle timeout: `metadata.idleTimeout` (seconds; default 0 = off). Every request for the sandbox through ApiServer (control and data plane) counts as activity; each replica writes the last-access time once a minute (only if newer); the leader deletes idle sandboxes when scanning (`kill_reason=idle_timeout`).
- Workerlet has no timers: sandboxes that expire while every ApiServer is down are deleted by the first scan after recovery.

### 4.4 Worker capacity and sandbox records

- **No liveness heartbeat.** ApiServer handles interactions; WorkerScaler handles Workers (same process, separate responsibilities, [06 §7](06-workerscaler.md)). After each interaction (create, delete) the replica calls `scaler.ObserveWorker(worker)`; WorkerScaler pulls that Worker's status and anomalies, writes the Worker Lease (ordered by boot time + change counter; older data is not written) and records anomalies as K8s Warning events. It also pulls once when a Worker becomes Ready (including after a Workerlet restart), and the leader syncs every Ready Worker once per `interval`, one at a time, for changes no interaction reports (image prefetch). Availability remains the Pod's Ready condition.
- Worker availability is the Pod's Ready condition.
- Sandbox get/connect read the record by name (strongly consistent); list reads each replica's informer cache (changes from other replicas visible within ~1 s).

### 4.5 Worker failure

All failure cases: [08](08-failure-modes.md).

- Worker Pod deleted: all its sandboxes are lost (no checkpoint/restore). When WorkerScaler (leader) sees `deletionTimestamp` on the Pod, it has ApiServer delete their records, each with a `killed` event (`kill_reason=worker_deleted`), and records `worker.sandboxes.evicted` ([06 §7.6](06-workerscaler.md)). The Worker Lease is garbage-collected with the Pod.
- Workerlet process restart: restarting the container kills all its runsc processes, i.e. the Worker is emptied. Only `worker.lifecycle.restarted` is recorded; sandbox records are handled as "found lost on use" ([11 §3.6](11-sandbox-lifecycle.md)).
- Sandbox exits on its own (OOM, init exit): found on use (Workerlet answers "not found"), then the record is deleted (`detail=sandbox_exited` or `not_found`); if nobody accesses it, at the latest when timeout / idle-timeout deletes it. Orphan reconciliation is not implemented.

## 5. Technology choices

| Item | Choice | Reason |
|---|---|---|
| Go | 1.27 (`toolchain go1.27.4`) | |
| client-go | v0.37.x | Uses only core/v1 Pod, coordination/v1 Lease and leaderelection, all GA in K8s 1.22 |
| Logging | `log/slog` (JSON) | Few dependencies |
| Internal communication | HTTP/JSON + internal token header (`X-Agent-Sandbox-Token`) | Simple, debuggable with curl; the data plane is an HTTP proxy anyway |
| Linux networking | `vishvananda/netlink`, `vishvananda/netns`, `google/nftables` | Same as Agent Substrate; no forking of `ip`/`nft` |
| gVisor | `release-20261123.0` (latest release that runs on kernel 5.4) | Newer releases carry many checkpoint/restore fixes. **Not 20261123.1**: its file bind mounts fail on kernel 5.4 (ENOSYS). Since 20261019.0, restore needs kernel ≥ 5.6, so future pause/resume only works on such nodes ([07 §3.1](07-compatibility.md)) |
| envd | 0.2.10 | |

## 6. Milestones

| Milestone | Scope | Acceptance |
|---|---|---|
| M1 single Worker (done) | Workerlet create/delete/proxy (runsc + network + envd) | `test/m1/verify.py` passes inside a Worker Pod |
| M2 control plane (done) | ApiServer: E2B API, scheduling, Leases, cache, data-plane proxy, leader election | Patched E2B Python SDK passes `test/e2e` |
| M3 elasticity (done) | WorkerScaler: scale up on target utilization, idle reclaim, status API | Scale-down never deletes a Worker that has sandboxes |

M1 acceptance checks (`test/m1/verify.py`):

1. Create; envd reachable through the Workerlet proxy; envd access token enforced.
2. Files are per sandbox; commands run as `user` with the env vars given at create.
3. Limits: guest memory / CPU follow the spec; the host cgroup exists.
4. Egress: public internet and DNS work. Private ranges are blocked by default ([optional TCP exceptions](04-network.md#private-tcp-destinations)). Cloud metadata, Pod-local addresses and other sandboxes remain blocked.
5. Delete leaves nothing behind (netns, veth, cgroup, state directory).
6. Density: the remaining IDs are created concurrently.

Not yet implemented: egress allowlist, DNS policy, cgroup v2 `memory.high`, pause/resume (checkpoint/restore), host-based routing, database storage for sandbox records.

## 7. Design decisions

1. Workers are **bare Pods** managed by WorkerScaler, not a Deployment/ReplicaSet: scale-down must delete **the specific empty Worker**, or sandboxes are lost. Deployment/ReplicaSet cannot target a Pod (`controller.kubernetes.io/pod-deletion-cost` is only a preference and races with new placements), StatefulSet deletes from the highest ordinal, and OpenKruise CloneSet (`podsToDelete`) requires a third-party controller. WorkerScaler cordons a Worker first and deletes it only once confirmed empty; it also replaces lost Workers and cleans up Failed Pods (without ApiServer no sandbox can be created anyway).
2. Sandbox records are kept by ApiServer (one Lease per sandbox); Worker capacity is written after interactions and by the leader's sequential periodic sync ([11](11-sandbox-lifecycle.md)).
3. Timeout and idle-timeout are enforced by ApiServer (leader); Workerlet keeps no timers.
4. A template is any OCI image; Workerlet **pulls, unpacks and caches it on first use** ([03 §6.1](03-workerlet.md)). The Worker image contains no templates and pulls nothing at startup.
5. Inside a sandbox the v1 template layout is kept: tini is PID 1 and `entrypoint.sh` starts envd; v1 template images work as is.
6. Workerlet reports insufficient capacity as HTTP 503 + `{"reason":"InsufficientCapacity"}`; ApiServer **decides whether to retry by `reason` only**, never by status code.
7. Go module path: `github.com/agent-sandbox/agent-sandbox`.

## 8. Known limitations

- envd runs with `-isnotfc` (v1 `entrypoint.sh` `ENVD_EXTRA_ARGS`); an idle sandbox uses about 0.35% of a core.
- `RLIMIT_AS` breaks programs that reserve large virtual address ranges (Node.js, Chrome, Go), so it is not set; templates cannot set it ([03 §6](03-workerlet.md)).
- Sandboxes resolve through Workerlet's DNS relay, which asks the Pod's nameservers; queries are not filtered (DNS tunnelling is possible).
- The external status code for insufficient capacity follows the E2B SDK error mapping ([05 §2.12](05-api.md)).

## 9. Code layout

```
cmd/
  agent-sandbox/  workerlet/    agent-sandbox = ApiServer + WorkerScaler (one process)
pkg/
  workerapi/         internal API types, error reasons, K8s label/annotation conventions (shared)
  sandboxid/         sandboxID generation and parsing
  workerclient/      ApiServer → Workerlet client
  e2b/               subset of E2B API types
  config/            ApiServer (incl. workerScaler) and Workerlet configuration (env) and defaults
  leader/            Lease-based leader election
  apiserver/         E2B handlers, auth, sandbox records, lifecycle (timeout/idle/lost), events, data-plane proxy
    registry/        Worker view merged from Pod + Lease informers (reused by WorkerScaler)
    scheduler/       scheduling algorithm (pure functions + in-flight reservations)
  workerlet/         sandbox lifecycle, envd init, internal API and proxy
    admission/       resource admission ledger (authoritative)
    runtime/         runsc implementation + fake (develop the control plane without gVisor)
    network/         sandbox networking + dev implementation
  workerscaler/      scaling control loop, Worker status pulls and Worker Leases; runs in the ApiServer process
deploy/              RBAC, Deployment, ConfigMap (incl. WorkerPool and Worker Pod template)
build/               control-plane image, Worker image
```

Local development: `make test` (the Makefile runs tests for the host platform even if the global `GOOS/GOARCH` targets linux/amd64). Workerlet can run on macOS with `runtime: fake` + `network: dev` to debug the control plane.

## 10. Requirements and compatibility

See [07](07-compatibility.md): kernel ≥ 4.15, Kubernetes ≥ 1.22 (≥ 1.25 for cgroup v2 nodes), automatic cgroup v1/v2 detection, prerequisites, verified environments and features, and how to validate a new environment.
