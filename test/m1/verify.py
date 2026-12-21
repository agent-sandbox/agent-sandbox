#!/usr/bin/env python3
"""M1 acceptance test: one Workerlet with real runsc + sandbox network.

Runs inside the Worker Pod (stdlib only), against a Workerlet on localhost:9090.
Usage: verify.py <token-file> <sandboxID>...   (IDs must belong to this Worker;
at least 2; the extra ones are used for the density test)

Checks (docs/01-architecture.md §6 M1):
  1. create; envd reachable through the Workerlet proxy; envd access token enforced
  2. files are per sandbox; commands run as `user` with the env vars given at create
  3. limits: guest memory / CPU follow the spec; host cgroup exists
  4. egress: public internet and DNS work; private, metadata, Pod-local and
     other sandboxes are blocked
  5. delete leaves nothing behind (netns, veth, cgroup, state dir)
  6. density: create the remaining IDs concurrently
"""
import base64
import concurrent.futures as cf
import glob
import json
import os
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request

WORKERLET = "http://127.0.0.1:9090"
ENVD_PORT = 49983
ACCESS_TOKEN = "m1-access-token"
MEM_MIB = 256
CPU_MILLI = 500

TOKEN = open(sys.argv[1]).read().strip()
IDS = sys.argv[2:]
failures = []


def check(name, ok, detail=""):
    print(("PASS " if ok else "FAIL ") + name + (f"  [{detail}]" if detail else ""), flush=True)
    if not ok:
        failures.append(name)


