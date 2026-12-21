package cgroup

import (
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
