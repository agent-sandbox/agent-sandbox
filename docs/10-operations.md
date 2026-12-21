# 10 Operations

Troubleshooting commands for ApiServer and Workers. Design background: [03](03-workerlet.md) (Workerlet, cgroups), [04](04-network.md) (network); APIs: [05](05-api.md).

## 1. Overall state

```bash
NS=agent-sandbox
kubectl -n $NS get pod -o wide                           # ApiServer and Workers
kubectl -n $NS get lease                                 # leader and per-Worker Leases
kubectl -n $NS get lease agent-sandbox-apiserver-leader -o jsonpath='{.spec.holderIdentity}'   # current leader
# Capacity of each Worker (the WorkerStatus of 05 §4.3) and last write time
kubectl -n $NS get lease -l agent-sandbox.github.io/role=worker \
  -o custom-columns='WORKER:.metadata.name,RENEW:.spec.renewTime,STATUS:.metadata.annotations.agent-sandbox\.github\.io/worker-status'
# Worker anomalies (sandbox OOM, sandbox exited, incomplete cleanup, image cache full, pre-pull failed)
kubectl -n $NS get events -l agent-sandbox.github.io/event-type=worker.anomaly
```

Usage of every Worker (CPU, memory, node disk, network, pressure; also on the console's Workers page, [05 §5.5](05-api.md)); `$T` is the internal token, read as shown below:

```bash
curl -s -H "X-Agent-Sandbox-Token: $T" http://<apiserver-pod-ip>:10000/admin/v1/workers/metrics | python3 -m json.tool
```

**Leases and scheduling** ([02](02-scheduling-lease.md), [06 §7](06-workerscaler.md)):
- Each Worker has a Lease of the same name, written by WorkerScaler: after any replica interacts with the Worker (create, delete, ...) it pulls the Worker's status and writes it if newer than the Lease. `renewTime` is the last write. The leader also pulls every Ready Worker once per `interval` (one at a time), but writes only when the status changed, so an idle Worker's `renewTime` not changing is normal.
- Scheduling uses the replica's own Worker view: the Lease plus any newer status the replica just pulled. Worker availability is the Pod's Ready condition.
- Worker anomalies are also logged by Workerlet (`"msg":"worker anomaly"`).

Scaling state (any replica; the action history is read from the leader's state Lease):

```bash
T=$(kubectl -n $NS get cm agent-sandbox-apiserver -o jsonpath='{.data.server\.json}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["internalToken"])')
curl -s -H "X-Agent-Sandbox-Token: $T" http://<apiserver-pod-ip>:10000/admin/v1/workerscaler | python3 -m json.tool
kubectl -n $NS logs <leader pod> | grep '"msg":"workerscaler"'      # each scaling action and its reason
```

Config hot reload ([config reference](config/README.md)); the same settings can be read and edited over HTTP ([05 §5.3](05-api.md), `/api/v1/config`):

```bash
kubectl -n $NS edit configmap agent-sandbox-apiserver            # everything except server.json applies on save, no restart; validated as a whole, an invalid edit is rejected entirely
kubectl -n $NS get cm agent-sandbox-apiserver -o jsonpath='{.data.apiKeys\.json}'   # API key list (plain text)
kubectl -n $NS logs -l app=agent-sandbox-apiserver --prefix | grep -E '"msg":"config (reloaded|changed but is invalid)"|take effect only after a restart'
```

### 1.1 Sandbox records and events ([11](11-sandbox-lifecycle.md))

```bash
kubectl -n $NS get lease -l agent-sandbox.github.io/role=sandbox                                  # all sandbox records (name = sandbox ID)
kubectl -n $NS get lease -l agent-sandbox.github.io/role=sandbox,agent-sandbox.github.io/worker=<worker>  # on one Worker
kubectl -n $NS get lease <sandboxID> -o jsonpath='{.metadata.annotations}'                  # record, end-at, last-active-at
kubectl -n $NS get events -l agent-sandbox.github.io/sandbox=<sandboxID>                          # events of one sandbox
kubectl -n $NS get events -l agent-sandbox.github.io/key=<key name>                               # events of one API key
kubectl -n $NS get events --field-selector reason=sandbox.lifecycle.killed -o jsonpath='{range .items[*]}{.message}{"\n"}{end}'
kubectl -n $NS get events --field-selector type=Warning                                    # lost sandboxes, Worker deleted/restarted
```

- Event messages are E2B-shaped JSON (`type`, `sandboxId`, `eventData.kill_reason`, ...; [11 §5](11-sandbox-lifecycle.md)). Retention is the cluster's `--event-ttl` (default 1 hour).
- ApiServer also logs each event as `msg="event"`; timeout/idle deletions are summarized in `lifecycle scan`.

## 2. Calling the Workerlet API inside a Worker

```bash
kubectl -n $NS exec -it <worker> -- bash
T=$(python3 -c 'import json; print(json.load(open("/etc/agent-sandbox/apiserver/server.json"))["internalToken"])'); H="X-Agent-Sandbox-Token: $T"; W=localhost:9090
curl -s -H "$H" $W/internal/v1/sandboxes | python3 -m json.tool       # all sandboxes on this Worker and capacity
curl -s -H "$H" $W/internal/v1/info                                     # version, runsc, features
curl -s -H "$H" $W/internal/v1/images | python3 -m json.tool             # image pre-pull state (pending/pulling/cached/failed/skipped)
curl -s -H "$H" $W/internal/v1/sandboxes/metrics | python3 -m json.tool  # CPU, memory, disk usage of all sandboxes
curl -s -H "$H" $W/internal/v1/worker/metrics | python3 -m json.tool     # the Worker's own usage
curl -s -H "$H" $W/internal/v1/sandboxes/<id> | python3 -m json.tool
curl -s -H "$H" -XDELETE $W/internal/v1/sandboxes/<id>                # force delete
```

See [05 §4](05-api.md). The following sections run inside the Worker Pod with `ID=<sandboxID>`.

## 3. cgroup

Which cgroup version:

```bash
grep -E ' - cgroup2? ' /proc/self/mountinfo | awk '{print "root="$4, $5, $6}'
cat /proc/self/cgroup
```

### 3.1 cgroup v1

```bash
# Mounts are remounted read-write (containerd mounts them ro); root is the container's own cgroup path
grep ' - cgroup ' /proc/self/mountinfo | awk '{print "root="$4, $5, $6}'
#   root=/kubepods/burstable/pod<uid>/<container id> /sys/fs/cgroup/memory rw,nosuid,nodev,noexec,relatime

cat /sys/fs/cgroup/memory/sandboxes/memory.limit_in_bytes   # total for all sandboxes = Pod limit − reserve
ls -d /sys/fs/cgroup/memory/sandboxes/sbx-*        # one directory per sandbox, under every controller
d=/sys/fs/cgroup/memory/sandboxes/sbx-$ID
cat $d/memory.limit_in_bytes $d/memory.usage_in_bytes $d/memory.max_usage_in_bytes
grep oom_kill $d/memory.oom_control                # OOM count
d=/sys/fs/cgroup/cpu,cpuacct/sandboxes/sbx-$ID
cat $d/cpu.cfs_quota_us $d/cpu.cfs_period_us $d/cpu.shares   # limit / period / weight from request
cat $d/cpu.stat                                    # nr_throttled, throttled_time: CPU limit throttling
cat /sys/fs/cgroup/memory/sandboxes/sbx-$ID/cgroup.procs   # sandbox processes (sentry, gofer, ...)
```

Example (200m/1 CPU, 256Mi/1Gi): `memory.limit_in_bytes=1073741824`, `cfs_quota_us=100000`, `cfs_period_us=100000`, `shares=204`.

### 3.2 cgroup v2

```bash
grep ' - cgroup2 ' /proc/self/mountinfo | awk '{print "root="$4, $5, $6}'
#   root=/ /sys/fs/cgroup rw,...                  (root=/ because of the private cgroup namespace)
cat /proc/self/cgroup                              # 0::/workerlet: the Pod's processes were moved into workerlet/
cat /sys/fs/cgroup/cgroup.subtree_control          # controllers delegated to children; must include cpu memory
wc -l < /sys/fs/cgroup/cgroup.procs                # must be 0 (v2 rule: no processes in a cgroup that delegates)
wc -l < /sys/fs/cgroup/workerlet/cgroup.procs
ls -d /sys/fs/cgroup/*/ /sys/fs/cgroup/sandboxes/*/   # workerlet/, sandboxes/ and each sbx-<id>/
cat /sys/fs/cgroup/sandboxes/cpu.max /sys/fs/cgroup/sandboxes/memory.max   # total for all sandboxes = Pod limit − reserve

d=/sys/fs/cgroup/sandboxes/sbx-$ID
cat $d/cpu.max $d/cpu.weight $d/memory.max $d/memory.current
cat $d/memory.events                               # oom, oom_kill counts
cat $d/cpu.stat                                    # nr_throttled, throttled_usec
cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max   # this container's limits (the Pod limit is higher up, not visible)
```

Example (same size): `cpu.max=100000 100000`, `cpu.weight=8`, `memory.max=1073741824`.

## 4. runsc

```bash
R="runsc --root=/run/agent-sandbox/runsc"
$R list                                           # all sandboxes: ID, PID, state, bundle
$R state $ID
$R exec $ID sh -c 'id; df -h /; ps aux'           # run a command in the sandbox as root (debugging)
cat /var/lib/agent-sandbox/sandboxes/$ID/bundle/config.json | python3 -m json.tool   # effective OCI spec
ps -eo pid,args | grep "runsc-sandbox.*$ID"       # sentry process and its flags
```

## 5. Network

```bash
ls /run/agent-sandbox/netns/                      # one netns per sandbox
ip -o -4 addr | grep 10.250                       # Pod-side veth asb<n>, address .4n+1/30
curl -s -H "$H" $W/internal/v1/sandboxes/$ID | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d["ip"], d["link"])'   # sandbox IP and Pod-side link
cat /run/agent-sandbox/net/$ID/hosts              # the same IP (the sandbox's /etc/hosts)
$R exec $ID cat /proc/net/route                   # routes inside the sandbox (gVisor netstack)
nsenter --net=/run/agent-sandbox/netns/$ID ip -o link show eth0   # only the link itself and its qdisc are visible

# Bandwidth limit (only if the template sets one, 04 §2.1)
tc -s qdisc show dev asb<n>                                          # ingress (into the sandbox): tbf
nsenter --net=/run/agent-sandbox/netns/$ID tc -s qdisc show dev eth0  # egress (out of the sandbox): tbf
#   without a limit both ends show "qdisc noqueue"

nft list table inet agent_sandbox                 # forward and input filtering: private-range deny list, DNS only to the relay
nft list table ip agent_sandbox                   # egress SNAT (masquerade)
cat /proc/sys/net/ipv4/ip_forward                 # must be 1
ss -lnup 'sport = :53'; ss -lntp 'sport = :53'    # the DNS relay (04 §5); upstreams: "dnsUpstreams" in the startup line "sandbox network ready"

# Reach a port in the sandbox directly from the Worker (bypassing the proxy)
curl -s -o /dev/null -w '%{http_code}\n' http://10.250.0.<4n+2>:49983/health
```

Note: once runsc starts, it **moves `eth0`'s addresses and routes into gVisor's own network stack** and removes them from the kernel netns. `nsenter ... ip addr` / `ip route` therefore show nothing; use `runsc exec` to see the sandbox's network. The link itself and its tbf qdisc stay in the kernel.

## 6. Disk

```bash
ps -eo args | grep -o "overlay2=[^ ]*" | grep $ID   # ",size=<N>m" means a limit is set
du -sh /var/lib/agent-sandbox/sandboxes/$ID         # actual writable-layer usage (emptyDir)
$R exec $ID df -h /                                 # size seen inside the sandbox
df -h /var/lib/agent-sandbox                        # Worker emptyDir total
```

## 7. Template image cache

```bash
ls /var/lib/agent-sandbox/images/                                  # one <digest> directory per image; .tmp-* are pulls in progress
python3 -m json.tool /var/lib/agent-sandbox/images/<digest>/image.json   # reference, size, Entrypoint/Cmd/Env/WorkingDir
du -sh /var/lib/agent-sandbox/images/*
curl -s -H "$H" $W/internal/v1/sandboxes | python3 -c 'import json,sys;print(json.load(sys.stdin)["status"].get("images"))'   # cached images reported to the scheduler
kubectl -n $NS logs <worker> | grep -E '"msg":"(image pulled|image evicted)'
```

On pull failures, look for the `image:` error of the failed creation in the Workerlet log: usually registry credentials (the Secret `DOCKER_CONFIG` points to) or network.

## 8. Logs

```bash
kubectl -n $NS logs <worker> | grep '"sandboxID":"<id>"'          # all logs of one sandbox
kubectl -n $NS logs <worker> | grep -E '"level":"(WARN|ERROR)"'
kubectl -n $NS logs -l app=agent-sandbox-apiserver --prefix | grep -E 'WARN|ERROR'
```

- All logs are JSON, client-go's (leader election) included; only a crash's stack trace is not.
- To ship them to a log backend as OpenTelemetry logs (no program change, works on serverless nodes), see [09](09-opentelemetry.md).
- **The sandbox's own output (entrypoint, envd) is not in the Workerlet log**; it is in the sandbox's state directory ([03 §9](03-workerlet.md)):

```bash
curl -s -H "X-API-Key: $KEY" "$API/sandboxes/<id>/logs?format=text&limit=200"          # public API (own sandboxes only)
curl -s -H "$H" "$W/internal/v1/sandboxes/<id>/logs?maxBytes=65536"                    # inside the Worker
tail -f /var/lib/agent-sandbox/sandboxes/<id>/output.log                              # inside the Worker, directly
```

  For a failed creation or a sandbox that exited on its own, the last 20 lines are in Workerlet's `create sandbox failed` (in `err`) and `sandbox exited on its own` (in `lastOutput`) logs.
- Setting `logLevel` to `debug` shows each runsc call's duration, scheduling decisions (`scheduled`: candidates, cached or not, capacity), every data-plane request, per-layer image timings, the full nft rules, etc.

**Tracing one creation**: the `X-Request-Id` response header from ApiServer (the Ingress-generated ID when behind an Ingress) appears in both logs:

```bash
RID=<X-Request-Id>
kubectl -n $NS logs -l app=agent-sandbox-apiserver --prefix | grep $RID   # scheduling, waiting for capacity, result
kubectl -n $NS logs <worker> | grep $RID                                 # internal request received by Workerlet
kubectl -n $NS logs <worker> | grep '"msg":"sandbox created"'           # phase timings (imageMs/networkMs/runtimeMs/envdMs/portsMs)
kubectl -n $NS logs <worker> | grep '"msg":"create sandbox failed"'     # on failure, the step field says where it stopped
```

Key log messages:

| Component | msg | Meaning |
|---|---|---|
| ApiServer | `request` | access log (method, path, status, took, userAgent, header with credentials cut to a third) |
| ApiServer | `create sandbox request` | the create body as sent (`params`, a JSON string; `envVars` values cut to a third), same `requestID` |
| ApiServer | `no capacity, waiting for a Worker` / `still waiting for capacity` / `capacity became available` | waiting for capacity ([05 §2.7](05-api.md)) |
| ApiServer | `worker rejected sandbox, retrying elsewhere` / `worker request failed, retrying elsewhere` | scheduling retry |
| ApiServer | `workerscaler pass` / `workerscaler` | scaling inputs and each action |
| ApiServer | `lifecycle scan` | timeout/idle deletions per scan |
| Workerlet | `sandbox created` / `create sandbox failed` | phase timings of each creation |
| Workerlet | `sandbox removed` (Warn with `teardown incomplete`) | removal reason (deleted/timeout/exited/create failed), lifetime |
| Workerlet | `sandbox exited on its own` | the sandbox exited by itself (OOM, entrypoint exit) |
| Workerlet | `image pull started` / `image pulled` / `image evicted` | image cache |
| Workerlet | `drain mode changed` | drain handshake before WorkerScaler deletes the Worker |
| Workerlet | `sandbox network ready` | which rule variant is in use (`antiSpoofFib`, `rejectDenied`) |
| Workerlet | `host ready` | startup done; includes the runsc version |

## 9. Common problems

| Symptom | Check |
|---|---|
| Create returns 503 | 1) §1: are the Worker Leases fresh; 2) does `allocatable` − `allocated` fit the template's request; 3) does the template's limit exceed `maxLimit` (Workerlet logs `exceed the worker's limits`) |
| Sandbox is listed but returns 404 | it exited on its own (OOM, entrypoint exit) or Workerlet restarted. Access removes the record and records a `lost` event; without access it stays until timeout / idle-timeout ([11 §3.6](11-sandbox-lifecycle.md), [08](08-failure-modes.md)) |
| Sandbox not deleted on time | the ApiServer leader checks timeout/idle every minute, so up to 1 minute late; nothing is deleted while ApiServer is down. Check the leader's `lifecycle scan` log |
| Creation slow but succeeds | ApiServer log: `waiting for a Worker` (waiting for scale-up); Workerlet `sandbox created`: which phase is slow |
| Create returns 400 `image ...` | image missing, no access (401/403) or bad reference: check the template's `image` and the Worker's registry credential Secret |
| First use of a template is slow or times out | the Worker is pulling the image for the first time (§7). The pull continues and is cached; retry later. If the registry is slow, use one close to the cluster |
| Creation times out or reports `envd not ready` | node overloaded or CPU limit too small ([07 §6](07-compatibility.md)); check the sandbox output (§8, `/logs`) for envd startup; failed creations include `last sandbox output` in the error |
| `port 49999 not ready` | the template's `readyPorts` service did not start; inspect processes with `runsc exec` |
| Workerlet fails to start: `needs a private cgroup namespace` | the runtime on a v2 node does not use a private cgroupns ([07 §2](07-compatibility.md)) |
| Workerlet fails to start: `ip_forward` | IPv4 forwarding is off on the node ([04 §6](04-network.md)) |
| Processes in a sandbox get killed | `oom_kill` rising in `memory.events` (v2) or `memory.oom_control` (v1): memory limit exceeded ([03 §7](03-workerlet.md)) |
| Sandbox is slow | `throttled` rising in `cpu.stat`: CPU-limit throttling; or heavy CPU overcommit on the Worker |
| Network is slow | `tc -s qdisc` on both ends; a tbf means the template sets a bandwidth limit |
| `No space left` when writing | writable layer reached the template's `limits.ephemeralStorage` (default 5Gi, [03 §6](03-workerlet.md)); set a larger value in templates that need it |

