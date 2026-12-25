package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
)

func TestSandboxProcessAndWatch(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "init.pid")
	os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	pid, start, err := sandboxProcess(pidFile)
	if err != nil || pid != os.Getpid() || start == "" {
		t.Fatalf("got %d %q %v", pid, start, err)
	}
	// A different start time means the PID now belongs to another process.
	inst := &runscInstance{done: make(chan struct{})}
	go inst.watch(pid, start+"0")
	select {
	case <-inst.Done():
	case <-time.After(3 * watchInterval):
		t.Fatal("watch did not notice the start time mismatch")
	}
}

func TestOCISpecSysAdmin(t *testing.T) {
	has := func(r *Runsc) bool {
		caps := r.ociSpec(Spec{ID: "x"})["process"].(map[string]any)["capabilities"].(map[string]any)["effective"].([]string)
		for _, c := range caps {
			if c == "CAP_SYS_ADMIN" {
				return true
			}
		}
		return false
	}
	if has(&Runsc{}) || !has(&Runsc{SysAdmin: true}) {
		t.Fatal("CAP_SYS_ADMIN: want only with SysAdmin")
	}
}

func TestCgroupName(t *testing.T) {
	if got := CgroupName("x"); got != "/sandboxes/sbx-x" {
		t.Fatalf("CgroupName = %q", got)
	}
}

func TestGlobalAllowSuid(t *testing.T) {
	has := func(r *Runsc) bool {
		for _, a := range r.global("/o", 0) {
			if a == "--allow-suid=true" {
				return true
			}
		}
		return false
	}
	if has(&Runsc{Root: "/r"}) || !has(&Runsc{Root: "/r", AllowSuid: true}) {
		t.Fatal("--allow-suid: want only with AllowSuid")
	}
}

// fakeRunsc writes a runsc stand-in that logs its subcommands to calls; its
// create takes a while and logs "created" at the end.
func fakeRunsc(t *testing.T) (r *Runsc, calls func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
for a in "$@"; do case "$a" in
create) echo create >>` + log + `; sleep 0.5; echo created >>` + log + `;;
start|delete) echo "$a" >>` + log + `;;
esac; done
`
	path := filepath.Join(dir, "runsc")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Runsc{Path: path, Root: dir}, func() string {
		b, _ := os.ReadFile(log)
		return strings.Join(strings.Fields(string(b)), " ")
	}
}

// A request that ends during runsc create does not kill runsc halfway: create
// completes, then the sandbox is deleted and never started.
func TestStartCanceledDuringCreate(t *testing.T) {
	r, calls := fakeRunsc(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for calls() == "" {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if _, err := r.Start(ctx, Spec{ID: "x", Dir: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if got := calls(); got != "create created delete" {
		t.Fatalf("runsc calls %q", got)
	}
	// Already canceled: runsc is not called at all.
	r, calls = fakeRunsc(t)
	if _, err := r.Start(ctx, Spec{ID: "x", Dir: t.TempDir()}); !errors.Is(err, context.Canceled) || calls() != "" {
		t.Fatalf("got %v, runsc calls %q", err, calls())
	}
}

// A runsc create that hangs is killed after startTimeout. It has left a
// process that `runsc delete` knows nothing about: it is found through the
// sandbox's cgroup and killed.
func TestStartCreateHangs(t *testing.T) {
	defer func(d time.Duration) { startTimeout = d }(startTimeout)
	startTimeout = 2 * time.Second

	root := t.TempDir() // stands in for a cgroup mount
	leaf := filepath.Join(root, cgroup.SandboxParent, "sbx-x")
	procs := filepath.Join(leaf, "cgroup.procs")
	path := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
case " $* " in
*" create "*) mkdir -p ` + leaf + `; sleep 60 & echo $! >` + procs + `; wait;;
*" delete "*) echo "container does not exist"; exit 1;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// The first run of a new executable can be slow (macOS checks it).
	if out, err := exec.Command(path).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	pid := make(chan int, 1)
	go func() { // as cgroupfs: an exited process leaves the cgroup
		p := 0
		for ; p == 0; time.Sleep(5 * time.Millisecond) {
			b, _ := os.ReadFile(procs)
			p, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		pid <- p
		for i := 0; i < 1000 && syscall.Kill(p, 0) == nil; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		os.Remove(procs)
	}()

	r := &Runsc{Path: path, Root: root, CgroupMounts: []cgroup.Mount{{Point: root, FSType: "cgroup2"}}, CgroupVersion: 2}
	t0 := time.Now()
	_, err := r.Start(context.Background(), Spec{ID: "x", Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "runsc create") || strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("got %v, want a runsc create error with a clean cleanup", err)
	}
	if d := time.Since(t0); d < startTimeout || d > startTimeout+4*time.Second {
		t.Fatalf("took %v", d)
	}
	select {
	case p := <-pid:
		if syscall.Kill(p, 0) == nil {
			t.Fatalf("process %d left behind", p)
		}
	default:
		t.Fatal("the fake runsc did not get to start its process in time")
	}
	if _, err := os.Stat(leaf); !os.IsNotExist(err) {
		t.Fatalf("cgroup left behind: %v", err)
	}
}
