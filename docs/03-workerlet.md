# 03 Workerlet

Workerlet runs inside each Worker Pod and is the sole authority for that Worker's resources. Its design is inspired by the gVisor worker of [Agent Substrate](https://github.com/agent-substrate/substrate) (`cmd/ateworker-gvisor`).

## 1. Worker image layout

The Worker image contains only Workerlet and gVisor (about 131MB) and **no templates**: a template is any OCI image, pulled and cached by Workerlet at runtime (§6.1).

| Path | Content |
|---|---|
| `/usr/local/bin/workerlet` | Workerlet |
| `/opt/gvisor/` | gVisor release (runsc must sit next to its helpers); `runsc` is symlinked to `/usr/local/bin/runsc` |
| `/var/lib/agent-sandbox/` | emptyDir (disk): per-sandbox overlay and bundle; `images/` holds pulled, unpacked template images (§6.1) |
| `/run/agent-sandbox/` | runsc root, netns mount points, resolv.conf, etc. |

## 2. Pod spec essentials

Same as Substrate's gVisor worker:

- Unprivileged, `drop: ALL`, add `SYS_ADMIN NET_ADMIN NET_RAW SETUID SETGID SETFCAP DAC_OVERRIDE FOWNER CHOWN IPC_LOCK NET_BIND_SERVICE`.
- `seccompProfile: Unconfined`, `appArmorProfile: Unconfined` (annotations on K8s < 1.30).
- `automountServiceAccountToken: false`, `enableServiceLinks: false`.
- `priorityClassName: agent-sandbox-worker`: a dedicated cluster-scoped PriorityClass (in `deploy/agent-sandbox.yaml`, applied by a cluster admin), value 1000000, **`preemptionPolicy: Never`**:
  - queued ahead of ordinary Pods (priority 0) and evicted after them under node pressure; not preempted by lower-priority Pods;
  - **never preempts anyone**: when nodes are full it waits (or the cluster autoscaler adds a node). In a shared cluster preemption would evict other teams' Pods. Allow preemption only on a dedicated, tainted node pool. The field is immutable: change it by deleting and re-creating the PriorityClass;
  - far below `system-cluster-critical` (2 billion). `system-node-critical` is not used because it would preempt CoreDNS, CSI and similar components.
- Annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`: the cluster autoscaler must not evict a Worker when scaling nodes down, or all its sandboxes are lost. Workers are retired by WorkerScaler, which drains and then deletes them ([06](06-workerscaler.md)).
- Priority does not protect against `kubectl drain` or node failure; WorkerScaler replaces the Worker and the affected sandboxes are lost (there is no checkpoint/restore).
- cpu and memory `resources.requests` and `resources.limits` are required; Workerlet derives capacity from them (§4). **Recommended: request = limit** (Guaranteed QoS), so the Worker is evicted last and is least likely to be OOM-killed.
- **No ephemeral-storage request or limit**: the image cache and sandbox writable layers use node disk directly, so the Worker is never evicted for exceeding a Pod disk limit. Disk is bounded by the image cache cap `WORKERLET_IMAGE_CACHE_MAX_GIB` (default 200, §6.1) and the per-sandbox writable-layer cap (template `limits.ephemeralStorage`, default 5Gi, §6). Node disk is shared by all Pods; if it fills up, the node enters disk pressure and the Worker using the most disk is evicted first.
- Environment (Downward API): `POD_NAME`, `POD_UID`, `POD_IP`, `HOST_IP` (added to the sandbox egress deny list, [04 §3](04-network.md)), `CPU_REQUEST`, `CPU_LIMIT`, `MEMORY_REQUEST`, `MEMORY_LIMIT`.

## 3. Startup

1. Host checks: runsc runs, cgroup version (`cmd/workerlet` `prepareHost`).
2. cgroup preparation (`pkg/workerlet/cgroup`), **v1 / v2 auto-detected** (hybrid mounts are treated as v1):
   - v1: each read-only controller mount is remounted `remount,bind,rw`, keeping nosuid/nodev/noexec. No cgroup namespace is needed: inside the container the root of each controller mount is the Pod's own cgroup.
   - v2: requires a private cgroupns (`/proc/self/cgroup` is `0::/`, the containerd/CRI-O default on v2), otherwise startup fails so the node's root cgroup is never touched; remount rw; move all Pod processes into a `workerlet/` leaf; enable all available controllers in `cgroup.subtree_control`, where `cpu` and `memory` must succeed (as Substrate's `cgroup.Delegate`). After a Workerlet restart it is already in `workerlet/`, so `0::/workerlet` is also accepted. `kubectl exec` keeps working (processes land in `workerlet/`).
   - In both modes a sandbox's cgroup is `sbx-<id>` under the Pod cgroup, created and removed by runsc. See §3.1.
3. Clean leftovers: `runsc delete -force` every container; remove stale `sbx-*` cgroup leaves (runsc joins an existing cgroup as-is, which would leave a new sandbox without a memory limit; same as Substrate's `removeStaleSandboxLeaf`); network leftovers ([04 §2](04-network.md)); `/var/lib/agent-sandbox/sandboxes/*`. Sandboxes keep running if Workerlet is `kill -9`ed; all are cleaned up on restart.
4. Install the nftables tables ([04 §3](04-network.md)), compute allocatable, start the HTTP server (:9090).

Workerlet does not persist sandbox state: a container restart kills all runsc processes, so after a restart the Worker is always empty.

### 3.1 cgroup preparation

**runsc writes each sandbox's limits; Workerlet only prepares the tree** (plus a total cap on the parent `sandboxes/`, §4). From the OCI spec's `cgroupsPath: /sandboxes/sbx-<id>` and `linux.resources`, runsc creates the cgroup, writes CPU and memory limits, places the sentry and gofer in it, and removes it on delete. runsc normally runs on the host and assumes a writable, delegatable cgroup tree; in an unprivileged K8s container neither holds, hence the preparation.

**Making it writable.** The cgroup filesystem is not read-only; the container's mount of it at `/sys/fs/cgroup` carries `ro`. Workerlet remounts that mount point dropping only `ro` and keeping its other flags (`remountRW` in `prepare_linux.go`), equivalent to `mount -o remount,bind,rw /sys/fs/cgroup/memory`. This needs `SYS_ADMIN` and Unconfined seccomp and AppArmor (the defaults forbid `mount`). Only this container's mount view changes.

**Why it is safe.** The container's `/sys/fs/cgroup` is rooted at its own cgroup:
- v1: each controller mount's root in mountinfo is the container's path (e.g. `/kubepods/burstable/pod<uid>/<container-id>`).
- v2: the cgroup namespace relocates `/` to the container's cgroup (`/proc/self/cgroup` shows `0::/` or `0::/workerlet`); without a private cgroupns Workerlet refuses to start.

The Pod limit is set by kubelet one level higher (`pod<uid>/`), outside the container's view, and a child cgroup cannot exceed its parent. Sandbox code sees only gVisor's emulated `/sys/fs/cgroup`.

**How runsc gets it.** runsc is a child of Workerlet in the same container and mount view, so `cgroupsPath` resolves relative to that root:

```
kubepods/burstable/pod<uid>/          <- kubelet sets the Pod limit (not visible in the container)
└── <container-id>/                   <- the container's /sys/fs/cgroup starts here
    ├── workerlet/                    <- v2 only: tini, Workerlet, kubectl exec
    └── sandboxes/                    <- created by Workerlet; total cap = Pod limit − reserved (§4)
        ├── sbx-<id1>/  cpu.max, memory.max  <- created and written by runsc
        └── sbx-<id2>/
```

**Why v2 moves processes.** v2's "no internal processes" rule: a cgroup that delegates controllers to children cannot hold processes itself. Writing `+cpu` to `cgroup.subtree_control` while tini and Workerlet sit in the root returns EBUSY. So Workerlet creates `workerlet/`, moves every root process into it (retrying because processes may fork meanwhile; ESRCH is ignored), then enables controllers. v1 has no such rule and each controller is a separate mount.

**Why not in the Dockerfile or an initContainer.** These steps change runtime state (the mount created by the container runtime, running processes, cgroup paths containing the Pod UID) and depend on the node's cgroup version. An initContainer has its own mount view and cgroup, and the main container's processes do not exist yet. So it is the first step of Workerlet startup (Go rather than a shell entrypoint: hybrid detection, cgroupns check, flag preservation, migration races, re-entrancy on restart, unit tests).

Inspecting this state in a Pod: [10 §3](10-operations.md).

### 3.2 Robustness

All sandbox records live only in Workerlet memory; if the Workerlet container restarts, every sandbox on the Worker is lost. So Workerlet must not crash or be restarted:

| Risk | Measure |
|---|---|
| Probe failure restarts the container | **No livenessProbe.** startupProbe and readinessProbe both on `/healthz`. startupProbe: every 1s, up to 120 times (2 minutes); Workerlet listens about 0.2s after start, so it is Ready about 1s after listening; still unhealthy after 2 minutes restarts the container. Then readinessProbe (timeout 5s, period 10s, 3 failures). Readiness failure only stops new sandboxes; existing ones keep running and stay reachable (the data plane does not require Ready, [02 §5.1](02-scheduling-lease.md)) |
| Sandboxes starve Workerlet | Reserve 1 CPU / 4Gi, enforced at runtime: the sandbox parent cgroup is capped at Pod limit − reserved (§4) |
| OOM inside the Pod hits Workerlet | Guaranteed QoS; Workerlet `oom_score_adj` -997; sandbox processes (runsc-sandbox, runsc-gofer) get -500 via OCI `process.oomScoreAdj`, so the kernel kills a sandbox first. -500 is still below other Burstable Pods, so node-level OOM still prefers other Pods |
| Go heap runaway | `debug.SetMemoryLimit` = 75% of reserved memory (default 3GiB) |
| Background goroutine panic | Exit watcher, image pulls, log rotation and image GC are wrapped in recover (`pkg/safe`): the panic is logged with stack and the process continues. A panicking pull still ends that pull so waiting creates get an error; a periodic task skips one round |
| Panic during create | Turned into an ordinary create failure with normal rollback (capacity, network, image); no admission leak |
| runsc hangs at startup | `runsc --version` and `runsc list` time out after 30s, `runsc delete` after 10s |
| Images or logs fill the disk | Image cache cap 200GiB, sandbox writable layer default 5Gi, sandbox output at most 2 × 4MiB each (§6, §9) |

Workerlet exits normally only when its Pod is deleted (WorkerScaler deletes only empty Workers).

## 4. Resource admission (authoritative)

Same rules as the K8s scheduler placing containers on a node: the Worker Pod is the "node", sandboxes are "containers".

- **Requests add up**: sum of sandbox requests ≤ Worker Pod request − reserved.
- **Limits do not add up**: limits may be overcommitted, but a single sandbox's limit may not exceed Worker Pod limit − reserved.

```
allocatable = {cpu: CPU_REQUEST − reserved.cpu, mem: MEMORY_REQUEST − reserved.mem, sandboxes: WORKERLET_MAX_SANDBOXES}
maxLimit    = {cpu: CPU_LIMIT − reserved.cpu,   mem: MEMORY_LIMIT − reserved.mem}
admit iff     sandbox.limits ≤ maxLimit
          and allocated + {sandbox.requests (memory + SANDBOX_OVERHEAD_MIB), 1} ≤ allocatable
```

Example, Worker Pod 3c/6c (request/limit), reserved taken as 0 for simplicity:
- sandbox 0.2c/1c: 3 ÷ 0.2 = 15 fit (limits total 15c, overcommitted). With the default 1c reserve: (3 − 1) ÷ 0.2 = 10.
- sandbox 4c/6c: request 4c > 3c, rejected.
- sandbox 0.2c/8c: limit 8c > 6c, rejected.

Memory works the same way.

| Env | Default | Notes |
|---|---|---|
| `CPU_REQUEST`, `CPU_LIMIT`, `MEMORY_REQUEST`, `MEMORY_LIMIT` | required | the Pod's own resources, from the Downward API |
| `WORKERLET_RESERVED_CPU_MILLI` | 1000 | for Workerlet itself (including the runsc create/start/delete CLI calls it runs and image unpacking). Subtracted from both request (admission) and limit (runtime cap) |
| `WORKERLET_RESERVED_MEMORY_MIB` | 4096 | as above. Workerlet uses about 12MiB resident; each runsc CLI call about 10MiB, adding up under concurrent creates; page cache from image unpacking is charged here too. Generous because an unstable Workerlet loses the whole Worker's sandboxes |
| `SANDBOX_OVERHEAD_MIB` | 0 | per-sandbox memory used **outside** its own cgroup, added to the request. Sentry and gofer are inside the sandbox cgroup and already bounded by its limit |
| `WORKERLET_MAX_SANDBOXES` | 1000 | sandboxes per Worker; also the IP pool size |

Worker Pod request and limit must both exceed the reserve, and request must not exceed limit, or Workerlet fails to start. With the default reserve, size Workers at least 4c/8Gi; e.g. the deploy default 8c/16Gi gives 7c/12Gi allocatable.

**The reserve is enforced at runtime, not just in accounting.** Because limits are overcommitted, admission alone cannot stop sandboxes from using the whole Pod and starving Workerlet. All sandbox cgroups live under one parent `sandboxes/`, capped at startup:

```
<Pod container cgroup>/
├── workerlet/      v2 only: tini, Workerlet, runsc CLI calls, kubectl exec
└── sandboxes/      cpu = CPU_LIMIT − reserved.cpu, memory = MEMORY_LIMIT − reserved.mem
    ├── sbx-<id1>/  the sandbox's own limit
    └── sbx-<id2>/
```

- Sandboxes together use at most `limit − reserved`; the rest is always left for Workerlet.
- Memory overrun causes OOM only inside `sandboxes/`, killing sandbox processes.
- On v1 a `sandboxes/` is created per controller; cpuset must copy `cpuset.cpus`/`cpuset.mems` from the parent or the new cgroup cannot hold processes.
- Example: Pod limit 2c/4Gi gives `sandboxes/` 1.75 CPU / 3840MiB on both v1 and v2 (`LimitSandboxes` in `pkg/workerlet/cgroup`).

Exit detection does not keep a `runsc wait` process per sandbox (§8): at about 10MiB each, charged to Workerlet, 1000 sandboxes would need 10GiB.

Sandbox cgroup settings match kubelet (§6):
- CPU quota from the limit, weight from the request (shares = request × 1024 / 1000; runsc converts to `cpu.weight` on v2);
- memory max from the limit; the memory request is used only for admission.

**Overcommit risk (same as K8s Burstable Pods):**
- **CPU** is compressible: overcommit only slows everyone down; request-based weights guarantee each sandbox its request share.
- **Memory** is not:
  - if sandboxes together exceed the Pod memory limit, the kernel OOM-kills a sandbox's process inside the Pod cgroup (§7); the Worker is unaffected;
  - if Pod usage exceeds the Pod request while the node is short of memory, kubelet may evict the whole Worker Pod and all its sandboxes.

  To avoid the second case, set the Worker Pod memory request = limit, or template memory request = limit (no overcommit).

- Admission is check-then-deduct under one lock; failure returns `InsufficientCapacity`.
- Released on create failure, sandbox exit and delete.
- Every change increments `observedAt`, a monotonic counter: sandbox admission and release, and any change of the status's image part (cache usage, cached or skipped images). With `bootTime` it orders statuses, so a newer one replaces the Worker Lease ([02](02-scheduling-lease.md)).

### 4.1 Why capacity counts requests

A Worker holds many sandboxes, and most of them are idle most of the time. Counting requests lets each template choose its own overcommit: the default `base` template requests 250m CPU with a 1 CPU limit, so four fit in 1 CPU of allocatable capacity (if memory allows). The scheduler sees this overcommit, because `allocated` is in requests, and the rule is the one users know from K8s.

Agent Substrate counts limits instead (its gVisor worker, as of November 2026):

| | Agent Substrate | Agent-Sandbox |
|---|---|---|
| Worker capacity | Pod **limit** − reserved | Pod **request** − reserved |
| Counted per sandbox | its limit | its request |
| Where CPU is overcommitted | on the node: Worker Pod request < limit | inside the Worker: sandbox request < limit |
| Overcommit ratio set by | the pool, one ratio for all its actors | each template |
| Visible to its scheduler | no | yes |
| A template author sets | limits | requests and limits |
| Reserved by default | 64Mi memory | 1 CPU / 4Gi |

Example: a Substrate Worker Pod with a 250m CPU request and a 1 CPU limit reports 1 CPU of capacity. Four such Pods take 1 CPU of the node's requests and may use up to 4 CPUs. When the node is busy, each may get only about 250m, while Substrate still counts 1 CPU for each.

Trade-offs:
- Counting limits is simpler for template authors (one number), and sandboxes in one Worker do not overcommit each other. It suits small Workers that hold one or a few sandboxes.
- Counting requests asks template authors for two numbers. In return, one large Worker can hold many mostly idle sandboxes, with the overcommit chosen per template.

With Worker Pod request = limit (recommended, §2), CPU is overcommitted in one place only, inside the Worker. Setting the Worker's CPU request below its limit does not add room for sandboxes here: it lowers `allocatable`.

### 4.2 Memory pressure and eviction

Memory limits may overcommit, so sandboxes can together reach the cap of `sandboxes/`. The kernel then OOM-kills in any of them, also in one within its request: guest memory lives in gVisor's memory file and is in no process's resident memory, so the kernel cannot tell which sandbox uses the most. `oom_score_adj` does not help on every kernel (`vm.oom_kill_largest_task=1` ignores it). So Workerlet acts before the kernel, as the kubelet does with Pods.

Every second it reads the memory of `sandboxes/`, without the page cache of files, which the kernel can reclaim (`pkg/workerlet/eviction.go`):

| Available memory | What happens |
|---|---|
| below the threshold: `WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT` (default 5) of the cap | memory pressure starts. New sandboxes are refused with `InsufficientCapacity`. The running sandbox that is furthest above its memory request is evicted, one per check, until the threshold is met |
| between the threshold and twice the threshold | pressure continues if it was on; nothing is evicted |
| twice the threshold or more | pressure ends |

- **Memory request is what a sandbox can count on; the limit is what it may use while the Worker has memory to spare.** A sandbox within its request is never evicted. If none is above its request, nothing is evicted.
- The whole sandbox is removed, not one process: the cgroup gives the memory of a sandbox, and gVisor hides which guest process holds it.
- `MemoryPressure` in `unschedulableReasons` of WorkerStatus tells the control plane. The Worker stays `ready` and is not cordoned ([06 §3.2](06-workerscaler.md)). The scheduler skips the Worker ([02 §5.1](02-scheduling-lease.md)) and WorkerScaler counts it as full, so the pool grows ([06 §3.2](06-workerscaler.md)).
- What the user sees: [08 §2.5](08-failure-modes.md).

**Why every second.** The kubelet checks every 10 s, but it has the kernel's OOM killer as a usable fallback; here the kernel picks the wrong sandbox. The interval and the threshold together set how fast memory may grow before a check comes too late. On a Worker with 100 GiB for sandboxes the default 5% is 5 GiB: at 10 s, 0.5 GiB/s from all sandboxes together would use it up, which a single sandbox can reach; at 1 s it takes 5 GiB/s. The cost is small: a check reads two cgroup files of `sandboxes/` (about 15 µs measured on an idle Worker), and the sandboxes one by one only below the threshold. On a small Worker the threshold is small too: raise the percentage there.

Limits of this mechanism: a sandbox that uses up the remaining memory within one second still reaches the cap, and the kernel OOM-kills as before. For sandboxes that must never be killed for others, set memory request = limit in **every** template that runs on the Worker.

CPU has no such state: a busy CPU slows sandboxes down and recovers by itself.

## 5. Create flow

```
1. Validate: sandboxID's Worker segment == this Worker; ID not in use; Worker not draining
2. Admission (failure -> 503 InsufficientCapacity)
3. Image: acquire and pin (§6.1; image missing / no access / bad reference -> 400 InvalidArgument, otherwise 500)
4. Network: allocate IP, create netns and veth, configure addresses and routes, write resolv.conf/hosts   [04]
5. Directories /var/lib/agent-sandbox/sandboxes/<id>/{bundle,overlay}; write the OCI bundle (§6)
6. runsc create (stdout/stderr to the output file, -pid-file) -> runsc start (10s timeout each); start exit watcher
7. Wait for envd: poll <sandbox IP>:49983/health (timeout 10s)
8. POST envd /init {envVars, accessToken} (also sends the X-Access-Token header for envd 0.2.10)
9. Wait for the template's readyPorts ([config reference](config/README.md))
10. State running (no timeout timer: timeouts are enforced by the ApiServer, 11 §3.4)
11. Return {sandbox, status}
On any failure: roll back in reverse (runsc delete -force, remove network, remove directories) and release admission and image
```

If the sandbox is deleted, or exits by itself (e.g. the entrypoint exits immediately), during creation, the pending waits (image, envd, ports) are cancelled at once and create returns `sandbox was deleted while being created` or `sandbox exited while being created` instead of timing out.

`runsc create` and `runsc start` are not interrupted when the request ends or the sandbox is deleted: a runsc killed halfway can leave the sentry and gofer running with no state for `runsc delete` to find them. Workerlet lets the running call finish (well under a second as a rule), then deletes the sandbox. A delete that arrives during creation waits for this, and the capacity is released only afterwards. So a create either ends with a running, admitted sandbox, or with nothing left and its capacity released.

Each create (success or failure) logs one Info line with per-step durations:

```json
{"msg":"sandbox created","sandboxID":"...","template":"base","ip":"10.250.0.2","link":"asb0",
 "step":"done","totalMs":4167,"imageMs":3972,"imagePulled":true,"digest":"sha256:ab25...",
 "networkMs":1,"runtimeMs":84,"envdMs":108,"portsMs":0}
```

On failure the same fields are logged and `step` names the failing step. Typical: with the image cached, runsc create+start about 84ms and envd ready about 108ms.

`envdAccessToken` is generated by the ApiServer (32 random bytes) and sent with the create request; Workerlet stores it and returns it in list/get.

See [05](05-api.md) and [11](11-sandbox-lifecycle.md) for the referenced API and lifecycle sections.

## 6. OCI bundle and runsc flags

| Item | Value |
|---|---|
| `root` | `path=/var/lib/agent-sandbox/images/<digest>/rootfs` (the unpacked template image, shared by all sandboxes of that image), `readonly=false`: writes go to each sandbox's overlay layer, never to the shared rootfs |
| Writable layer | runsc global flag `--overlay2=root:dir=/var/lib/agent-sandbox/sandboxes/<id>/overlay,size=<N>m` (on disk; **not** `root:memory`, because a full in-memory overlay gets the sentry OOM-killed) |
| Disk cap | the `size=` above: gVisor caps the writable layer itself; when full the sandbox gets ENOSPC and `df /` shows that size; no host filesystem quota needed. From template `limits.ephemeralStorage`, **default 5Gi when unset** (`config.DefaultEphemeralStorage`). The Worker Pod has no disk limit (§2), so this default is required, or one sandbox could fill the node. A safety cap only, not used for scheduling. Counts only what the sandbox writes, not the image itself |
| `process.args` | the image's Entrypoint + Cmd, as a container runtime does (the base template uses `/usr/bin/tini -- /usr/local/bin/entrypoint.sh`: tini is PID 1, entrypoint.sh starts envd on :49983). Config `sandboxArgs` is used only when both are empty |
| `process.env` | config `sandboxEnv` (PATH, LANG, LC_ALL, and `ENVD_EXTRA_ARGS=-isnotfc`, passed to envd by entrypoint.sh) overlaid with the image ENV; the image wins on conflicts. Image ENV is also merged into envd `/init` envVars (values passed at create win), because envd does not pass its own environment to commands |
| `process.cwd` | the image WorkingDir, `/` if empty; relative paths are resolved against `/` (OCI requires absolute paths; Docker interprets them the same way) |
| `process.user` | root (envd must start processes as other users) |
| `process.capabilities` | Docker's default 14 (CHOWN, SETUID, SETGID, KILL, NET_BIND_SERVICE, ...), effective only inside gVisor. **Required**: without them envd fails to run commands as `user` (setuid EPERM) |
| CAP_SYS_ADMIN | **Off by default.** Worker env `SANDBOX_SYS_ADMIN=true` adds it to all sandboxes (startup log field `sandboxSysAdmin`), allowing mounts inside the sandbox, e.g. s3fs over FUSE (gVisor provides `/dev/fuse`), matching root in an E2B microVM; without it s3fs fails with `fusermount: mount failed: Operation not permitted`. It applies only to gVisor's emulated kernel: no access to host mounts/cgroups, the Pod-netns network rules (nftables, tc), other sandboxes or Worker files. The cost is a larger reachable sentry surface (mount, FUSE, namespaces), so it is off by default; when on, keep gVisor patched |
| setuid / setgid | **Off by default.** runsc ignores the setuid and setgid bits unless started with `--allow-suid`, so even with `NoNewPrivs=0` and a root-owned setuid `sudo`, a non-root user gets `sudo: effective uid is not 0`. Worker env `SANDBOX_ALLOW_SUID=true` ([env](config/env.md)) passes the flag, and `sudo`/`su` work for `user` when the image has `sudo` and a sudoers entry (the startup log field `allowSuid`). Like CAP_SYS_ADMIN it applies only to gVisor's emulated kernel; the cost is that a sandbox user can become root inside it (processes in a sandbox are root-capable anyway through envd), so it is off by default |
| `process.rlimits` | `RLIMIT_NOFILE` 65536; `RLIMIT_NPROC` 1024; `RLIMIT_AS` not set (it breaks Node.js/Chrome/Go and other programs that reserve large virtual address ranges). Templates cannot change them |
| `mounts` | `/etc/resolv.conf` (the gateway: Workerlet's DNS relay), `/etc/hosts` (read-only bind, [04 §2](04-network.md)) |
| `hostname` | sandboxID |
| `linux.namespaces[network].path` | the sandbox netns (`/run/agent-sandbox/netns/<id>`) |
| `linux.cgroupsPath` | `/sandboxes/sbx-<id>` (created by runsc under the container cgroup's `sandboxes/`, §4) |
| `linux.resources` | `memory.limit` = memory limit; `cpu.quota/period` = CPU limit; `cpu.shares` = CPU request × 1024 / 1000 (minimum 2, as kubelet). E.g. a 200m/1c, 256Mi/1Gi sandbox gets `cpu.max=100000 100000`, `cpu.weight=8` (same as kubelet for a 200m container), `memory.max=1Gi` |

runsc invocations:

| Phase | Flags |
|---|---|
| global | `--root=/run/agent-sandbox/runsc --host-settings=ignore --network=sandbox --overlay2=root:dir=... --log-format=json` |
| create | `--bundle <b> --pid-file <f> <id>` (`--cpu-num-from-quota` is a global flag and on by default: guest CPU count follows the quota) |
| start | `<id>` |
| delete | `-force <id>` with a 10s timeout (`runsc kill` can hang on a stuck sandbox). On failure Workerlet SIGKILLs the sandbox main process (after checking its start time to guard against PID reuse) so it stops using CPU and memory; leftover runsc state is cleaned on the next Workerlet restart. Last, Workerlet kills every process still in the sandbox's cgroup and removes the cgroup (`KillSandbox` in `pkg/workerlet/cgroup`), which also covers processes runsc has no state for |

Every runsc process gets `GOMAXPROCS=<Pod CPU limit, rounded>`: otherwise the Go runtime sizes for all host CPUs and is heavily throttled in a small Pod on a many-core node (e.g. `runsc create` about 5s vs 0.2s with the setting on a 384-core node).

runsc stdout/stderr must be redirected: a detached sandbox inherits the caller's stdout, so a pipe reader would never see EOF.

Sandbox startup cost is dominated by kernel time in syscalls (mounts, process and memory-map creation); on very large, heavily loaded nodes it can take seconds, and much longer with tiny CPU limits (0.1 CPU). Prefer ordinary, moderately loaded nodes for Workers.

### 6.1 Template images: pull, unpack, cache

A template names an OCI image ([config reference](config/README.md)). Workerlet pulls images on demand and caches them on the Worker (`pkg/workerlet/imagecache`), so any image can be a template and changing templates never requires a new Worker image.

Inspired by Substrate's `internal/imagecache`. Images are cached **per image** rather than per layer: all layers of an image are unpacked in order into one directory. This works on any kernel and needs no extra mounts (Substrate's per-layer overlayfs assembly needs the `lowerdir+` option, Linux 6.6.23+, and a privileged mounter); the cost is that layers are not shared between images. gVisor adds each sandbox's writable layer on top as usual.

1. **Resolve**: digest references are used as-is. A tag names one image: its digest is looked up with one HEAD request the first time and then kept in memory for good, so a create never waits for the registry again once the Worker knows the tag (the template prefetch usually resolves it before the first create). A changed image needs a new tag; a rebuilt image under an existing tag is not picked up until the Worker restarts. If an image was evicted meanwhile, it is pulled again by the same digest.
2. **Hit**: if `images/<digest>/image.json` exists it is used without network access. A corrupt record moves the directory aside and re-pulls; other read errors (e.g. EIO) fail without pulling.
3. **Pull**: concurrent requests for one image share one pull (singleflight). The cache is checked again before pulling; if the rename target already exists, the existing copy is used. A pull is not bound by the requesting call's timeout, only by `pullTimeout` (default 10 minutes).
   - Layers are streamed, decompressed and unpacked into a `.tmp-*` directory, then atomically renamed into place;
   - each layer is read to EOF so the client library verifies its digest;
   - leftover `.tmp-*` directories are removed on Workerlet restart.
4. **Safe unpacking**:
   - Go `os.Root` confines all writes to the target directory: `..`, absolute paths and outward symlinks cannot escape;
   - whiteouts (`.wh.<name>`) delete lower files; names that denote no file (`.wh.`, `.wh..`, `.wh..wh.*` AUFS metadata) are ignored, so a parent directory is never deleted by mistake;
   - an opaque marker (`.wh..wh..opq`) **recursively** hides all lower content under the directory (including lower files in subdirectories this layer also has);
   - numeric ownership, permission bits (including setuid/setgid/sticky) and mtimes are kept; if a directory appears several times in a layer the last entry wins, and directories later replaced or deleted get no attributes;
   - an image whose unpacked size exceeds the cache cap (`maxGiB`) fails instead of filling the disk;
   - device files and FIFOs are skipped (`/dev` is provided by the runtime).
5. **Use**: the rootfs is shared read-only. Entrypoint + Cmd, env and WorkingDir come from the image config (§6). The image is marked in use while a sandbox lives: "check exists + mark in use" happens under one lock (`Acquire`), and eviction checks the mark and moves the directory under the same lock, so an image cannot be evicted between lookup and marking.
6. **Eviction**: on-demand and prefetched images share one cache. Two rules:
   - **Template-list cleanup**: the list sent by the ApiServer is the complete set of template images, so images not in the list and not in use are deleted without waiting for the cache to fill. Runs before and after each prefetch round (before: make room; after: remove the old version a moved tag left behind); a round runs when a new list arrives (and for retries of failed images, below). Matching is by digest: each tag keeps only the version it currently points to; unresolved entries (pulling, failed) are kept by name. Never deleted: in use, being pulled, or pulled within the last 2 minutes (e.g. a new template pulled by a create before the list arrived). No cleanup after a restart until the first list arrives.
   - **Size cap** (like kubelet image GC): when the cache exceeds `WORKERLET_IMAGE_CACHE_MAX_GIB` (default 200), images that are neither in use nor in the list are evicted least-recently-used first until under the cap. In-use and recently pulled (2 minutes) images are kept; eviction renames before deleting so it never races a reader. Checked after each pull and every 5 minutes.
7. **Logs**: `image pull started` (layer count, compressed size), `image pulled` (unpacked size, total time), `image evicted`, cache hit (Debug).
8. **Background prefetch**: a Worker pulls nothing at startup and becomes Ready immediately. When it turns Ready, and whenever template images change, the ApiServer sends it the **full list of template images** (`PUT /internal/v1/images`) without checking what it already has.
   - Workerlet pulls missing images in the background, one at a time, without affecting readiness or creates;
   - a create for an image being prefetched joins that pull (matched by digest), so nothing is downloaded twice;
   - listed images are never evicted; when the cache is at its cap, no new image is pulled and its state is `skipped`. Cache usage and skipped images are reported in WorkerStatus `imageCache` (visible in the Worker Lease and WorkerScaler status). An image becoming skipped, or a failed prefetch, records a Worker issue (`image_cache_full` / `image_prefetch_failed`), which WorkerScaler turns into a Warning event ([06 §7.3](06-workerscaler.md));
   - a failed prefetch is retried, for the failed images only, with a growing delay (10s, 20s, … up to 5 minutes, like the kubelet's image pull back-off) until it succeeds or a new list arrives, which starts over. Nothing runs on a timer otherwise: an image evicted or skipped (cache at its cap) is pulled again when the next list arrives or a create needs it;
   - the list is kept only in memory; after a Workerlet restart the ApiServer resends it when the Worker is Ready again;
   - status: `GET /internal/v1/images`.

   With prefetch, the first create of a template on a new Worker takes about 0.24s instead of several seconds spent pulling.
9. **Scheduling locality**: Workers report cached images in `WorkerStatus.images`; the scheduler prefers Workers that already have the image ([02 §5.2](02-scheduling-lease.md)), avoiding cold pulls.
10. **Listing in memory**: the list of cached images (for status, metrics, eviction) is read from disk once and then kept in memory. A use updates its entry; a pull, an eviction or a corrupt record makes the next listing read the disk again. Status and metrics calls therefore read no image record.

Credentials: the Worker Pod optionally mounts a `kubernetes.io/dockerconfigjson` Secret (not needed for public images), referenced by `DOCKER_CONFIG`. Credentials are used only by the Workerlet process; sandboxes cannot see the Worker filesystem.

| Env | Default | Notes |
|---|---|---|
| `WORKERLET_IMAGE_CACHE_DIR` | `/var/lib/agent-sandbox/images` | on the Worker emptyDir; survives Workerlet restarts |
| `WORKERLET_IMAGE_CACHE_MAX_GIB` | 200 | cache cap (unpacked size), shared by on-demand pulls and prefetch. The Worker has no disk limit (§2), so the cache uses node disk shared with all Pods on the node. The cap also gives GC a trigger: after a tag change the old version is evicted once the cap is exceeded |
| `WORKERLET_IMAGE_PULL_TIMEOUT` | 10m | cap per pull |
| `WORKERLET_IMAGE_INSECURE` | false | use HTTP to the registry (test registries only) |

Notes:
- A cold pull happens on the first create of an image on a Worker; its duration depends on image size and registry speed. Since scheduling prefers Workers with the image cached, usually only new Workers or new templates see it. The pull outlives the request: when the ApiServer `createTimeout` (120s) expires the pull still completes and is cached, so a retry hits.
- Use a registry that is fast from the cluster; a slow remote registry can make cold pulls take many minutes.

## 7. Memory-limit behaviour

| cgroup | Behaviour | Measures |
|---|---|---|
| v1 | On overrun the host kernel's OOM killer picks one host process of the sandbox by resident memory. gVisor does not take part. If it picks a stub, one guest process ends and the sandbox survives; if it picks the sentry or the stub of init, the sandbox exits. The choice is not predictable: guest memory lives in the sentry's memory file and most of it is not counted in any process's resident memory, so the sentry (tens of MB) and the stubs (the part of the file each currently maps) are close. Measured: the same test (one process allocating 3 GB in a 1Gi sandbox) ended the whole sandbox on one node (2026-12-01) and only that process on another (2026-12-22). Handling of each case: [08 §2.1](08-failure-modes.md) | keep init small (tini); disk overlay; **never** use `oom_kill_disable` (the sandbox freezes and runsc exec/kill hang) |
| v2 | same | possible improvement: after create, replace `memory.max` with an equal `memory.high` plus stall detection (Substrate `memlimit.go`) |

**No swap.** On a node with swap (for example zram), a cgroup over its memory limit is swapped out instead of OOM-killed, so the limit would not hold and the excess would use node memory outside every limit. Like Kubernetes for containers, Workerlet forbids swap for sandboxes: on v2 it sets `memory.swap.max=0` on `sandboxes/` (hierarchical, covers every sandbox); on v1 it sets `memory.memsw.limit_in_bytes` equal to `memory.limit_in_bytes` on `sandboxes/` and on each sandbox cgroup between `runsc create` and `runsc start` (memsw is not hierarchical). When the kernel does not account swap (no such files), nothing can be set; the startup line `sandboxes cgroup capped` shows `noSwap=false`, and on v1 Workerlet logs a warning.

`pids.limit` has no effect on guest processes; use `RLIMIT_NPROC`.

## 8. Exit, timeout and delete

- Exit watcher: one goroutine per sandbox checks every second whether the sandbox main process (`runsc-sandbox`, from the pid file written by `runsc create`) is alive, comparing its start time to guard against PID reuse. On exit it runs the same cleanup as delete and releases admission. The main process exits about 0.5s after the sandbox init exits; Workerlet notices within about 1s.
  - `runsc wait` is used only when the pid file cannot be read; otherwise it would keep a ~10MiB process per sandbox in Workerlet's cgroup.
  - Only "process gone" (ENOENT/ESRCH) or "start time changed" counts as exit; other read errors (e.g. temporarily out of file descriptors) log a warning and retry next second.
- Exit reason: on exit Workerlet first reads the sandbox cgroup's OOM-kill count (v1 `memory.oom_control`, v2 `memory.events` `oom_kill`), then cleans up, and remembers "exited / oom_killed + time" in memory for 1 hour. An eviction (§4.2) is remembered the same way, as `evicted`. During that time requests for it return NotFound with an `exit` field (data plane: response header `X-Agent-Sandbox-Exit`), which the ApiServer uses to state the reason in events ([11 §3.6](11-sandbox-lifecycle.md)). A memory overrun ends either one guest process or the whole sandbox (§7); only the second is an exit.
- Timeouts: **Workerlet keeps no timers.** timeout and idle-timeout are enforced by the ApiServer, which calls Workerlet to delete ([11 §3.4–3.5](11-sandbox-lifecycle.md)). When a sandbox exits by itself Workerlet cleans up and releases capacity without notifying the ApiServer, which finds out on next access ([11 §3.6](11-sandbox-lifecycle.md)).
- Delete is idempotent: unknown sandbox returns 404.
- Cleanup is independent of the deleting request: if the caller disconnects or times out, cleanup still completes. If any step fails (runsc, network, directories), Workerlet logs `sandbox removed, teardown incomplete` (Warn) and still releases capacity (otherwise it would leak forever); leftovers are cleaned on the next restart.
- A sandbox being deleted accepts no more data-plane requests.
- Workerlet's own error responses (including "sandbox not found" in the data-plane proxy) carry `X-Agent-Sandbox-Error: <reason>`; the header is stripped from responses relayed from the sandbox. This lets the ApiServer tell "the Worker no longer has this sandbox" from a 404 returned by a program inside the sandbox.
- `WorkerStatus.bootTime` is the Workerlet process start time, used to order two status reports ([02 §4](02-scheduling-lease.md)) and to locate issues when status is pulled ([06 §7.2](06-workerscaler.md)). Sandboxes lost by a Workerlet restart are discovered by the ApiServer on use ([11 §3.6](11-sandbox-lifecycle.md)).

## 9. Logs and metrics

- **Sandbox output bypasses Workerlet**: stdout/stderr of the sandbox main process (tini -> entrypoint.sh -> envd, plus services the entrypoint starts) go directly to `/var/lib/agent-sandbox/sandboxes/<id>/output.log`.
  - Workerlet opens the file with O_APPEND and passes the descriptor to `runsc create` as stdout/stderr; the sandbox writes it directly and **Workerlet never reads, forwards or parses it**, so output volume costs Workerlet no CPU or memory.
  - Size cap `SANDBOX_LOG_MAX_MIB` (default 4). Every 10s Workerlet stats each file; above the cap it copies it to `output.log.1` and truncates the original (logrotate copytruncate), so a sandbox uses at most 2 × the cap. Lines written between copy and truncate (a microsecond window) are lost. New output after truncation starts at offset 0, with no sparse hole.
  - Read via ApiServer `GET /api/e2b/sandboxes/{id}/logs` ([05 §2.9](05-api.md)) or Workerlet `GET /internal/v1/sandboxes/{id}/logs`; the file tail is read on demand only.
  - Deleted with the sandbox (its state directory). On create failure or sandbox exit Workerlet reads the last 20 lines into the error message and a Warn log (`lastOutput`), the only automatic reader, and bounded.
  - Not included: output of commands run through the SDK `commands.run()` (including `background=True`); envd pipes those back to the SDK (`result.stdout`, handle `wait()`, `on_stdout`). The log contains only envd's own records of them (command line, pid, start).
  - Lines have no timestamps (nothing is parsed); programs that need them print their own (envd does).
- Workerlet's own logs: internal API access log (writes and 5xx at Info; reads and data plane at Debug; `GET /internal/v1/status` polls only on 5xx), with the `requestID` passed by the ApiServer ([05 §2.13](05-api.md)).
- Startup log: cleanup time, image cache state (count, size), network rules (fib anti-spoofing, reject), sandbox parent cgroup caps, allocatable and reserve.
- Metrics: one background task reads every running sandbox's cgroup and the Worker's own every 10 s (`workerapi.WorkerMetricsInterval`); `GET /internal/v1/sandboxes/{id}/metrics`, `GET /internal/v1/sandboxes/metrics` and `GET /internal/v1/worker/metrics` return the latest round, so a metrics request reads no file. A sandbox not yet in two rounds (created in the last 10–20 s) is measured on request over 200 ms; several such sandboxes are measured together. Sandbox metrics read the cgroup files directly (works even if the sentry is stuck; no `runsc events`): CPU is the average between two rounds, memory includes page cache (cache reported separately), disk is the blocks actually allocated by the writable-layer directory. v1 reads `cpuacct.usage`, `memory.usage_in_bytes`, `memory.stat`; v2 reads `cpu.stat`, `memory.current`, `memory.stat`.
- Worker metrics ([05 §4.3](05-api.md)), from the same rounds: CPU and memory come from the Pod's own cgroup (the root of the cgroup mounts) and from `sandboxes/`: CPU time and CFS throttling from `cpu.stat` (v1 `cpuacct.usage`), memory as working set (usage − `inactive_file`; v1 the hierarchical `total_*` counters). Disk is `statfs` of the state directory plus the image cache and writable-layer sizes; network is `/proc/net/dev` without loopback and sandbox veths; pressure is PSI (`cpu.pressure`, `memory.pressure`, `io.pressure`, v2 only). Each round reads a few files per cgroup and walks each sandbox's writable-layer directory once (for the sandbox and the Worker total).

### 9.1 Feature-gated interfaces

Updating Workerlet means re-creating all Workers, so foreseeable interfaces are built in ahead of time; the ApiServer checks the `features` of `GET /internal/v1/info` to know whether a Worker supports one:

| Endpoint | feature | Purpose |
|---|---|---|
| `GET /internal/v1/info` | — | version, runsc version, cgroup version, boot time, supported features |
| `GET /internal/v1/sandboxes/{id}/metrics`, `GET /internal/v1/sandboxes/metrics` | `metrics` | E2B metrics API; future monitoring and usage-based scheduling |
| `PUT/GET /internal/v1/images` | `images` | template image prefetch (§6.1) |
| `GET /internal/v1/sandboxes/{id}/logs` | `logs` | sandbox output (§9) |
| `POST /internal/v1/drain` | `drain` | drain before scale-down ([06 §3](06-workerscaler.md)) |

Not supported (would require a Workerlet update): pause/resume, snapshot and fork (gVisor checkpoint/restore; restore does not work on kernel 5.4, [07 §3.1](07-compatibility.md)); per-sandbox egress rules (E2B `PUT /sandboxes/{id}/network`); resizing a running sandbox (CPU, memory, bandwidth).

## 10. Processes inside the sandbox

tini is PID 1 (reaps zombies, forwards signals); `entrypoint.sh` creates `/workspace` and starts envd.

**envd and cgroups**: envd 0.2.10 has no cgroup management; newer envd (0.11) has a cgroup manager but does not start it in `-isnotfc` mode, which is always used. No cgroupfs is mounted inside the sandbox, mounting one needs CAP_SYS_ADMIN (off by default), and any cgroup seen inside is emulated by gVisor: the sandbox's CPU and memory limits are enforced on the host and cannot be changed from inside. If envd exits, the sandbox exits and the exit watcher reclaims it (§8).

## 11. Internal API

See [05 §4](05-api.md).
