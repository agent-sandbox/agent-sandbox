package workerlet

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
)

// evictionInterval: how often the sandboxes' memory is checked. Short,
// because a sandbox can allocate hundreds of MiB per second.
const evictionInterval = time.Second

// RunMemoryEviction keeps the sandboxes together below their memory cap
// until ctx ends (docs/03-workerlet.md §4.2). At the cap the kernel would
// OOM-kill in any sandbox: gVisor's guest memory is in no process's resident
// memory, so the kernel cannot tell who uses too much. Like the kubelet,
// Workerlet acts first, on the sandbox that is furthest above its request.
func (m *Manager) RunMemoryEviction(ctx context.Context) {
	t := time.NewTicker(evictionInterval)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := safe.Call("memoryEviction", m.checkMemory) // a panic skips one round only
		if err != nil && !failing {
			slog.Error("memory eviction: check failed", "err", err)
		}
		failing = err != nil
	}
}

// checkMemory is one round: it updates the memory pressure and evicts at
// most one sandbox, so that the next round sees the memory that freed.
func (m *Manager) checkMemory() error {
	c := m.cfg.Capacity
	_, limitMiB := c.SandboxLimits()
	limit := limitMiB << 20
	threshold := limit / 100 * c.EvictionMemoryAvailablePercent
	used, err := cgroup.SandboxesMemory(m.cgMounts, m.cgVersion)
	if err != nil {
		return err
	}
	available := limit - used
	attrs := []any{"availableMiB", available >> 20, "thresholdMiB", threshold >> 20, "limitMiB", limit >> 20}
	switch {
	case available < threshold:
		if m.ledger.SetUnschedulable(workerapi.UnschedulableMemoryPressure, true) {
			slog.Warn("memory pressure: new sandboxes are refused", attrs...)
		}
	case available >= 2*threshold: // not at the threshold itself: no flapping
		if m.ledger.SetUnschedulable(workerapi.UnschedulableMemoryPressure, false) {
			slog.Info("memory pressure is over", attrs...)
		}
		return nil
	default:
		return nil
	}

	sb, held := m.furthestAboveRequest()
	if sb == nil {
		slog.Debug("memory pressure: no sandbox above its request", attrs...)
		return nil
	}
	m.evict(sb, held, available)
	return nil
}

// furthestAboveRequest returns the running sandbox whose memory exceeds its
// request the most, and that memory; nil if all are within their requests.
func (m *Manager) furthestAboveRequest() (*sandbox, int64) {
	var worst *sandbox
	var worstOver, worstHeld int64
	for _, info := range m.List() {
		if info.State != workerapi.StateRunning {
			continue
		}
		held, err := cgroup.SandboxMemory(m.cgMounts, m.cgVersion, runtime.CgroupLeaf(info.SandboxID))
		if err != nil {
			slog.Debug("memory eviction: read sandbox cgroup", "sandboxID", info.SandboxID, "err", err) // e.g. gone meanwhile
			continue
		}
		if over := held - info.MemoryRequestMiB<<20; over > worstOver {
			if sb, ok := m.lookup(info.SandboxID); ok {
				worst, worstOver, worstHeld = sb, over, held
			}
		}
	}
	return worst, worstHeld
}

// evict removes a sandbox because of memory pressure. Its next use gets
// NotFound with ExitEvicted; WorkerScaler records the anomaly as an Event.
func (m *Manager) evict(sb *sandbox, held, available int64) {
	sb.mu.Lock()
	info, removed := sb.info, sb.removed
	sb.mu.Unlock()
	if removed {
		return // being deleted already: its memory is about to be free
	}
	usage := fmt.Sprintf("memory used %d MiB, request %d MiB", held>>20, info.MemoryRequestMiB)
	slog.Warn("memory pressure: evicting sandbox", "sandboxID", info.SandboxID, "template", info.Template,
		"usedMiB", held>>20, "requestMiB", info.MemoryRequestMiB, "limitMiB", info.MemoryLimitMiB, "availableMiB", available>>20)
	// Before destroy: a request during teardown learns why.
	m.rememberExit(info.SandboxID, workerapi.ExitEvicted, " ("+usage+")")
	m.destroy(context.Background(), sb, "evicted")
	m.anomalies.Record(workerapi.WorkerAnomaly{Kind: workerapi.AnomalySandboxEvicted, SandboxID: info.SandboxID,
		Message: fmt.Sprintf("evicted under memory pressure: %s; %d MiB available on the Worker", usage, available>>20)})
}
