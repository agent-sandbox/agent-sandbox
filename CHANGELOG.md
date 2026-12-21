# Changelog

Versions follow [Semantic Versioning](https://semver.org/); tags have no `v` prefix (e.g. `2.0.0`). A release tag publishes `ghcr.io/agent-sandbox/agent-sandbox:<tag>` and `ghcr.io/agent-sandbox/agent-sandbox-worker:<tag>` (and moves `latest`); the ApiServer and Worker images of a release always share its version.

## 2.0.0-rc.1 - 2026-12-22

First release of v2, a redesign of [v1](https://github.com/agent-sandbox/agent-sandbox/tree/releases-v1.x) (1.0.x): many gVisor sandboxes per Worker Pod instead of one Pod per sandbox.

- **Isolation**: one gVisor sandbox per sandbox in unprivileged Worker Pods without a ServiceAccount token; per-sandbox CPU, memory, writable-layer and bandwidth limits; a network address per sandbox with a blocklist for internal destinations; each API key sees only its own sandboxes.
- **E2B compatible**: control plane (create, list, get, connect, timeout and refresh, kill, logs, metrics, lifecycle events) and data plane through envd (commands, files, PTY, `e2b-code-interpreter`).
- **Kubernetes only**: no database or CRDs. Sandbox records are Leases, history is Kubernetes Events, configuration is one ConfigMap, hot-reloaded; config API to read and edit it ([05 §5.3](docs/05-api.md#53-config-api)).
- **WorkerScaler**: built into the ApiServer leader; keeps each Worker pool at its target utilization, drains and removes idle Workers, rolls Workers to a new pod template without interrupting sandboxes.
- **Workerlet**: admission by capacity, sandbox networking with DNS relay, template image cache with prefetch.
- **Admin API and web console**: WorkerScaler status, Worker usage (CPU, memory, disk, network), every sandbox of every key, force delete ([05 §5](docs/05-api.md#5-admin-api-apiserver)); the console is served by the ApiServer at `/ui/` ([05 §5.4](docs/05-api.md#54-web-console)).
- **Operations**: several ApiServer replicas with leader election; graceful drain on shutdown; JSON logs, with an OpenTelemetry shipping example ([09](docs/09-opentelemetry.md)).
