# 11 Sandbox Lifecycle

ApiServer owns the sandbox lifecycle: records, timeouts, failure detection and events.

## 1. Responsibilities

| Component | Responsibility |
|---|---|
| ApiServer | the whole sandbox lifecycle: create, get, delete, timeout, idle-timeout (later pause/resume/snapshot); stores all sandbox records and state; records events |
| Workerlet | only two things: drive gVisor (create, delete, runtime parameters other than timeouts) and proxy traffic to sandboxes. **No timeout timers**, no unsolicited reporting. Kept simple and stable because Workers are hard to update |
| WorkerScaler | the whole Worker lifecycle ([06 §7](06-workerscaler.md)): count, creation, deletion, rolling; pulls Worker status and writes Worker Leases; detects Worker deletion (Pod gets a `deletionTimestamp`) and then calls ApiServer's `DeleteSandboxesByWorker` to drop that Worker's sandbox records; Worker events. Scaling, deletion handling and events are leader-only; status pulls and Worker Lease writes are done by whichever replica interacted with the Worker (§4) |

As in E2B, a sandbox is either `running` or `paused` (`paused` awaits checkpoint/restore; pause returns 501 for now). There is no `creating` state: a record exists only after a successful creation.

## 2. Sandbox record

One Kubernetes Lease per sandbox, in ApiServer's namespace. Every ApiServer replica caches all records with an informer.

| Item | Content |
|---|---|
| Name | sandbox ID (`<key name>-<Worker name suffix>-<random>`, [sandbox-id.md](sandbox-id.md)) |
| Labels | `agent-sandbox.github.io/role=sandbox`, `agent-sandbox.github.io/worker=<Worker name>`, `agent-sandbox.github.io/key=<key name>`. The owner (64-hex sha256) exceeds the 63-character label limit, so owner filtering is done in memory |
| Annotation `agent-sandbox.github.io/sandbox` | JSON with the fields fixed at creation: owner, template, image, size (requests/limits/disk/bandwidth), worker, metadata, envdAccessToken, startedAt, idleTimeoutSeconds, state |
| Annotation `agent-sandbox.github.io/end-at` | timeout expiry (absolute time); empty for a sandbox without timeout (§9) |
| Annotation `agent-sandbox.github.io/last-active-at` | last activity (§3.5) |
| Size | metadata limited to 64 KB in total (a Lease object may be 1.5 MB) |

- Fields that change each have their own annotation and are patched separately, so concurrent updates from several replicas do not overwrite each other.
- metadata is stored because list filtering by metadata and idle-timeout use it.
- envdAccessToken is in the record: anyone who can read Leases in this namespace can reach the sandbox's envd. This is the same trade-off as keeping API keys in a ConfigMap ([config reference](config/README.md)).
- Scale: tens of thousands of records in each replica's informer cache are fine.

## 3. Flows

### 3.1 Create

```
user → ApiServer: pick a Worker, generate the sandbox ID
     → Workerlet: create the gVisor sandbox (image, network, envd /init, ready ports)
     → success: write the sandbox Lease (state=running); refresh the Worker Lease; record a created event → respond
     → failure: return the error, write no record
     → Workerlet succeeded but the Lease write failed: delete the sandbox on Workerlet (rollback), return the error
```

Waiting for capacity and retrying on another Worker are described in [05 §2.7](05-api.md) and [02 §5.3](02-scheduling-lease.md).

### 3.2 Get

- get, connect: read the informer cache; **if absent, read the Lease by name once** (it may have just been created by another replica and not yet reached this informer, typically tens to hundreds of ms); 404 only if still absent.
- list: read the informer cache, filter by owner, metadata and state. Nothing is pulled from Workerlets.
- Data plane: routed directly by the Worker segment of the sandbox ID, independent of whether the record has synced.

### 3.3 Delete

```
user → ApiServer → Workerlet deletes the gVisor sandbox
     → delete the sandbox Lease; refresh the Worker Lease; record a killed event (kill_reason=request) → respond
```

- If Workerlet answers "not found", or the record's Worker Pod no longer exists: the record is still deleted and success returned, but the event is `lost` (`detail=not_found` / `sandbox_exited` / `worker_not_found`, §3.6). Same for timeout / idle-timeout deletions.
- If the Worker is not routable (Pod not Running or no IP): Workerlet is not called; only the record is deleted.
- If two replicas delete the same sandbox concurrently (e.g. a user delete racing an expiry), the one that actually deletes the record records the event; there is only one event.
- If Workerlet is unreachable, an error is returned and the record kept; the user can retry.
- ApiServer waits up to 20 s for Workerlet to delete the sandbox. It usually takes less than 0.1 s, but up to about 15 s when `runsc delete` hangs, for example while GiBs of file data are still being written to disk ([03 §6](03-workerlet.md)).

