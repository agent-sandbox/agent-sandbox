package runtime

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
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
