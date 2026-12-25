# 05 API

Four APIs: the public control plane (§2) and data plane (§3), the Workerlet internal API (§4), and the ApiServer admin API (§5). Configuration (ConfigMap keys, hot reload, templates) is in the [config reference](config/README.md).

| | Public API (ApiServer) | Internal API (Workerlet) | Admin API (ApiServer) |
|---|---|---|---|
| Callers | E2B SDKs, applications | ApiServer; operators when debugging | Administrators, a management UI |
| Address | `http://<host>/api/e2b` (Service `agent-sandbox:80`, Pod `:10000`) | `http://<Worker Pod IP>:9090` | `http://<apiserver>:10000/admin/v1`, `/api/v1/config` |
| Auth | `X-API-Key: <key>` (`e2b_` prefix optional) | `X-Agent-Sandbox-Token: <internal token>` | The same internal token |
| Format | E2B-compatible | Project-defined (`pkg/workerapi`) | Project-defined |

---

## 1. Conventions

Configure SDKs with `E2B_API_URL=http(s)://<host>/api/e2b`. (v1 used `/e2b/v1`; v2 uses `/api/e2b` because newer SDKs append `/v2/...`, which made `/e2b/v1/v2/...`. Migrating from v1 means changing `E2B_API_URL`.)

The examples below use:

```bash
API=http://<host>/api/e2b
KEY=<api key>
```

---

## 2. Public control plane (E2B-compatible)

### 2.1 Endpoints

