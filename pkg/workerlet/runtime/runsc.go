package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
)

// Runsc runs each sandbox as a gVisor sandbox via the runsc CLI.
// See docs/03-workerlet.md §6.
type Runsc struct {
	Path string // runsc binary
	Root string // --root
	// GoMaxProcs is set as GOMAXPROCS for every runsc process (usually the
	// Pod's CPU limit). The runsc build sizes its Go runtime to all host
	// CPUs; on a 384-core node with a 2-core Pod each runsc call was CPU
	// throttled (startup 30-100ms instead of 5ms; create+start 5s).
	GoMaxProcs int
	// SysAdmin adds CAP_SYS_ADMIN to the sandbox process (off by default):
	// mounts such as s3fs over FUSE then work, as for root in an E2B
	// microVM. It exists only inside gVisor's kernel, never on the host; the
	// cost is more sentry code reachable (docs/03-workerlet.md §6). Env
	// SANDBOX_SYS_ADMIN=true on the Worker turns it on.
	SysAdmin bool
	// CgroupMounts and CgroupVersion locate the sandbox cgroups (set once
	// the host is prepared); with them every sandbox cgroup is kept from
	// using swap (cgroup.NoSwap). Empty: not done.
	CgroupMounts  []cgroup.Mount
	CgroupVersion int
	// AllowSuid passes --allow-suid to runsc (off by default): setuid and
	// setgid bits take effect in the sandbox, so sudo works for a non-root
	// user. Without it runsc ignores them ("effective uid is not 0"). Like
	// SysAdmin it exists only inside gVisor's kernel.
	AllowSuid bool
}

// command builds a runsc invocation with the runtime environment.
func (r *Runsc) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.Path, args...)
	if r.GoMaxProcs > 0 {
		cmd.Env = append(os.Environ(), "GOMAXPROCS="+strconv.Itoa(r.GoMaxProcs))
	}
	return cmd
}

// global flags; diskMiB > 0 sets the writable layer size, which only matters
// on create (later calls read the sandbox's saved config).
func (r *Runsc) global(overlayDir string, diskMiB int64) []string {
	overlay := "--overlay2=root:dir=" + overlayDir
	if diskMiB > 0 {
		// gVisor's own limit on the overlay upper layer: portable, no host
		// filesystem quota needed.
		overlay += ",size=" + strconv.FormatInt(diskMiB, 10) + "m"
	}
	args := []string{
		"--root=" + r.Root,
		"--host-settings=ignore",
		"--network=sandbox",
		"--log-format=json",
		overlay,
	}
	if r.AllowSuid {
		args = append(args, "--allow-suid=true")
	}
	return args
}

// startTimeout bounds one runsc create or start call (normally well under a
// second). A runsc killed by it is cleaned up like any failed start. A
// variable for tests.
var startTimeout = 10 * time.Second

