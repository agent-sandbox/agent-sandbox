# 08 Failure Modes

What happens when something fails: what is lost, who finds out and when, what happens to the sandbox records, which events are recorded, and what the user sees. The mechanisms are described in the linked documents; this page puts the cases side by side.

## 1. Summary

| Case | Lost | Found by | Sandbox records | Events | User sees |
|---|---|---|---|---|---|
| Sandbox memory limit reached (§2.1) | one guest process, or the whole sandbox | one process: nobody; whole sandbox: Workerlet within 1 s, ApiServer on next use | one process: kept; whole sandbox: deleted on next use, or at timeout | one process: none; whole sandbox: `worker.anomaly` (`sandbox_oom_killed`), `killed` (`lost`, `exit=oom_killed`) | one process: `SIGKILL` (exit code -1 in the SDK, 137 `Killed` in a shell, 502 on its port); whole sandbox: 404 `exited on its own (oom_killed)` |
| Worker short of memory (§2.5) | the sandbox furthest above its memory request | Workerlet within 1 s, ApiServer on next use | deleted on next use, or at timeout | `worker.anomaly` (`sandbox_evicted`); `killed` (`lost`, `exit=evicted`) | 404 `was evicted: ...`; new sandboxes go to other Workers |
| Sandbox exits on its own (§2.2) | the sandbox | Workerlet within 1 s, ApiServer on next use | deleted on next use, or at timeout | `worker.anomaly` (`sandbox_exited`); `killed` (`lost`, `exit=exited`) | 404 `exited on its own (exited)` |
| Sandbox disk limit reached (§2.3) | nothing | the program in the sandbox | kept | none | `No space left on device` |
| Workerlet restarts, including its own OOM (§3.1) | every sandbox on the Worker | WorkerScaler (`restartCount`), ApiServer on next use | deleted on next use, or at timeout | `worker.lifecycle.restarted`; `killed` (`lost`, `not_found`) | 404 `not found` |
| Worker Pod deleted or evicted, node failure (§3.2) | every sandbox on the Worker | WorkerScaler, at once | all deleted at once | `killed` (`worker_deleted`) for each; `worker.sandboxes.evicted` | 404 `not found` |
| Worker not Ready (§3.3) | nothing | Kubernetes readiness probe | kept | Warning event with the Kubernetes reason, after 5 minutes | new sandboxes go to other Workers |
| Template image cache full or prefetch failed (§3.4) | nothing | Workerlet | kept | `worker.anomaly` (`image_cache_full`, `image_prefetch_failed`) | the first create of that template pulls the image |
| Teardown incomplete (§3.5) | nothing | Workerlet | already deleted | `worker.anomaly` (`teardown_incomplete`) | nothing |
| One ApiServer replica stops (§4.1) | its in-flight requests | Kubernetes | kept | none | other replicas serve |
| All ApiServer replicas stop (§4.2) | nothing; sandboxes keep running | operator | kept; timeouts wait | none | API and data plane unavailable |
| Create finds no capacity (§5) | nothing | ApiServer | none written | none | 503 after `createTimeout` |

## 2. Sandbox

### 2.1 Memory limit reached (OOM)

Each sandbox has its own memory cgroup limited to the template's memory limit, and may not use swap ([03 §7](03-workerlet.md)). All sandboxes together are capped at the Worker Pod limit minus the Workerlet reserve ([03 §4](03-workerlet.md)). When either limit is reached, the kernel OOM-kills a process of a sandbox. Workerlet tries to prevent the second case by evicting a sandbox first (§2.5). Workerlet and the other sandboxes keep running.

On the host a sandbox is one sentry process plus one stub process per guest process. The kernel picks one of them ([03 §7](03-workerlet.md)):

- **A stub**: one guest process ends with `SIGKILL`. The sandbox keeps running. Workerlet does not see an exit, so there is no event and nothing in the API; only `oom_kill` in the sandbox cgroup goes up ([10 §9](10-operations.md)). The user sees a killed process: `commands.run` fails with exit code -1, a shell prints `Killed` and exit status 137, and a server that was killed answers 502 `sandbox port unreachable` on its port. Nothing in the sandbox says it was an OOM: `dmesg` is gVisor's and does not show host OOM kills.
- **The sentry, or the stub of the sandbox's init process**: the whole sandbox exits.

Which one is picked is not predictable, so clients must handle both: the same test has ended only the allocating process and, on another node, the whole sandbox.

When the whole sandbox exits:

