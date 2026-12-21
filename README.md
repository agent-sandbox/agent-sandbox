<div align="center">
  <h1>Agent-Sandbox</h1>

  <img alt="agent-sandbox" src="./docs/imgs/hero.png" width="400px">

  <h3>One Deployment. Every sandbox your agent needs.</h3>

  <p><b>🚀 Fast</b>: sandboxes created in milliseconds<br>
  <b>🤖 Easy for agents</b>: any agent can easily use it with the SDKs or CLI<br>
  <b>😎 Easy for admins</b>: simple to use, only Kubernetes 1.22+, installs with one <code>kubectl apply</code></p>

  <p>
    <img alt="go version" src="https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white">
    <img alt="version" src="https://img.shields.io/github/v/tag/agent-sandbox/agent-sandbox?label=version&color=brightgreen">
  </p>
</div>

---

## What is Agent-Sandbox?

AI agents need a safe place to run code written by an LLM: one sandbox per user or per agent, created fast and in large numbers. Agent-Sandbox provides these sandboxes on your own Kubernetes cluster through the [E2B](https://e2b.dev/) API.

### Why v2?

v1 ([releases-v1.x](https://github.com/agent-sandbox/agent-sandbox/tree/releases-v1.x)) runs one Pod for each sandbox. This design has two limits:

- **Performance**: each sandbox creation includes Pod scheduling and network setup. Creation speed and throughput are limited by the Kubernetes control plane.
- **Security**: sandboxes are containers that share the host kernel of the node. A kernel exploit in one sandbox affects the node and all other sandboxes on it.

v2 is a new design. Each sandbox has its own kernel, and many sandboxes run inside one Worker:

```
Node ─► Worker (Workerlet) ─► sandbox, sandbox, ...
```

v2 creates each sandbox inside a running Worker. Creation needs no Pod scheduling and no network setup, and template images are cached on the Workers. The design is inspired by [Agent Substrate](https://github.com/agent-substrate/substrate). v2 keeps from v1 the E2B API, templates, SDK setup, Kubernetes as the only dependency, and support for older clusters and kernels.

### Compared with other sandbox projects

There are two common ways to run sandboxes on Kubernetes:

- **Kubernetes-native**: a CRD and a controller create one Pod for each sandbox.
- **Self-scheduling**: the project runs its own system to create sandboxes, such as [Agent Substrate](https://github.com/agent-substrate/substrate).

<table>
  <tr>
    <th></th>
    <th colspan="2">Agent-Sandbox v2<br>Self-scheduling</th>
    <th colspan="2">Kubernetes-native<br>(one Pod per sandbox)</th>
    <th colspan="2">Self-scheduling<br>(e.g. Agent Substrate)</th>
  </tr>
  <tr>
    <td><b>Create time</b></td>
    <td>Milliseconds</td>
    <td>😀</td>
    <td>Seconds (Pod scheduling and network setup); faster with a pool of ready Pods</td>
    <td>🙁</td>
    <td>Milliseconds</td>
    <td>😀</td>
  </tr>
  <tr>
    <td><b>Isolation</b></td>
    <td>Own user-space kernel for each sandbox</td>
    <td>😀</td>
    <td>runc by default: shares the node kernel; own kernel with a gVisor or Kata RuntimeClass</td>
    <td>😐</td>
    <td>Own kernel (gVisor or microVM)</td>
    <td>😀</td>
  </tr>
  <tr>
    <td><b>Resource utilization</b></td>
    <td>High: sandboxes on a Worker share its CPU and memory dynamically</td>
    <td>😀</td>
    <td>Each sandbox is a Pod, with the overhead of a Pod</td>
    <td>😐</td>
    <td>Each running sandbox holds its full size on the Worker</td>
    <td>😐</td>
  </tr>
  <tr>
    <td><b>SDK and API</b></td>
    <td>Fully compatible with E2B SDKs and REST API. Verified with the Python SDK: e2b 2.21.1 and e2b 2.64.0.</td>
    <td>😀</td>
    <td>Own API / E2B</td>
    <td>😀</td>
    <td>Own API</td>
    <td>😐</td>
  </tr>
  <tr>
    <td><b>Dependencies</b></td>
    <td>Only Kubernetes: no CRDs, no database</td>
    <td>😀</td>
    <td>CRDs and a controller</td>
    <td>😐</td>
    <td>A database, CRDs, node agents and network gateways</td>
    <td>🙁</td>
  </tr>
  <tr>
    <td><b>Compatibility</b></td>
    <td>Kubernetes 1.22+, Linux kernel 4.15+, cgroup v1 or v2, no virtualization needed</td>
    <td>😀</td>
    <td>No kernel requirement beyond Kubernetes itself; Kata needs virtualization</td>
    <td>😀</td>
    <td>Agent Substrate: Linux kernel 6.7+ (or 6.6.23+), cgroup v2 only; microVMs need <code>/dev/kvm</code></td>
    <td>🙁</td>
  </tr>
  <tr>
    <td><b>Install</b></td>
    <td>One <code>kubectl apply</code></td>
    <td>😀</td>
    <td>Install the CRDs and controller</td>
    <td>😐</td>
    <td>Several components, with a setup tool</td>
    <td>🙁</td>
  </tr>
</table>

## Features

### 🚀 Fast
- **Tested at scale**: in a test cluster, 1000 sandboxes (each with request 0.13 CPU / 512 MiB, limit 0.5 CPU / 1 GiB) were created per minute, and each was checked and then deleted. Create latency was p50 0.15 s and p95 0.25 s.
- **Instant creation on Workers**: a new sandbox starts inside a Worker that is already running. Creation needs no Pod scheduling, no network setup and no image pull; the Worker only starts the sandbox and its envd.
- **Image pre-caching**: Workers pull and unpack every template image in advance, and again when templates change in the ConfigMap. The first sandbox of a template starts as fast as the rest. Images no longer used by any template are removed automatically.
- **Warm capacity**: Worker pools create Workers and reserve capacity in advance. A new sandbox gets a running Worker right away. Each Worker pool sets the target utilization (default 60%, which keeps 40% of capacity free), the minimum free capacity (sandboxes, CPU or memory) and the minimum number of Workers.

### 📈 High utilization
- **Elastic resource sharing**: sandboxes on a Worker share its CPU and memory dynamically. Each sandbox keeps a guaranteed share, and busy sandboxes use the CPU and memory that idle ones leave free.
- **More sandboxes per node**: each sandbox holds only its guaranteed share of the Worker, so a node runs more sandboxes than the sum of their full sizes.
- **Bin-packing**: new sandboxes fill the busiest Workers first, so Workers stay full and idle Workers scale down and return their resources to the cluster.

### 🤖 Easy for agents
- **Native E2B support**: the E2B REST API, SDKs and CLI work with Agent-Sandbox.
- **Ready for coding agents**: Claude Code, Codex and other agents already know E2B. They use Agent-Sandbox with the same code they write for E2B.
- **Control plane**: create, list, get, connect, timeout and refresh, kill, logs, metrics and lifecycle events.
- **Data plane**: [envd](https://github.com/e2b-dev/infra) runs in every sandbox, so commands, files, PTY and `e2b-code-interpreter` all work.


### 😎 Easy for admins
Simple to use, simple to run.

- **Kubernetes is the only dependency**: no database, no CRDs, no message queue. Sandbox records are Leases, history is Kubernetes Events, configuration is one ConfigMap.
- **Hot reload**: templates, API keys, Worker pools and timeouts apply within seconds of a ConfigMap edit; an invalid edit is rejected as a whole.
- **Autoscaling Workers**: the built-in WorkerScaler keeps each Worker pool at its target utilization, scales down idle Workers, and rolls Workers to a new template without interrupting sandboxes.
- **Highly available**: run the ApiServer with several replicas; one leader runs timeouts and scaling.

### 🛡️ Isolation
- **Own kernel per sandbox**: each sandbox has its own user-space kernel; the host kernel is never exposed to sandbox code.
- **Unprivileged Workers without cluster credentials**: Workers run with a fixed set of capabilities (no `privileged`), and get no ServiceAccount token. A compromised Worker cannot reach the Kubernetes API.
- **Per-sandbox limits**: CPU and memory (cgroups), writable-layer size and network bandwidth caps, and its own network address with a blocklist for internal destinations.
- **Multi-tenant**: each API key owns its sandboxes and can list and manage only those.

## Architecture

```mermaid
flowchart TD
    subgraph AGENTS["AI Agents"]
        direction TB
        CC(["Claude Code"]):::agent
        CX(["Codex"]):::agent
        OT(["Other AI Agent ..."]):::agent
    end

    subgraph USER["User / UI"]
        direction TB
        UAPI(["REST API"]):::human
    end

    subgraph ASBGROUP["Agent-Sandbox ApiServer (N replicas)"]
        direction LR
        subgraph APIS["ApiServer"]
            direction TB
            AP(["E2B API<br/>auth<br/>scheduling<br/>proxy"]):::core
        end
        subgraph WS["WorkerScaler (on the leader)"]
            direction TB
            WSN(["worker pools<br/>scale up / down<br/>replace Workers"]):::core
        end
    end

    K8S[("Kubernetes API<br/>Leases, Events, ConfigMap")]:::k8s

    subgraph POOL["Worker pool"]
        direction LR
        subgraph W1["Worker"]
            direction TB
            WL1(["Workerlet"]):::worker
            S11[["Code Sandbox"]]:::sandbox
            S12[["Browser Sandbox"]]:::sandbox
            S13[["Service Sandbox"]]:::sandboxExt
        end
        subgraph W2["Worker"]
            direction TB
            WL2(["Workerlet"]):::worker
            S21[["Code Sandbox"]]:::sandbox
            S22[["Custom Sandbox"]]:::sandbox
        end
    end

    AGENTS -->|E2B SDK / CLI| APIS
    USER -->|REST API| APIS
    APIS --- WS
    APIS -->|create / delete / proxy| WL1
    APIS -->|create / delete / proxy| WL2
    WS -.->|create / scale / replace Workers| K8S
    APIS -.->|sandbox records and events| K8S
    WL1 --> S11
    WL1 --> S12
    WL1 --> S13
    WL2 --> S21
    WL2 --> S22

    classDef agent fill:#f3f1ff,stroke:#7c6cf0,stroke-width:1.5px,color:#4c3fb8
    classDef human fill:#f8fafc,stroke:#64748b,stroke-width:1.5px,color:#334155
    classDef core fill:#6c5ce7,stroke:#4c3fb8,stroke-width:1.5px,color:#ffffff
    classDef k8s fill:#eef4ff,stroke:#326ce5,stroke-width:1.5px,color:#1e3a8a
    classDef worker fill:#0f766e,stroke:#115e59,stroke-width:1.5px,color:#ffffff
    classDef sandbox fill:#ecfdf9,stroke:#14b8a6,stroke-width:1.5px,color:#0f766e
    classDef sandboxExt fill:#fff7e6,stroke:#f59e0b,stroke-width:2px,color:#92400e

    style AGENTS fill:#fbfaff,stroke:#d8d6f5,stroke-width:1px,stroke-dasharray: 3 3,color:#6b7280
    style USER fill:#f8fafc,stroke:#94a3b8,stroke-width:1.5px,color:#334155
    style ASBGROUP fill:#ffffff,stroke:#a99dff,stroke-width:1.5px,color:#4c3fb8
    style APIS fill:#f3f1ff,stroke:#7c6cf0,stroke-width:1.5px,color:#4c3fb8
    style WS fill:#f3f1ff,stroke:#7c6cf0,stroke-width:1.5px,color:#4c3fb8
    style POOL fill:#fafefe,stroke:#cdeee7,stroke-width:1px,stroke-dasharray: 3 3,color:#6b7280
    style W1 fill:#ffffff,stroke:#14b8a6,stroke-width:1.5px,color:#0f766e
    style W2 fill:#ffffff,stroke:#14b8a6,stroke-width:1.5px,color:#0f766e

    linkStyle 0 stroke:#7c6cf0,stroke-width:1.5px
    linkStyle 1 stroke:#64748b,stroke-width:1.5px
    linkStyle 2 stroke:#a99dff,stroke-width:1.5px
    linkStyle 3,4 stroke:#f59e0b,stroke-width:2px
    linkStyle 5,6 stroke:#326ce5,stroke-width:1.2px,stroke-dasharray: 4 3
    linkStyle 7,8,9,10,11 stroke:#14b8a6,stroke-width:1.5px
```

Each Worker runs many sandboxes, and each sandbox has its own kernel. The ApiServer creates sandboxes on Workers and proxies all sandbox traffic. The WorkerScaler keeps each Worker pool at its target size.

| Component | Role |
|---|---|
| **ApiServer** | E2B-compatible API and auth; schedules sandboxes onto Workers with retries; sandbox records, timeouts and idle timeouts; proxies sandbox traffic  |
| **WorkerScaler** | Runs inside the ApiServer (on the leader): creates, drains and replaces Workers per pool  |
| **Workerlet** | The only authority on a Worker's capacity; creates and deletes sandboxes; sandbox networking and template image cache |

## Compatibility

| Item | Requirement                                      | Verified                                       |
|---|--------------------------------------------------|------------------------------------------------|
| Kubernetes | 1.22 or later (1.25 or later on cgroup v2 nodes) | 1.32                                           |
| Linux kernel  | 4.15 or later                                    | 5.4 (cgroup v1), 5.15 (cgroup v2)              |
| E2B SDK (Python) | 2.21.1 ~ 2.64.0                              | e2b 2.21.1, 2.64.0; e2b-code-interpreter 2.4.1 |
| Virtualization | any VM or bare-metal node           | Cloud VMs / Serverless instances               |

## 👉 Quick start

### 1. Install

```shell
kubectl create namespace agent-sandbox
# Replace both REPLACE_ME values in deploy/agent-sandbox.yaml first (internal token and API key).
kubectl apply -f deploy/agent-sandbox.yaml
```

Step-by-step instructions, requirements, exposing the API, private registries and upgrades: [docs/install.md](docs/install.md).

### 2. Usage
**Requirements:**
```
e2b == 2.21.1
e2b-code-interpreter == 2.4.1
```

```shell
export E2B_API_URL=http://<host>/api/e2b
export E2B_DOMAIN=<host>
export E2B_API_KEY=<a key from apiKeys.json>
```

Use the Python SDK to create a sandbox, run a command, write and read a file, and then kill the sandbox:

```python
from e2b import Sandbox

# timeout: delete the sandbox 300 s after creation.
# idleTimeout (Agent-Sandbox only): also delete it after 120 s without any request.
sbx = Sandbox.create("base", timeout=300, metadata={"idleTimeout": "120"})

# Run a command in the sandbox and print its stdout
print(sbx.commands.run("python3 -c 'print(1 + 1)'").stdout)

# Write a file in the sandbox and read it back
sbx.files.write("/workspace/hello.txt", "hello")
print(sbx.files.read("/workspace/hello.txt"))

# Kill the sandbox when done
sbx.kill()
```

`idleTimeout` is set in seconds as a metadata string. Every request to the sandbox counts as activity: SDK commands, file access, port access and API calls such as get or connect. The sandbox is deleted when `timeout` or `idleTimeout` is reached, whichever comes first. Details: [docs/11-sandbox-lifecycle.md](docs/11-sandbox-lifecycle.md).

The API base path is `/api/e2b`. Agent-Sandbox v1 used `/e2b/v1`: when moving from v1, change `E2B_API_URL`.

## Templates

A template names the image a sandbox runs and its size, in `templates.json` of the ConfigMap. The default template `base` uses [`sandbox-base`](templates/sandbox-base) (Python 3.12 with envd). Any image works as a template if envd runs in it; see [templates/](templates) for how the images are built.

## Documentation

Installation, configuration, API reference, operations and design: [docs/](docs/).

## Configuration

All configuration lives in the ConfigMap `agent-sandbox-apiserver` (ApiServer and WorkerScaler, including the Workerlet settings of each pool). Every field, with its default: [docs/config](docs/config/README.md).

## Build from source

```shell
make            # gofmt check, vet, test, build
make images     # bin/ and the images agent-sandbox and agent-sandbox-worker
make push REGISTRY=<registry> VERSION=<version>
```

The Worker image embeds a pinned gVisor release from [build/gvisor.tar.zstd](build/agent-sandbox-worker.Dockerfile). Releases are tagged `2.x.y` (no `v` prefix); images are published at `ghcr.io/agent-sandbox/agent-sandbox` and `ghcr.io/agent-sandbox/agent-sandbox-worker`.

## ❤️ Contributing

Issues and pull requests are welcome. Run `make` before sending a change.
