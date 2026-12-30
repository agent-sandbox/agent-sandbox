# Environment variables and command-line flags

## ApiServer (agent-sandbox)

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `POD_NAMESPACE` | `agent-sandbox` | Namespace it runs in: Workers, Leases, events and the ConfigMap are all there. The deployment sets it with the Downward API (`metadata.namespace`) |
| `KUBERNETES_SERVICE_HOST` / `KUBERNETES_SERVICE_PORT` | set by Kubernetes | In-cluster access to the Kubernetes API (client-go); needed unless `-kubeconfig` is given |

### Command-line flags

None.

## Workerlet (agent-sandbox-worker)

Workerlet reads no file and takes no flags: every setting is an environment variable of the `workerlet` container, set in the pool's `podTemplate` like any other K8s workload (`env:` of the container). Unset or empty means the default. Variables are read once at startup, and they are part of the `podTemplate`, so changing one rolls the pool's Workers ([06 §8](../06-workerscaler.md)). A wrongly typed value (`WORKERLET_IMAGE_CACHE_MAX_GIB=lots`) stops Workerlet at startup with the variable named; whether a value makes sense (a negative cache size, say) is not checked, unless noted below. Booleans are `true` / `false`; durations are Go durations (`10s`, `5m`).

```json
"env": [
  {"name": "WORKERLET_IMAGE_CACHE_MAX_GIB", "value": "40"},
  {"name": "WORKERLET_LOG_LEVEL", "value": "debug"},
  {"name": "SANDBOX_ALLOW_SUID", "value": "true"}
]
```

### Pod identity and resources (required; Downward API)

| Variable | Description |
|---|---|
| `POD_UID` | `metadata.uid`. Required |
| `POD_NAME` | `metadata.name`, must be `<pool>-<12 [a-z0-9]>` (WorkerScaler names Workers so; its suffix is the Worker segment of sandbox IDs) |
| `CPU_REQUEST` / `CPU_LIMIT` | The Pod's CPU request and limit, `resourceFieldRef` with divisor `1m`. Required |
| `MEMORY_REQUEST` / `MEMORY_LIMIT` | The Pod's memory request and limit, `resourceFieldRef` with divisor `1Mi`. Required |

Capacity works as in the Kubernetes scheduler: the sum of sandbox requests stays within the Pod's requests minus the reserve; each sandbox's limits stay within the Pod's limits minus the reserve, and limits may overcommit ([03 §4](../03-workerlet.md)).

### Workerlet