// Start creates and starts the sandbox. Once runsc create runs, ctx no longer
// interrupts it: a runsc killed halfway may leave the sentry and gofer running
// before it has saved the state that `runsc delete` needs to find them. When
// ctx ends meanwhile, the sandbox is destroyed and ctx's error returned. On
// any error nothing of the sandbox is left.
func (r *Runsc) Start(ctx context.Context, spec Spec) (Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bundle := filepath.Join(spec.Dir, "bundle")
	overlay := filepath.Join(spec.Dir, "overlay")
	for _, d := range []string{bundle, overlay} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	cfg, err := json.MarshalIndent(r.ociSpec(spec), "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), cfg, 0o600); err != nil {
		return nil, err
	}

	inst := &runscInstance{r: r, id: spec.ID, overlay: overlay, done: make(chan struct{})}
	pidFile := filepath.Join(spec.Dir, "init.pid")

	// The init process inherits create's stdout/stderr and keeps them open for
	// its whole life. They must be *os.File (with a plain io.Writer, exec
	// would wait for EOF and create would never return): the
	// sandbox's log file, written by the sandbox directly, so its output
	// never passes through Workerlet. runsc create's own errors land there too.
	out := spec.Output
	if out == nil {
		devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			return nil, err
		}
		defer devNull.Close()
		out = devNull
	}
	detached := context.WithoutCancel(ctx)
	cctx, ccancel := context.WithTimeout(detached, startTimeout)
	defer ccancel()
	create := r.command(cctx, append(r.global(overlay, spec.DiskLimitMiB),
		"create", "--bundle", bundle, "--pid-file", pidFile, spec.ID)...)
	create.Stdout = out
	create.Stderr = out
	t0 := time.Now()
	err = create.Run()
	tCreate := time.Since(t0)
	if err != nil {
		return nil, inst.abort(detached, fmt.Errorf("runsc create: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return nil, inst.abort(detached, err)
	}
	// Between create and start: the cgroup exists and nothing runs in the
	// sandbox yet. On v2 the sandboxes/ parent already forbids swap.
	if r.CgroupVersion == 1 {
		if _, err := cgroup.NoSwap(r.CgroupMounts, 1, strings.TrimPrefix(CgroupName(spec.ID), "/")); err != nil {
			return nil, inst.abort(detached, fmt.Errorf("sandbox cgroup: %w", err))
		}
	}
	sctx, scancel := context.WithTimeout(detached, startTimeout)
	defer scancel()
	if out, err := runOutput(r.command(sctx, append(r.global(overlay, 0), "start", spec.ID)...)); err != nil {
		return nil, inst.abort(detached, fmt.Errorf("runsc start: %w: %s", err, out))
	}
	if err := ctx.Err(); err != nil {
		return nil, inst.abort(detached, err)
	}
	slog.Debug("runsc started", "sandboxID", spec.ID, "create", tCreate.String(), "start", (time.Since(t0) - tCreate).String())
	if pid, start, err := sandboxProcess(pidFile); err == nil {
		inst.pid, inst.start = pid, start
		safe.Go("watch "+spec.ID, func() { inst.watch(pid, start) })
	} else {
		slog.Warn("cannot watch sandbox process, falling back to runsc wait", "sandboxID", spec.ID, "err", err)
		safe.Go("wait "+spec.ID, inst.wait)
	}
	return inst, nil
}

// CgroupName is a sandbox's cgroup path relative to the Pod's cgroup,
// e.g. "/sandboxes/sbx-<id>" (metrics read it).
func CgroupName(id string) string { return "/" + cgroupPrefix + id }

// CgroupLeaf is the last element of CgroupName ("sbx-<id>").
func CgroupLeaf(id string) string { return path.Base(CgroupName(id)) }

// cgroupPrefix names sandbox cgroups: cgroupsPath "/sandboxes/sbx-<id>" under
// the Pod's cgroup; the "sandboxes" parent caps them all (cgroup.LimitSandboxes).
var cgroupPrefix = cgroup.SandboxParent + "/sbx-"

// Cleanup force-deletes every container under our --root, then removes
// stale sandbox cgroups.
func (r *Runsc) Cleanup(ctx context.Context) error {
	lctx, lcancel := context.WithTimeout(ctx, 30*time.Second) // a hung runsc must not block startup
	defer lcancel()
	if out, err := r.command(lctx, "--root="+r.Root, "list", "-quiet").Output(); err == nil {
		for _, id := range bytes.Fields(out) {
			c, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := r.command(c, "--root="+r.Root, "delete", "-force", string(id)).Run(); err != nil {
				slog.Warn("cleanup: runsc delete", "id", string(id), "err", err)
			}
			cancel()
		}
	}
	mounts, err := cgroup.Mounts()
	if err != nil {
		return err
	}
	return cgroup.RemoveLeaves(mounts, cgroupPrefix)
}

type runscInstance struct {
	r       *Runsc
	id      string
	overlay string
	pid     int    // sandbox process (pid file of create), 0 if unknown
	start   string // its start time, to tell it from a later process reusing the PID
	once    sync.Once
	done    chan struct{}
}

func (i *runscInstance) Done() <-chan struct{} { return i.done }

// watchInterval: how often a sandbox's process is checked for exit.
const watchInterval = time.Second

// sandboxProcess reads the sandbox process (the pid file of `runsc create`)
// and its start time, which tells it apart from a later process that reuses
// the PID.
func sandboxProcess(pidFile string) (int, string, error) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, "", err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, "", fmt.Errorf("pid file %s: %w", pidFile, err)
	}
	start, err := processStart(pid)
	return pid, start, err
}