### 3.4 Timeout (hard timeout, as in E2B)

- `endAt` = creation time + timeout. `set_timeout`, `refresh` and `connect` with a timeout recompute it from now (E2B semantics), write it to the Lease and record an updated event (`set_timeout`).
- The leader scans the records in memory every **1 minute** and deletes those with `now ≥ endAt` as in §3.3, `kill_reason=timeout`. Deletion is at most 1 minute late (user timeouts usually start at 60 s).

### 3.5 Idle-timeout

- Source: `metadata.idleTimeout` (seconds) at creation, e.g. `Sandbox.create(template="sandbox-base", timeout=240, metadata={"idleTimeout": "600"})`. Absent or `"0"` disables it; anything that is not a non-negative integer makes creation return 400. It is returned to the user with the metadata unchanged.
- Activity: **every request for this sandbox that passes through ApiServer counts**: control plane (get, connect, set_timeout, refresh, ...) and data plane (`/sandboxes/router/...`: SDK commands, file reads/writes, port access). list does not count.
- Recording: each replica keeps the last access time in memory (only for sandboxes with idleTimeout > 0) and writes `lastActiveAt` to the Lease **every minute**, only if newer than the informer's value. No locking is needed across replicas and the time never moves backwards.
- Decision: the leader's 1-minute scan deletes sandboxes with `idleTimeout > 0` and `now − lastActiveAt ≥ idleTimeout` as in §3.3, `kill_reason=idle_timeout`. `lastActiveAt` starts at the creation time.
- Timeout and idle-timeout both apply; whichever comes first deletes the sandbox.

### 3.6 Failure detection

Rules:
1. **Record in ApiServer, sandbox gone from the Worker**: detected and handled on use. Use means any access (connect, set_timeout, refresh, metrics, logs, delete, data plane) and timeout / idle-timeout deletion.
2. **Sandbox on the Worker without a record** (orphan): not handled (§7).
3. **Worker deleted**: detected by WorkerScaler (Pod gets a `deletionTimestamp`), which calls ApiServer's `DeleteSandboxesByWorker` to delete all its records at once. There is no periodic scan for Worker existence.

| Case | Detection | Handling |
|---|---|---|
| Sandbox exits on its own (OOM, entrypoint exit), or Workerlet evicts it under memory pressure ([03 §4.2](03-workerlet.md)) | Workerlet cleans it up immediately (frees capacity) and remembers how it exited for 1 hour. On the next use Workerlet answers "not found" with the exit reason | delete the record, record killed (`kill_reason=lost`, `detail=sandbox_exited`, `exit=oom_killed`, `evicted` or `exited`; `detail=not_found` if Workerlet no longer remembers); the access returns 404, e.g. "exited on its own (oom_killed)" |
| Workerlet restarts (container restart; all its sandboxes are lost) | WorkerScaler sees the Pod's `restartCount` increase | only `worker.lifecycle.restarted` is recorded. **Records are not deleted**: lost sandboxes are found on use per rule 1 (`detail=not_found`), at the latest at timeout / idle-timeout deletion |
| The record's Worker Pod no longer exists (e.g. deleted while all ApiServer replicas were down) | Worker not found on use | delete the record, record killed (`lost`, `detail=worker_not_found`); the access returns 404 |
| Worker Pod deleted (scale-down, roll, manual delete, eviction, including eviction about 5 minutes after a node becomes unreachable) | WorkerScaler (leader) sees the Pod's `deletionTimestamp` (or the delete event); a new leader checks all Workers once | ApiServer `DeleteSandboxesByWorker(worker, "worker_deleted")`: delete all records, each with killed (`kill_reason=worker_deleted`); WorkerScaler records `worker.sandboxes.evicted` (if there were sandboxes). Failures are retried by the leader in the next pass. When the Pod object disappears, `worker.lifecycle.deleted` is recorded |

- During the Pod's termination grace period its sandboxes still run although their records are gone; they end with the Pod. Normal scale-down and rolls only delete empty Workers.
- Accessing a lost sandbox returns 404; the user creates a new one.
- All failure cases side by side, with causes and prevention: [08](08-failure-modes.md).

## 4. Workers

