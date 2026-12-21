# 07 Compatibility

What a Worker node needs, which environments and features are verified, and how to verify a new environment. Principle: use only standard Linux and Kubernetes capabilities; no node configuration changes, no kernel modules, no dependency on a specific cloud or CNI. Workerlet checks every prerequisite in §2 at startup and fails with the reason if one is not met.

## 1. Summary

### 1.1 Verified

Verified with `test/m1/verify.py` and the end-to-end suite in `test/e2e` (§5, §6).

| Item | Verified version / environment |
|---|---|
| Linux kernel | 5.4 (cgroup v1), 5.15 (Ubuntu 22.04, cgroup v2) |
| cgroup | v1; v2 with a private cgroup namespace |
| Kubernetes | 1.32 (managed) |
| Container runtime | containerd 1.7 (v1 nodes), 1.6 (v2 nodes) |
| CPU architecture | x86_64 |
| CNI | a cloud VPC CNI |
| Virtualization | cloud VMs without KVM (gVisor systrap platform) |
| gVisor | **release-20261123.0 (current)**: E2E passes on 5.4 / cgroup v1. release-20261116.0: passes on 5.4 and 5.15. release-20261012.0: passes on 5.4. **release-20261123.1: does not work on 5.4** (§3.1) |
| envd | 0.2.10 |
| E2B SDK (Python) | e2b 2.21.1 + e2b-code-interpreter 2.4.1; e2b 2.64.0 |

### 1.2 Supported in theory (derived from component requirements, not tested)

