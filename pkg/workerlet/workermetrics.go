package workerlet

import (
	"context"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/network"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
)

// rawSample is what one round reads; rates come from two rounds.
type rawSample struct {
	at           time.Time
	pod, sbx     cgroup.Stats
	cgOK         bool
	rx, tx       uint64
	netOK        bool
	cpuP, memP   cgroup.Pressure
	ioP          cgroup.Pressure
	pressureOK   bool
	disk         *workerapi.WorkerDisk
	running, crt int
	sbxs         map[string]sandboxRaw // running sandboxes whose cgroup could be read
}

// sandboxRaw is one sandbox's reading in a round.
type sandboxRaw struct {
	info workerapi.Sandbox
	st   cgroup.Stats
	disk int64 // allocated blocks of its writable layer
}

// RunWorkerMetrics samples the Worker's usage and every running sandbox's
// every workerapi.WorkerMetricsInterval until ctx ends (docs/03-workerlet.md
// §9); the metrics APIs serve the latest round. The first pair of rounds is
// 1 s apart, so rates are available at once.
func (m *Manager) RunWorkerMetrics(ctx context.Context) {
	prev := m.readRaw()
	wait := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		cur := m.readRaw()
		wm := m.workerMetrics(prev, cur)
		sbx := sandboxMetricsOf(prev, cur)
		m.wmMu.Lock()
		m.wm, m.sbxMetrics = &wm, sbx
		m.wmMu.Unlock()
		prev, wait = cur, workerapi.WorkerMetricsInterval
	}
}

// WorkerMetrics returns the latest sample; before the first one, a sample
// taken now (without rates).
func (m *Manager) WorkerMetrics() workerapi.WorkerMetrics {
	m.wmMu.Lock()
	wm := m.wm
	m.wmMu.Unlock()
	if wm != nil {
		return *wm
	}
	cur := m.readRaw()
	return m.workerMetrics(cur, cur)
}

func (m *Manager) readRaw() rawSample {
	s := rawSample{at: time.Now()}
	if m.cgVersion != 0 {
		pod, err1 := cgroup.PodStats(m.cgMounts, m.cgVersion)
		sbx, err2 := cgroup.SandboxesStats(m.cgMounts, m.cgVersion)
		s.pod, s.sbx, s.cgOK = pod, sbx, err1 == nil && err2 == nil
		s.cpuP, s.memP, s.ioP, s.pressureOK = cgroup.PodPressure(m.cgMounts, m.cgVersion)
	}
	if b, err := os.ReadFile("/proc/net/dev"); err == nil {
		s.rx, s.tx, s.netOK = podNetBytes(string(b))
	}
	var layers int64
	s.sbxs = map[string]sandboxRaw{}
	for _, sb := range m.List() {
		disk := allocatedBytes(filepath.Join(m.cfg.StateDir, sb.SandboxID, "overlay"))
		layers += disk
		if sb.State != workerapi.StateRunning {
			s.crt++
			continue
		}
		s.running++
		if m.cgVersion == 0 {
			continue
		}
		if st, err := cgroup.SandboxStats(m.cgMounts, m.cgVersion, runtime.CgroupLeaf(sb.SandboxID)); err == nil {
			s.sbxs[sb.SandboxID] = sandboxRaw{info: sb, st: st, disk: disk}
		}
	}
	s.disk = m.diskUsage(layers)
	return s
}

// sandboxMetricsOf turns two rounds into the metrics of each sandbox read in
// both (one created since the previous round waits for the next).
func sandboxMetricsOf(prev, cur rawSample) map[string]workerapi.SandboxMetrics {
	out := make(map[string]workerapi.SandboxMetrics, len(cur.sbxs))
	for id, c := range cur.sbxs {
		if p, ok := prev.sbxs[id]; ok {
			out[id] = sandboxMetric(c.info, p.st, prev.at, c.st, cur.at, c.disk)
		}
	}
	return out
}