- **Capacity**: Workers are maintained by WorkerScaler ([06 §7](06-workerscaler.md)). Whichever ApiServer replica interacts with a Worker (create, delete, ...) then calls `scaler.ObserveWorker(worker)`; that replica's WorkerScaler pulls the Worker's status and anomalies and updates the Lease (**all replicas write**, so each scheduling view updates immediately). Workerlet's create/delete responses carry no capacity. The status's `ObservedAt` is a counter that increases monotonically in Workerlet; **a status older than the Lease's is not written**, so concurrent replicas never overwrite new data with old.
- **New Worker, Workerlet restart**: after a restart the Pod goes NotReady then Ready; WorkerScaler (leader) pulls once when the Worker becomes Ready. Sandboxes lost in the restart are handled by §3.6.
- **Periodic sync, no liveness heartbeat**: the leader also syncs every Ready Worker once per `interval`, one at a time, so the Lease follows changes no interaction reports (image prefetch, eviction) ([06 §7.1](06-workerscaler.md)). Availability is the Pod's Ready condition, never the sync's result.
- **Worker Lease is deleted with the Pod**: its ownerReference points to the Worker Pod, so Kubernetes garbage-collects it.
- Scale-down idleness uses the sandbox count in the Lease. A sandbox that exited on its own and is never accessed keeps its Worker from counting as idle until its timeout.

### 4.1 Leader state

What only the leader produces is kept in the annotations of a second Lease, `<leaderLeaseName>-state` (default `agent-sandbox-apiserver-leader-state`), not on the election Lease, which client-go reads and writes every 2 s. It survives a leader change and every replica can read it (the admin API, [05 §5.1](05-api.md)):

