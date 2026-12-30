# 04 Network

Design: **one IP per sandbox**, forwarded by the Pod's kernel, with masquerade for egress and one nftables deny-list table.

Each sandbox has its own netns with an `eth0`, connected to the Pod netns by a veth whose Pod side `asb<n>` is the sandbox's default gateway. Sandbox IPs are numbered by Workerlet and are meaningful only inside the Pod. Egress is masqueraded to the Pod IP. By default, sandboxes can reach the public internet and Workerlet's DNS relay. See [private TCP destinations](#private-tcp-destinations) for opt-in exceptions. Inbound requests reach a sandbox only through Workerlet, which connects to `sandbox IP:port` directly.

```
                 cluster network / internet
                       ▲   │
    (egress: SNAT to Pod IP)│   │(ingress: ApiServer -> Workerlet :9090)
┌──────────────────────┼───▼─────────────────────────────────────┐
│ Worker Pod (Pod netns)  eth0 = Pod IP                           │
│   Workerlet  -- connects to 10.250.0.2:49983 --┐                │
│   nftables: deny list + masquerade             │                │
│                                                ▼                │
│   asb0 10.250.0.1 ══veth══ eth0 10.250.0.2   sandbox 0 (gVisor) │
│   asb1 10.250.0.5 ══veth══ eth0 10.250.0.6   sandbox 1 (gVisor) │
│   ...                                                           │
└─────────────────────────────────────────────────────────────────┘
```

## 1. Address allocation

- Env `SANDBOX_SUBNET` (default `10.250.0.0/16`) is split into /30 blocks, one per sandbox: block n has gateway `.4n+1` (Pod side `asb<n>`) and sandbox `.4n+2`. A /16 holds 16384 blocks; the default `maxSandboxes` = 1000 uses `10.250.0.0`–`10.250.15.255`.
- Startup check: the subnet must not contain the DNS relay's upstreams or overlap the Pod's own addresses (they would be routed to a sandbox veth).
- **IPs are managed by Workerlet, not by CNI or K8s**: an in-memory index pool (`ipPool` in `pkg/workerlet/network/sandbox.go`).
  - Create takes a free index n, derives the block's two addresses and configures both veth ends;
  - delete returns n after the link and netns are removed; freed indexes are reused first (LIFO);
  - when all indexes are taken (`WORKERLET_MAX_SANDBOXES`), create fails.
- No persistence: after a Workerlet restart the Worker is always empty ([03 §3](03-workerlet.md)); startup deletes all leftover `asb*` links and netns and the pool starts fresh.
- **An IP means something only inside its Worker Pod**: every Worker uses the same `SANDBOX_SUBNET`, so sandboxes on different Workers can both be `10.250.0.2`, and they are unreachable from outside the Pod.
  - The public API therefore returns no IP; clients always go through `/sandboxes/router/{id}/{port}`, proxied by Workerlet.
  - On egress the Pod kernel rewrites the source to the Pod IP (SNAT); the outside world sees the Pod IP.
  - Workerlet internal API sandbox records include `ip` and `link` (Pod-side link name) for troubleshooting ([05 §4.3](05-api.md), [10 §5](10-operations.md)).

## 2. Setup and teardown

Create (`pkg/workerlet/network/sandbox_linux.go`):
1. Allocate index n.
2. Create a netns and bind-mount it at `/run/agent-sandbox/netns/<id>` (unshare runs on a locked OS thread that is discarded afterwards, so no other goroutine ends up in the wrong netns).
3. Create the veth: Pod side `asb<n>`, peer `eth0` **created directly inside the sandbox netns** (create-then-move is slower and holds the global RTNL lock longer); MTU equals the Pod's egress interface.
4. Addresses: Pod side `.1/30` up; sandbox side `lo` up, `eth0` `.2/30` up, default route via `.1`. runsc `--network=sandbox` moves these addresses and routes into the gVisor network stack and removes them from the kernel netns (afterwards `ip addr` in the netns does not show them, [10 §5](10-operations.md)).
5. Bandwidth limits (§2.1).
6. Write the sandbox's `resolv.conf` (one nameserver: the gateway `.1`, i.e. the DNS relay; no search domains) and `hosts`, mounted read-only into the sandbox.

Teardown: delete `asb<n>` (the peer goes with it) -> unmount and delete the netns file -> delete generated files -> return the index.

Startup (`Init`): delete all `asb*` links and `/run/agent-sandbox/netns/*`, atomically re-install the nftables tables, then start the DNS relay (§5).

### 2.1 Bandwidth limits

Bandwidth is a safety cap only and is not used for scheduling. Syntax follows K8s `kubernetes.io/ingress-bandwidth` / `egress-bandwidth`, in bit/s:
- the template sets `bandwidth: {ingress: 16M, egress: 16M}`; either direction may be omitted;
- **no `bandwidth` means no limit** (no default) and no qdisc is created.

ingress is traffic into the sandbox (downloads); egress is traffic from the sandbox (uploads, internet access).

A tbf qdisc on each veth end shapes traffic **leaving** that end:

| Direction | Location |
|---|---|
| ingress (into the sandbox) | root qdisc of the Pod-side `asb<n>` |
| egress (out of the sandbox) | root qdisc of the sandbox-side `eth0` (in the sandbox netns) |

- Parameters: burst = 10ms of traffic, at least 256KiB; queue latency up to 25ms (as the CNI bandwidth plugin).
- Security: the qdiscs are in the host kernel; the sandbox uses gVisor's own network stack and cannot touch them.
- Cleanup: qdiscs go away with the veth.
- Requirements: only kernel `sch_tbf`; no ifb device.
- Egress is not policed (dropped) on the Pod side: gVisor TCP recovers from drops very slowly (a 100M police limit yielded about 1.3 Mbit/s), whereas the queueing tbf reaches the limit.

Measured on cgroup v1 and v2 Workers: a 16M limit gives about 15.3–15.4 Mbit/s each way; 100M gives 93–96 Mbit/s.

## 3. nftables (one table in the Pod netns)

Only traffic on `asb*` links is handled; other Pod traffic is unaffected (policy accept).

```
table inet agent_sandbox {
  chain forward {
    type filter hook forward priority filter; policy accept;
    oifname "asb*" ct state established,related accept      # return traffic
    oifname "asb*" drop                                      # no inbound connections to sandboxes (incl. sandbox-to-sandbox)
    iifname "asb*" ct state invalid drop
    iifname "asb*" ip saddr != <SANDBOX_SUBNET> drop          # anti-spoofing: source must be in the sandbox subnet
    iifname "asb*" fib saddr . iif oif missing drop          # stricter anti-spoofing: source must belong to the incoming veth (if supported)
    iifname "asb*" ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16,
                              172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4,
                              <node IP HOST_IP>/32, <deniedCIDRs> } reject with icmpx type admin-prohibited
    iifname "asb*" meta nfproto ipv4 accept                  # everything else (internet)
    iifname "asb*" drop                                      # IPv6 etc.
  }
  chain input {                                              # no access to the Pod itself (Workerlet :9090, Pod IP, gateway addresses)
    type filter hook input priority filter; policy accept;
    iifname "asb*" ct state established,related accept      # replies to Workerlet's connections to sandboxes
    iifname "asb*" meta l4proto { tcp, udp } th dport 53 accept   # the DNS relay (§5)
    iifname "asb*" drop
    meta l4proto { tcp, udp } th dport 53 drop              # the relay is not a resolver for anyone else
  }
}
table ip agent_sandbox {
  chain prerouting {                                         # empty: kernels < 4.18 reverse-NAT replies only if a prerouting NAT chain is registered
    type nat hook prerouting priority dstnat;
  }
  chain postrouting {
    type nat hook postrouting priority srcnat;
    ip saddr <SANDBOX_SUBNET> oifname != "asb*" masquerade
  }
}
```

- Filtering is in `table inet agent_sandbox` (kernel >= 3.14), NAT in `table ip agent_sandbox`; NAT in an `inet` table would need kernel >= 5.2.
- Applied with `nft -f -` in one transaction (`add table; delete table; table {...}`) replacing the old tables. The Worker image must include `nftables`.
- **Degrades by kernel capability**: some kernels lack `nft_fib` (e.g. some 5.4 kernels) or `nft_reject_inet`. Workerlet tries "fib + reject", then "reject only", then "neither (drop)"; a failed attempt rolls back the whole transaction, never leaving partial rules. The chosen variant is logged in the startup line `sandbox network ready` as `antiSpoofFib` and `rejectDenied`. Without fib, subnet-level anti-spoofing still applies (a sandbox can only spoof addresses of other sandboxes on the same Worker).
- **reject instead of drop** (as Substrate) so programs fail immediately; in practice gVisor's TCP still waits for the timeout on ICMP admin-prohibited, so it behaves like drop, with no downside.
- The node IP (`HOST_IP`, Downward API) is denied too, so node ports such as kubelet (10250) are closed to sandboxes even if the node IP is not in a private range.
- If the cluster's K8s API endpoint is a public IP, add it to `deniedCIDRs`.
- Other tables in the same Pod netns whose forward chain defaults to drop will block sandbox traffic (any base chain's drop is final).
- The full applied ruleset is in the Debug log `nft ruleset applied`; inspect the live rules with `nft list table inet agent_sandbox` ([10 §5](10-operations.md)).

### Private TCP destinations

To reach a dedicated private Git or package server, an operator can set this variable in the Worker container of a pool's `podTemplate`:

```json
{"name": "SANDBOX_ALLOWED_PRIVATE_TCP", "value": "10.20.30.40:443,192.168.5.7:8443"}
```

Each pair adds one outbound TCP exception after the sandbox isolation and source checks, before the default private-range rejection. Other ports, UDP, DNS forwarding and public egress are unchanged. Unset or empty keeps the original rules. This applies to **every sandbox on the Worker**. A sandbox's environment and SDK options cannot change it.

Use literal RFC 1918 IPv4 addresses and ports 1–65535. Workerlet refuses to start on invalid entries, missing IPv4 `HOST_IP`, or conflicts with the node, Worker, sandbox subnet or `SANDBOX_DENIED_CIDRS`. Link-local addresses, including cloud metadata, cannot be selected.

Use stable, dedicated destinations. The rule cannot distinguish hostnames, paths, or changes in ownership of an address. Never list shared proxies, cluster control endpoints or other sensitive services. Changes to the pool template roll the Workers. Check connectivity to the intended endpoint and confirm other private destinations remain blocked.

## 4. Ingress (data plane)

The ApiServer proxies `/sandboxes/router/{id}/{port}/...` to `Workerlet :9090 /proxy/{id}/{port}/...`. Workerlet looks up the sandbox and connects to `sandbox IP:port` directly using `httputil.ReverseProxy` (`FlushInterval=-1` for envd's streaming responses; WebSocket Upgrade supported). No DNAT, no Pod ports used.

## 5. DNS

Sandboxes resolve through Workerlet: their `resolv.conf` names their gateway (`.4n+1`), and Workerlet listens on `0.0.0.0:53` (UDP and TCP) in the Pod netns and asks the upstream nameservers itself (`pkg/workerlet/network/dnsrelay.go`). Upstreams default to the nameservers in the Pod's `/etc/resolv.conf` (normally cluster DNS); `sandboxDNS` overrides them. Nothing needs configuring per environment.

Why a relay rather than forwarding sandbox packets to cluster DNS: queries leaving from the Pod resolve exactly as the Pod's own do. On eklet (TKE serverless nodes) a Service ClusterIP such as kube-dns is translated only for connections the Pod opens; forwarded sandbox packets to the ClusterIP get no reply. A NodeLocal DNSCache address (169.254.20.10) works the same way.

- UDP: each query is sent on its own connected socket to the upstreams in order, 2 s per attempt; SERVFAIL, NOTIMP and REFUSED move on to the next, and if all fail the last such answer is returned. Answers must match the query ID and have QR set. A truncated answer is passed back as is, and the client retries over TCP.
- TCP: one upstream connection per client connection, bytes passed through (pipelined queries and half-close work); closed after 10 s idle.
- Only sources in `SANDBOX_SUBNET` are answered, at most 64 in-flight UDP queries plus open TCP connections per sandbox (excess UDP is dropped, excess TCP closed). nftables drops port 53 to the Pod from any other interface (§3).
- Messages are not parsed beyond the header, and queries are not filtered: internal names can resolve even when the destination IP is blocked. DNS tunnelling is not addressed.
- A sandbox may still use a public resolver of its own (e.g. `8.8.8.8`); that is ordinary forwarded egress. Cluster DNS is no longer reachable directly (its ClusterIP is in the deny list).
- The relay replies from the address the routing table picks towards the sandbox, i.e. its gateway; a query sent to another local address (e.g. the Pod IP) gets an answer the sandbox discards.
- The relay lives as long as Workerlet; a Workerlet restart empties the Worker anyway ([03 §3](03-workerlet.md)).

## 6. Pod requirements

- `NET_ADMIN` (veth, addresses, routes, nftables), `SYS_ADMIN` (unshare, netns mounts), `NET_BIND_SERVICE` (the DNS relay on port 53; without it Workerlet fails at startup).
- Pod `net.ipv4.ip_forward` = 1. A new netns inherits IPv4 settings from the node, and K8s nodes must have forwarding enabled (kube-proxy/CNI need it; kubeadm preflight checks it), so this normally holds. Workerlet checks at startup and fails with remediation hints (enable it on the node, or allow it via kubelet `--allowed-unsafe-sysctls` and set it on the Pod). `/proc/sys` is read-only in the container; Workerlet does not change it.
- Node kernel modules `veth`, `nf_tables`, `nft_nat`, `nft_masq`, `nft_ct`, `sch_tbf` (available since 3.18; verified on 5.4 and 5.15).

## 8. Not supported yet

- Egress domain allow-lists and per-connection logging: would need a proxy mode (traffic redirected to a proxy in Workerlet, deciding by SNI/Host).
- DNS query filtering (Substrate validates each query against the egress policy); the relay (§5) is where it would go.
