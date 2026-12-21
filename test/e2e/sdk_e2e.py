#!/usr/bin/env python3
"""End-to-end test through the official E2B Python SDK (pip install e2b).

Exercises ApiServer + Workerlet + runsc as a user would: control plane
(create/list/get/timeout/connect/kill), data plane through the path router
(envd files, commands, streaming, a user HTTP port), owner isolation,
capacity exhaustion (503) and timeout expiry.

Test cases, in the order they run. Cases 1-13 share one sandbox (the default
template, "base"); the rest create their own. A case prints PASS/FAIL with a
detail line; the exit code is non-zero if any failed.

  1.  create                  Sandbox.create() with metadata and envVars; reports the create time.
  2.  info                    get_info(): sandbox ID, templateID "base", metadata, is_running().
  3.  commands                run as "user" and as "root"; envVars reach the process;
                              a non-zero exit code raises with that code.
  4.  streaming output        on_stdout chunks arrive while the command still runs
                              (Connect streams are not buffered by the two proxy layers).
  5.  files                   256 KiB binary and UTF-8 text round trip, directory listing,
                              checksum verified inside the sandbox.
  6.  background process      start, appear in commands.list(), kill.
  7.  user port via router    http.server on :8000 in the sandbox, fetched through
                              /sandboxes/router/{id}/8000/.
  8.  egress blocked          connections to private ranges and the metadata address fail.
  9.  dns + https             a script in the sandbox resolves E2E_DNS_HOST through the
                              Workerlet DNS relay, fetches it over HTTPS (status < 500), and
                              gets NXDOMAIN for a ".invalid" name. With logLevel debug this
                              leaves type=network audit lines (docs/09-opentelemetry.md).
  10. set_timeout + connect   set_timeout() moves end_at; Sandbox.connect() gives a working handle.
  11. list + isolation        the owner lists it; another key cannot list, get or connect it,
                              and its kill() has no effect.
  12. pause                   not supported: the SDK gets 501.
  13. kill                    kill() succeeds, the sandbox is gone (404), a second kill() reports
                              "not found", and it drops out of the list.
  14. code interpreter        (E2E_CODE_TEMPLATE) run_code() right after create, state kept
                              between calls, exceptions reported, a new context is isolated.
  15. safety caps             (E2E_LIMITED_TEMPLATE) writing past the writable-layer cap gives
                              ENOSPC at about the cap and recovers after rm; 8 MB up and down
                              through the data plane stays under the bandwidth cap (x1.3).
  16. refused                 (E2E_REJECT_TEMPLATES) a template no Worker can host gets 503.
  17. capacity                (E2E_CAPACITY) fill the whole pool concurrently, every sandbox
                              answers, the next create gets 503.
  18. timeout + idle expiry   timeout=10s and metadata idleTimeout=15 sandboxes are removed by
                              the leader's minutely scan (not earlier than their timeouts,
                              within about 100 s).
  19. no leftovers            no sandbox of this key remains.

Environment:
  E2B_API_URL         http://<host>/api/e2b
  E2B_DOMAIN          <host>            (data plane: http://<host>/sandboxes/router/...)
  E2B_API_KEY         key of user A
  E2B_API_KEY_OTHER   key of user B     (isolation checks)
  E2E_CAPACITY        sandboxes that fit in the whole pool (capacity test; 0 skips)
  E2E_DNS_HOST        name the sandbox resolves and fetches over https (default baidu.com)
  E2E_CODE_TEMPLATE   template with the code interpreter on :49999 (e2b-code-interpreter
                      tests; default sandbox-base-code, empty skips)
  E2E_REJECT_TEMPLATES  comma-separated templates that no Worker can host
                      (request above the Worker's requests, or limit above its
                      limits); each create must be refused with 503
  E2E_LIMITED_TEMPLATE  template with small safety caps (writable layer and
                      bandwidth); empty skips. Its caps:
  E2E_LIMITED_DISK_MIB, E2E_LIMITED_BPS   (e.g. 512 and 16000000)

Verified with e2b 2.21.1 + e2b-code-interpreter 2.4.1 (main versions in use) and e2b 2.64.
"""
import concurrent.futures as cf
import os
import sys
import time
import traceback
import urllib.request

from e2b import Sandbox
from e2b.connection_config import ConnectionConfig
from e2b.exceptions import NotFoundException, SandboxException

try:  # e2b >= 2.6x maps 503 to ServiceBusyException; 2.21 raises SandboxException("503: ...")
    from e2b.exceptions import ServiceBusyException
