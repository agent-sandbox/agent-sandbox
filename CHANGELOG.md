# Changelog

Versions follow [Semantic Versioning](https://semver.org/); tags have no `v` prefix (e.g. `2.0.0`). A release tag publishes `ghcr.io/agent-sandbox/agent-sandbox:<tag>` and `ghcr.io/agent-sandbox/agent-sandbox-worker:<tag>` (and moves `latest`); the ApiServer and Worker images of a release always share its version.

## 2.0.0-rc.2 - Unreleased

- **Added: eviction under memory pressure.** When less than 5% of a Worker's sandbox memory is available, Workerlet evicts the sandbox furthest above its memory request; sandboxes within their request are not evicted. Until memory recovers, the Worker takes no new sandboxes and WorkerScaler counts it as full. The next use of an evicted sandbox returns 404 with the reason. Set the threshold with `WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT` (`0` turns it off) ([03 §4.2](docs/03-workerlet.md#42-memory-pressure-and-eviction)).
- **Added: why a Worker takes no new sandboxes.** The admin API (`unschedulableReasons`) and the web console show the reason, for example `MemoryPressure` ([05 §5.1](docs/05-api.md#51-workerscaler-status)).
- **Fixed: leftover processes.** A create that is canceled or times out no longer leaves gVisor processes running. Deleting a sandbox also kills any process left in its cgroup.
- **Fixed: 502 on a slow delete.** ApiServer now waits up to 20 s for a sandbox to be deleted, instead of `workerTimeout` (5 s). Deleting a sandbox while it writes GiBs of data no longer returns an error.
- **Docs**: why Worker capacity counts requests, not limits ([03 §4.1](docs/03-workerlet.md#41-why-capacity-counts-requests)).

## 2.0.0-rc.1 - 2026-12-22

First release of v2, a redesign of [v1](https://github.com/agent-sandbox/agent-sandbox/tree/releases-v1.x) (1.0.x): many gVisor sandboxes per Worker Pod instead of one Pod per sandbox.

- **Isolation**: one gVisor sandbox per sandbox in unprivileged Worker Pods without a ServiceAccount token; per-sandbox CPU, memory, writable-layer and bandwidth limits; a network address per sandbox with a blocklist for internal destinations; each API key sees only its own sandboxes.
- **E2B compatible**: control plane (create, list, get, connect, timeout and refresh, kill, logs, metrics, lifecycle events) and data plane through envd (commands, files, PTY, `e2b-code-interpreter`).
- **Kubernetes only**: no database or CRDs. Sandbox records are Leases, history is Kubernetes Events, configuration is one ConfigMap, hot-reloaded; config API to read and edit it ([05 §5.3](docs/05-api.md#53-config-api)).
- **WorkerScaler**: built into the ApiServer leader; keeps each Worker pool at its target utilization, drains and removes idle Workers, rolls Workers to a new pod template without interrupting sandboxes.
- **Workerlet**: admission by capacity, sandbox networking with DNS relay, template image cache with prefetch.
- **Admin API and web console**: WorkerScaler status, Worker usage (CPU, memory, disk, network), every sandbox of every key, force delete ([05 §5](docs/05-api.md#5-admin-api-apiserver)); the console is served by the ApiServer at `/ui/` ([05 §5.4](docs/05-api.md#54-web-console)).
- **Operations**: several ApiServer replicas with leader election; graceful drain on shutdown; JSON logs, with an OpenTelemetry shipping example ([09](docs/09-opentelemetry.md)).
