# Configuration reference

| File | Component | Contents |
|---|---|---|
| [apiserver/](apiserver) | ApiServer (including WorkerScaler) | One file per key of the ConfigMap `agent-sandbox-apiserver`; fields are described below |
| [env.md](env.md) | All | Environment variables and command-line flags; all Workerlet settings are here |

The files list every field with its program default, except for examples (templates, `workerScaler.json` pools, API keys, the token) noted below. In practice, write only the fields you change; the others keep their defaults. A unit test in `pkg/config` parses them, so a misspelled field or a drifted default fails the build.

## ApiServer: ConfigMap `agent-sandbox-apiserver`

One JSON document per key:

| Key | Contents | Takes effect |
|---|---|---|
| [`server.json`](apiserver/server.json) | `listen`, `leaderLeaseName`, `internalToken`. Required (it holds the token) | **Restart the ApiServer**; for `internalToken`, also recreate the Workers |
| [`runtime.json`](apiserver/runtime.json) | Log level, timeouts, scheduling, default template | Within seconds of an edit |
| [`templates.json`](apiserver/templates.json) | Sandbox templates: template name → template | Within seconds of an edit |
| [`workerScaler.json`](apiserver/workerScaler.json) | Worker pools and automatic scaling | Within seconds of an edit |
| [`apiKeys.json`](apiserver/apiKeys.json) | E2B API keys | Within seconds of an edit |

The hot-reloadable keys can also be read and edited over HTTP: [`/api/v1/config`](../05-api.md) (a write goes to this ConfigMap, so everything below applies to it too).

Rules:
- Omitted keys and fields keep the program defaults; unknown keys and fields are errors, so a typo is reported instead of being silently ignored. The keys of the former layout (`config.json`, `api-keys`, `internal-token`) are reported with the key that replaced them.
- The ConfigMap is validated as a whole: an invalid edit to any key is logged as an error naming the key, and the running configuration stays in effect, including the keys that were valid.
- `templates.json` replaces the default templates as a whole; it is not merged with them.
- Every template and API key accepts `metadata`: free-form string pairs, kept but not interpreted, for future use.
- Workers mount `server.json` and read `internalToken` from it at startup.
- Keys and fields are Go-style camelCase (including `limits.ephemeralStorage`).

### How it is loaded

Configuration is **built-in defaults + the ConfigMap**; there is no local config file. The ConfigMap must exist, and its namespace is the Pod's `POD_NAMESPACE`. It is a ConfigMap rather than a Secret so it can be edited as plain text (`kubectl edit`). Anyone who can read ConfigMaps in the namespace (for example through the built-in `view` role) can see the API keys and the token, so restrict namespace read access. The same trade-off applies to the sandbox records, which hold each sandbox's envd access token ([11 §2](../11-sandbox-lifecycle.md)).

The ApiServer **watches the ConfigMap** with an informer (RBAC: configmaps get/list/watch), so an edit applies in about 1 s without waiting for the kubelet to sync a mounted file. Each change is parsed and validated, then swapped in as a whole; if it is invalid, the running configuration stays and an error is logged (`config changed but is invalid`) naming the key and field. A request uses one configuration snapshot from start to end. A change to `server.json` is only logged as a warning: it needs a restart.

What is checked, all together (keys refer to each other, for example `defaultTemplate` must exist in `templates.json`):
- `internalToken` at least 16 chars and not a placeholder; `logLevel` one of `debug`/`info`/`warn`/`error`.
- `workerTimeout` and `createTimeout` above 0; `scheduler.strategy` one of `MostAllocated`/`LeastAllocated`; `scheduler.topK` and `maxAttempts` at least 1.
- `0 < defaultTimeoutSeconds ≤ maxTimeoutSeconds`; `defaultTemplate` exists.
- Each template has `image` and `limits.cpu`/`limits.memory`.
- Pool names are required and unique, and `minWorkers ≤ maxWorkers`.
- API key `name` and `key` are required and unique, and the key is not a placeholder.

A removed API key gets 401 at once.

### Templates

`image` can be any OCI image the Workers can reach. The Workerlet pulls and caches it, and the image's Entrypoint/Cmd, ENV and WorkingDir apply ([03 §6.1](../03-workerlet.md)). Several templates may share an image at different sizes. Any Worker can run any template; the scheduler prefers Workers that already cache the image. Resource semantics (requests are summed, limits may overcommit) are in [03 §4](../03-workerlet.md), the writable layer in [03 §6](../03-workerlet.md) and bandwidth in [04 §2.1](../04-network.md).

**`readyPorts`**: if a template serves ports besides envd (for example the code interpreter on 49999), declare them. After envd is ready and `/init` is done, the Workerlet waits until each port accepts TCP connections (up to `readyPortsWait`, default 60 s) before create returns; on timeout the sandbox is destroyed and the create fails. The reason: the SDK calls `run_code()` right after `Sandbox.create()` without retrying, so an unready port means `connection refused` (Jupyter and the code server take about 17 s to start at 500m CPU).

### Fields

`server.json` (read at startup):

