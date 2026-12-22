aaa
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
        subgraph W1["Worker A"]
            direction TB
            WL1(["Workerlet"]):::worker
            S12[["Code/Browser Sandbox"]]:::sandbox
            S13[["Service Sandbox"]]:::sandboxExt
        end
        subgraph W2["Worker B"]
            direction TB
            WL2(["Workerlet"]):::worker
            S22[["... / Custom Sandbox"]]:::sandbox
        end
    end

    AGENTS -->|E2B SDK / CLI| APIS
    USER -->|REST API| APIS
    APIS --- WS
    APIS -->|create / delete / proxy| WL1
    APIS -->|create / delete / proxy| WL2
    WS -.->|create / scale / replace Workers| K8S
    APIS -.->|sandbox records and events| K8S
    WL1 --> S12
    WL1 --> S13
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
```
