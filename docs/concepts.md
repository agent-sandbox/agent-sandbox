# Concepts

> This page names the moving parts and how they fit together; each section links to the document with the details.

## 1. The picture

```
 E2B SDK / UI ──► ApiServer (N replicas, one is the leader) ──► Worker (Pod running Workerlet) ──► Sandbox (gVisor)
                   │  └─ WorkerScaler (inside, leader acts)       │  Worker Pods belong to a Pool
                   └──────── Kubernetes API: Pods, Leases, Events, ConfigMap
```

A **user** asks for a **sandbox**. An **ApiServer** replica picks a **Worker** with room and has its **Workerlet** start the sandbox. The **WorkerScaler** keeps each **Pool** of Workers the right size. Kubernetes holds all state; there is no database.

## 2. Glossary

| Concept | What it is |
|---|---|
| **Sandbox** | One isolated environment (a gVisor container with its own IP) that runs a user's code, started from a Template. Has an ID, a lifetime and an owner (API key). |
| **Template** | A named sandbox recipe in `templates.json`: image, CPU/memory requests and limits, disk and bandwidth caps, ready ports. The SDK picks one by `templateID`. Not to be confused with a pool's `podTemplate`. |
| **API key** | Identifies a user of the public API (`apiKeys.json`). A sandbox belongs to the key that created it; other keys cannot see it. |
| **Worker** | A Kubernetes **Pod** that runs one Workerlet and hosts many sandboxes. Bare Pod, named `<pool>-<12 random>`; the suffix is part of every sandbox ID on it. |
| **Workerlet** | The process inside a Worker: the only authority on that Worker's resources. Creates and deletes sandboxes on request, wires their network, proxies data-plane traffic. No timers, no Kubernetes access. Analogy: kubelet. |
| **Pool** (WorkerPool) | A set of Workers with the same Pod spec (`podTemplate`) and the same scaling rules (`minWorkers`, `maxWorkers`, `targetUtilization`, `scaleDownUnneededTime`), configured in `workerScaler.json`. Usually one pool. Pools only shape and size Workers: scheduling treats the Workers of all pools as one set, and creates waiting for capacity grow the first pool. |
| **ApiServer** | The Deployment (2+ replicas) that serves the E2B API, authenticates, schedules, keeps sandbox records and timeouts, proxies the data plane and serves the admin API. Analogy: kube-apiserver plus scheduler. |
| **WorkerScaler** | The component that owns the Worker lifecycle: how many Workers each Pool has, creating, draining, deleting, rolling them. Runs **inside the ApiServer process** and acts only on the leader. Analogy: Cluster Autoscaler. |
| **Leader** | The one ApiServer replica that holds the election Lease. Only it scales Workers, deletes expired sandboxes and writes Worker events. Every replica can serve requests. |
| **Lease** | A small Kubernetes object used as a record. Four kinds are used, see §4. |
| **Internal token** | The shared secret between ApiServer, Workerlets and administrators (`X-Agent-Sandbox-Token`). It is the credential of the admin API and UI. |

## 3. Who does what

| | ApiServer | WorkerScaler (in ApiServer) | Workerlet |
|---|---|---|---|
| Runs as | Deployment, N replicas | a loop in each replica | one per Worker Pod |
| Decides | which Worker gets a sandbox; when a sandbox expires | how many Workers, which to remove | whether a sandbox fits on this Worker |
| Talks to | users, Workerlets, Kubernetes | Kubernetes (Pods, Leases), Workerlets | ApiServer only |
| Leader only? | timeout scan only | acting only (every replica observes) | n/a |
| Never | stores state outside Kubernetes | places sandboxes | calls Kubernetes |

A Worker holds elevated capabilities and runs tenant code, so it gets no cluster credentials. The tenant boundary is gVisor.

## 4. State, and where it lives