## 10. Changing WorkerScaler configuration

Changes to `workerScaler.json` in the ConfigMap apply within seconds without a restart: ApiServer runs a WorkerScaler pass right after loading the new config. An invalid config is rejected and the old one stays in use (an error is logged).

**Existing Workers are never actively replaced or force-deleted because of a config change; their sandboxes are not affected.** By field:

| Field changed | Effect | Existing Workers |
|---|---|---|
| `enabled` → false | no scaling. Worker maintenance continues: status pulls, Lease writes, image lists, events ([06 §7](06-workerscaler.md)) | unchanged. **Note**: a cordoned Worker stays cordoned and takes no new sandboxes; remove the annotation (below) or re-enable |
| `interval` | used from the next scheduled pass | none |
| `minWorkers` up, `targetUtilization` down, `minFree` up | more Workers desired; scale up immediately: uncordon first, then create | kept |
| `minWorkers` down, `targetUtilization` up | fewer Workers desired | only Workers **idle for `scaleDownUnneededTime`** are reclaimed: cordon, then drain and delete if still empty after 10 s. Workers with sandboxes are never deleted |
| `maxWorkers` below the current count | no new Workers | **not force-deleted**; the excess is reclaimed as above once idle |
| `scaleDownUnneededTime` shorter | idle time is always tracked and compared with the new value | Workers already idle longer are cordoned in the next pass |
| `podTemplate` (image, resources, env, ...) | new Workers use the new template; **old-template Workers are rolled one by one** ([06 §8](06-workerscaler.md)): add a new Worker, stop the old one taking sandboxes, delete it once its sandboxes end | no sandbox is lost. Changing image content without changing the tag does not trigger a roll ([06 §8.1](06-workerscaler.md)) |
| pool `name` changed, or a pool removed | Workers are created under the new pool name | old-pool Workers become unmanaged (`plan` is `not managed` in the status API): still scheduled and maintained, but **never scaled down or replaced**; clean them up manually |

Scheduling ignores pools: any Ready, uncordoned Worker can take sandboxes. During a roll, a retiring Worker takes no new sandboxes.

Manual operations:

```bash
# Uncordon (Worker takes sandboxes again)
kubectl -n $NS annotate pod <worker> agent-sandbox.github.io/cordoned-
# Retire a Worker by hand (effective only with enabled: false, see below): cordon first,
# delete once allocated.sandboxes is 0 in the status API
kubectl -n $NS annotate pod <worker> agent-sandbox.github.io/cordoned=$(date -u +%Y-%m-%dT%H:%M:%SZ)
kubectl -n $NS delete pod <worker>
```

With `enabled: true`, WorkerScaler owns cordoning and a manual cordon does not retire a Worker gradually: if the Worker still has sandboxes it is uncordoned in the next pass (within 10 s); if empty, it is uncordoned when capacity is needed, otherwise drained and deleted after 10 s.
