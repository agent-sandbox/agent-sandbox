package cgroup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const sample = `25 30 0:23 / /sys rw,nosuid shared:7 - sysfs sysfs rw
31 25 0:27 / /sys/fs/cgroup/memory ro,nosuid,nodev,noexec,relatime master:9 - cgroup cgroup rw,memory
32 25 0:28 / /sys/fs/cgroup/cpu,cpuacct rw,nosuid - cgroup cgroup rw,cpu,cpuacct
`

func TestParseMountinfo(t *testing.T) {
	m, err := parseMountinfo(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m[0].Point != "/sys/fs/cgroup/memory" || !m[0].ReadOnly() || m[1].ReadOnly() {
		t.Fatalf("%+v", m)
	}
	if Version(m) != 1 {
		t.Fatal("want v1")
	}
	if Version([]Mount{{FSType: "cgroup2"}}) != 2 || Version(nil) != 0 {
		t.Fatal("version detection")
	}
}

func TestKillSandbox(t *testing.T) {
	root := t.TempDir()
	mounts := []Mount{{Point: root, FSType: "cgroup"}}
	if n, err := KillSandbox(mounts, "sbx-gone"); n != 0 || err != nil {
		t.Fatalf("missing cgroup: %d %v", n, err)
	}
	for _, name := range []string{"", "..", "a/b"} {
		if _, err := KillSandbox(mounts, name); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, SandboxParent, "sbx-a")
	os.MkdirAll(dir, 0o755)
	// 0 is a process of another PID namespace: must be skipped.
	os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte("0\n"+strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644)
	go func() { // as cgroupfs: the cgroup can be removed once its processes are gone
		cmd.Wait()
		os.Remove(filepath.Join(dir, "cgroup.procs"))
	}()
	n, err := KillSandbox(mounts, "sbx-a")
	if n != 1 || err != nil {
		t.Fatalf("got %d %v, want 1 process killed", n, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cgroup still there: %v", err)
	}
}
