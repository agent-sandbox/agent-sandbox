// Package admission is the Workerlet's capacity ledger: the single authority
// on what this Worker can still host. See docs/03-workerlet.md §4.
//
// It follows the K8s scheduler: sandbox requests are summed against the
// Pod's requests minus Workerlet's reserve; limits are not summed and may
// overcommit, but one sandbox's limit cannot exceed the Pod's limits minus the
// reserve (all sandbox cgroups sit in one parent capped there).
package admission

import (
	"sync"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

type Ledger struct {
	mu          sync.Mutex
	allocatable workerapi.Resources
	maxLimit    workerapi.Resources
	overheadMiB int64
	held        map[string]workerapi.Resources
	allocated   workerapi.Resources
	observedAt  uint64
}

// New computes allocatable from the configured capacity.
func New(c config.Capacity) *Ledger {
	return &Ledger{
		allocatable: workerapi.Resources{
			CPUMilli:  c.CPURequestMilli - c.ReservedCPUMilli,
			MemoryMiB: c.MemoryRequestMiB - c.ReservedMemoryMiB,
			Sandboxes: c.MaxSandboxes,
		},
		// The "sandboxes" cgroup is capped at limits − reserved; a larger
		// sandbox limit could never be reached.
		maxLimit:    workerapi.Resources{CPUMilli: c.CPULimitMilli - c.ReservedCPUMilli, MemoryMiB: c.MemoryLimitMiB - c.ReservedMemoryMiB},
		overheadMiB: c.SandboxOverheadMiB,
		held:        map[string]workerapi.Resources{},
	}
}

// Reserve holds the sandbox's requests for id, or fails with InsufficientCapacity.
func (l *Ledger) Reserve(id string, r workerapi.SandboxResources) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[id]; ok {
		return workerapi.Errorf(workerapi.ReasonAlreadyExists, "sandbox %s already admitted", id)
	}
	if !r.LimitsWithin(l.maxLimit) {
		return workerapi.Errorf(workerapi.ReasonInsufficientCapacity,
			"limits cpu=%dm mem=%dMiB exceed the worker's limits cpu=%dm mem=%dMiB",
			r.CPULimitMilli, r.MemoryLimitMiB, l.maxLimit.CPUMilli, l.maxLimit.MemoryMiB)
	}
	cost := r.Requests()
	cost.MemoryMiB += l.overheadMiB
	free := l.allocatable.Sub(l.allocated)
	if !free.Fits(cost) {
		return workerapi.Errorf(workerapi.ReasonInsufficientCapacity,
			"requests cpu=%dm mem=%dMiB, free cpu=%dm mem=%dMiB sandboxes=%d",
			cost.CPUMilli, cost.MemoryMiB, free.CPUMilli, free.MemoryMiB, free.Sandboxes)
	}
	l.held[id] = cost
	l.allocated = l.allocated.Add(cost)
	l.observedAt++
	return nil
}

// Release frees what id holds. Releasing an unknown id is a no-op.
func (l *Ledger) Release(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cost, ok := l.held[id]
	if !ok {
		return
	}
	delete(l.held, id)
	l.allocated = l.allocated.Sub(cost)
	l.observedAt++
}

func (l *Ledger) Status() workerapi.WorkerStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return workerapi.WorkerStatus{Allocatable: l.allocatable, Allocated: l.allocated, MaxLimit: l.maxLimit, ObservedAt: l.observedAt}
}