| Item | Range | Basis | Note |
|---|---|---|---|
| Linux kernel | **≥ 4.15** (≥ 4.14.77 with cgroup v1) | §3 | 4.15–5.3 and ≥ 5.16 untested |
| cgroup | v1, v2, hybrid (treated as v1); detected at startup | §2 | hybrid untested |
| Kubernetes | **≥ 1.22**; ≥ 1.25 for cgroup v2 nodes | §4 | 1.22–1.31 and ≥ 1.33 untested |
| Container runtime | containerd, CRI-O (cgroup v2 needs a private cgroup namespace; both default to it) | §2 | CRI-O untested |
| CPU architecture | x86_64; arm64 is supported by gVisor | gVisor | arm64 untested |
| CNI | any (networking is configured only inside the Worker Pod's own network namespace) | [04](04-network.md) | other CNIs untested |
| Virtualization | any Linux VM or bare metal; KVM not required | gVisor systrap | |
| gVisor version | see the version × kernel matrix in §3.1; run E2E on every kernel in use before switching | §3.1 | 20261123.0 untested on 5.15 / cgroup v2 |

Before using an untested environment in production, run the acceptance steps in §7.

## 2. Prerequisites

| Requirement | Purpose | Portability | If not met |
|---|---|---|---|
| Worker Pod adds 10 capabilities, seccomp/AppArmor Unconfined, no `privileged` | run runsc in an unprivileged Pod | standard K8s fields; see the [FAQ](faq.md) if Pod Security rejects the Pod | Pod is rejected, or runsc fails to start |
| cgroup v1: controller mounts can be remounted read-write | per-sandbox memory/CPU limits | default runc/containerd mounts suffice | startup error |
| cgroup v2: private cgroup namespace (`/proc/self/cgroup` is `0::/`) | same; Workerlet moves the Pod's processes into `workerlet/` and delegates controllers to child cgroups | default in containerd and CRI-O | startup error; the node's root cgroup is never touched |
| `net.ipv4.ip_forward=1` in the Pod | sandbox egress is forwarded by the Pod's kernel | a new network namespace inherits the node's IPv4 setting, and K8s nodes must forward anyway | startup error, suggesting enabling it on the node or allowing the Pod to set it via kubelet `--allowed-unsafe-sysctls` |
| Kernel nf_tables (nft_nat, nft_masq, nft_ct) and veth | sandbox networking | present since kernel 3.18 | rule installation fails at startup |
| Kernel `sch_tbf` | per-sandbox bandwidth limit ([04 §2.1](04-network.md)) | shipped by all distribution kernels | sandbox creation fails |
| Worker can reach the template image registry | Workerlet pulls template images at runtime ([03 §6.1](03-workerlet.md)) | independent of containerd and the node's image cache | creation fails; the first creation using an image is slow if the registry is slow |
| `SANDBOX_SUBNET` does not contain the DNS addresses sandboxes use | default `10.250.0.0/16`, used only inside the Pod | configurable | startup error |

Things to watch:
- **Service mesh**: Worker Pods must not get a sidecar (Istio etc. rewrite in-Pod traffic rules). The Worker Pod template sets `sidecar.istio.io/inject: "false"`.
- **Node selection**: nodes with a kernel below 4.15 (e.g. CentOS 7's 3.10) cannot run gVisor. Restrict Workers with nodeSelector/affinity in the pool's Pod template.
- **Very large, heavily loaded nodes**: see §6.

## 3. Kernel version

| Part | Minimum | Basis |
|---|---|---|
| gVisor (runsc, systrap platform) | 4.14.77 | gVisor requirement |
| cgroup v2 mode | 4.15 (v2 cpu controller); cgroup namespaces need 4.6 | kernel features |
| sandbox networking | 3.18 (nft masquerade). NAT rules live in the `ip` table, not `inet`, avoiding the 5.2 requirement for NAT in inet tables | kernel features |
| pause/resume (gVisor checkpoint/restore, future) | **5.6** (gVisor ≥ 20261019.0 uses `openat2`, no fallback); no requirement for ≤ 20261012.0 | §3.1 |

**Kernel ≥ 4.15 is the single requirement** (excluding future pause/resume): 4.14.77 works in theory with cgroup v1; cgroup v2 needs 4.15. Only 5.4 and 5.15 are verified; run §7 before using another kernel.

Future pause/resume relies on gVisor checkpoint/restore, which on the current gVisor needs kernel ≥ 5.6. On 5.4 nodes only sandboxes that need no checkpoint/restore can run.

### 3.1 gVisor version × kernel matrix

✅ verified　❌ verified broken　— untested　(theory) derived from release notes

| gVisor version | Kernel 5.4 / cgroup v1 | Kernel 5.15 / cgroup v2 | Kernel needed for C/R restore | Note |
|---|---|---|---|---|
| release-20261012.0 | ✅ E2E | — | none (restore works on 5.4) | immature C/R (many fixes followed) |
| release-20261116.0 | ✅ M1 + E2E | ✅ M1 | ≥ 5.6 (`openat2`) | |
| **release-20261123.0 (current)** | ✅ E2E, application images, 50 concurrent creations | — (theory: works; no new kernel requirement) | ≥ 5.6 | newest release that works on 5.4 |
| release-20261123.1 | ❌ every file bind mount fails (ENOSYS); sandboxes do not start | — (theory: the syscall exists on 5.15) | ≥ 5.6 | wait for a fixed release |

The 20261123.1 failure: gofer reports `creating mount point "/proc/fs/root/etc/resolv.conf": function not implemented`. Every sandbox gets read-only file mounts of `/etc/resolv.conf` and `/etc/hosts` ([04 §5](04-network.md)); directory mounts are fine. The likely cause is the change "avoid symlink creation and FIFO hangs on file mount setup (#17933)", which uses a syscall missing on 5.4.

What this means for deployment:
- **Mixed-kernel clusters**: all Workers use one Worker image, so the gVisor version must work on the oldest kernel. With 5.4 nodes that is 20261123.0.
- **pause/resume (future)**: releases after 20261019.0 restore only on kernels ≥ 5.6. Split WorkerPools by kernel then (e.g. a 5.15 pool offering pause/resume; 5.4 pools only plain sandboxes).
- **Upgrade procedure**: switch version, run `test/e2e` (including application images) on a node of every kernel in use, update this table. Workerlet's startup log `host ready` records the actual runsc version.

### 3.2 gVisor version choice: release-20261123.0

**Use the newest release that runs on kernel 5.4**, currently release-20261123.0. Run E2E on a 5.4 node before upgrading.

Changes in 20261123.0 versus 20261116.0 that do not affect us: colons allowed in cgroup paths, overlay stacking limited to 2 (as in Linux), `/proc/[pid]/fdinfo` requires ptrace permission, `State.Save` control RPC removed, several C/R fixes. 20261123.1 additionally enables `--oci-seccomp` by default (our OCI spec has no seccomp, so no effect), puts Sentry and gofer in their own cgroup namespace, and moves the shim to task v3.

Changes since 20261012.0 and their impact:

| Change | Impact |
|---|---|
| Go runtime sets GOMAXPROCS from the cgroup quota | none: Workerlet sets `GOMAXPROCS` for every runsc process explicitly ([03 §6](03-workerlet.md)) |
| device cgroup limits inside the sandbox | small: sandbox processes cannot see host devices; the Worker Pod is not privileged |
| tighter seccomp filters | small: defence in depth; gVisor remains the isolation boundary |
| checkpoint/restore fixes | re-evaluate when C/R is implemented |

Every runsc flag we use exists since 20261012.0: `--overlay2=root:dir=...,size=`, `--network=sandbox`, `--host-settings=ignore`, `--cpu-num-from-quota` (on by default), `--log-format=json`, `create --pid-file`, `delete -force`.

## 4. Kubernetes version

Only stable APIs are used: core/v1 (Pod, Secret, ConfigMap, Service, Event), coordination.k8s.io/v1 (Lease: Worker capacity, sandbox records, leader election), apps/v1, rbac.authorization.k8s.io/v1, networking.k8s.io/v1. The version limits come from Pod security fields and node cgroups:

| Dependency | Minimum | Note |
|---|---|---|
| `securityContext.seccompProfile` (Unconfined) | 1.19 | earlier versions only had the annotation; the manifests use the field |
| AppArmor Unconfined | any | the field `securityContext.appArmorProfile` exists only since 1.30; older API servers **silently drop** it, AppArmor stays on and runsc mounts fail. The Worker Pod template therefore sets **both the field and the annotation** `container.apparmor.security.beta.kubernetes.io/workerlet: unconfined` |
| cgroup v2 nodes | 1.25 | kubelet cgroup v2 support is GA in 1.25; no requirement for v1 nodes |
| Pod security admission | — | Only where it is enforced: see the [FAQ](faq.md) |

Conclusions:
- **Minimum supported: 1.22.** It works from 1.19 technically, but 1.19–1.21 are out of support.
- **≥ 1.25** with cgroup v2 nodes.
- **Verified: 1.32.** Verify other versions with §7.

client-go is v0.37 and only calls the stable APIs above, with no features specific to newer API servers (such as streaming list), so it is compatible with older API servers.

## 5. Verified environments

| # | OS | Kernel | cgroup | Runtime | Node size | K8s |
|---|---|---|---|---|---|---|
| A | Linux distribution with kernel 5.4 | 5.4 | v1 | containerd 1.7 | 16 cores / 128 GiB, AMD EPYC | 1.32 (managed) |
| B | Ubuntu 22.04 | 5.15 | v2 (private cgroupns) | containerd 1.6 | 384 cores / 2.2 TiB, AMD EPYC, GPU node, load 50–85 | 1.32 (managed) |
| C | same as A | 5.4 | v1 | containerd 1.7 | 16 cores, low load | 1.32 (managed) |

C is the same type as A and runs the E2E suite: a base sandbox is created in 0.3 s, a code-interpreter template in 5.6 s.

Common conditions:
- Worker Pod: 2 CPU / 2Gi, security settings as in the Worker Pod template (`deploy/agent-sandbox.yaml`);
- gVisor release-20261116.0 (systrap); later E2E reruns on 5.4 with release-20261012.0 and release-20261123.0 (§3.1). **B (5.15 / v2) has not been verified with 20261123.0**;
- envd 0.2.10, template equivalent to `sandbox-base`;
- acceptance script `test/m1/verify.py`.

## 6. Verified features

| Feature | A (5.4 / v1) | B (5.15 / v2) |
|---|---|---|
| Workerlet startup: environment checks, cgroup setup, network rules | ✅ | ✅ (8 controllers delegated) |
| Create sandbox; envd ready and `/init` done | ✅ 0.14–0.27 s | ✅ about 3 s (see below) |
| envd through the Workerlet proxy; internal token and envd access token checks | ✅ | ✅ |
| Files visible only in their own sandbox; commands run as `user`; env vars applied | ✅ | ✅ |
| Memory/CPU limits: sandbox sees its memory size and 2 vCPU; host cgroup values correct | ✅ | ✅ |
| Egress: DNS and internet work | ✅ | ✅ |
| Egress blocked to: Workerlet/Pod IP, gateway, other sandboxes, K8s API, metadata 169.254.0.23 / 169.254.169.254, node kubelet | ✅ | ✅ |
| Nothing left after delete (runsc, links, netns, cgroups, directories) | ✅ | ✅ |
| Workerlet restarted after `kill -9` cleans up everything | ✅ | ✅ |
| Over capacity: rejected (503 `InsufficientCapacity`) | ✅ | ✅ |
| 9 concurrent sandboxes of 0.1 CPU | ✅ 1.4 s | ❌ envd not ready within 10 s |
| Idle overhead per sandbox | about 20 MiB memory, 0.35% of a core | — |

B's slowness is not caused by cgroup v2. Starting one sandbox costs 1.6–2.7 CPU-seconds on B versus 0.15 on A, almost all of it kernel time: the mounts, process creation and memory mappings gVisor does at startup are slow on this very large, heavily loaded node. With a 0.1-CPU sandbox, startup takes over ten seconds.

Recommendation: run Workers on ordinary-sized nodes with moderate load.

Compatibility fixes now in Workerlet:
- runsc's Go runtime sized its concurrency to all host CPUs and was heavily throttled in a small Pod on a large node. Workerlet sets `GOMAXPROCS=<Pod CPU limit>` for every runsc process (`runsc create` on B: about 5 s → 0.2 s).
- On cgroup v2, a restarted Workerlet already sits in the `workerlet/` child cgroup; this is recognized as a private cgroup namespace.
- NAT rules are in the `ip` table rather than `inet`, removing the kernel 5.2 dependency.

## 7. Verifying a new environment

1. Create a Pod on the target node (nodeSelector) with the Worker Pod's security settings (`deploy/agent-sandbox.yaml`, `workerScaler.json` podTemplate); the image needs runsc, nftables and python3.
2. Make sure the Pod can reach the template image registry (Workerlet pulls at runtime, [03 §6.1](03-workerlet.md)); for a private registry mount a dockerconfigjson Secret and set `DOCKER_CONFIG`.
3. Copy in `bin/workerlet`, the config file and the token file; set `POD_UID`, `POD_NAME`, `CPU_REQUEST`, `CPU_LIMIT`, `MEMORY_REQUEST`, `MEMORY_LIMIT`; start Workerlet.
4. Generate at least 2 sandbox IDs belonging to this Worker (`pkg/sandboxid`; the Worker segment is derived from `POD_UID`, see [sandbox-id.md](sandbox-id.md)) and run:
   `NODE_IP=<node IP> python3 test/m1/verify.py <token file> <sandboxID>...`
5. When everything passes, the environment is verified.