// processStart returns field 22 (starttime) of /proc/<pid>/stat.
func processStart(pid int) (string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	// The command name (field 2) may contain spaces; fields after it are plain.
	rest := string(b[bytes.LastIndexByte(b, ')')+1:])
	f := strings.Fields(rest) // f[0] is field 3
	if len(f) < 20 {
		return "", fmt.Errorf("short /proc/%d/stat", pid)
	}
	return f[19], nil
}

// watch closes done once the sandbox process has exited. The sandbox process
// exits within ~0.5s of its init (measured), so this replaces one long-lived
// `runsc wait` per sandbox, which cost ~10MB each in Workerlet's cgroup.
func (i *runscInstance) watch(pid int, start string) {
	defer i.once.Do(func() { close(i.done) })
	t := time.NewTicker(watchInterval)
	defer t.Stop()
	for range t.C {
		s, err := processStart(pid)
		switch {
		case err == nil && s == start:
			continue // still running
		case err == nil:
			slog.Debug("sandbox process exited (PID reused)", "sandboxID", i.id, "pid", pid)
			return
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH):
			slog.Debug("sandbox process exited", "sandboxID", i.id, "pid", pid)
			return
		default:
			// e.g. EMFILE under pressure: not an exit; check again next tick.
			slog.Warn("cannot check sandbox process", "sandboxID", i.id, "pid", pid, "err", err)
		}
	}
}

// wait blocks in `runsc wait` until the sandbox's init exits (fallback).
func (i *runscInstance) wait() {
	defer i.once.Do(func() { close(i.done) })
	cmd := i.r.command(context.Background(), append(i.r.global(i.overlay, 0), "wait", i.id)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		slog.Debug("runsc wait returned", "id", i.id, "err", err, "out", string(out))
	}
}

// abort destroys a sandbox that failed to start and returns cause, with the
// cleanup's error if that failed too.
func (i *runscInstance) abort(ctx context.Context, cause error) error {
	if err := i.Destroy(ctx); err != nil {
		slog.Error("clean up a sandbox that failed to start", "sandboxID", i.id, "err", err)
		return fmt.Errorf("%w (cleanup: %v)", cause, err)
	}
	return cause
}

// Destroy deletes the sandbox, then kills whatever is left in its cgroup:
// processes that runsc does not know of, or could not stop.
func (i *runscInstance) Destroy(ctx context.Context) error {
	err := i.delete(ctx)
	if i.r.CgroupVersion == 0 {
		return err
	}
	n, kerr := cgroup.KillSandbox(i.r.CgroupMounts, CgroupLeaf(i.id))
	if n > 0 {
		slog.Warn("killed leftover sandbox processes", "sandboxID", i.id, "processes", n)
	}
	return errors.Join(err, kerr)
}

func (i *runscInstance) delete(ctx context.Context) error {
	// `runsc kill` can hang on a stuck sandbox; `delete -force` does not need its cooperation.
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := runOutput(i.r.command(c, append(i.r.global(i.overlay, 0), "delete", "-force", i.id)...))
	if err == nil || bytes.Contains(out, []byte("does not exist")) {
		return nil
	}
	err = fmt.Errorf("runsc delete: %w: %s", err, bytes.TrimSpace(out))
	// Last resort: kill the sandbox process so it stops using CPU and memory
	// (its runtime state stays behind and is removed on Workerlet restart).
	if i.pid > 0 {
		if s, perr := processStart(i.pid); perr == nil && s == i.start {
			if kerr := syscall.Kill(i.pid, syscall.SIGKILL); kerr != nil {
				return fmt.Errorf("%w; kill %d: %v", err, i.pid, kerr)
			}
			slog.Warn("runsc delete failed, sandbox process killed", "sandboxID", i.id, "pid", i.pid, "err", err)
		}
	}
	return err
}

func runOutput(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }

// ociSpec builds the OCI runtime config. Kept as plain maps to avoid a
// dependency for a handful of fields; switch to runtime-spec types if it grows.
func (r *Runsc) ociSpec(s Spec) map[string]any {
	mounts := []map[string]any{
		{"destination": "/proc", "type": "proc", "source": "proc"},
		{"destination": "/dev", "type": "tmpfs", "source": "tmpfs"},
		{"destination": "/sys", "type": "sysfs", "source": "sysfs", "options": []string{"nosuid", "noexec", "nodev", "ro"}},
	}
	for guest, host := range s.Files {
		mounts = append(mounts, roBind(guest, host))
	}
	namespaces := []map[string]any{{"type": "pid"}, {"type": "ipc"}, {"type": "uts"}, {"type": "mount"}}
	if s.NetNSPath != "" {
		namespaces = append(namespaces, map[string]any{"type": "network", "path": s.NetNSPath})
	} else {
		namespaces = append(namespaces, map[string]any{"type": "network"})
	}
	const period = 100000
	caps := append([]string{}, defaultCaps...)
	if r.SysAdmin {
		caps = append(caps, "CAP_SYS_ADMIN")
	}
	return map[string]any{
		"ociVersion": "1.0.0",
		"hostname":   s.ID,
		// The image rootfs is shared by every sandbox of the image; writes go
		// to the sandbox's own overlay upper (--overlay2), never into it.
		"root": map[string]any{"path": s.RootFS, "readonly": false},
		"process": map[string]any{
			"terminal": false,
			"user":     map[string]any{"uid": 0, "gid": 0},
			// Without this the process has no capabilities and envd cannot
			// start commands as another user (setuid EPERM).
			"capabilities": map[string]any{
				"bounding": caps, "effective": caps, "permitted": caps,
			},
			"cwd": cwdOr(s.Cwd),
			// runsc applies it to the sandbox's processes (sentry, gofer):
			// in an OOM inside the Worker Pod the kernel picks a sandbox
			// rather than Workerlet (-997 as a Guaranteed Pod), whose death
			// would lose every sandbox. Still below any Burstable Pod's
			// score, so node-level OOMs keep preferring other Pods.
			"oomScoreAdj": SandboxOOMScoreAdj,
			"args":        s.Args,
			"env":         s.Env,
			// RLIMIT_AS is deliberately not set: it breaks Node.js/Chrome/Go (docs/03-workerlet.md §6).
			"rlimits": []map[string]any{
				{"type": "RLIMIT_NOFILE", "hard": 65536, "soft": 65536},
				{"type": "RLIMIT_NPROC", "hard": 1024, "soft": 1024},
			},
		},
		"mounts": mounts,
		"linux": map[string]any{
			"namespaces":  namespaces,
			"cgroupsPath": "/" + cgroupPrefix + s.ID, // nested under the container cgroup (docs/03-workerlet.md §3)
			"resources": map[string]any{
				"memory": map[string]any{"limit": s.MemoryLimitMiB << 20},
				"cpu": map[string]any{
					"quota": s.CPULimitMilli * period / 1000, "period": period,
					// Same conversion as kubelet (MilliCPUToShares); runsc turns it into cpu.weight on v2.
					"shares": max(s.CPURequestMilli*1024/1000, 2),
				},
			},
		},
	}
}

// SandboxOOMScoreAdj is the OOM score adjustment of sandbox processes.
const SandboxOOMScoreAdj = -500

// defaultCaps is Docker's default set, which v1 sandboxes (runc) had
// (CAP_SYS_ADMIN is added with Runsc.SysAdmin). They
// apply inside the gVisor sentry only; gVisor stays the isolation boundary.
var defaultCaps = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FSETID", "CAP_FOWNER", "CAP_MKNOD", "CAP_NET_RAW",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETFCAP", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE",
	"CAP_SYS_CHROOT", "CAP_KILL", "CAP_AUDIT_WRITE",
}

func roBind(dst, src string) map[string]any {
	return map[string]any{"destination": dst, "type": "bind", "source": src, "options": []string{"bind", "ro"}}
}

// cwdOr returns an absolute working directory: OCI requires one, while an
// image's WorkingDir may be relative (Docker resolves it against "/").
func cwdOr(cwd string) string {
	return path.Join("/", cwd)
}