| Variable | Default | Description |
|---|---|---|
| `WORKERLET_LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error` |
| `WORKERLET_LISTEN` | `:9090` | Listen address of the internal API and the data-plane proxy (the ApiServer calls this port; requests need the internal token) |
| `WORKERLET_INTERNAL_TOKEN_FILE` | `/etc/agent-sandbox/apiserver/server.json` | File holding the internal token: the ApiServer ConfigMap's `server.json` mounted by the `podTemplate` (its `internalToken` is read), or a file holding just the token |
| `WORKERLET_RUNTIME` | `runsc` | `runsc` (production, gVisor) \| `fake` (no real sandboxes; control-plane development) |
| `WORKERLET_NETWORK` | `sandbox` | `sandbox` (one netns and IP per sandbox, Linux) \| `dev` (forward everything to `WORKERLET_DEV_TARGET`; development) |
| `WORKERLET_DEV_TARGET` | `""` | Where data-plane requests go when the network is `dev` (`host:port`) |
| `WORKERLET_RUNSC_PATH` / `WORKERLET_RUNSC_ROOT` | `/usr/local/bin/runsc` / `/run/agent-sandbox/runsc` | The runsc binary and its state directory |
| `WORKERLET_STATE_DIR` | `/var/lib/agent-sandbox/sandboxes` | Per-sandbox bundle, writable layer and output log (on the Worker's emptyDir) |
| `WORKERLET_RUN_DIR` | `/run/agent-sandbox` | Netns mount points and per-sandbox runtime files (resolv.conf, hosts, ...) |
| `WORKERLET_IMAGE_CACHE_DIR` | `/var/lib/agent-sandbox/images` | Template image cache (pulled and unpacked locally, shared read-only by sandboxes) |
| `WORKERLET_IMAGE_CACHE_MAX_GIB` | `200` | Cap on the unpacked images (GiB). Above it, the least recently used images that no sandbox uses and no template lists are removed. Listed images are kept; when the cache is full no new ones are prefetched (an `image_cache_full` anomaly is recorded). Set it below the disk you have ([production.md](../production.md)) |
| `WORKERLET_IMAGE_PULL_TIMEOUT` | `10m` | Timeout of one image pull |
| `WORKERLET_IMAGE_INSECURE` | `false` | Reach registries over plain HTTP instead of HTTPS (test registries only) |
| `WORKERLET_SKIP_ENVD_INIT` | `false` | Skip envd's `/init` call (images without envd; development) |
| `WORKERLET_ENVD_READY_WAIT` | `10s` | How long a create waits for envd to become ready |
| `WORKERLET_READY_PORTS_WAIT` | `1m` | How long a create then waits for the template's `readyPorts` to accept connections |
| `WORKERLET_MAX_SANDBOXES` | `1000` | Most sandboxes on one Worker |
| `WORKERLET_RESERVED_CPU_MILLI` / `WORKERLET_RESERVED_MEMORY_MIB` | `1000` / `4096` | CPU and memory kept for the Workerlet itself (and the runsc commands it runs); sandboxes cannot use them. The Workerlet's Go soft memory limit is 75% of the reserved memory |
| `WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT` | `5` | Memory eviction threshold: when less than this percentage of the sandboxes' memory (Pod limit − reserve) is available, the Workerlet refuses new sandboxes and evicts the sandbox that is furthest above its memory request. The refusal ends when twice the threshold is available. An integer from 0 to 25, checked at startup; `0` turns it off ([03 §4.2](../03-workerlet.md)) |

### Sandboxes

| Variable | Default | Description |
|---|---|---|
| `SANDBOX_SYS_ADMIN` | `false` | Gives sandboxes CAP_SYS_ADMIN inside gVisor, for mounts such as s3fs over FUSE ([03 §6](../03-workerlet.md)) |
| `SANDBOX_ALLOW_SUID` | `false` | Setuid and setgid bits take effect in sandboxes (runsc `--allow-suid`), so `sudo` and `su` work for a non-root user, given a `sudo` in the image and a sudoers entry. Off by default: without it runsc ignores the bits (`sudo: effective uid is not 0`). A user can then become root inside the sandbox; this is limited to gVisor's kernel (the same trade-off as `SANDBOX_SYS_ADMIN`, [03 §6](../03-workerlet.md)) |
| `SANDBOX_SUBNET` | `10.250.0.0/16` | Sandbox address range, one /30 per sandbox. Only meaningful inside the Worker Pod; every Worker may use the same range |
| `SANDBOX_DENIED_CIDRS` | `""` | Comma-separated ranges added to the built-in egress deny list. Built in: 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4, and the node's own IP (env `HOST_IP`) |
| `SANDBOX_ALLOWED_PRIVATE_TCP` | `""` | Comma-separated RFC 1918 IPv4:port pairs for outbound TCP from every sandbox on this Worker. Requires IPv4 `HOST_IP`. Invalid or conflicting entries fail startup. See [private TCP destinations](../04-network.md#private-tcp-destinations) |
| `SANDBOX_DNS` | `""` | Comma-separated upstream nameservers of Workerlet's DNS relay, which sandboxes resolve through; empty: the Worker Pod's `/etc/resolv.conf` (usually right) |
| `SANDBOX_ARGS` | `/usr/bin/tini -- /usr/local/bin/entrypoint.sh` | Command (split on spaces) used only for an image without Entrypoint and Cmd |
| `SANDBOX_ENV` | `PATH`, `LANG`, `LC_ALL`, `ENVD_EXTRA_ARGS=-isnotfc` | Base environment of sandbox processes, one `KEY=VALUE` per line; the image's ENV and the create's `envVars` override it. The template's `entrypoint.sh` passes `ENVD_EXTRA_ARGS` to envd: `-isnotfc` means not in Firecracker, so no MMDS polling and logs go to stdout. A template image that sets its own `ENVD_EXTRA_ARGS` replaces this value, so it must include `-isnotfc`. The list is replaced as a whole |
| `SANDBOX_LOG_MAX_MIB` | `4` | Cap of each sandbox's output log file (MiB); above it the file is rotated once (at most about twice this per sandbox) |
| `SANDBOX_OVERHEAD_MIB` | `0` | Memory each sandbox uses outside its own cgroup, added to its memory request. gVisor's sentry and gofer run inside the sandbox cgroup, so 0 |
