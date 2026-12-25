package workerlet

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/admission"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
)

func TestPodNetBytes(t *testing.T) {
	const dev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  999999      10    0    0    0     0          0         0   999999      10    0    0    0     0       0          0
  eth0: 1000      10    0    0    0     0          0         0     2000      20    0    0    0     0       0          0
  asb3:  500       5    0    0    0     0          0         0      700       7    0    0    0     0       0          0
  eth1:  100       1    0    0    0     0          0         0       50       1    0    0    0     0       0          0
`
	rx, tx, ok := podNetBytes(dev)
	if !ok || rx != 1100 || tx != 2050 {
		t.Fatalf("rx %d tx %d ok %v", rx, tx, ok)
	}
	if _, _, ok := podNetBytes(""); ok {
		t.Fatal("empty input reported")
	}
}

// Rates come from two rounds; limits from the Pod's capacity.
func TestWorkerMetricsFromTwoRounds(t *testing.T) {
	cfg := config.DefaultWorkerlet()
	cfg.Capacity = config.Capacity{CPULimitMilli: 8000, MemoryLimitMiB: 16384, ReservedCPUMilli: 1000, ReservedMemoryMiB: 4096, MaxSandboxes: 10}
	m := NewManager(cfg, admission.New(cfg.Capacity), nil, nil, nil)
	t0 := time.Unix(1000, 0)
	prev := rawSample{at: t0, cgOK: true, netOK: true, rx: 1000, tx: 5000,
		pod: cgroup.Stats{CPUUsageNanos: 10e9},
		sbx: cgroup.Stats{CPUUsageNanos: 6e9, CPUPeriods: 100, CPUThrottled: 10}}
	cur := rawSample{at: t0.Add(10 * time.Second), cgOK: true, netOK: true, rx: 21000, tx: 6000,
		pod:     cgroup.Stats{CPUUsageNanos: 35e9, MemoryBytes: 6 << 30, InactiveFile: 1 << 30, CacheBytes: 2 << 30},
		sbx:     cgroup.Stats{CPUUsageNanos: 26e9, CPUPeriods: 200, CPUThrottled: 35, MemoryBytes: 4 << 30},
		running: 3, crt: 1}

	wm := m.workerMetrics(prev, cur)
	if c := wm.CPU; c == nil || c.LimitMilli != 8000 || c.UsedMilli != 2500 || c.SandboxesLimitMilli != 7000 ||
		c.SandboxesUsedMilli != 2000 || c.SandboxesThrottledPct != 25 {
		t.Fatalf("cpu %+v", wm.CPU)
	}
	if mm := wm.Memory; mm == nil || mm.LimitBytes != 16<<30 || mm.UsedBytes != 5<<30 || mm.CacheBytes != 2<<30 ||
		mm.SandboxesLimitBytes != 12<<30 || mm.SandboxesUsedBytes != 4<<30 {
		t.Fatalf("memory %+v", wm.Memory)
	}
	if n := wm.Network; n == nil || n.RxBytes != 21000 || n.RxBytesPerSec != 2000 || n.TxBytesPerSec != 100 {
		t.Fatalf("network %+v", wm.Network)
	}
	if wm.Sandboxes != (workerapi.WorkerSandboxSums{Running: 3, Creating: 1}) || wm.Pressure != nil {
		t.Fatalf("sandboxes %+v pressure %+v", wm.Sandboxes, wm.Pressure)
	}

	// One round only (before the sampler's first pair): no rates.
	if one := m.workerMetrics(cur, cur); one.CPU.UsedMilli != 0 || one.Network.RxBytesPerSec != 0 || one.Memory.UsedBytes != 5<<30 {
		t.Fatalf("single round %+v %+v", one.CPU, one.Network)
	}
	// No cgroups (fake runtime): CPU and memory left out.
	if none := m.workerMetrics(rawSample{at: t0}, rawSample{at: t0.Add(time.Second)}); none.CPU != nil || none.Memory != nil || none.Network != nil {
		t.Fatalf("without cgroups %+v", none)
	}
}

// The handler's sample before the sampler ran: disk and process are there.
func TestWorkerMetricsBeforeFirstRound(t *testing.T) {
	cfg := config.DefaultWorkerlet()
	cfg.StateDir = t.TempDir()
	m := NewManager(cfg, admission.New(config.Capacity{MaxSandboxes: 1}), nil, nil, nil)
	wm := m.WorkerMetrics()
	if wm.Disk == nil || wm.Disk.TotalBytes <= 0 || wm.Disk.Path != cfg.StateDir || wm.Workerlet.Goroutines <= 0 || wm.Workerlet.HeapBytes <= 0 {
		t.Fatalf("%+v %+v", wm.Disk, wm.Workerlet)
	}
}

// A sandbox gets metrics once two rounds have read it.
func TestSandboxMetricsOf(t *testing.T) {
	info := func(id string) workerapi.Sandbox {
		return workerapi.Sandbox{SandboxID: id, SandboxResources: workerapi.SandboxResources{CPULimitMilli: 2000, MemoryLimitMiB: 1024, EphemeralStorageLimitMiB: 5120}}
	}
	t0 := time.Unix(1000, 0)
	prev := rawSample{at: t0, sbxs: map[string]sandboxRaw{
		"a": {info: info("a"), st: cgroup.Stats{CPUUsageNanos: 1e9}},
		"b": {info: info("b")}, // gone since
	}}
	cur := rawSample{at: t0.Add(10 * time.Second), sbxs: map[string]sandboxRaw{
		"a": {info: info("a"), st: cgroup.Stats{CPUUsageNanos: 6e9, MemoryBytes: 300, CacheBytes: 100, MemoryLimit: 512 << 20}, disk: 4096},
		"c": {info: info("c")}, // new: next round
	}}
	got := sandboxMetricsOf(prev, cur)
	a, ok := got["a"]
	if len(got) != 1 || !ok {
		t.Fatalf("%v", got)
	}
	// 5 s of CPU in 10 s on 2 cores = 25%; the cgroup limit is below the
	// requested one, so it is the total.
	if a.CPUCount != 2 || a.CPUUsedPct != 25 || a.MemUsed != 300 || a.MemCache != 100 || a.MemTotal != 512<<20 ||
		a.DiskUsed != 4096 || a.DiskTotal != 5120<<20 || !a.Timestamp.Equal(cur.at) {
		t.Fatalf("%+v", a)
	}
}

// Metrics come from the cache; sandboxes not in it yet are measured on
// request, all together.
func TestSandboxMetricsCacheAndMeasure(t *testing.T) {
	root := t.TempDir()
	cfg := config.DefaultWorkerlet()
	cfg.StateDir = t.TempDir()
	m := NewManager(cfg, admission.New(config.Capacity{MaxSandboxes: 10}), nil, nil, nil)
	m.cgVersion, m.cgMounts = 2, []cgroup.Mount{{Point: root, FSType: "cgroup2"}}
	for _, id := range []string{"s1", "s2", "s3"} {
		m.sandboxes[id] = &sandbox{info: workerapi.Sandbox{SandboxID: id, State: workerapi.StateRunning,
			SandboxResources: workerapi.SandboxResources{CPULimitMilli: 1000, MemoryLimitMiB: 256}}}
		dir := filepath.Join(root, cgroup.SandboxParent, runtime.CgroupLeaf(id))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 10\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "memory.current"), []byte("77\n"), 0o644)
	}
	m.sbxMetrics = map[string]workerapi.SandboxMetrics{"s1": {SandboxID: "s1", MemUsed: 1}}

	start := time.Now()
	if mt, err := m.Metrics("s1"); err != nil || mt.MemUsed != 1 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("cached: %+v %v after %v", mt, err, time.Since(start))
	}
	if mt, err := m.Metrics("s2"); err != nil || mt.MemUsed != 77 || mt.SandboxID != "s2" {
		t.Fatalf("measured: %+v %v", mt, err)
	}
	start = time.Now()
	all := m.MetricsAll()
	took := time.Since(start)
	if len(all) != 3 || all[0].MemUsed != 1 || all[1].MemUsed != 77 || all[2].SandboxID != "s3" {
		t.Fatalf("%+v", all)
	}
	if took > 2*sandboxNowWindow {
		t.Fatalf("two sandboxes measured one after the other: %v", took)
	}
	if _, err := m.Metrics("nope"); !workerapi.IsReason(err, workerapi.ReasonNotFound) {
		t.Fatalf("unknown sandbox: %v", err)
	}
}