| Field | Default | Description |
|---|---|---|
| `listen` | `:10000` | Listen address |
| `leaderLeaseName` | `agent-sandbox-apiserver-leader` | Name of the leader-election Lease |
| `internalToken` | — | Required. Token between the ApiServer and the Workerlets, at least 16 chars (`openssl rand -hex 32`) |

`runtime.json`:

| Field | Default | Description |
|---|---|---|
| `logLevel` | `info` | `debug` \| `info` \| `warn` \| `error` |
| `workerTimeout` | `5s` | Timeout of one call to a Workerlet, except create (`createTimeout`) and delete (always 20 s, [11 §3.3](../11-sandbox-lifecycle.md)) |
| `createTimeout` | `2m` | Upper bound on a whole create: waiting for capacity (including scaling up a new Worker), pulling the image, starting, and waiting for ready ports. Answers 503 when reached. Keep it below the gateway's read timeout |
| `scheduler.strategy` | `MostAllocated` | `MostAllocated`: fill the busiest Workers first (makes scale-down easier); `LeastAllocated`: prefer idle Workers |
| `scheduler.topK` | `3` | Pick one of the K best-scoring Workers at random, so that concurrent creates do not all land on one Worker |
| `scheduler.maxAttempts` | `3` | Workers tried per round (the next one is tried when one rejects or cannot be reached) |
| `defaultTemplate` | `base` | Template used when a create names none; must be in `templates.json` |
| `defaultTimeoutSeconds` | `300` | Lifetime when a create gives no timeout; also used by refresh without a duration |
| `maxTimeoutSeconds` | `3600` | Upper bound of timeout and `metadata.idleTimeout`; larger values are rejected with 400 |
| `envdVersion` | `0.2.10` | envd version reported to SDKs by the E2B API (SDKs enable features by it); should match the envd in the images |

`templates.json` (an object: template name → template; the default is one template `base`):

| Field | Default | Description |
|---|---|---|
| `image` | — | Required. The OCI image the sandbox runs; a Worker pulls and caches it on first use, and template images are also prefetched |
| `requests.cpu` / `.memory` | same as limits | Capacity held on the Worker (admission and scheduling use it) |
| `limits.cpu` / `.memory` | — | Required. The sandbox's cgroup caps; may overcommit |
| `limits.ephemeralStorage` | `5Gi` | Size cap of the sandbox's writable layer (ENOSPC inside when full); not used for scheduling |
| `bandwidth.ingress` / `.egress` | `0` (none) | Bandwidth into / out of the sandbox in bit/s; quantities such as `100M` work; at least 64k |
| `readyPorts` | `[]` | Ports besides envd that must accept connections before create returns, e.g. `[49999]` for the code interpreter |
| `metadata` | `{}` | Free-form string pairs, not interpreted |

`workerScaler.json`:

| Field | Default | Description |
|---|---|---|
| `enabled` | `false` | Automatic scaling. When off, the scaler only observes (the status API shows its plan); Worker maintenance continues (status pulls, Lease writes, image lists, events) |
| `interval` | `10s` | Interval between periodic passes; creates, capacity changes and config edits also trigger a pass at once |
| `pools[]` | `[]` | Worker pools. None by default; the `default` pool in the file is an example, the same as in `deploy/agent-sandbox.yaml` |
| `pools[].name` | — | Required; a DNS label of at most 50 chars. Worker Pods are named `<name>-<12 random chars>` |
| `pools[].minWorkers` | `0` | Minimum number of Workers |
| `pools[].maxWorkers` | `0` (no limit) | Maximum number of Workers |
| `pools[].targetUtilization` | `60` | Target utilization (%): scale up when CPU, memory or sandbox count exceeds it. `100` turns it off |
| `pools[].minFree.cpuMilli` / `.memoryMiB` / `.sandboxes` | `0` | Floor on free capacity (absolute); scale up when below it. `0` disables the check |
| `pools[].scaleDownUnneededTime` | `10m` | A Worker with no sandbox for this long is scaled down |
| `pools[].podTemplate` | — | The Worker Pod: image, resources (keep requests equal to limits), security context, Downward API environment, mounts for `server.json` (the internal token) and registry credentials. The example is the production template; the environment the Workerlet needs is in [env.md](env.md). A change applies to new Workers, and existing Workers are replaced one at a time without losing sandboxes: a replacement is created first, then the old Worker takes no new sandboxes and is deleted once its sandboxes are gone. Changing only the content behind an image tag is not detected: use digests or new tags |

`apiKeys.json` (an array; the default is none, so every E2B API request is rejected):

| Field | Default | Description |
|---|---|---|
| `name` | — | Required, unique; 1–10 chars of `[a-z0-9-]`, not starting or ending with `-`. Starts the IDs of that key's sandboxes |
| `key` | — | Required, unique. An `e2b_` prefix is ignored when matching (SDKs add it) |
| `metadata` | `{}` | Free-form string pairs, not interpreted |

### Workerlet settings

Workerlet is configured by environment variables of its container in the pool's `podTemplate`, not by pool fields: see [env.md](env.md#workerlet-agent-sandbox-worker). They are part of the `podTemplate`, so changing one rolls the pool's Workers like any other template change ([06 §8](../06-workerscaler.md)).