except ImportError:
    ServiceBusyException = None


# --- SDK patch (same as v1 examples/config.py): path routing over plain HTTP.
def _host(self, sandbox_id, sandbox_domain, port):
    return f"{sandbox_domain or self.domain}/sandboxes/router/{sandbox_id}/{port}"


def _url(self, sandbox_id, sandbox_domain, port=None):
    return "http://" + self.get_host(sandbox_id, sandbox_domain, self.envd_port if port is None else port)


ConnectionConfig.get_host = _host
ConnectionConfig.get_sandbox_url = _url
ConnectionConfig.get_sandbox_direct_url = _url  # newer SDKs only

try:
    from e2b_code_interpreter import Sandbox as CodeSandbox
    from e2b_code_interpreter.constants import JUPYTER_PORT

    CodeSandbox._jupyter_url = property(lambda self: "http://" + self.get_host(JUPYTER_PORT))
except ImportError:
    CodeSandbox = None

KEY = os.environ["E2B_API_KEY"]
OTHER = os.environ["E2B_API_KEY_OTHER"]
CAPACITY = int(os.environ.get("E2E_CAPACITY", "0"))
CODE_TEMPLATE = os.environ.get("E2E_CODE_TEMPLATE", "sandbox-base-code")
LIMITED_TEMPLATE = os.environ.get("E2E_LIMITED_TEMPLATE", "")
LIMITED_DISK_MIB = int(os.environ.get("E2E_LIMITED_DISK_MIB", "0"))
LIMITED_BPS = int(os.environ.get("E2E_LIMITED_BPS", "0"))
REJECT_TEMPLATES = [t for t in os.environ.get("E2E_REJECT_TEMPLATES", "").split(",") if t]

results = []


def check(name, fn):
    t0 = time.time()
    try:
        detail = fn() or ""
        results.append((True, name))
        print(f"PASS {name} ({time.time() - t0:.1f}s) {detail}", flush=True)
    except Exception as e:  # noqa: BLE001
        results.append((False, name))
        print(f"FAIL {name} ({time.time() - t0:.1f}s): {type(e).__name__}: {e}", flush=True)
        traceback.print_exc(limit=3)


def expect(cond, msg):
    if not cond:
        raise AssertionError(msg)


def expect_busy(create):
    """create() must be refused with 503 (no capacity); returns the error text."""
    try:
        s = create()
    except Exception as e:  # noqa: BLE001
        busy = ServiceBusyException and isinstance(e, ServiceBusyException)
        busy = busy or (isinstance(e, SandboxException) and str(e).startswith("503"))
        expect(busy, f"expected 503, got {type(e).__name__}: {e}")
        return f"{type(e).__name__}: {e}"
    s.kill()
    raise AssertionError(f"created {s.sandbox_id}, expected 503")


def worker_of(sandbox_id):
    return sandbox_id.split("-")[1]  # <keyShort>-<workerShortID>-<random> (docs/sandbox-id.md)


def mine(api_key=KEY):
    return {s.sandbox_id for s in Sandbox.list(api_key=api_key).next_items()}


def eventually(cond, what, timeout=8):
    """List reads each replica's cache of the sandbox records (docs/11-sandbox-lifecycle.md §3.2):
    another replica's create or delete shows up within about a second."""
    t0 = time.time()
    while not cond():
        if time.time() - t0 > timeout:
            raise AssertionError(f"{what} not true within {timeout}s")
        time.sleep(0.3)
    return time.time() - t0


def gone(sid):
    """Per-sandbox reads are strongly consistent: they read the record from the API."""
    try:
        Sandbox.get_info(sid, api_key=KEY)
        return False
    except NotFoundException:
        return True


sbx = None


def t_create():
    global sbx
    t0 = time.time()
    sbx = Sandbox.create(timeout=300, metadata={"suite": "e2e"}, envs={"E2E_VAR": "hello"}, api_key=KEY)
    return f"id={sbx.sandbox_id} create={time.time() - t0:.2f}s"


def t_info():
    info = sbx.get_info()
    expect(info.sandbox_id == sbx.sandbox_id, info)
    expect(info.template_id == "base", info.template_id)
    expect(info.metadata.get("suite") == "e2e", info.metadata)
    expect(sbx.is_running(), "is_running false")
    return f"end_at={info.end_at:%H:%M:%S}"


