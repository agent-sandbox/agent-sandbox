# 09 Exporting logs with OpenTelemetry

ApiServer and Workerlet write their logs as JSON lines to stdout ([10 §8](10-operations.md)). This document ships them to a log backend as OpenTelemetry (OTLP) logs, without changing either program: one [Grafana Alloy](https://grafana.com/docs/alloy/latest/) Deployment reads the containers' stdout through the Kubernetes logs API (`pods/log`, the API behind `kubectl logs -f`), turns each line into an OTLP log record and sends it over OTLP/HTTP. The example backend is VictoriaLogs; any backend that accepts OTLP/HTTP logs works by changing the exporter URL.

The manifest is [deploy/opentelemetry/alloy.yaml](../deploy/opentelemetry/alloy.yaml) (verified with Alloy v1.22.0 on TKE serverless nodes).

## 1. Why the logs API

| Approach | Needs | Fits here |
|---|---|---|
| Collector DaemonSet reading `/var/log/pods` | DaemonSets and node files | No: serverless nodes (eklet) do not run DaemonSets or expose node files |
| Collector sidecar | the program writing a file or pushing OTLP | Needs a program change and one Collector per Worker Pod |
| **Collector Deployment reading `pods/log`** | `get pods/log` RBAC; `kubectl logs` working on the nodes | **Yes**: no program change, one Pod for the whole namespace |

Alloy is a Collector distribution with a component for this, `loki.source.kubernetes`; the OpenTelemetry Collector itself has none.

Each followed container is one long-lived stream through kube-apiserver to the kubelet (or eklet). That is fine for tens to hundreds of Pods; at thousands of Pods, measure the load on kube-apiserver first.

## 2. Pipeline

```
discovery.kubernetes (Pods in the namespace)
  -> discovery.relabel        keep the apiserver container of ApiServer Pods and the workerlet container of Worker Pods
  -> loki.source.kubernetes   follow each container's log through pods/log
  -> loki.process             take the line's "time" as the timestamp
  -> otelcol.receiver.loki    convert to OTLP log records
  -> otelcol.processor.transform     JSON fields -> attributes, msg -> body, level -> severity
  -> otelcol.processor.groupbyattrs  per-Pod keys -> resource attributes
  -> otelcol.processor.batch
  -> otelcol.exporter.otlphttp       backend
```

A Pod created later (a new Worker, a new ApiServer replica) is picked up within seconds; a deleted Pod's stream ends.

## 3. Install

```bash
# edit alloy.yaml: backend URL in otelcol.exporter.otlphttp, namespace if not agent-sandbox
kubectl apply -f deploy/opentelemetry/alloy.yaml
kubectl -n agent-sandbox rollout status deploy/alloy-logs
kubectl -n agent-sandbox logs deploy/alloy-logs | grep -E 'opened log stream|error'
```

One `opened log stream` line per followed container is expected. The manifest creates:

| Object | Purpose |
|---|---|
| ServiceAccount, Role, RoleBinding `alloy-logs` | `get/list/watch pods` and `get pods/log`, in the namespace only |
| ConfigMap `alloy-logs` | `config.alloy`, the pipeline above |
| PersistentVolumeClaim `alloy-logs` (10Gi, default StorageClass) | `--storage.path`: the read positions (§5) |
| Deployment `alloy-logs` | 1 replica, strategy `Recreate` (the volume is ReadWriteOnce) |

The image is `grafana/alloy:v1.22.0`; mirror it to your registry if the cluster cannot pull from Docker Hub. `--stability.level=public-preview` is needed by `loki.source.kubernetes`.

## 4. What a record looks like

A Workerlet line

```json
{"time":"2026-12-09T08:48:02.798192907Z","level":"INFO","msg":"request","component":"workerlet","requestID":"d60924c7-…","method":"DELETE","path":"/internal/v1/sandboxes/e2e-…","status":204,"took":"65ms"}
```

becomes

| OTLP | Value |
|---|---|
| timestamp | `time` (when the program logged it) |
| body | `msg` (`request`) |
| severity_text / severity_number | `level`: `DEBUG` 5, `INFO` 9, `WARN` 13, `ERROR` 17 |
| resource `service.name` | `component` (`apiserver` / `workerlet`) |
| resource `k8s.namespace.name`, `k8s.pod.name`, `k8s.container.name`, `k8s.node.name` | from the Pod |
| attribute `pool` | the Worker's pool (Worker Pods only) |
| other attributes | every other JSON field: `requestID`, `sandboxID`, `status`, …; nested objects such as `eventData` are kept nested (VictoriaLogs shows them as `eventData.worker`, …) |

client-go's own messages (leader election: `Attempting to acquire leader lease...`, `Successfully acquired lease`) are written the same way, as JSON with `component`; its verbose messages (`klog -v` above 0) stay hidden even at `logLevel: debug`. A line that is still not JSON, such as a Go panic's stack trace, is sent as it is: the whole line is the body, with no severity.

In VictoriaLogs every resource attribute is a stream field, so each container is its own stream.

### 4.1 Querying (VictoriaLogs LogsQL)

```
"k8s.namespace.name":="agent-sandbox" severity_text:ERROR                 # errors of both components
requestID:="<X-Request-Id>" | sort by (_time)                             # one request across ApiServer and Workerlet
service.name:=workerlet sandboxID:="<id>" | sort by (_time)               # one sandbox on its Worker
service.name:=apiserver _msg:="event" type:="sandbox.lifecycle.killed"     # sandbox events (11)
service.name:=apiserver type:="network" sandboxID:="<id>"                  # weak audit: data-plane requests of a sandbox (debug level)
service.name:=workerlet type:="network" sandboxID:="<id>"                  # weak audit: the sandbox's DNS lookups (debug level)
```

**Weak audit (`type=network`, debug level).** Two kinds of `request` records carry `type=network`; they are written only with `logLevel: debug`:

- ApiServer, every request through `/sandboxes/router/`: `sandboxID`, `proto` (`http`, `sse`, `grpc`, `connect`, `websocket`), `header` (every request header; the value of a credential header, i.e. one whose name contains `auth`, `token`, `cookie`, `secret`, `password`, `key`, `credential` or `session`, is cut to its first third (rounded down) plus `...`, so it is not logged whole; other values are kept in full) and `bodySize` (the `Content-Length`; absent when the client sent none, e.g. a stream).
- Workerlet, every UDP DNS query a sandbox sends to the relay ([04 §5](04-network.md)): `ip` (source address, i.e. the sandbox IP, same field as in the "sandbox created" log), `sandboxID` (looked up from it; empty if unknown), `qname` and `took`. DNS over TCP is not logged.

```

`requestID` is the same in ApiServer and Workerlet logs ([10 §8](10-operations.md)), so one query shows the whole path of a request. If the backend is shared with other systems, always filter on `k8s.namespace.name` or `service.name`.

## 5. Read positions

`loki.source.kubernetes` keeps, per container, the timestamp of the last line it sent, in `positions.yml` under `--storage.path`. When a stream reopens (Alloy restarted, connection dropped) it asks for the log since that time.

- The manifest puts `--storage.path` on a PersistentVolumeClaim, so a new Alloy Pod continues where the last one stopped. With an `emptyDir` instead, a container restart is fine but a new Pod reads every container's log again from the start and the backend gets those lines twice.
- The time is inclusive, so after a reopen the last line already sent is sent again: at most one duplicate line per container per restart.
- A position belongs to a container and its labels. Changing the labels set in `discovery.relabel` makes every container a new target, read again from the start: avoid it on a running installation, or accept the duplicates.

## 6. Operating it

**Changing the config.** There is no reloader sidecar. After `kubectl apply` of the ConfigMap, wait until the mounted file has it (up to about a minute), then reload; do not restart the Pod for a config change.

```bash
kubectl -n agent-sandbox exec deploy/alloy-logs -- cat /etc/alloy/config.alloy | grep <something you changed>
kubectl -n agent-sandbox port-forward deploy/alloy-logs 12345:12345 &
curl -X POST localhost:12345/-/reload            # "config reloaded"; on an error the old config keeps running
```

**State.** The Alloy UI at `localhost:12345` (same port-forward) shows each component's health and, under `loki.source.kubernetes.sandbox`, the followed targets.

**When lines are lost.**
- A Pod deleted before its last lines were read: its log is gone with it. WorkerScaler drains and deletes Workers; their final lines can be missed if Alloy was disconnected at that moment.
- Alloy down for longer than the kubelet keeps a container's log (rotation by size): the rotated part is gone.
- The backend unreachable: `otelcol.exporter.otlphttp` retries with backoff and keeps a queue in memory; a long outage, or Alloy restarting during one, drops what is queued.

**Resources.** 100m CPU and 256Mi memory requested; the load grows with the number of followed containers and the log volume (`logLevel: debug` is much more).

## 7. Other backends

Change the two URLs in `otelcol.exporter.otlphttp`: `client.endpoint` is the base URL, `logs_endpoint` the full logs path when it is not the standard `/v1/logs`. For a backend that needs auth, add `auth = otelcol.auth.basic.<name>.handler` or `client { headers = {...} }` (see the Alloy documentation for `otelcol.exporter.otlphttp`).