| Method | Path | Notes |
|---|---|---|
| POST | `/sandboxes`, `/v2/sandboxes` | Create ([§2.3](#23-create-a-sandbox)). Newer SDKs use `/v2` only, same fields |
| GET | `/v2/sandboxes`, `/sandboxes` | List the caller's sandboxes ([§2.4](#24-list-sandboxes)) |
| GET | `/sandboxes/{id}` | Detail |
| DELETE | `/sandboxes/{id}` | Delete |
| POST | `/sandboxes/{id}/timeout` | `{"timeout": seconds}`, counted from now |
| POST | `/sandboxes/{id}/refreshes` | `{"duration": seconds}`, counted from now |
| POST | `/sandboxes/{id}/connect`, `/v2/sandboxes/{id}/connect` | Like GET for a running sandbox; optional `timeout` (v2 `memory` ignored) |
| GET | `/sandboxes/{id}/logs`, `/v2/sandboxes/{id}/logs` | Output of the sandbox main process ([§2.9](#29-sandbox-logs)) |
| GET | `/sandboxes/{id}/metrics` | Current metrics sample ([§2.10](#210-metrics)) |
| GET | `/sandboxes/metrics?sandbox_ids=a,b` | Current samples of up to 100 sandboxes |
| GET | `/events/sandboxes`, `/events/sandboxes/{id}` | E2B lifecycle events ([§2.11](#211-events)) |
| GET | `/health` | 200 `Health check successful`; 503 during graceful shutdown |
| POST | `/sandboxes/{id}/pause`, `/resume`, `/snapshots` | 501: checkpoint/restore not supported |

### 2.2 Authentication

- `X-API-Key` header (or `?api_key=`). SDK ≥ 2.27 requires the `e2b_` prefix; it is stripped before comparison.
- Keys come from `apiKeys.json` ([config reference](config/README.md)), each with a name; changes apply within 1 s, and a removed key gets 401 at once.
- owner = hex `sha256(key without prefix)`, stored with the sandbox; the raw key is **never stored**.
- All by-ID operations check the owner; another caller's sandbox returns 404 (existence is not revealed).

### 2.3 Create a sandbox

`POST /sandboxes` or `POST /v2/sandboxes`.

| Field | Type | Required | Description |
|---|---|---|---|
| `templateID` | string | no | Template name, default `defaultTemplate`. Size (CPU, memory, optional disk and bandwidth caps) comes from the template config |
| `timeout` | int | no | Lifetime in seconds. Absent: `defaultTimeoutSeconds` (300). 1 to `maxTimeoutSeconds` (default 3600): as given. **Negative (e.g. -1) = never expires**, but requires `metadata.idleTimeout` > 0 (deleted after that much idle time), else 400. 0 or above the max: 400. A permanent sandbox shows `endAt` = startedAt + 100 years; `metadata.idleTimeout` is capped by the same bound (400 if above) |
| `metadata` | map[string]string | no | Custom labels; list can filter on them. `idleTimeout` (seconds) sets the idle timeout, see [§2.6](#26-extend-or-shorten-the-lifetime) |
| `envVars` | map[string]string | no | Environment for commands in the sandbox |
| others (`autoPause`, `secure`, `network`, `mcp`, ...) | | | Accepted and ignored |

```bash
curl -XPOST $API/sandboxes -H "X-API-Key: $KEY" -H 'content-type: application/json' \
  -d '{"templateID":"limited","timeout":600,"metadata":{"user":"alice"},"envVars":{"FOO":"bar"}}'
```

Response `201`:

```json
{
  "sandboxID": "e2e-v3xd05qhy96e-bcqyzzjjho8w",
  "templateID": "limited",
  "clientID": "v3xd05qhy96e",
  "envdVersion": "0.2.10",
  "envdAccessToken": "<token for envd>",
  "trafficAccessToken": null,
  "domain": null
}
```

- `sandboxID`: `<key name, ≤10 chars>-<Worker name suffix, 12 chars>-<random, 12 chars>` ([sandbox-id](sandbox-id.md)).
- `clientID`: shortID of the Worker (suffix of the Worker Pod name).
- With `domain` null the SDK uses `E2B_DOMAIN`.
- When create returns, envd and the template's `readyPorts` are reachable ([config reference](config/README.md)).

### 2.4 List sandboxes

`GET /v2/sandboxes` (legacy `GET /sandboxes` is the same). Returns only the caller's sandboxes.

| Query | Description |
|---|---|
| `metadata` | URL-encoded `k=v&k2=v2`; all must match, e.g. `metadata=user%3Dalice` |
| `state` | `running` (repeatable or comma-separated); without `running` the list is empty (no paused state) |
| `template` | Template name |
| `startedAfter` | RFC3339 time |
| `order` | `asc` for oldest first; default newest first (by start time) |
| `limit`, `nextToken` | Page size 1–100 (default 100) and the token from the previous page. Always paged on `/v2`; on `/sandboxes` only when either is given |

Response headers: `X-Total-Running` (matching sandboxes), `X-Next-Token` (when more pages exist).

```bash
curl "$API/v2/sandboxes?metadata=user%3Dalice" -H "X-API-Key: $KEY"
```

```json
[
  {
    "sandboxID": "e2e-v3xd05qhy96e-bcqyzzjjho8w",
    "templateID": "limited",
    "clientID": "v3xd05qhy96e",
    "cpuCount": 1,
    "memoryMB": 1024,
    "diskSizeMB": 512,
    "envdVersion": "0.2.10",
    "metadata": {"user": "alice"},
    "startedAt": "2026-11-26T12:27:51.592493868+08:00",
    "endAt": "2026-11-26T12:37:51.592493868+08:00",
    "state": "running"
  }
]
```

| Field | Description |
|---|---|
| `cpuCount` | CPU limit rounded up: vCPUs seen in the sandbox |
| `memoryMB` | Memory limit (MiB) |
| `diskSizeMB` | Disk cap (MiB); 0 if the template sets none |
| `endAt` | Expiry; ApiServer deletes the sandbox then (checked every minute, at most 1 minute late) |

The list comes from the replica's cache and is **eventually consistent** ([§2.8](#28-consistency)). Administrators who need every key's sandboxes use [§5.2](#52-sandboxes).

**Get**: `GET /sandboxes/{id}` → `200`, list-item fields plus `envdAccessToken` and `domain`. `404` if missing or owned by another key. Strongly consistent.

**Delete**: `DELETE /sandboxes/{id}` → `204`; `404` if missing.

### 2.5 Unsupported

`/sandboxes/{id}/pause`, `/resume` and `/snapshots` return `501` (checkpoint/restore is unavailable on kernel 5.4, [07 §3.1](07-compatibility.md)). `autoPause` and `lifecycle` (`on_timeout`, `auto_resume`) are accepted for SDK compatibility and ignored: expiry always deletes.

### 2.6 Extend or shorten the lifetime

| Endpoint | Body | Response |
|---|---|---|
| `POST /sandboxes/{id}/timeout` | `{"timeout": 900}`: expire 900 s from **now**. Required | `204` |
| `POST /sandboxes/{id}/refreshes` | `{"duration": 900}`, same; body or `duration` may be omitted (then `defaultTimeoutSeconds`) | `204` |
| `POST /sandboxes/{id}/connect`, `POST /v2/sandboxes/{id}/connect` | Optional `{"timeout": 900}`; omitted = expiry unchanged. As in E2B, **only extends**: new expiry = max(old, now + timeout); a permanent sandbox stays permanent | `200`, same as the create response |

Durations must be 1 to `maxTimeoutSeconds`; 0, negative or above the max return 400. **These endpoints cannot make a sandbox permanent** (only create can). set_timeout and refresh count from now, so they can shorten, and they give a permanent sandbox an expiry.

- **timeout** (hard, as in E2B): set at create; `set_timeout`, `refresh`, and `connect` with a timeout recompute it from now.
- **idle-timeout**: `metadata={"idleTimeout": "600"}` (seconds) at create. Absent or 0 = off; not a non-negative integer = 400. Control- and data-plane requests for the sandbox count as activity; list does not.
- Whichever expires first deletes the sandbox. The ApiServer leader checks **every minute**, so deletion is at most 1 minute late ([11 §3.4–3.5](11-sandbox-lifecycle.md)).

### 2.7 Create timeout and waiting for capacity

`createTimeout` (default **120 s**; `deploy/agent-sandbox.yaml` sets 160 s) covers the whole create: **waiting for capacity** (including a new Worker from WorkerScaler), image pull, sandbox start, ready ports.

- When no Worker fits, the request does not fail at once: it retries every 500 ms and triggers WorkerScaler. Waiting requests count their requests as WorkerScaler demand ([06 §3](06-workerscaler.md)), so a pool with 0 Workers or full Workers scales up. Logs: `no capacity, waiting for a Worker` / `capacity became available`.
- Immediate 503 only when the template fits on no Worker even if empty (`neverFits`), or when `createTimeout` passes without capacity.
- An unreachable Worker (2 s dial timeout) is excluded for the rest of that create.
- If the client disconnects while waiting, waiting stops and nothing is created. A sandbox the Workerlet already created when the client goes away is kept (its record is written) and ends by its timeout or idle timeout.
- **SDK timeout**: the e2b SDK default `request_timeout` is 60 s, enough for a new Worker in a burst (~10–20 s). To use the full 120 s set `request_timeout ≥ 130`; the Ingress `proxy-read-timeout` must also be ≥ 130 s.

### 2.8 Consistency

ApiServer runs several replicas; any replica may serve a request. Sandbox records are kept by ApiServer (one Lease per sandbox, [11 §2](11-sandbox-lifecycle.md)).
- **By-ID operations are strongly consistent**: get, connect, timeout, delete read the record directly (no cache). connect and set_timeout also ask the Workerlet; if the sandbox has exited, they return 404 and delete the record.
- **List reads the replica's informer cache**: creates/deletes on other replicas usually show within 1 s, at worst 5 s.
- A sandbox that exits on its own and is never accessed is found only when its timeout / idle-timeout deletion runs (no periodic reconciliation, [11 §3.6](11-sandbox-lifecycle.md)).

To check whether a sandbox still exists, use get or connect, not list.

### 2.9 Sandbox logs

```
GET /sandboxes/{id}/logs?limit=1000[&format=text]        (also /v2/sandboxes/{id}/logs)
```

stdout/stderr of the sandbox main process (tini → entrypoint.sh → envd, and services the entrypoint starts): the latest `limit` lines (default 1000, max 10000). SDK `commands.run()` output is not included (it goes straight to the client). The sandbox writes the file in its own directory, not through the Workerlet ([03 §9](03-workerlet.md)); at most about 2 × `sandboxLogMaxMiB` (default 4 MiB) is kept per sandbox.

```json
{"logs": [{"timestamp": "2026-12-01T05:33:46Z", "level": "info", "message": "entrypoint: started envd (pid=5) on port 49983", "fields": {}},
          {"timestamp": "2026-12-01T05:33:46.12Z", "level": "debug", "message": "Setting 7 env vars", "fields": {"logger": "envd"}}],
 "truncated": false}
```

- `/v2`: `logs[{timestamp, level, message, fields}]`. Legacy: `logs[{timestamp, line}]` plus `logEntries` in the v2 shape.
- JSON lines (envd) are parsed for `timestamp`/`time`, `level`, `message`/`msg`, other keys go to `fields`; other lines get the file's last write time and level `info`.
- `truncated: true`: older output was left out (over `limit`, or rotated away).
- `format=text`: plain text, one line each, header `X-Log-Truncated`.
- Logs are deleted with the sandbox (404).

### 2.10 Metrics

```bash
curl -s -H "X-API-Key: $KEY" $API/sandboxes/<id>/metrics
# [{"timestamp":"2026-12-01T05:43:51Z","timestampUnix":1795974231,"cpuCount":1,"cpuUsedPct":0,
#   "memUsed":18874368,"memTotal":1073741824,"memCache":0,"diskUsed":0,"diskTotal":5368709120}]
curl -s -H "X-API-Key: $KEY" "$API/sandboxes/metrics?sandbox_ids=<id1>,<id2>"
# {"sandboxes":{"<id1>":{...},"<id2>":{...}}}
```

E2B `SandboxMetric` (cpuCount, cpuUsedPct, memUsed/memTotal/memCache, diskUsed/diskTotal). **Current sample only** (E2B returns a time series); `start`/`end` are ignored. The Worker samples every sandbox every 10 s and answers with the latest sample; `cpuUsedPct` is the average over those 10 s, relative to `cpuCount` cores. A sandbox created in the last 10–20 s is measured on request, over 200 ms. SDK `get_metrics()` works. Batch: up to 100 IDs; IDs not owned by the caller or unreachable are omitted.

### 2.11 Events

```bash
curl -s -H "X-API-Key: $KEY" "$API/events/sandboxes/<id>?orderAsc=true"
curl -s -H "X-API-Key: $KEY" "$API/events/sandboxes?limit=20&types=sandbox.lifecycle.killed"
```

Query: `offset` (default 0), `limit` (1–100, default 10), `orderAsc` (default false, newest first), `types` (repeatable or comma-separated). Returns E2B `SandboxEvent`s:

```json
[{"version":"v1","id":"…","type":"sandbox.lifecycle.updated",
  "eventData":{"set_timeout":"2026-12-01T05:43:46Z","source":{"client_ip":"…","user_agent":"e2b-python-sdk/2.21.1","request_id":"…"},"worker":"default-13xtfcdpyiqp"},
  "sandboxBuildId":"","sandboxExecutionId":"<id>","sandboxId":"<id>","sandboxTeamId":"default","sandboxTemplateId":"base",
  "timestamp":"2026-12-01T05:33:46Z"}]
```

Only events of the caller's sandboxes; another key's sandbox ID returns 404. Backed by K8s Events; retention = cluster event TTL (default 1 hour, [11 §5](11-sandbox-lifecycle.md)).

### 2.12 Errors

Body `{"code": <HTTP status>, "message": "<text>"}`:

| Status | When | Example message |
|---|---|---|
| 400 | Bad body, unknown template; template image missing or not authorized | `unknown template nope`; `create sandbox: InvalidArgument: image ...: registry answered 404: ...` |
| 401 | Invalid API key | `invalid API key` |
| 404 | Sandbox missing or not the caller's | `sandbox <id> not found` |
| 501 | pause/resume/snapshot | `pause/resume/snapshot are not supported yet` |
| 503 | Template fits on no Worker (immediate), or no capacity by `createTimeout` (default 120 s) | `no worker has enough capacity, retry later` |

Out of capacity is **503**, not 429: SDKs map 429 to `RateLimitException`, which is the wrong meaning. SDK behaviour (tested): e2b 2.21.1 raises `SandboxException("503: no worker has enough capacity, retry later")`; e2b 2.6x raises `ServiceBusyException` ("no capacity, retry later").

### 2.13 Request ID, logging and health

Each request has an ID: the incoming `X-Request-Id` (e.g. from Ingress) or a generated one. It is returned in every response and passed to the Workerlet in the same header; both log it as `requestID` ([10 §8](10-operations.md)), so one ID finds the request in ApiServer and Workerlet logs. Access log: E2B write operations and all 5xx at Info; reads and data plane at Debug; every line carries the request headers (`header`, the value of a credential header such as `X-API-Key` cut to its first third); `GET /admin/v1/workerscaler` (polled by the admin UI) only on 5xx. A create also logs `create sandbox request` (Info) with every body field in `params` (one JSON string, so client-chosen keys add no log fields), ignored ones included; each `envVars` value is cut to its first third, like a credential header.

ApiServer also serves `GET /healthz` (liveness; the body is `{"status":"ok","version":"<build version>"}`) and `GET /readyz` (readiness; 503 during graceful shutdown).

---

## 3. Public data plane

### 3.1 Ports inside a sandbox

Path routing:

```
ANY http://<host>/sandboxes/router/{sandboxID}/{port}/{path...}
```

- No API key check on the data plane (SDKs do not send it to envd).
- envd (port 49983) checks `X-Access-Token: <envdAccessToken>` itself.
- Other ports (e.g. a user's server on 8000) are currently unauthenticated, like E2B's default public ports; `trafficAccessToken` may be added later.
- Streaming responses and WebSocket are supported.
- Host routing `<port>-<sandboxID>.<domain>` is planned; sandbox IDs are already valid DNS labels.

```bash
curl http://<host>/sandboxes/router/<sandboxID>/49983/health   # 204
```

SDK setup (e2b 2.21.1 / e2b-code-interpreter 2.4.1; full version at the top of `test/e2e/sdk_e2e.py`):

```python
import os
from e2b.connection_config import ConnectionConfig
os.environ["E2B_API_URL"] = "http://<host>/api/e2b"
os.environ["E2B_DOMAIN"] = "<host>"
os.environ["E2B_API_KEY"] = "<key>"
ConnectionConfig.get_host = lambda self, sid, dom, port: f"{dom or self.domain}/sandboxes/router/{sid}/{port}"
ConnectionConfig.get_sandbox_url = lambda self, sid, dom, port=None: "http://" + self.get_host(sid, dom, self.envd_port if port is None else port)
# e2b-code-interpreter also needs:
from e2b_code_interpreter import Sandbox
from e2b_code_interpreter.constants import JUPYTER_PORT
Sandbox._jupyter_url = property(lambda self: "http://" + self.get_host(JUPYTER_PORT))
```

### 3.2 Coverage of the E2B API (per e2b-dev/infra openapi.yml)

| E2B API | Status | Notes |
|---|---|---|
| sandbox: create (v1/v2), list (v1/v2), detail, delete, timeout, refreshes, connect (v1/v2), logs (v1/v2), metrics (single/batch), `/health` | Supported | metrics: current sample only |
| lifecycle events: `/events/sandboxes`, `/events/sandboxes/{id}` | Supported | Retention = K8s event TTL |
| pause, resume, snapshots, fork, `PUT /sandboxes/{id}/paused-retention` | 501 | Need checkpoint/restore, unavailable on kernel 5.4 ([07 §3.1](07-compatibility.md)) |
| event webhooks (`/events/webhooks*`) | No | |
| `PUT /sandboxes/{id}/network` (allowOut/denyOut, ...) | No | Needs per-sandbox egress rules in Workerlet |
| template management (`/templates*`, `/v2/templates*`, `/v3/templates`, tags, builds) | No | Templates are configured in the ConfigMap; no builds |
| api-keys, secrets, volumes, teams, admin, `/unstable/*` | No | Keys live in `apiKeys.json`; no teams |
| `Idempotency-Key`, `error_code` in errors | No | |

PTY (`sandbox.pty`) goes through envd and needs no ApiServer support; tested with e2b 2.21.1 (create, input, `/dev/pts/0`, resize, color output, kill).

---

## 4. Internal API (Workerlet)

### 4.1 Calling it

Listens on `:9090`. Every path except `/healthz` requires `X-Agent-Sandbox-Token: <internal token>` (`internalToken` in ConfigMap key `server.json`: ApiServer reads it via the API; Workers mount `server.json` at `/etc/agent-sandbox/apiserver/server.json` and the Workerlet reads it at startup). Missing or wrong token: `401`, plain-text body `unauthorized`.

`Authorization` is not used because data-plane requests pass through to envd, which uses `Authorization: Basic <user>:` to select the user. The Workerlet strips `X-Agent-Sandbox-Token` before forwarding.

To call it by hand, **exec into the Worker Pod and use localhost** (the token never leaves the Pod):

```bash
kubectl -n agent-sandbox exec -it <worker-pod> -- bash
T=$(python3 -c 'import json; print(json.load(open("/etc/agent-sandbox/apiserver/server.json"))["internalToken"])')
H="X-Agent-Sandbox-Token: $T"
W=localhost:9090
curl -s -H "$H" $W/internal/v1/sandboxes | python3 -m json.tool
```

### 4.2 Endpoints

| Method | Path | Body | Success |
|---|---|---|---|
| GET | `/healthz` | — | `200` (no token) |
| GET | `/internal/v1/sandboxes` | — | `200` `{"sandboxes": [Sandbox]}` (all owners; for operators) |
| GET | `/internal/v1/sandboxes/{id}` | — | `200` `Sandbox` |
| POST | `/internal/v1/sandboxes` | `CreateSandboxRequest` | `201` `{"sandbox": Sandbox}` |
| DELETE | `/internal/v1/sandboxes/{id}` | — | `204` |
| GET | `/internal/v1/status?since=<seq>&boot=<bootTime Unix ns>` | — | `200` `{"status": WorkerStatus, "anomalies": [WorkerAnomaly]}`: anomalies with seq > since; all retained ones if boot is not the current bootTime ([06 §7.2](06-workerscaler.md)) |
| GET | `/internal/v1/sandboxes/{id}/logs?maxBytes=N` | — | `200` text/plain: last N bytes at most (default 256 KiB, max 8 MiB), starting at a whole line; headers `X-Log-Truncated: true/false`, `Last-Modified` |
| GET | `/internal/v1/info` | — | `200` `{"version","runscVersion","cgroupVersion","bootTime","features":["logs","drain","status","workerMetrics","metrics","images"]}`; ApiServer uses `features` to know what an older Worker supports |
| GET | `/internal/v1/sandboxes/{id}/metrics` | — | `200` `SandboxMetrics` (sandboxID, timestamp, cpuCount, cpuUsedPct, memUsed, memTotal, memCache, diskUsed, diskTotal; cgroup CPU and memory, allocated writable-layer disk), from the latest 10 s round ([03 §9](03-workerlet.md)) |
| GET | `/internal/v1/sandboxes/metrics` | — | `200` array of `SandboxMetrics` for all running sandboxes on the Worker, from the latest round |
| GET | `/internal/v1/worker/metrics` | — | `200` `WorkerMetrics`: the Worker's own CPU, memory, disk and network usage, from the latest round (§4.3) |
| PUT | `/internal/v1/images` | `{"images": ["<ref>", ...]}` (full list, replaces the previous one) | `200` `ImagesStatus`; missing images are pre-pulled in the background ([03 §6.1](03-workerlet.md)) |
| GET | `/internal/v1/images` | — | `200` `{"desired":[{"ref","state":"pending\|pulling\|cached\|failed\|skipped","error"}],"cached":[...],"cacheBytes","maxBytes"}` |
| POST | `/internal/v1/drain` | `{"drain": bool}` | `200` `{"draining": bool, "sandboxes": int}` |
| ANY | `/proxy/{id}/{port}/{path...}` | pass-through (path escaping kept as sent; `%2F` stays `%2F`) | pass-through |

`drain`: WorkerScaler calls it before deleting a Worker ([06 §3.2](06-workerscaler.md)). While on, creates fail with `InsufficientCapacity` (`worker is draining`); existing sandboxes are unaffected. `sandboxes` is the current count (including ones being created). Drain by hand: `curl -s -H "$H" -XPOST $W/internal/v1/drain -d '{"drain":true}'`.

The internal API does not filter by owner: list returns every user's sandboxes on the Worker.

### 4.3 Schema

**Sandbox**

| Field | Type | Description |
|---|---|---|
| `sandboxID` | string | |
| `owner` | string | Hex sha256 of the API key (without `e2b_`); the raw key is not stored |
| `template` | string | |
| `image` | string | Template image |
| `cpuRequestMilli` / `cpuLimitMilli` | int | CPU request / limit in millicores ([03 §4](03-workerlet.md)). Requests count against Worker capacity, limits are cgroup caps |
| `memoryRequestMiB` / `memoryLimitMiB` | int | Memory request / limit |
| `ephemeralStorageLimitMiB` | int, optional | Writable layer cap; a backstop, not used for admission or scheduling. ApiServer always sets it (5120 = 5Gi when the template has none); when calling the Workerlet directly, 0 or absent = no cap |
| `ingressBandwidthBps` / `egressBandwidthBps` | int, optional | Bandwidth into / out of the sandbox, bit/s; 0 or absent = unlimited |
| `metadata` | map[string]string | |
| `envdAccessToken` | string | |
| `state` | string | `creating` or `running` |
| `ip` | string | Sandbox address inside the Worker Pod (`.4n+2`); valid only in that Pod, may repeat across Workers ([04 §1](04-network.md)) |
| `link` | string | Pod-side veth `asb<n>`; carries gateway `.4n+1` and the ingress tbf shaper |
| `startedAt` | RFC3339 | Start time by the Workerlet clock (compare with `bootTime`). The Workerlet keeps no expiry (ApiServer owns timeouts) |

**CreateSandboxRequest**: `sandboxID` (generated by ApiServer), `owner`, `template`, resource fields, `metadata`, `envdAccessToken` from `Sandbox`, plus:

| Field | Type | Description |
|---|---|---|
| `envVars` | map[string]string | Set through envd `/init` |
| `readyPorts` | []int | Ports besides envd that must accept connections before returning ([config reference](config/README.md)) |
| `image` | string | Required: template image; pulled first if not cached ([03 §6.1](03-workerlet.md)) |

Validation:
- The Worker part of `sandboxID` must equal this Worker's shortID (12-char suffix of the Worker Pod name).
- `owner`, `template` required.
- CPU and memory requests > 0 and request ≤ limit.
- An image pull failure returns `Internal` with the pull error in the message.

Create and delete responses carry no `WorkerStatus`.

**WorkerStatus** (returned by `GET /internal/v1/status`; WorkerScaler stores it in the Worker Lease annotation `agent-sandbox.github.io/worker-status`)

| Field | Description |
|---|---|
| `allocatable` | `{cpuMilli, memoryMiB, sandboxes}`: Pod requests − reserved; `sandboxes` is the count limit |
| `allocated` | Sum of sandbox requests |
| `maxLimit` | Per-sandbox limit cap: Pod limits − reserved (`sandboxes` unused) |
| `unschedulableReasons` | Why the Workerlet refuses new sandboxes for now; left out when it takes them. `MemoryPressure`: the sandboxes' memory is almost used up ([03 §4.2](03-workerlet.md)) |
| `images` | Cached template images (as referenced), most recently used first, up to 50; the scheduler prefers Workers that have the image |
| `bootTime` | Workerlet process start (RFC3339); sandboxes created before it are gone |
| `imageCache` | `{usedBytes, maxBytes, skipped[]}`: image cache usage; `skipped` = template images not pre-pulled because the cache is full |
| `observedAt` | Incremented on each change within the process (capacity, unschedulable reasons, image cache); with `bootTime` orders two statuses |

**WorkerMetrics** (`GET /internal/v1/worker/metrics`)

Workerlet samples the Worker every 10 s and returns the latest sample; CPU and network rates are averages over the 10 s before `timestamp`. Nothing is written to the Worker Lease. A part that cannot be read is left out: `cpu` and `memory` need the runsc runtime (cgroups), `pressure` needs cgroup v2 with PSI, `network` needs `/proc/net/dev`.

| Field | Description |
|---|---|
| `timestamp` | When the sample was taken |
| `cpu` | `{limitMilli, usedMilli}`: the Worker Pod's CPU limit and use (Workerlet and sandboxes); `{sandboxesLimitMilli, sandboxesUsedMilli}`: the same for the sandboxes' parent cgroup (limit = Pod limit − reserve); `sandboxesThrottledPct`: share of CPU periods in which the sandboxes were held back by their parent limit |
| `memory` | `{limitBytes, usedBytes}`: Pod limit and working set (usage − inactive page cache, as kubelet counts it); `cacheBytes`: page cache; `{sandboxesLimitBytes, sandboxesUsedBytes}`: the sandboxes' parent cgroup |
| `disk` | The node filesystem of the state directory (`path`), shared with every Pod on the node: `totalBytes`, `usedBytes`, `availableBytes`, `inodesTotal`, `inodesUsed`; this Worker's part of it: `imageCacheBytes` / `imageCacheMaxBytes`, `sandboxesUsedBytes` (all writable layers) |
| `network` | The Pod's interfaces, sandbox veths left out: `rxBytes`, `txBytes` (since the interfaces were created), `rxBytesPerSec`, `txBytesPerSec` |
| `pressure` | PSI of the Pod's cgroup, `{cpu, memory, io}` each `{some, full}`: percent of the last 10 s in which some (or all) tasks waited for the resource |
| `workerlet` | The Workerlet process: `goroutines`, `heapBytes`, `goMemoryLimitBytes`, `openFDs`, `maxFDs` |
| `sandboxes` | `{running, creating}` counts |

**WorkerAnomaly** ([06 §7.3](06-workerscaler.md))

| Field | Description |
|---|---|
| `seq` | Increments from 1 within the Workerlet process |
| `time` | When it happened |
| `kind` | `sandbox_oom_killed`, `sandbox_evicted`, `sandbox_exited`, `teardown_incomplete`, `image_cache_full`, `image_prefetch_failed` |
| `sandboxID` / `image` / `message` | When applicable |

### 4.4 Examples

List:

```json
{
  "sandboxes": [
    {
      "sandboxID": "e2e-v3xd05qhy96e-bcqyzzjjho8w",
      "owner": "<sha256>",
      "template": "limited",
      "image": "ghcr.io/agent-sandbox/sandbox-base:1.0.0",
      "cpuRequestMilli": 200, "cpuLimitMilli": 1000,
      "memoryRequestMiB": 256, "memoryLimitMiB": 1024,
      "ephemeralStorageLimitMiB": 512,
      "ingressBandwidthBps": 16000000, "egressBandwidthBps": 16000000,
      "metadata": {"user": "alice"},
      "envdAccessToken": "<token>",
      "state": "running",
      "startedAt": "2026-11-26T12:27:51.592493868+08:00"
    }
  ]
}
```

Create directly on a Worker (**debugging only**: bypasses ApiServer scheduling and auth; with an arbitrary owner no API key can see the sandbox):

```bash
curl -s -H "$H" -XPOST $W/internal/v1/sandboxes -d '{
  "sandboxID": "dbg0-<worker shortID>-docexample01", "owner": "debug", "template": "base",
  "image": "ghcr.io/agent-sandbox/sandbox-base:1.0.0",
  "cpuRequestMilli": 200, "cpuLimitMilli": 1000, "memoryRequestMiB": 256, "memoryLimitMiB": 1024,
  "ephemeralStorageLimitMiB": 2048, "ingressBandwidthBps": 50000000, "egressBandwidthBps": 20000000,
  "envdAccessToken": "tok"}'
# 201 {"sandbox": {...}}
```

envd through the proxy:

```bash
curl -s -o /dev/null -w "%{http_code}\n" -H "$H" $W/proxy/<sandboxID>/49983/health   # 204
```

### 4.5 Errors

Body `{"reason": "<Reason>", "message": "<text>", "exit": "<optional>"}`. `exit` appears only on NotFound when the sandbox exited on its own or was evicted within the last hour: `exited`, `oom_killed` or `evicted`. A data-plane proxy 404 also carries headers `X-Agent-Sandbox-Error` and `X-Agent-Sandbox-Exit`. ApiServer decides by `reason` only, never by status code, so a proxy's response with the same code is not misread.

| reason | HTTP | ApiServer action | Example message |
|---|---|---|---|
| `InvalidArgument` | 400 | Return 400 | `sandbox <id> does not belong to worker <shortID>`; `image ...: registry answered 401: ...` |
| `NotFound` | 404 | Return 404 | `sandbox nope not found` |
| `AlreadyExists` | 409 | Retry once with a new ID (should not happen) | `sandbox ... exists` |
| `InsufficientCapacity` | 503 | Retry on another Worker | `limits cpu=8000m mem=64MiB exceed the worker's limits cpu=2000m mem=4096MiB`; `requests cpu=..., free cpu=...` |
| `Internal` | 500 | Return 500 | runsc, network and other internal errors |

Proxy cannot reach the sandbox port: `502`, plain-text `sandbox port unreachable: ...`.

---

## 5. Admin API (ApiServer)

For administrators and a management UI. Every endpoint needs the header `X-Agent-Sandbox-Token: <internal token>` (the same token as the Workerlet internal API); a missing or wrong token returns `401`. Any replica answers.

```bash
T=$(kubectl -n agent-sandbox get cm agent-sandbox-apiserver -o jsonpath='{.data.server\.json}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["internalToken"])')
ADMIN=http://<apiserver>:10000
```

| Method and path | Description |
|---|---|
| `GET /admin/v1/workerscaler` | WorkerScaler status ([§5.1](#51-workerscaler-status)) |
| `GET /admin/v1/sandboxes` | Every sandbox of every API key, paged ([§5.2](#52-sandboxes)) |
| `GET`, `DELETE /admin/v1/sandboxes/{id}` | One sandbox; force delete |
| `GET /admin/v1/workers/metrics` | Every Worker's usage ([§5.5](#55-worker-metrics)) |
| `GET`, `PUT`, `DELETE /api/v1/config/...` | Read and edit the configuration ([§5.3](#53-config-api)) |
| `GET /ui/` | Web console ([§5.4](#54-web-console)); static files, no token |

### 5.1 WorkerScaler status

`GET /admin/v1/workerscaler`. Any replica answers with the same computation. `recentActions`, `leaderInfo` and `lifecycleScan` come from the leader's Lease and its state Lease ([11 §4.1](11-sandbox-lifecycle.md)), so every replica shows the same (`leader` says whether the answering replica is the leader).

```bash
curl -s -H "X-Agent-Sandbox-Token: $T" $ADMIN/admin/v1/workerscaler
```

Example (abridged):

```json
{
  "enabled": true,
  "leader": true,
  "pools": [
    {
      "name": "e2e",
      "config": {
        "minWorkers": 1, "maxWorkers": 3, "targetUtilizationPercent": 60,
        "minFree": {"sandboxes": 0, "cpuMilli": 0, "memoryMiB": 0},
        "scaleDownUnneededTime": "1m0s"
      },
      "workers": {"total": 2, "ready": 1, "pending": 1, "cordoned": 0, "failed": 0, "deleting": 0, "outdated": 0},
      "capacity":  {"cpuMilli": 1500, "memoryMiB": 3584, "sandboxes": 2000},
      "allocated": {"cpuMilli": 0, "memoryMiB": 0, "sandboxes": 0},
      "free":      {"cpuMilli": 1500, "memoryMiB": 3584, "sandboxes": 2000},
      "waiting":   {"cpuMilli": 0, "memoryMiB": 0, "sandboxes": 0},
      "utilizationPercent": {"cpu": 0, "memory": 0, "sandboxes": 0},
      "desiredWorkers": 1,
      "desiredReason": "minWorkers 1",
      "plan": "steady",
      "templateHash": "3f9a1c07be",
      "workerList": [
        {
          "name": "e2e-7lbmj", "node": "<node>", "state": "ready", "created": "2026-11-26T14:36:53+08:00",
          "allocatable": {"cpuMilli": 750, "memoryMiB": 1792, "sandboxes": 1000},
          "allocated": {"cpuMilli": 0, "memoryMiB": 0, "sandboxes": 0},
          "restarts": 0,
          "templateHash": "3f9a1c07be",
          "imageCache": {"usedBytes": 4400000000, "maxBytes": 214748364800},
          "images": ["registry.example.com/sandbox/base:1.2"],
          "emptyFor": "42s"
        },
        {"name": "e2e-dwc6j", "node": "<node>", "state": "pending", "...": "..."}
      ]
    }
  ],
  "recentActions": [
    {"time": "2026-11-26T14:36:53+08:00", "pool": "e2e", "kind": "create", "worker": "e2e-7lbmj", "reason": "desired 2 (cpu utilization target 60%)"},
    {"time": "2026-11-26T14:34:20+08:00", "pool": "e2e", "kind": "delete", "worker": "e2e-k84s2", "reason": "still empty after cordon"}
  ]
}
```

| Field | Description |
|---|---|
| `workers` | Worker counts by state. `ready` schedulable; `pending` created, not ready; `cordoned` scaling down; `outdated` built from an old podTemplate (including retiring ones, [06 §8](06-workerscaler.md)) |
| `capacity` / `allocated` / `free` | By requests. Capacity = sum of ready allocatable + pending count × average per-Worker capacity |
| `waiting` | Summed requests of creates that found no Worker with room and are waiting for capacity (up to `createTimeout`). Counted as demand on top of `allocated`, so the pool scales up for them, from zero too. Only creates on the leader replica are counted, and only in the first pool |
| `utilizationPercent` | allocated ÷ capacity per dimension; any dimension above `targetUtilizationPercent` scales up |
| `desiredWorkers` / `desiredReason` | Desired ready + pending count and the deciding rule (e.g. `cpu utilization target 60%`, `minWorkers 1`, `memory minFree 8192`) |
| `plan` | What the next check will do: `steady`, `create 1`, `cordon <name>`, `delete <name>`, `uncordon <name>`, `cleanup <name>`, `capped by maxWorkers`; during template rollover `retire <name>`, `create 1 (replaces outdated <name>)`, `template rollover waits for room under maxWorkers` |
| `templateHash` | Hash of the pool's current podTemplate; each Worker has its own `templateHash`, old ones flagged `outdated: true` ([06 §8](06-workerscaler.md)) |
| `workerList[].state`, `created` | State as counted in [06 §3.2](06-workerscaler.md) (`ready`, `pending`, `cordoned`, `failed`, `deleting`); the Pod's creation time |
| `workerList[].unschedulableReasons` | Why the Worker refuses new sandboxes for now (e.g. `MemoryPressure`), from its Lease status; left out when it takes them. `state` stays `ready` ([06 §3.2](06-workerscaler.md)) |
| `workerList[].imageCache`, `images` | From the Worker's Lease status: image cache usage and the cached images, most recently used first (up to 50) |
| `workerList[].emptyFor` | How long the Worker has been empty; reaching `scaleDownUnneededTime` reclaims it |
| `recentActions` | The last 100 actions of the leader (create, cordon, uncordon, retire, delete, cleanup), oldest first, with `error` on failure. Kept in the state Lease, so a leader change or restart does not lose them |
| `leaderInfo` | The election Lease: `holder` (Pod name), `self` (the answering replica leads), `since` (acquired), `renewedAt`, `transitions` (leader changes since the Lease was created). Absent if the Lease cannot be read |
| `lifecycleScan` | The leader's last timeout scan ([11 §3.4](11-sandbox-lifecycle.md)): `at`, `tookMs`, `records` (checked), `timedOut` and `idleDeleted` (sandboxes deleted), `failed` (retried next scan). Written when it deleted or failed something, else at most every 30 s; absent before the first scan |

Pool labels not in the config (e.g. a hand-made Worker with another pool name) are listed too, with empty `config` and `plan` `not managed: ...`.

### 5.2 Sandboxes

Unlike the public API ([§2](#2-public-control-plane-e2b-compatible)), which shows a caller only the sandboxes of its own API key, these endpoints cover every key, so an administrator can see and remove any sandbox.

**List**: `GET /admin/v1/sandboxes`

| Query | Description |
|---|---|
| `page` | Page number from 1 (default 1) |
| `pageSize` | 1–100 (default 30) |
| `worker`, `keyName`, `template` | Exact match |
| `state` | `creating` or `running` (repeatable or comma-separated) |
| `metadata` | URL-encoded `k=v&k2=v2`; all must match |

An invalid `page` or `pageSize` returns `400`. Sandboxes are ordered by start time, then ID, so the same data always pages the same way. The list reads the replica's cache ([§2.8](#28-consistency)), and a sandbox created or deleted while someone pages may repeat or be skipped at a page boundary: refresh the list.

```bash
curl -s -H "X-Agent-Sandbox-Token: $T" "$ADMIN/admin/v1/sandboxes?page=1&pageSize=30&keyName=alice"
```

```json
{
  "items": [
    {
      "sandboxID": "alice-v3xd05qhy96e-bcqyzzjjho8w",
      "keyName": "alice",
      "template": "base",
      "image": "ghcr.io/agent-sandbox/sandbox-base:1.0.0",
      "worker": "default-v3xd05qhy96e",
      "resources": {"cpuRequestMilli": 250, "cpuLimitMilli": 1000, "memoryRequestMiB": 512, "memoryLimitMiB": 1024, "ephemeralStorageLimitMiB": 5120},
      "state": "running",
      "startedAt": "2026-12-09T08:48:02Z",
      "endAt": "2026-12-09T08:53:02Z",
      "lastActiveAt": "2026-12-09T08:49:10Z",
      "idleTimeoutSeconds": 600,
      "metadata": {"user": "alice"}
    }
  ],
  "total": 42,
  "page": 1,
  "pageSize": 30
}
```

`total` counts all sandboxes matching the filters, so a UI can compute the number of pages. A page past the end has empty `items`. `endAt` is absent for a permanent sandbox. The `owner` hash and `envdAccessToken` are never returned.

**Get**: `GET /admin/v1/sandboxes/{id}` → `200` with one item as above; `404` if missing. Read directly, not from the cache.

**Delete**: `DELETE /admin/v1/sandboxes/{id}` → `204`; `404` if missing; `502` if the Worker could not be reached (the record is kept, retry). It deletes as a normal delete does ([11 §3](11-sandbox-lifecycle.md)); the killed event has `kill_reason: admin` and the caller's address in `source`.

### 5.3 Config API

Read and edit the settings that apply without a restart. `server.json` (listen address, leader lease name, internal token) is not exposed: it is read at startup only.

The ConfigMap `agent-sandbox-apiserver` stays the single source of truth. A write validates the whole ConfigMap exactly as a `kubectl edit` would (unknown fields and invalid values are errors), writes it, and every replica applies it through its ConfigMap watch within seconds. A write therefore returns when the ConfigMap holds the change; a `GET` on another replica may show the old value for a moment. A restart keeps the change. The ApiServer's Role needs `update` on that ConfigMap (`deploy/agent-sandbox.yaml`).

| Method and path | Description |
|---|---|
| `GET /api/v1/config` | The running configuration: `runtime`, `templates`, `workerScaler`, `apiKeys` |
| `GET` / `PUT /api/v1/config/runtime` | Read / replace `runtime.json` |
| `GET` / `PUT /api/v1/config/templates` | Read / replace `templates.json` (the whole set) |
| `GET` / `PUT` / `DELETE /api/v1/config/templates/{name}` | One template; the others stay as written. The name is 1–63 chars of letters, digits, `.`, `_`, `-`, starting with a letter or digit (checked on write only). The default template cannot be deleted |
| `GET` / `PUT /api/v1/config/workerscaler` | Read / replace `workerScaler.json` |
| `GET` / `PUT /api/v1/config/apikeys` | Read / replace `apiKeys.json` (the whole list) |
| `PUT` / `DELETE /api/v1/config/apikeys/{name}` | One API key; body `{"key": "...", "metadata": {...}}` |

The request body of a `PUT` is the document as described in the [config reference](config/README.md); a replace is the whole document, so omitted fields return to their defaults. API keys are shown masked (`e2b_****`) by every read and write, so a read cannot be written back: use the per-key `PUT`.

Errors use the E2B error body: `400` invalid body or the resulting configuration is invalid (the message names the problem; nothing is written), `401` token, `404` unknown template or API key, `409` the ConfigMap kept changing concurrently (retry), `501` editing not enabled.

```bash
curl -s -H "X-Agent-Sandbox-Token: $T" $ADMIN/api/v1/config/runtime
curl -s -X PUT -H "X-Agent-Sandbox-Token: $T" -d '{"logLevel": "debug"}' $ADMIN/api/v1/config/runtime
curl -s -X PUT -H "X-Agent-Sandbox-Token: $T" \
  -d '{"image": "registry/img:1", "limits": {"cpu": "2", "memory": "4Gi"}}' $ADMIN/api/v1/config/templates/large
curl -s -X DELETE -H "X-Agent-Sandbox-Token: $T" $ADMIN/api/v1/config/templates/large
```

### 5.4 Web console

The ApiServer serves the web console ([`ui/`](../ui/README.md)) at `http://<host>/ui/`, through the same Service and Ingress as the API. The files themselves need no credential; the console asks for the internal token (administrator view) and sends it with its API calls, as above.

- The files come from the directory given by `--ui-dir` (default `ui/dist`, relative to the working directory; in the image: `/ui/dist`, built by `make ui`). If the directory is missing, `/ui/` answers `404` and everything else works as usual.
- `GET /ui` redirects to `ui/` with a relative `Location`, so a path prefix added by a reverse proxy in front is kept. The console uses relative asset paths and hash routing, so it works under any prefix.
- Directories are not listed (`404`).

### 5.5 Worker metrics

`GET /admin/v1/workers/metrics` asks every Worker for its latest usage sample (`GET /internal/v1/worker/metrics`, [§4.3](#43-schema)), in parallel, and returns them ordered by name. Nothing is stored; each call reads the Workers again. A Worker that is not running, cannot be reached, or runs a Workerlet without this API has `error` and no `metrics`. The web console shows the result on the Workers page.

```bash
curl -s -H "X-Agent-Sandbox-Token: $T" $ADMIN/admin/v1/workers/metrics
```

```json
{
  "workers": [
    {
      "worker": "default-v3xd05qhy96e",
      "metrics": {
        "timestamp": "2026-12-22T08:00:00Z",
        "cpu": {"limitMilli": 8000, "usedMilli": 2350, "sandboxesLimitMilli": 7000, "sandboxesUsedMilli": 2100, "sandboxesThrottledPct": 0},
        "memory": {"limitBytes": 17179869184, "usedBytes": 6442450944, "cacheBytes": 2147483648, "sandboxesLimitBytes": 12884901888, "sandboxesUsedBytes": 5368709120},
        "disk": {"path": "/var/lib/agent-sandbox/sandboxes", "totalBytes": 214748364800, "usedBytes": 64424509440, "availableBytes": 150323855360,
                 "inodesTotal": 13107200, "inodesUsed": 412000, "imageCacheBytes": 9448928051, "imageCacheMaxBytes": 214748364800, "sandboxesUsedBytes": 734003200},
        "network": {"rxBytes": 81234567, "txBytes": 12345678, "rxBytesPerSec": 52000, "txBytesPerSec": 8100},
        "pressure": {"cpu": {"some": 1.2, "full": 0}, "memory": {"some": 0, "full": 0}, "io": {"some": 0.4, "full": 0.1}},
        "workerlet": {"goroutines": 312, "heapBytes": 48234496, "goMemoryLimitBytes": 3221225472, "openFDs": 410, "maxFDs": 1048576},
        "sandboxes": {"running": 21, "creating": 0}
      }
    },
    {"worker": "default-k84s2abcdefg", "error": "not running"}
  ]
}
```