def t_commands():
    r = sbx.commands.run("id -un; echo $E2E_VAR; cat /etc/hostname")
    lines = r.stdout.split()
    expect(lines[0] == "user", r.stdout)
    expect(lines[1] == "hello", f"envVars not passed: {r.stdout}")
    r = sbx.commands.run("id -u", user="root")
    expect(r.stdout.strip() == "0", r.stdout)
    try:
        sbx.commands.run("exit 3")
        raise AssertionError("non-zero exit not raised")
    except Exception as e:  # CommandExitException
        expect(getattr(e, "exit_code", None) == 3, e)


def t_streaming():
    chunks = []
    r = sbx.commands.run("for i in 1 2 3; do echo line$i; sleep 0.5; done", on_stdout=lambda s: chunks.append((time.time(), s)))
    expect(r.stdout.split() == ["line1", "line2", "line3"], r.stdout)
    expect(len(chunks) >= 2 and chunks[-1][0] - chunks[0][0] > 0.6, f"not streamed: {chunks}")
    return f"{len(chunks)} chunks over {chunks[-1][0] - chunks[0][0]:.1f}s"


def t_files():
    data = os.urandom(256 * 1024)
    sbx.files.write("/home/user/blob.bin", data)
    expect(sbx.files.read("/home/user/blob.bin", format="bytes") == data, "binary round trip")
    sbx.files.write("/home/user/a.txt", "héllo")
    expect(sbx.files.read("/home/user/a.txt") == "héllo", "text round trip")
    names = {e.name for e in sbx.files.list("/home/user")}
    expect({"blob.bin", "a.txt"} <= names, names)
    r = sbx.commands.run("sha256sum /home/user/blob.bin")
    import hashlib
    expect(r.stdout.split()[0] == hashlib.sha256(data).hexdigest(), "checksum in sandbox")


def t_background():
    h = sbx.commands.run("sleep 600", background=True)
    expect(any(p.pid == h.pid for p in sbx.commands.list()), "background process not listed")
    expect(sbx.commands.kill(h.pid), "kill returned false")


def t_user_port():
    sbx.commands.run("cd /tmp && echo port-ok > index.html && python3 -m http.server 8000 >/dev/null 2>&1", background=True)
    url = "http://" + sbx.get_host(8000) + "/index.html"
    for _ in range(30):
        try:
            body = urllib.request.urlopen(url, timeout=3).read().decode()
            expect(body.strip() == "port-ok", body)
            return url
        except Exception:  # noqa: BLE001
            time.sleep(0.5)
    raise AssertionError(f"{url} not reachable")


def t_egress_policy():
    code = (
        "import socket\n"
        "def tcp(h,p):\n"
        "  try: socket.create_connection((h,p),2).close(); return 'open'\n"
        "  except Exception as e: return type(e).__name__\n"
        "print(tcp('10.100.0.1',443), tcp('169.254.169.254',80))\n"
    )
    sbx.files.write("/tmp/probe.py", code)
    out = sbx.commands.run("python3 /tmp/probe.py").stdout.split()
    expect("open" not in out, f"private ranges reachable: {out}")
    return f"private={out}"


DNS_HOST = os.environ.get("E2E_DNS_HOST", "baidu.com")  # a name the Workers' upstream resolvers can answer


def t_dns_request():
    """A script in the sandbox resolves a name (through the Workerlet DNS relay) and fetches it over HTTPS.
    With logLevel debug this leaves type=network records: the router requests that ran the script (ApiServer)
    and the lookup itself with qname/sandboxID/ip (Workerlet); the test only proves the path works."""
    code = (
        "import socket, urllib.request\n"
        f"h = {DNS_HOST!r}\n"
        "ips = sorted({a[4][0] for a in socket.getaddrinfo(h, 443, socket.AF_INET)})\n"
        "st = urllib.request.urlopen('https://' + h, timeout=10).status\n"
        "try: socket.getaddrinfo('no-such-name.invalid', 443); bad = 'resolved'\n"
        "except socket.gaierror: bad = 'nxdomain'\n"
        "print(len(ips), st, bad)\n"
    )
    sbx.files.write("/tmp/dns.py", code)
    n, status, bad = sbx.commands.run("python3 /tmp/dns.py", timeout=30).stdout.split()
    expect(int(n) >= 1, f"{DNS_HOST} did not resolve")
    expect(int(status) < 500, f"https://{DNS_HOST} -> {status}")
    expect(bad == "nxdomain", f"invalid name: {bad}")
    return f"{DNS_HOST}: {n} addr, https {status}, .invalid {bad}; sandbox {sbx.sandbox_id}"