1. Workerlet notices within about 1 second, reads the OOM-kill count of the sandbox cgroup, cleans up and releases the capacity. It remembers `exit=oom_killed` for 1 hour ([03 §8](03-workerlet.md)). The exit counts as `oom_killed` when the count is above 0, so a sandbox that lost a process to OOM earlier and later exits for another reason is also reported as `oom_killed`.
2. Workerlet records the anomaly `sandbox_oom_killed`. WorkerScaler pulls it after the next interaction with that Worker, or at the leader's periodic sync, and records a Warning event `worker.anomaly` on the Worker Pod ([06 §7.3](06-workerscaler.md)).
3. On the next use of the sandbox (connect, set_timeout, refresh, logs, metrics, data plane, delete), the Workerlet answers "not found" with the exit reason. ApiServer deletes the record, records `sandbox.lifecycle.killed` with `kill_reason=lost`, `detail=sandbox_exited`, `exit=oom_killed`, and answers 404 `sandbox <id> exited on its own (oom_killed)` ([11 §3.6](11-sandbox-lifecycle.md)).
4. Without any use, the record stays until its timeout or idle timeout deletes it. The event then is the same `lost` event. Until then the sandbox is still listed and counts toward the Worker's sandbox count for scale-down.

After 1 hour the Workerlet no longer remembers the exit; the event says `detail=not_found` and the 404 says `not found`.

To keep a sandbox alive under memory pressure: keep the init process small and give the template a larger memory limit.

### 2.2 Sandbox exits on its own

The sandbox's init process ends (the entrypoint exits or crashes). Handling is the same as §2.1 with `exit=exited` and the anomaly `sandbox_exited`. The last 20 lines of the sandbox output are in the Workerlet log `sandbox exited on its own` (`lastOutput`).

A sandbox that exits during create fails that create; ApiServer writes no record and records no anomaly.

### 2.3 Disk limit reached

The writable layer of a sandbox is a file on the node disk with the size of the template's `limits.ephemeralStorage` (default 5Gi, [03 §6](03-workerlet.md)). When it is full, writes fail with `No space left on device`. The sandbox keeps running. Raise the limit in the template.

### 2.4 CPU limit reached

CPU is throttled to the template's limit. The sandbox is slower and keeps running. `throttled` in the sandbox's `cpu.stat` goes up ([10 §9](10-operations.md)).

### 2.5 Worker short of memory (eviction)

The sandboxes of a Worker together have almost used up their memory: less than 5% is available by default. Workerlet removes the sandbox that is furthest above its memory request, and refuses new sandboxes until 10% is available ([03 §4.2](03-workerlet.md)). The evicted sandbox may be below its own memory limit.

1. Workerlet logs `memory pressure: evicting sandbox`, remembers `exit=evicted` for 1 hour and records the anomaly `sandbox_evicted` with the memory use and request.
2. On the next use, the record is deleted as in §2.1, with `exit=evicted`, and the answer is 404 `sandbox <id> was evicted: its Worker was short of memory and it used more than its memory request`.
3. Creates go to other Workers. WorkerScaler counts the Worker as full and adds one if needed.

To avoid it, raise the template's memory request to what its sandboxes really use.

## 3. Worker

### 3.1 Workerlet restarts

All sandbox state lives in Workerlet memory. When the Workerlet container restarts, all runsc processes end with it and the Worker is empty. Workerlet cleans up what is left (runsc state, cgroups, network, directories) at startup ([03 §3](03-workerlet.md)).

Causes, and how each is prevented ([03 §3.2](03-workerlet.md)):

| Cause | Prevention |
|---|---|
| Workerlet is OOM-killed | Workerlet has a memory reserve (default 4Gi) that sandboxes cannot use. The Go heap has a soft limit of 75% of the reserve. Workerlet has `oom_score_adj` -997 and sandbox processes -500, so an OOM inside the Pod kills sandbox processes first |
| Probe failure | no livenessProbe; a failing readinessProbe only stops new sandboxes |
| Panic in a background task | recovered and logged; the process continues |

After a restart:

1. The Pod goes NotReady and then Ready (about 1 second after Workerlet listens). WorkerScaler (leader) pulls the Worker's status when it becomes Ready, so the capacity is correct at once.
2. WorkerScaler sees `restartCount` go up and records `worker.lifecycle.restarted`.
3. Sandbox records are kept. Each one is found missing on its next use: 404 `not found`, and `killed` with `kill_reason=lost`, `detail=not_found`. The exit reason is lost with the restart. Records that are never used are deleted at their timeout or idle timeout.

### 3.2 Worker Pod deleted or evicted

Causes: a manual `kubectl delete`, `kubectl drain`, kubelet eviction under node memory or disk pressure, a node that is unreachable for about 5 minutes, or the node's kernel OOM killer. Scale-down and template rollover delete only empty Workers ([06](06-workerscaler.md)).

Prevention ([03 §2](03-workerlet.md)):