| Annotation | Content | Written |
|---|---|---|
| `agent-sandbox.github.io/scaler-actions` | WorkerScaler's last 100 actions, JSON | by the leader at the end of each pass that acted, merged into what is there (a former leader's), so a handover never drops history |
| `agent-sandbox.github.io/lifecycle-scan` | The last timeout scan ([§3.4](#34-timeout-hard-timeout-as-in-e2b)): time, duration, sandboxes checked, deleted, failed | by the leader after a scan that deleted or failed something, else at most every 30 s |

Writes are optimistic (resourceVersion): a concurrent write is read again and merged. A failed write is logged and retried after the next pass. Who leads, since when and how often it changed is the election Lease itself (`holderIdentity`, `acquireTime`, `leaseTransitions`).

## 5. Events

Stored as Kubernetes Events; retention is the cluster's (`--event-ttl`, default 1 hour).

| Event field | Content |
|---|---|
| reason | event type, e.g. `sandbox.lifecycle.killed` |
| involvedObject | the sandbox Lease or Worker Pod (a reference, not an owner; the event survives the object) |
| labels | `agent-sandbox.github.io/sandbox`, `agent-sandbox.github.io/worker`, `agent-sandbox.github.io/key`, `agent-sandbox.github.io/event-type`, for `kubectl get events -l ...` |
| message | the JSON below |

The message follows the structure of E2B lifecycle events (docs.e2b.dev/sandbox/lifecycle-events-api):

```json
{
  "version": "v1",
  "id": "<uuid>",
  "type": "sandbox.lifecycle.killed",
  "timestamp": "2026-12-01T10:00:00Z",
  "sandboxId": "e2e-iebc9fge6513-0mq4hapntzp0",
  "sandboxTemplateId": "base",
  "sandboxTeamId": "default",
  "eventData": {
    "kill_reason": "idle_timeout",
    "took_ms": 85,
    "source": {"client_ip": "10.0.0.10", "user_agent": "e2b-python-sdk/2.21.1", "request_id": "..."},
    "worker": "default-iebc9fge6513"
  }
}
```

| type | Trigger | eventData |
|---|---|---|
| `sandbox.lifecycle.created` | successful creation | took_ms, source, worker |
| `sandbox.lifecycle.updated` | set_timeout / refresh / connect with a timeout | `set_timeout` (new expiry, RFC3339), source |
| `sandbox.lifecycle.killed` | deletion | `kill_reason`: `request` (SDK delete), `timeout`, `idle_timeout`, `worker_deleted` (its Worker was deleted, detected by WorkerScaler), `lost` (found missing on use; with `detail`: `not_found`, `sandbox_exited` (with `exit`), `worker_not_found`); took_ms, source (for `request`), worker |
| `sandbox.lifecycle.paused` / `resumed` | once checkpoint/restore is supported | — |
| `worker.scaler.cordon` / `uncordon` / `retire` / `cleanup`, and `worker.scaler.<action>` with `error` for a failed action | WorkerScaler's other actions, and failures ([06 §7.5](06-workerscaler.md)) | pool, reason, error |
| `worker.lifecycle.created` / `deleted` / `restarted` | WorkerScaler created it, Pod deleted, Workerlet restarted | reason (scale-up reason, scale-down, unexpected), worker, number of affected sandboxes |
| `worker.sandboxes.evicted` | the Worker Pod is being deleted and WorkerScaler had ApiServer delete its sandbox records (only if there were any) | `reason` (`worker_deleted`), `sandboxes` (records deleted), `deletion_requested_at` (the Pod's deletionTimestamp) |

- `sandboxTeamId` is always `default` (there are no teams).
- E2B's `execution` and `sandbox_metadata` are omitted: events record actions, not logs.
- Message length: events are written as legacy core/v1 Events (no `eventTime`/`reportingController`), so the 1 KB note limit of new-style Events does not apply; the longest observed message is 461 bytes.
- The E2B events API (`GET /api/e2b/events/sandboxes` and `/events/sandboxes/{id}`) reads these Events, so its range is limited by the cluster's event retention.

## 6. Kubernetes API writes

| Operation | Writes |
|---|---|
| Create | sandbox Lease, Worker Lease, Event: 3 |
| Delete (including timeout, idle, lost) | same 3 |
| set_timeout etc. | sandbox Lease, Event: 2 |
| Activity | 1 per minute per sandbox with idleTimeout (e.g. 10,000 such sandboxes: about 170/s); none by default |

ApiServer RBAC therefore includes leases create/delete/patch and events create.

## 7. Known limitations

- **Orphan sandboxes**: if ApiServer crashes after Workerlet created a sandbox but before the record is written, or the rollback delete fails, the sandbox has no record, is never deleted and holds capacity. A future reconciliation will address this.
- **Sandbox exited on its own**: not noticed until accessed; the record and its capacity stay until the timeout deletion.
- **All ApiServer replicas down**: timeout and idle-timeout are not enforced (Workerlet has no timers); the first scan after recovery catches up.
- **Informer lag**: get/connect fall back to a direct read by name; list may miss a sandbox for a few hundred ms after creation.

## 9. Timeout limits and retries

**Limits**: timeout and idle-timeout must not exceed `maxTimeoutSeconds` (default 3600, i.e. 1 hour). Larger values **return 400** (the message states the limit); they are never silently clamped. This applies to the timeout of create, set_timeout, refresh and connect, and to `metadata.idleTimeout` at creation.

**Sandboxes without timeout**: a negative timeout at creation means the sandbox never expires, but `metadata.idleTimeout` > 0 is then required, so an unused sandbox is still deleted. Its `end-at` annotation is empty; the timeout scan skips it and only the idle check applies. set_timeout, refresh and connect cannot make a sandbox timeout-free; set_timeout and refresh can give it an expiry. This prepares for pause: such sandboxes will be paused when idle and resumed on access, suiting long-running services such as websites. `autoPause` and `lifecycle` parameters are currently ignored (no pause; expiry deletes).

**Absent vs 0**: duration fields are parsed as pointers to distinguish "absent" from "0". Absent: create and refresh use `defaultTimeoutSeconds` (300); connect leaves the expiry unchanged; set_timeout returns 400 (required). 0: 400. Negative: means "no timeout" only at creation (above); 400 elsewhere. `metadata.idleTimeout` differs: absent or `"0"` both disable idle-timeout.

**Retries**: so that network blips or transient API failures neither surface as user errors nor lose a write.

| Call | Retry |
|---|---|
| ApiServer, WorkerScaler → Kubernetes API: sandbox record create, read, endAt update, activity write, delete; event writes; Worker Pod create, delete, cordon annotation | transient errors (timeout, 429, 5xx, connection reset or refused) are retried with backoff, 3 attempts in total (200 ms, 400 ms, with jitter), within the caller's deadline (`pkg/kuberetry`). All idempotent: AlreadyExists on a retried create counts as success (sandbox IDs and Pod names are random); NotFound on delete counts as success |
| WorkerScaler → Kubernetes API: Worker Lease write | as above; on a conflict (another replica just wrote) re-read the Lease and write again only if still newer |
| ApiServer, WorkerScaler → Workerlet: all calls except create (get, list, delete, status, info, metrics, logs, images, drain) | on a network error, one retry after 200 ms (all idempotent), within the caller's deadline |
| ApiServer → Workerlet: create | retried once as above only if the connection was never established (request certainly not sent); if the request was sent but the outcome is unknown, the same Worker is not retried: best-effort delete, then another Worker ([02 §5.3](02-scheduling-lease.md)) |
| Data-plane proxy | no retry (streams cannot be replayed) |
| timeout / idle deletion | failures are retried in the next scan (1 minute later) |
| informers, leader election, ConfigMap watch | client-go's own reconnect |
