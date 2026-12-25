# 02 Scheduling and Leases

## 1. Principle

> **The Lease is a scheduling hint; Workerlet is the sole authority on resources. A Lease may be briefly stale; Workerlet rejection (`{"reason":"InsufficientCapacity"}`) plus retry makes the system eventually consistent.**

Consequences:
- A stale Lease costs efficiency, not correctness, so a conflicting Lease write is simply given up.
- WorkerStatus carries `bootTime` (Workerlet process start) and `observedAt` (a per-process monotonic change counter). Before writing a Worker Lease, (bootTime, observedAt) is compared and **anything older than the Lease is not written**: concurrent writers never roll capacity back, and after a Workerlet restart the counter restarts but the newer bootTime still wins.
- WorkerScaler writes the Worker Lease when it pulls Workerlet status after an interaction, and the leader also syncs every Ready Worker once per `interval`, one Worker at a time ([06 §7.1](06-workerscaler.md)), so changes no interaction reports (an image prefetch finishing) reach the Lease too. This is not a liveness heartbeat: availability is the Pod's Ready condition ([11 §4](11-sandbox-lifecycle.md)).

## 2. Worker discovery

ApiServer (and WorkerScaler, in the same process) runs informers in its namespace on:

| Object | Selector | Used for |
|---|---|---|
| Pod | `agent-sandbox.github.io/role=worker` | Pod IP, Ready, being deleted, cordon mark, Pod UID |
| Lease | `agent-sandbox.github.io/role=worker` | Capacity (WorkerStatus, written after interactions and by the periodic sync when newer) |

They are merged by name into the in-memory `Worker` view (Lease name = Pod name).

`workerShortID` is the 12-character random suffix of the Worker Pod name (WorkerScaler names Pods `<pool>-<12 random>`, see [sandbox-id](sandbox-id.md)). ApiServer keeps a `workerShortID → Worker` index for data-plane routing. If two live Pods share a shortID (very unlikely), the later one is not scheduled and a warning is logged.

### Pod conventions

| Key | Kind | Written by | Meaning |
|---|---|---|---|
| `agent-sandbox.github.io/role: worker` | label | WorkerScaler | Marks a Worker Pod |
| `agent-sandbox.github.io/pool: <name>` | label | WorkerScaler | Owning WorkerPool |
| `agent-sandbox.github.io/template-hash: <hash>` | label | WorkerScaler | Pod template version ([06 §8.1](06-workerscaler.md)) |
| `agent-sandbox.github.io/cordoned: "<time>"` | annotation | WorkerScaler | Draining; no new sandboxes |

## 3. Lease structure

```yaml
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata:
  name: <worker pod name>
  labels:
    agent-sandbox.github.io/role: worker
    agent-sandbox.github.io/pool: <pool>
  annotations:
    agent-sandbox.github.io/worker-status: '{"allocatable":{"cpuMilli":4000,"memoryMiB":21504,"sandboxes":1000},"allocated":{"cpuMilli":100,"memoryMiB":512,"sandboxes":1},"maxLimit":{"cpuMilli":4000,"memoryMiB":21504,"sandboxes":0},"images":["..."],"bootTime":"2026-12-01T04:47:24.729Z","observedAt":12}'
  ownerReferences: [{kind: Pod, name: <worker pod>, uid: <pod uid>}]   # garbage-collected with the Pod
spec:
  holderIdentity: <worker pod name>
  renewTime: <last capacity write, informational only>
```

Under 1 KB. No per-sandbox detail: each sandbox has its own record Lease (`agent-sandbox.github.io/role=sandbox`, [11 §2](11-sandbox-lifecycle.md)).

### 3.1 Availability and capacity

- **Available** is decided by the Pod: `Running` and `Ready`, has a Pod IP, not cordoned, not being deleted, and capacity known (status present). There is no Lease-renewal grace period.
- **Capacity**: after each interaction (create, delete, ...) the replica that talked to the Worker calls `scaler.ObserveWorker`; WorkerScaler pulls `GET /internal/v1/status` and
  1. keeps the status in this replica's memory, where scheduling uses it immediately if newer than the Lease (no wait for the informer);
  2. writes the Worker Lease asynchronously (only if newer).
- **New Worker / Workerlet restart**: capacity is unknown until an interaction, so WorkerScaler (leader) pulls once when a Worker becomes Ready (a restarted Workerlet goes NotReady then Ready). Each WorkerScaler pass also pulls Workers that are Ready but have no capacity (e.g. no leader existed when they became Ready). After that, the periodic sync keeps it current.
- **Dead Worker**: readiness probe fails → NotReady → no longer scheduled. If a chosen Worker cannot be reached, create retries on another Worker at once (§5.3).

ApiServer writes the Lease on the Worker's behalf because Worker Pods hold no K8s credentials (code in a sandbox can never reach cluster permissions).

## 4. Write rules