| Object | Kind | Written by | Holds |
|---|---|---|---|
| Worker Pod | Pod | WorkerScaler | The Worker itself; labels `role`, `pool`, `template-hash`; annotation `cordoned` while draining |
| Worker Lease | Lease, named like the Pod | ApiServer replicas (after each interaction) | The Worker's last reported capacity (allocatable, allocated, images). A scheduling **hint**; deleted with the Pod |
| Sandbox record | Lease, named by sandbox ID | ApiServer | Owner, template, Worker, start, `endAt`, idle timeout, last activity |
| Election Lease | Lease | client-go leader election | Who leads, since when, how many changes |
| State Lease | Lease `<election>-state` | the leader | The scaler's last 100 actions and the last timeout scan ([11 §4.1](11-sandbox-lifecycle.md)) |
| Events | core/v1 Event | ApiServer, WorkerScaler | Sandbox lifecycle (E2B format) and Worker events; kept for the cluster's event TTL (1 h by default) |
| Configuration | ConfigMap `agent-sandbox-apiserver` | operators / the config API | `server`, `runtime`, `templates`, `workerScaler`, `apiKeys`; hot-reloaded |

Principle ([02](02-scheduling-lease.md)): the Lease is a hint; the Workerlet decides. A stale Lease costs efficiency, never correctness: a Workerlet that has no room answers `InsufficientCapacity` and the ApiServer tries another Worker.

## 5. How it works

### 5.1 A sandbox is created

1. A replica authenticates the key and resolves the template.
2. It picks a Worker from its in-memory view (Pods + Worker Leases), preferring ones that already cache the image, and generates the ID `<key>-<worker suffix>-<random>`.
3. It asks that Workerlet to create the sandbox. The Workerlet admits it against its own capacity, sets up the network, starts gVisor and envd, and answers.
4. The replica writes the sandbox record and returns. If the Worker was full it retries on another (up to 3 attempts); if no Worker fits it **waits** up to `createTimeout` while the WorkerScaler adds one.

Later requests carry the ID, whose Worker segment routes the data plane straight to the right Pod. See [01](01-architecture.md), [sandbox-id](sandbox-id.md).

### 5.2 A sandbox ends

By request, by `endAt` (hard timeout) or by idle timeout. The leader scans the records every minute and deletes expired ones through the Workerlet; users' requests count as activity. A sandbox that dies on its own is found when next used. If a whole Worker goes, the leader drops its sandboxes' records. See [11](11-sandbox-lifecycle.md).

### 5.3 The number of Workers changes

Every replica computes, per Pool, the capacity and utilization from the Worker view; the leader acts every `interval` and whenever capacity changes:

- **Scale up** when any of CPU, memory or sandbox count exceeds `targetUtilization`, when free capacity is below `minFree`, or when creates are waiting for room (even from zero Workers). Bounded by `maxWorkers`.
- **Scale down** when a Worker has been empty for `scaleDownUnneededTime`: **cordon** it (no new sandboxes), **drain** it (the Workerlet rejects creates and confirms zero sandboxes), then delete the Pod. A sandbox that arrives meanwhile un-cordons it. A Worker with sandboxes is never deleted.
- **Roll** when a Pool's `podTemplate` changes: Workers built from the old one are retired once empty and replaced.
- **Clean up** failed Pods. A Worker that is merely not Ready is waited for, and a Warning event carries Kubernetes' reason after 5 minutes.

See [06](06-workerscaler.md).

### 5.4 A Worker or ApiServer fails

- Workerlet restarts: its sandboxes are gone, their records are found lost on next use.
- Worker Pod deleted: the leader deletes all its sandbox records (`killed`, `worker_deleted`).
- Leader dies: another replica wins the election within seconds and continues; history and last scan are in the state Lease, and a Worker's idle time carries over because it is derived from its Lease.

## 6. Two kinds of "template"

| | Sandbox template | Pool `podTemplate` |
|---|---|---|
| Describes | what a **sandbox** runs and how big it is | the **Worker Pod** that hosts sandboxes |
| Where | `templates.json` | `workerScaler.json`, per pool |
| Chosen by | the user (`templateID`) | the operator |
| Change effect | next create | Workers roll (§5.3) |

## 7. Two APIs, two credentials

| | Public API | Admin API |
|---|---|---|
| Path | `/api/e2b/...` | `/admin/v1/...`, `/api/v1/config/...` |
| Credential | an API key (`X-API-Key`) | the internal token (`X-Agent-Sandbox-Token`) |
| Sees | own sandboxes | all sandboxes, Workers, scaler status, configuration |

The web console (`ui/`) mirrors this: an administrator view with the internal token, and (planned) a user view with the user's own key. See [05](05-api.md).