// sandboxMetric is one sandbox's metrics from two cgroup readings: CPU is
// the average between them, relative to the cores of its CPU limit.
func sandboxMetric(info workerapi.Sandbox, prev cgroup.Stats, prevAt time.Time, cur cgroup.Stats, at time.Time, disk int64) workerapi.SandboxMetrics {
	cpus := max((info.CPULimitMilli+999)/1000, 1)
	pct := 0.0
	if el := at.Sub(prevAt); el > 0 {
		pct = float64(sub(cur.CPUUsageNanos, prev.CPUUsageNanos)) / float64(el.Nanoseconds()) / float64(cpus) * 100
	}
	memTotal := info.MemoryLimitMiB << 20
	if cur.MemoryLimit > 0 && cur.MemoryLimit < memTotal {
		memTotal = cur.MemoryLimit
	}
	return workerapi.SandboxMetrics{
		SandboxID: info.SandboxID, Timestamp: at.UTC(), CPUCount: cpus, CPUUsedPct: round2(min(pct, 100*float64(cpus))),
		MemUsed: cur.MemoryBytes, MemTotal: memTotal, MemCache: cur.CacheBytes,
		DiskUsed: disk, DiskTotal: info.EphemeralStorageLimitMiB << 20,
	}
}

// sandboxNowWindow: how long a sandbox not yet in a round is watched to
// measure its CPU.
const sandboxNowWindow = 200 * time.Millisecond

// Metrics returns one sandbox's latest metrics. A sandbox the background
// rounds have not covered yet (created in the last round or two) is
// measured now, over sandboxNowWindow.
func (m *Manager) Metrics(id string) (*workerapi.SandboxMetrics, error) {
	sb, ok := m.lookup(id)
	if !ok {
		return nil, m.notFound(id)
	}
	if m.cgVersion == 0 {
		return nil, workerapi.Errorf(workerapi.ReasonInvalidArgument, "metrics need the runsc runtime")
	}
	m.wmMu.Lock()
	mt, cached := m.sbxMetrics[id]
	m.wmMu.Unlock()
	if cached {
		return &mt, nil
	}
	return m.measureNow(sb.snapshot())
}

func (m *Manager) measureNow(info workerapi.Sandbox) (*workerapi.SandboxMetrics, error) {
	name := runtime.CgroupLeaf(info.SandboxID)
	t0 := time.Now()
	first, err := cgroup.SandboxStats(m.cgMounts, m.cgVersion, name)
	if err != nil {
		return nil, workerapi.Errorf(workerapi.ReasonInternal, "read cgroup: %v", err)
	}
	time.Sleep(sandboxNowWindow)
	t1 := time.Now()
	st, err := cgroup.SandboxStats(m.cgMounts, m.cgVersion, name)
	if err != nil {
		return nil, workerapi.Errorf(workerapi.ReasonInternal, "read cgroup: %v", err)
	}
	mt := sandboxMetric(info, first, t0, st, t1, allocatedBytes(filepath.Join(m.cfg.StateDir, info.SandboxID, "overlay")))
	return &mt, nil
}

// MetricsAll returns the latest metrics of every running sandbox; the few
// not covered by a round yet are measured now, together.
func (m *Manager) MetricsAll() []workerapi.SandboxMetrics {
	if m.cgVersion == 0 {
		return []workerapi.SandboxMetrics{}
	}
	m.wmMu.Lock()
	cache := m.sbxMetrics
	m.wmMu.Unlock()
	var out []workerapi.SandboxMetrics
	var missing []workerapi.Sandbox
	for _, sb := range m.List() {
		if sb.State != workerapi.StateRunning {
			continue
		}
		if mt, ok := cache[sb.SandboxID]; ok {
			out = append(out, mt)
		} else {
			missing = append(missing, sb)
		}
	}
	measured := make([]*workerapi.SandboxMetrics, len(missing))
	var wg sync.WaitGroup
	for i, sb := range missing {
		wg.Add(1)
		go func() {
			defer wg.Done()
			measured[i], _ = m.measureNow(sb) // gone meanwhile: left out
		}()
	}
	wg.Wait()
	for _, mt := range measured {
		if mt != nil {
			out = append(out, *mt)
		}
	}
	if out == nil {
		out = []workerapi.SandboxMetrics{}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SandboxID < out[j].SandboxID })
	return out
}