def t_timeout_and_connect():
    before = sbx.get_info().end_at
    sbx.set_timeout(900)
    after = sbx.get_info().end_at
    expect((after - before).total_seconds() > 500, f"{before} -> {after}")
    again = Sandbox.connect(sbx.sandbox_id, api_key=KEY)
    expect(again.commands.run("echo c").stdout.strip() == "c", "connect")


def t_list_and_isolation():
    eventually(lambda: sbx.sandbox_id in mine(), "own sandbox listed")
    expect(sbx.sandbox_id not in mine(OTHER), "visible to another key")
    for op in (lambda: Sandbox.get_info(sbx.sandbox_id, api_key=OTHER),
               lambda: Sandbox.connect(sbx.sandbox_id, api_key=OTHER)):
        try:
            op()
            raise AssertionError("another key could access the sandbox")
        except NotFoundException:
            pass
    expect(Sandbox.kill(sbx.sandbox_id, api_key=OTHER) is False, "another key killed it")
    expect(sbx.is_running(), "sandbox gone after foreign kill")


def t_pause_unsupported():
    try:
        sbx.pause()
        raise AssertionError("pause succeeded")
    except Exception as e:  # noqa: BLE001
        expect("501" in str(e) or "not supported" in str(e).lower(), e)


def t_kill():
    sid = sbx.sandbox_id
    expect(sbx.kill() is True, "kill")
    expect(gone(sid), "get after kill should be 404")
    expect(Sandbox.kill(sid, api_key=KEY) is False, "second kill should be not found")
    lag = eventually(lambda: sid not in mine(), "dropped from list")
    return f"list caught up after {lag:.1f}s"


def t_capacity():
    t0 = time.time()
    with cf.ThreadPoolExecutor(CAPACITY) as ex:
        futs = [ex.submit(Sandbox.create, timeout=120, api_key=KEY) for _ in range(CAPACITY)]
        boxes, errs = [], []
        for f in futs:
            try:
                boxes.append(f.result())
            except Exception as e:  # noqa: BLE001
                errs.append(e)
    took = time.time() - t0
    try:
        expect(not errs, f"{len(errs)}/{CAPACITY} creates failed: {errs[:2]}")
        per_worker = {}
        for b in boxes:
            per_worker[worker_of(b.sandbox_id)] = per_worker.get(worker_of(b.sandbox_id), 0) + 1
        refusal = expect_busy(lambda: Sandbox.create(timeout=60, api_key=KEY))
        for b in boxes:  # every one is alive and reachable
            expect(b.commands.run("echo ok").stdout.strip() == "ok", b.sandbox_id)
        return f"{CAPACITY} concurrent in {took:.1f}s, per worker {per_worker}, next -> {refusal}"
    finally:
        with cf.ThreadPoolExecutor(8) as ex:
            list(ex.map(lambda b: b.kill(), boxes))


def t_expiry():
    """ApiServer's leader scans every minute (docs/11-sandbox-lifecycle.md §3.4): a 10s timeout ends
    between 10s and about 70s after create. An idle timeout (metadata
    idleTimeout) ends a sandbox nobody accesses, in the same scan."""
    s = Sandbox.create(timeout=10, api_key=KEY)
    idle = Sandbox.create(timeout=600, metadata={"idleTimeout": "15"}, api_key=KEY)
    t0 = time.time()
    expect(not gone(s.sandbox_id), "sandbox missing right after create")
    done = {}
    while time.time() - t0 < 100 and len(done) < 2:
        # list, not get: get is an access and would keep the idle one alive
        listed = mine()
        for name, sid in (("timeout", s.sandbox_id), ("idle", idle.sandbox_id)):
            if name not in done and sid not in listed:
                done[name] = time.time() - t0
        time.sleep(2)
    for b in (s, idle):
        try:
            b.kill()
        except Exception:
            pass
    expect("timeout" in done, "sandbox outlived its timeout")
    expect("idle" in done, "idle sandbox outlived its idle timeout")
    expect(done["timeout"] >= 9 and done["idle"] >= 14, f"ended too early: {done}")
    return f"timeout gone after {done['timeout']:.0f}s, idle after {done['idle']:.0f}s"


