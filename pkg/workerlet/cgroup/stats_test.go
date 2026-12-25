package cgroup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSandboxStats(t *testing.T) {
	v2 := t.TempDir()
	dir := filepath.Join(v2, SandboxParent, "sbx-x")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 1500\nuser_usec 1000\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.current"), []byte("4096\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 1024\nfile 2048\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max\n"), 0o644)
	st, err := SandboxStats([]Mount{{Point: v2, FSType: "cgroup2"}}, 2, "sbx-x")
	if err != nil || st.CPUUsageNanos != 1_500_000 || st.MemoryBytes != 4096 || st.CacheBytes != 2048 || st.MemoryLimit != 0 {
		t.Fatalf("v2 %+v %v", st, err)
	}
	base := t.TempDir()
	cpu, mem := filepath.Join(base, "cpu,cpuacct"), filepath.Join(base, "memory")
	for _, d := range []string{cpu, mem} {
		os.MkdirAll(filepath.Join(d, SandboxParent, "sbx-x"), 0o755)
	}
	os.WriteFile(filepath.Join(cpu, SandboxParent, "sbx-x", "cpuacct.usage"), []byte("777\n"), 0o644)
	os.WriteFile(filepath.Join(mem, SandboxParent, "sbx-x", "memory.usage_in_bytes"), []byte("100\n"), 0o644)
	os.WriteFile(filepath.Join(mem, SandboxParent, "sbx-x", "memory.stat"), []byte("cache 40\nrss 60\n"), 0o644)
	os.WriteFile(filepath.Join(mem, SandboxParent, "sbx-x", "memory.limit_in_bytes"), []byte("1073741824\n"), 0o644)
	st, err = SandboxStats([]Mount{{Point: cpu, FSType: "cgroup"}, {Point: mem, FSType: "cgroup"}}, 1, "sbx-x")
	if err != nil || st.CPUUsageNanos != 777 || st.MemoryBytes != 100 || st.CacheBytes != 40 || st.MemoryLimit != 1<<30 {
		t.Fatalf("v1 %+v %v", st, err)
	}
}