// workerMetrics turns two rounds into a sample; rates are over cur − prev
// (zero when they are the same round).
func (m *Manager) workerMetrics(prev, cur rawSample) workerapi.WorkerMetrics {
	c := m.cfg.Capacity
	wm := workerapi.WorkerMetrics{
		Timestamp: cur.at.UTC(),
		Disk:      cur.disk,
		Workerlet: processMetrics(),
		Sandboxes: workerapi.WorkerSandboxSums{Running: cur.running, Creating: cur.crt},
	}
	el := cur.at.Sub(prev.at).Seconds()
	if cur.cgOK {
		sbxCPU, sbxMemMiB := c.SandboxLimits()
		wm.CPU = &workerapi.WorkerCPU{
			LimitMilli: c.CPULimitMilli, SandboxesLimitMilli: sbxCPU,
		}
		if prev.cgOK && el > 0 {
			wm.CPU.UsedMilli = milliRate(prev.pod.CPUUsageNanos, cur.pod.CPUUsageNanos, el)
			wm.CPU.SandboxesUsedMilli = milliRate(prev.sbx.CPUUsageNanos, cur.sbx.CPUUsageNanos, el)
			if dp := sub(cur.sbx.CPUPeriods, prev.sbx.CPUPeriods); dp > 0 {
				wm.CPU.SandboxesThrottledPct = round2(float64(sub(cur.sbx.CPUThrottled, prev.sbx.CPUThrottled)) / float64(dp) * 100)
			}
		}
		wm.Memory = &workerapi.WorkerMemory{
			LimitBytes: c.MemoryLimitMiB << 20, UsedBytes: cur.pod.WorkingSet(), CacheBytes: cur.pod.CacheBytes,
			SandboxesLimitBytes: sbxMemMiB << 20, SandboxesUsedBytes: cur.sbx.WorkingSet(),
		}
	}
	if cur.netOK {
		wm.Network = &workerapi.WorkerNetwork{RxBytes: cur.rx, TxBytes: cur.tx}
		if prev.netOK && el > 0 {
			wm.Network.RxBytesPerSec = round2(float64(sub(cur.rx, prev.rx)) / el)
			wm.Network.TxBytesPerSec = round2(float64(sub(cur.tx, prev.tx)) / el)
		}
	}
	if cur.pressureOK {
		p := func(x cgroup.Pressure) workerapi.Pressure { return workerapi.Pressure{Some: x.Some, Full: x.Full} }
		wm.Pressure = &workerapi.WorkerPressure{CPU: p(cur.cpuP), Memory: p(cur.memP), IO: p(cur.ioP)}
	}
	return wm
}

// diskUsage reads the filesystem of the state directory and what this
// Worker keeps on it (layers: all writable layers); nil if the filesystem
// cannot be read.
func (m *Manager) diskUsage(layers int64) *workerapi.WorkerDisk {
	var st syscall.Statfs_t
	if err := syscall.Statfs(m.cfg.StateDir, &st); err != nil {
		return nil
	}
	bs := int64(st.Bsize)
	d := &workerapi.WorkerDisk{
		Path:           m.cfg.StateDir,
		TotalBytes:     int64(st.Blocks) * bs,
		UsedBytes:      int64(st.Blocks-st.Bfree) * bs,
		AvailableBytes: int64(st.Bavail) * bs,
		InodesTotal:    int64(st.Files),
		InodesUsed:     int64(st.Files - st.Ffree),
	}
	if m.images != nil {
		d.ImageCacheBytes, d.ImageCacheMaxBytes = m.images.Usage()
	}
	d.SandboxesUsedBytes = layers
	return d
}

// podNetBytes sums the received and sent bytes of the Pod's interfaces in
// /proc/net/dev, leaving out loopback and sandbox veths.
func podNetBytes(procNetDev string) (rx, tx uint64, ok bool) {
	for _, line := range strings.Split(procNetDev, "\n") {
		name, rest, found := strings.Cut(line, ":")
		if !found {
			continue // the two header lines
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, network.LinkPrefix) {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 16 {
			continue
		}
		r, err1 := strconv.ParseUint(f[0], 10, 64)
		t, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rx, tx, ok = rx+r, tx+t, true
	}
	return rx, tx, ok
}

func processMetrics() workerapi.WorkerletProcess {
	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)
	p := workerapi.WorkerletProcess{Goroutines: goruntime.NumGoroutine(), HeapBytes: int64(ms.HeapAlloc)}
	if lim := debug.SetMemoryLimit(-1); lim != math.MaxInt64 {
		p.GoMemoryLimit = lim
	}
	if fds, err := os.ReadDir("/proc/self/fd"); err == nil {
		p.OpenFDs = len(fds)
	}
	var rl syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) == nil && rl.Cur < math.MaxInt64 {
		p.MaxFDs = int64(rl.Cur)
	}
	return p
}

func sub(cur, prev uint64) uint64 {
	if cur < prev {
		return 0 // counter reset
	}
	return cur - prev
}

func milliRate(prevNanos, curNanos uint64, seconds float64) int64 {
	return int64(math.Round(float64(sub(curNanos, prevNanos)) / seconds / 1e6))
}

func round2(x float64) float64 { return math.Round(x*100) / 100 }