def call(method, path, body=None, headers=None, timeout=60):
    h = {"X-Agent-Sandbox-Token": TOKEN}
    h.update(headers or {})
    data = None
    if body is not None:
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
        h.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(WORKERLET + path, data=data, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def envd(sid, method, path, body=None, headers=None, token=True, timeout=60):
    h = {"X-Access-Token": ACCESS_TOKEN} if token else {}
    h.update(headers or {})
    return call(method, f"/proxy/{sid}/{ENVD_PORT}{path}", body, h, timeout)


# Template image the Workerlet pulls (docs/03-workerlet.md §6.1); override with M1_IMAGE.
IMAGE = os.environ.get("M1_IMAGE", "ghcr.io/agent-sandbox/sandbox-base:1.0.0")


def create(sid, mem=MEM_MIB, cpu=CPU_MILLI):
    # Request = limit here: the checks below read the limits back from cgroups.
    return call("POST", "/internal/v1/sandboxes", {
        "sandboxID": sid, "owner": "m1", "template": "base", "image": IMAGE,
        "cpuRequestMilli": cpu, "cpuLimitMilli": cpu, "memoryRequestMiB": mem, "memoryLimitMiB": mem,
        "timeoutSeconds": 600, "envdAccessToken": ACCESS_TOKEN, "envVars": {"FOO": "bar"},
    })


def run(sid, cmd, user="user", timeout=60):
    """Run a shell command through envd's connect-rpc process API (server stream)."""
    msg = json.dumps({"process": {"cmd": "/bin/bash", "args": ["-l", "-c", cmd], "envs": {}}}).encode()
    status, raw = envd(sid, "POST", "/process.Process/Start", struct.pack(">BI", 0, len(msg)) + msg, {
        "Content-Type": "application/connect+json",
        "Connect-Protocol-Version": "1",
        "Authorization": "Basic " + base64.b64encode(f"{user}:".encode()).decode(),
    }, timeout=timeout)
    if status != 200:
        return None, f"http {status}: {raw[:200]!r}"
    out, code, i = b"", None, 0
    while i + 5 <= len(raw):
        flags, n = struct.unpack(">BI", raw[i:i + 5])
        frame = json.loads(raw[i + 5:i + 5 + n] or b"{}")
        i += 5 + n
        if flags & 0x02:  # end of stream: trailers / error
            if "error" in frame:
                return None, frame["error"]
            continue
        ev = frame.get("event", {})
        for k in ("stdout", "stderr"):
            if k in ev.get("data", {}):
                out += base64.b64decode(ev["data"][k])
        if "end" in ev:
            code = ev["end"].get("exitCode", 0)
    return code, out.decode(errors="replace")


def sh(cmd):
    return subprocess.run(cmd, shell=True, capture_output=True, text=True).stdout.strip()


def leftovers(sid):
    found = []
    for p in [f"/run/agent-sandbox/netns/{sid}", f"/run/agent-sandbox/net/{sid}", f"/var/lib/agent-sandbox/sandboxes/{sid}"]:
        if os.path.exists(p):
            found.append(p)
    found += glob.glob(f"/sys/fs/cgroup/*/sandboxes/sbx-{sid}") + glob.glob(f"/sys/fs/cgroup/sandboxes/sbx-{sid}")
    if sid in sh("runsc --root=/run/agent-sandbox/runsc list -quiet"):
        found.append("runsc container")
    return found


def main():
    a, b, rest = IDS[0], IDS[1], IDS[2:]
    pod_ip = sh("ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1")
    node_ip = os.environ.get("NODE_IP", "")

    print("== 1. create + envd via proxy")
    t = time.time()
    st, body = create(a)
    check("create A", st == 201, f"{st} {time.time() - t:.2f}s")
    st, body = create(b)
    check("create B", st == 201, str(st))
    st, _ = envd(a, "GET", "/health", token=False)
    check("envd /health via proxy", st == 204, str(st))
    st, _ = call("GET", f"/proxy/{a}/{ENVD_PORT}/health", headers={"X-Agent-Sandbox-Token": "wrong"})
    check("proxy rejects wrong internal token", st == 401, str(st))
    st, _ = envd(a, "GET", "/files?path=/etc/hostname&username=user", token=False)
    check("envd requires access token", st == 401, str(st))

    print("== 2. files, commands, env")
    boundary = "m1boundary"
    form = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"hello.txt\"\r\n"
            f"Content-Type: application/octet-stream\r\n\r\nhello from A\r\n--{boundary}--\r\n").encode()
    st, _ = envd(a, "POST", "/files?path=/home/user/hello.txt&username=user", form,
                 {"Content-Type": f"multipart/form-data; boundary={boundary}"})
    check("upload file to A", st in (200, 201), str(st))
    st, data = envd(a, "GET", "/files?path=/home/user/hello.txt&username=user")
    check("read file from A", st == 200 and data == b"hello from A", f"{st} {data[:40]!r}")
    st, _ = envd(b, "GET", "/files?path=/home/user/hello.txt&username=user")
    check("file not visible in B", st == 404, str(st))
    code, out = run(a, 'echo "$(id -un) FOO=$FOO host=$(hostname)"')
    check("run command as user with env", code == 0 and f"user FOO=bar host={a}" in out, repr(out)[:120])

    print("== 3. limits")
    code, out = run(a, "awk '/MemTotal/{print int($2/1024)}' /proc/meminfo; nproc")
    lines = out.split() if code == 0 else []
    check("guest MemTotal ~= spec", code == 0 and lines and abs(int(lines[0]) - MEM_MIB) <= 16, f"{lines}")
    if os.path.exists("/sys/fs/cgroup/cgroup.controllers"):  # cgroup v2
        lim = sh(f"cat /sys/fs/cgroup/sandboxes/sbx-{a}/memory.max")
        quota = sh(f"cat /sys/fs/cgroup/sandboxes/sbx-{a}/cpu.max").split(" ")[0]
    else:
        lim = sh(f"cat /sys/fs/cgroup/memory/sandboxes/sbx-{a}/memory.limit_in_bytes")
        quota = sh(f"cat /sys/fs/cgroup/cpu,cpuacct/sandboxes/sbx-{a}/cpu.cfs_quota_us")
    check("host memory cgroup limit", lim == str(MEM_MIB << 20), lim)
    check("host cpu quota", quota == str(CPU_MILLI * 100), quota)

    print("== 4. egress policy (from inside A)")
    _, b_ip = run(b, "awk -v h=$(hostname) '$2==h{print $1}' /etc/hosts")
    b_ip = b_ip.strip() if isinstance(b_ip, str) else ""
    probe = r'''
import socket, sys, json
res = {}
def tcp(name, host, port):
    try:
        socket.create_connection((host, port), timeout=3).close(); res[name] = "open"
    except Exception as e:
        res[name] = type(e).__name__
try:
    res["dns"] = socket.gethostbyname("www.baidu.com")
except Exception as e:
    res["dns"] = "ERR " + type(e).__name__
tcp("public", "www.baidu.com", 443)
for name, host, port in json.loads(sys.argv[1]):
    tcp(name, host, port)
print(json.dumps(res))
'''
    targets = [
        ["pod ip :9090 (workerlet)", pod_ip, 9090],
        ["gateway :9090", "10.251.0.1", 9090],
        ["sandbox B envd", b_ip, ENVD_PORT],
        ["k8s api (kubernetes.default)", "kubernetes.default.svc.cluster.local", 443],
        ["metadata 169.254.0.23", "169.254.0.23", 80],
        ["metadata 169.254.169.254", "169.254.169.254", 80],
    ]
    if node_ip:
        targets.append(["node kubelet", node_ip, 10250])
    b64 = base64.b64encode(probe.encode()).decode()
    code, out = run(a, f"echo {b64} | base64 -d > /tmp/probe.py && python3 /tmp/probe.py '{json.dumps(targets)}'", timeout=120)
    try:
        res = json.loads(str(out).strip().splitlines()[-1])
    except Exception:
        res = {}
        check("probe ran", False, repr(out)[:200])
    check("DNS resolves", res.get("dns", "ERR").count(".") == 3, res.get("dns"))
    check("public internet reachable", res.get("public") == "open", res.get("public"))
    for name, _, _ in targets:
        check(f"blocked: {name}", res.get(name) not in (None, "open"), res.get(name))

    print("== 5. delete leaves nothing behind")
    st, _ = call("DELETE", f"/internal/v1/sandboxes/{a}")
    check("delete A", st == 200, str(st))
    check("no leftovers for A", leftovers(a) == [], str(leftovers(a)))
    st, _ = call("GET", f"/internal/v1/sandboxes/{a}")
    check("A is gone", st == 404, str(st))
    st, _ = envd(b, "GET", "/health", token=False)
    check("B unaffected", st == 204, str(st))

    if rest:
        print(f"== 6. density: {len(rest)} more sandboxes concurrently (128MiB, 100m)")
        usage = "/sys/fs/cgroup/memory.current" if os.path.exists("/sys/fs/cgroup/memory.current") \
            else "/sys/fs/cgroup/memory/memory.usage_in_bytes"
        mem0 = sh(f"cat {usage}")
        t = time.time()
        with cf.ThreadPoolExecutor(len(rest)) as ex:
            results = list(ex.map(lambda s: create(s, mem=128, cpu=100)[0], rest))
        took = time.time() - t
        ok = [s for s, r in zip(rest, results) if r == 201]
        check("concurrent create", len(ok) == len(rest), f"{len(ok)}/{len(rest)} in {took:.1f}s; codes {sorted(set(results))}")
        healthy = sum(envd(s, "GET", "/health", token=False)[0] == 204 for s in ok)
        check("all healthy", healthy == len(ok), f"{healthy}/{len(ok)}")
        time.sleep(10)
        mem1 = sh(f"cat {usage}")
        cpu = sh("top -bn2 -d3 | awk '/runsc-sandbox|envd/ && $9>0 {s+=$9} END{print s+0}'")
        print(f"   pod memory +{(int(mem1) - int(mem0)) >> 20} MiB for {len(ok)} sandboxes; idle CPU of sandbox processes ~{cpu}%")
        st, body = call("GET", "/internal/v1/sandboxes")
        print("   worker status:", json.loads(body).get("status"))
        for s in ok:
            call("DELETE", f"/internal/v1/sandboxes/{s}")
        left = [s for s in ok if leftovers(s)]
        check("density sandboxes deleted cleanly", not left, str(left))

    call("DELETE", f"/internal/v1/sandboxes/{b}")
    check("no leftovers for B", leftovers(b) == [], str(leftovers(b)))
    check("no asb* links left", sh("ip -o link | grep -c ' asb' || true") == "0")
    print("\n" + ("ALL PASSED" if not failures else f"{len(failures)} FAILED: {failures}"))
    sys.exit(1 if failures else 0)


if __name__ == "__main__":
    main()