// The Pod's and the sandboxes' cgroups: working set, throttling, the v1
// hierarchical total_* counters, and PSI (v2 only).
func TestPodStatsAndPressure(t *testing.T) {
	v2 := t.TempDir()
	write := func(dir, name, body string) {
		os.MkdirAll(dir, 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(v2, "cpu.stat", "usage_usec 3000\nnr_periods 200\nnr_throttled 50\nthrottled_usec 9\n")
	write(v2, "memory.current", "10000\n")
	write(v2, "memory.stat", "anon 4000\nfile 6000\ninactive_file 2500\n")
	write(v2, "memory.max", "8589934592\n")
	write(v2, "cpu.pressure", "some avg10=1.25 avg60=0.50 avg300=0.10 total=123\nfull avg10=0.75 avg60=0.00 avg300=0.00 total=45\n")
	write(v2, "memory.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	write(v2, "io.pressure", "some avg10=3.50 avg60=0.00 avg300=0.00 total=1\nfull avg10=2.00 avg60=0.00 avg300=0.00 total=1\n")
	write(filepath.Join(v2, SandboxParent), "cpu.stat", "usage_usec 2000\nnr_periods 100\nnr_throttled 10\n")
	write(filepath.Join(v2, SandboxParent), "memory.current", "7000\n")
	write(filepath.Join(v2, SandboxParent), "memory.stat", "file 3000\ninactive_file 1000\n")
	mounts := []Mount{{Point: v2, FSType: "cgroup2"}}

	pod, err := PodStats(mounts, 2)
	if err != nil || pod.CPUUsageNanos != 3_000_000 || pod.CPUPeriods != 200 || pod.CPUThrottled != 50 ||
		pod.WorkingSet() != 7500 || pod.CacheBytes != 6000 || pod.MemoryLimit != 8<<30 {
		t.Fatalf("v2 pod %+v %v", pod, err)
	}
	sbx, err := SandboxesStats(mounts, 2)
	if err != nil || sbx.CPUUsageNanos != 2_000_000 || sbx.CPUThrottled != 10 || sbx.WorkingSet() != 6000 {
		t.Fatalf("v2 sandboxes %+v %v", sbx, err)
	}
	cpu, mem, io, ok := PodPressure(mounts, 2)
	if !ok || cpu != (Pressure{Some: 1.25, Full: 0.75}) || mem != (Pressure{}) || io != (Pressure{Some: 3.5, Full: 2}) {
		t.Fatalf("pressure %v %v %v %v", cpu, mem, io, ok)
	}
	os.Remove(filepath.Join(v2, "io.pressure"))
	if _, _, _, ok := PodPressure(mounts, 2); ok {
		t.Fatal("pressure without io.pressure (no PSI) reported")
	}

	base := t.TempDir()
	cpuDir, memDir := filepath.Join(base, "cpu,cpuacct"), filepath.Join(base, "memory")
	write(cpuDir, "cpuacct.usage", "5000\n")
	write(cpuDir, "cpu.stat", "nr_periods 40\nnr_throttled 4\nthrottled_time 99\n")
	write(memDir, "memory.usage_in_bytes", "900\n")
	write(memDir, "memory.stat", "cache 10\ninactive_file 5\ntotal_cache 300\ntotal_inactive_file 100\n")
	write(memDir, "memory.limit_in_bytes", "9223372036854771712\n")
	v1 := []Mount{{Point: cpuDir, FSType: "cgroup"}, {Point: memDir, FSType: "cgroup"}}
	pod, err = PodStats(v1, 1)
	if err != nil || pod.CPUUsageNanos != 5000 || pod.CPUPeriods != 40 || pod.CPUThrottled != 4 ||
		pod.CacheBytes != 300 || pod.WorkingSet() != 800 {
		t.Fatalf("v1 pod %+v %v", pod, err)
	}
	if _, _, _, ok := PodPressure(v1, 1); ok {
		t.Fatal("pressure on v1")
	}
}

func TestNoSwap(t *testing.T) {
	// v1: memsw follows memory.limit_in_bytes; no memsw file: not limited.
	root := t.TempDir()
	mem := filepath.Join(root, "memory")
	dir := filepath.Join(mem, "sandboxes", "sbx-a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mounts := []Mount{{Point: mem, FSType: "cgroup"}}
	os.WriteFile(filepath.Join(dir, "memory.limit_in_bytes"), []byte("1073741824\n"), 0o644)
	if ok, err := NoSwap(mounts, 1, "sandboxes/sbx-a"); ok || err != nil {
		t.Fatalf("without memsw: ok=%v err=%v", ok, err)
	}
	os.WriteFile(filepath.Join(dir, "memory.memsw.limit_in_bytes"), []byte("9223372036854771712\n"), 0o644)
	if ok, err := NoSwap(mounts, 1, "sandboxes/sbx-a"); !ok || err != nil {
		t.Fatalf("v1: ok=%v err=%v", ok, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "memory.memsw.limit_in_bytes")); string(b) != "1073741824" {
		t.Fatalf("memsw = %q", b)
	}
	// v2: memory.swap.max = 0; no file: not limited.
	v2 := t.TempDir()
	os.MkdirAll(filepath.Join(v2, "sandboxes"), 0o755)
	m2 := []Mount{{Point: v2, FSType: "cgroup2"}}
	if ok, err := NoSwap(m2, 2, "sandboxes"); ok || err != nil {
		t.Fatalf("v2 without swap.max: ok=%v err=%v", ok, err)
	}
	os.WriteFile(filepath.Join(v2, "sandboxes", "memory.swap.max"), []byte("max\n"), 0o644)
	if ok, err := NoSwap(m2, 2, "sandboxes"); !ok || err != nil {
		t.Fatalf("v2: ok=%v err=%v", ok, err)
	}
	if b, _ := os.ReadFile(filepath.Join(v2, "sandboxes", "memory.swap.max")); string(b) != "0" {
		t.Fatalf("swap.max = %q", b)
	}
}

// Memory held leaves out file page cache, active and inactive, on v1 from the
// hierarchical counters; shared memory (guest memory) counts.
func TestSandboxesMemory(t *testing.T) {
	root := t.TempDir()
	mem := filepath.Join(root, "memory")
	for _, d := range []string{filepath.Join(root, SandboxParent), filepath.Join(mem, SandboxParent)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, SandboxParent, "memory.current"), []byte("1000\n"), 0o644)
	os.WriteFile(filepath.Join(root, SandboxParent, "memory.stat"), []byte("anon 100\nfile 900\nshmem 600\nactive_file 100\ninactive_file 200\n"), 0o644)
	if n, err := SandboxesMemory([]Mount{{Point: root, FSType: "cgroup2"}}, 2); err != nil || n != 700 {
		t.Fatalf("v2: %d %v", n, err)
	}
	os.WriteFile(filepath.Join(mem, SandboxParent, "memory.usage_in_bytes"), []byte("1000\n"), 0o644)
	os.WriteFile(filepath.Join(mem, SandboxParent, "memory.stat"), []byte("active_file 0\ninactive_file 0\ntotal_shmem 600\ntotal_active_file 100\ntotal_inactive_file 200\n"), 0o644)
	if n, err := SandboxesMemory([]Mount{{Point: mem, FSType: "cgroup"}}, 1); err != nil || n != 700 {
		t.Fatalf("v1: %d %v", n, err)
	}
	if _, err := SandboxesMemory(nil, 2); err == nil {
		t.Fatal("no cgroup: want an error")
	}
}