def t_code_interpreter():
    t0 = time.time()
    cs = CodeSandbox.create(template=CODE_TEMPLATE, timeout=300, api_key=KEY)
    created = time.time() - t0
    try:
        # Straight after create, as users do: create waits for the template's
        # readyPorts (the code server on 49999), so no retry here.
        ex = cs.run_code("x = 41\nx + 1")
        expect(ex.text == "42", f"result {ex.text!r} {ex.error}")
        ex = cs.run_code("print('out'); x")  # state kept between calls
        expect(ex.logs.stdout == ["out\n"] and ex.text == "41", f"{ex.logs} {ex.text}")
        ex = cs.run_code("1/0")
        expect(ex.error is not None and ex.error.name == "ZeroDivisionError", ex.error)
        ctx = cs.create_code_context()
        ex = cs.run_code("'x' in globals()", context=ctx)
        expect(ex.text == "False", f"new context sees old state: {ex.text}")
        expect(cs.commands.run("echo ok").stdout.strip() == "ok", "commands in code template")
        return f"create={created:.1f}s (includes code server start)"
    finally:
        cs.kill()


def t_limits():
    s = Sandbox.create(template=LIMITED_TEMPLATE, timeout=300, api_key=KEY)
    try:
        # Disk: write past the writable layer's size -> ENOSPC, at about the cap.
        r = s.commands.run(f"dd if=/dev/zero of=/home/user/fill bs=1M count={LIMITED_DISK_MIB + 200} 2>&1; "
                           "ls -l /home/user/fill | awk '{print $5}'", timeout=120)
        written = int(r.stdout.split()[-1]) >> 20
        expect("No space left" in r.stdout, f"no ENOSPC: {r.stdout[-300:]}")
        expect(LIMITED_DISK_MIB * 0.8 <= written <= LIMITED_DISK_MIB, f"wrote {written}MiB, cap {LIMITED_DISK_MIB}MiB")
        s.commands.run("rm -f /home/user/fill")
        s.commands.run("echo still-writable > /home/user/ok")  # space is back after rm

        # Bandwidth: 8MB each way through the data plane; the cap must hold.
        size = 8 << 20
        t0 = time.time()
        s.files.write("/tmp/in.bin", os.urandom(size))  # into the sandbox
        ingress = size * 8 / (time.time() - t0)
        s.commands.run(f"head -c {size} /dev/urandom > /tmp/out.bin")
        s.commands.run("cd /tmp && python3 -m http.server 8000 >/dev/null 2>&1", background=True)
        url = "http://" + s.get_host(8000) + "/out.bin"
        for _ in range(30):
            try:
                t0 = time.time()
                got = len(urllib.request.urlopen(url, timeout=60).read())
                egress = got * 8 / (time.time() - t0)
                break
            except OSError:
                time.sleep(0.5)
        else:
            raise AssertionError("http server not reachable")
        expect(got == size, f"downloaded {got}")
        for name, bps in (("ingress", ingress), ("egress", egress)):
            expect(bps <= LIMITED_BPS * 1.3, f"{name} {bps / 1e6:.1f}Mbit/s above cap {LIMITED_BPS / 1e6:.0f}Mbit/s")
        return (f"disk ENOSPC at {written}MiB (cap {LIMITED_DISK_MIB}); ingress {ingress / 1e6:.1f}, "
                f"egress {egress / 1e6:.1f} Mbit/s (cap {LIMITED_BPS / 1e6:.0f})")
    finally:
        s.kill()


check("create", t_create)
if sbx:
    for name, fn in [("info", t_info), ("commands as user/root, envVars, exit code", t_commands),
                     ("streaming output", t_streaming), ("files upload/download/list", t_files),
                     ("background process list/kill", t_background), ("user port via router", t_user_port),
                     ("egress: private ranges blocked", t_egress_policy),
                     ("dns + https from the sandbox", t_dns_request),
                     ("set_timeout + connect", t_timeout_and_connect),
                     ("list + owner isolation", t_list_and_isolation),
                     ("pause -> not supported", t_pause_unsupported), ("kill", t_kill)]:
        check(name, fn)
if CodeSandbox and CODE_TEMPLATE:
    check(f"code interpreter ({CODE_TEMPLATE})", t_code_interpreter)
if LIMITED_TEMPLATE:
    check(f"safety caps: disk + bandwidth ({LIMITED_TEMPLATE})", t_limits)
for tpl in REJECT_TEMPLATES:
    check(f"refused: {tpl}", lambda tpl=tpl: expect_busy(lambda: Sandbox.create(template=tpl, timeout=60, api_key=KEY)))
if CAPACITY:
    check(f"capacity: {CAPACITY} concurrent, then 503", t_capacity)
check("timeout + idle-timeout expiry", t_expiry)
check("no leftovers", lambda: eventually(lambda: not mine(), "no sandboxes left") and None)

failed = [n for ok, n in results if not ok]
print(f"\n{len(results) - len(failed)}/{len(results)} passed" + (f"; failed: {failed}" if failed else ""))
sys.exit(1 if failed else 0)