- Set the Worker Pod memory request equal to the limit (Guaranteed QoS). Kubelet evicts Guaranteed Pods last.
- The PriorityClass `agent-sandbox-worker` makes the Worker the last to be evicted under node pressure.
- The annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` keeps the cluster autoscaler from removing the node.
- Sandbox processes have `oom_score_adj` -500, so the node's OOM killer picks processes of other Pods first.
- Templates with memory request equal to limit do not overcommit the Worker.

Handling ([06 §7.6](06-workerscaler.md), [11 §3.6](11-sandbox-lifecycle.md)):

1. All sandboxes on the Worker are lost. There is no checkpoint or restore.
2. WorkerScaler (leader) sees the Pod's `deletionTimestamp`. A Pod evicted by kubelet ends in phase `Failed`; WorkerScaler deletes it in its next pass (`cleanup`), which sets the `deletionTimestamp`.
3. ApiServer deletes every sandbox record of the Worker at once and records `killed` with `kill_reason=worker_deleted` for each. WorkerScaler records `worker.sandboxes.evicted`, and `worker.lifecycle.deleted` when the Pod object is gone.
4. WorkerScaler creates new Workers when free capacity is below the target ([06 §5](06-workerscaler.md)).
5. A Worker deleted while every ApiServer replica was down is found on use: 404 and `killed` with `kill_reason=lost`, `detail=worker_not_found`.

Users get 404 on the next request and create a new sandbox.

### 3.3 Worker not Ready

A Worker that fails its readiness probe takes no new sandboxes. Its sandboxes keep running and stay reachable through the data plane ([02 §3.1](02-scheduling-lease.md)). A create that picked it and cannot reach it retries on another Worker. WorkerScaler records a Warning event with the Kubernetes reason after 5 minutes not Ready ([06 §7.5](06-workerscaler.md)).

### 3.4 Template image cache full or prefetch failed

- **Cache full**: the template image cache is capped by `WORKERLET_IMAGE_CACHE_MAX_GIB` (default 200). Listed images that do not fit are `skipped` and recorded once as `image_cache_full`. A create that needs a skipped image pulls it on demand.
- **Prefetch failed**: recorded once as `image_prefetch_failed`; retried with back-off up to every 5 minutes. A create that needs the image pulls it on demand; a missing image or missing access fails the create with 400.

See [03 §6.1](03-workerlet.md).

### 3.5 Teardown incomplete

A delete that leaves something behind (runsc state, network, directory) still releases the capacity. Workerlet logs `sandbox removed, teardown incomplete` and records `teardown_incomplete`. The leftovers are removed at the next Workerlet restart ([03 §8](03-workerlet.md)).

## 4. Control plane

### 4.1 One ApiServer replica stops

The other replicas serve all requests; any replica serves any sandbox. A stopping replica fails `/readyz` and finishes its in-flight requests within the termination grace period (180 s in `deploy/agent-sandbox.yaml`). When the replica stops abruptly:

- In-flight requests fail; clients retry.
- A create that the Workerlet completed but whose record was not written leaves an orphan sandbox (§6).
- If it was the leader, another replica takes over within about 15 seconds (the leader Lease duration). The new leader checks all Workers once for deletions, resends the template image list, and continues the timeout scan. Timeout deletions are late by that much.

### 4.2 All ApiServer replicas stop

Sandboxes keep running on their Workers. The API and the data plane are unavailable, because both go through ApiServer. No timeout or idle timeout is enforced and no Worker is created or deleted. When a replica starts, it reads all records from Kubernetes, becomes leader, deletes the sandboxes whose timeout has passed, and handles Workers deleted in the meantime (§3.2, step 5).

### 4.3 Kubernetes API errors

ApiServer and WorkerScaler retry transient errors (timeout, 429, 5xx, connection errors) 3 times with back-off ([11 §9](11-sandbox-lifecycle.md)). After that, the request fails:

- create: the sandbox is deleted on the Workerlet and the create fails;
- delete: the sandbox is deleted on the Workerlet; the record is deleted at the next delete or timeout;
- events: the event is dropped and logged.

## 5. Create failures

| Case | Result ([02 §5.3](02-scheduling-lease.md), [05 §2.7](05-api.md)) |
|---|---|
| No Worker has capacity | the create waits up to `createTimeout` (default 120 s) while WorkerScaler adds Workers; then 503 |
| The template fits on no Worker, even an empty one | 503 at once |
| The chosen Worker has no capacity or cannot be reached | retried on another Worker, up to `maxAttempts` (default 3) |
| Image missing, no access, or bad reference | 400 |
| The sandbox does not start, or envd or a ready port does not come up | the create fails with the last lines of the sandbox output |
| The client disconnects while waiting | nothing is created |

## 6. Not handled

- **Swap on nodes without swap accounting**: when the kernel does not account swap, Workerlet cannot forbid it. On such a node with swap enabled, a sandbox over its memory limit is swapped out instead of OOM-killed: it slows down, and the swapped memory is outside every limit. Workerlet logs a warning at startup ([03 §7](03-workerlet.md)).
- **Orphan sandboxes**: a sandbox that exists on a Workerlet without a record (ApiServer stopped between create and record, or a rollback delete failed). It keeps running and uses capacity until the Workerlet restarts ([11 §7](11-sandbox-lifecycle.md)).
- **Exited sandboxes that nobody uses**: the record stays until its timeout and keeps its Worker from counting as idle for scale-down.