| Writer | When | How | On conflict |
|---|---|---|---|
| WorkerScaler, on the replica that interacted with the Worker | After pulling `GET /internal/v1/status` ([06 §7](06-workerscaler.md)) | Lease absent: Create (with ownerReference); present: Update the status annotation (only if newer) | Re-read and retry (up to 3 times); back off on transient errors; give up otherwise, the next pull writes again |

- Writes are coalesced per Worker: at most one in-flight write per Worker; while one runs only the latest value is kept and written afterwards.
- ApiServer never writes Worker Leases directly; it only calls `scaler.ObserveWorker(worker)`.

## 5. Scheduling algorithm

Inputs: the template spec (requests and limits, [03 §4](03-workerlet.md)) and an exclude list (Workers that already rejected this request). `allocatable` and `allocated` are counted in **requests**; `maxLimit` is the Worker Pod's limit.

### 5.1 Filter

A Worker must satisfy all of:
1. Pod `Running` and `Ready`, has a Pod IP, no `deletionTimestamp` (data-plane and by-ID requests do not require Ready: sandboxes on a briefly NotReady Worker remain reachable; an unreachable one returns 502);
2. no cordon annotation;
3. capacity known (Lease or this replica's latest pulled WorkerStatus, §3.1);
4. `free = allocatable - allocated - inflight` fits the template request (cpu, memory and sandbox count);
5. template limit ≤ `maxLimit` (cpu, memory);
6. `unschedulableReasons` in WorkerStatus is empty: otherwise its Workerlet refuses new sandboxes for now, e.g. under memory pressure ([03 §4.2](03-workerlet.md)). Neither the scheduler nor WorkerScaler looks at which reason it is;
7. not in the exclude list.

There is no template filter: any Worker can run any template (images are pulled on demand, [03 §6.1](03-workerlet.md)).

`inflight` is the capacity of create requests this replica has sent but not yet got answers for (per Worker, in memory, removed on response or failure). It keeps concurrent requests on one replica from piling onto the same Worker. Picking a Worker and recording inflight happen under one lock, so concurrent requests always see each other. Between the response and the status pull there is a short window in which another create may over-place on that Worker; Workerlet rejects what does not fit and ApiServer retries elsewhere.

### 5.2 Scoring and selection

- Default **bin-packing (`MostAllocated`)**: score = memory allocation ratio including this request; fuller Workers first, freeing whole Workers for scale-down.
- Optional **spreading (`LeastAllocated`)**.
- **Image locality first**: Workers that already cache the template image (`WorkerStatus.images`, [03 §6.1](03-workerlet.md)) always rank before those that do not; a cold pull takes seconds to minutes, far more than slightly worse packing.
- One of the top `topK` (default 3) is picked at random so replicas with the same stale view do not pile onto one Worker. If any cached Worker fits, the random choice is only among cached Workers.

### 5.3 Retry

| Workerlet result | Action |
|---|---|
| Success | Return |
| `reason=InsufficientCapacity` | Exclude the Worker, reschedule |
| Connection failed (request not sent; dial timeout 2 s) | Exclude the Worker for the rest of this create, reschedule |
| Timeout / connection broken / 5xx without reason (request may have run) | Best-effort `DELETE` of the sandboxID, exclude the Worker, reschedule |
| `reason=InvalidArgument` (e.g. image missing, no permission, bad reference) | Return 400; another Worker would not help |
| Other (internal) errors | Return the error |

- At most `maxAttempts` (default 3) attempts; each retry generates a new sandboxID (different Worker segment).
- If a round fails only for capacity, the request waits for capacity up to `createTimeout` ([05 §2.7](05-api.md)) before reporting insufficient capacity (status code in [05 §2.12](05-api.md)).
- Orphans: if the best-effort delete fails, a sandbox without a record may remain on the Workerlet (it has no timer, so it does not go away) and keeps using capacity. Reconciliation is not implemented.

## 6. Configuration

In `runtime.json` ([config reference](config/README.md)):

| Setting | Default | Notes |
|---|---|---|
| `scheduler.strategy` | `MostAllocated` | or `LeastAllocated` |
| `scheduler.topK` | 3 | |
| `scheduler.maxAttempts` | 3 | |

## 7. Scale: Workers per ApiServer

Without Worker polling, K8s API writes depend on operation rate, hardly on Worker count ([11 §6](11-sandbox-lifecycle.md)):

| Load | Cost | Notes |
|---|---|---|
| Sandbox create/delete | ~3 writes each (sandbox record, Worker Lease, Event) | 10 creates/s ≈ 30 writes/s |
| `set_timeout` etc. | 2 writes each | |
| Activity time | 1 write/min per sandbox with idleTimeout | 10,000 such sandboxes ≈ 170 writes/s; 0 by default |
| Informer memory | Workers + sandboxes | ~1–2 KB per sandbox record; 100,000 ≈ 200 MB per replica |
| Data-plane proxy | Independent of Worker count | Scale ApiServer replicas with traffic |

The limit is the total sandbox count (informer memory, etcd objects) and operation rate, not Worker count. Tens of thousands of concurrent sandboxes are fine; beyond that, moving sandbox records to a database is the planned path.
