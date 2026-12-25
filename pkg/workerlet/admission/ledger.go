// Package admission is the Workerlet's capacity ledger: the single authority
// on what this Worker can still host. See docs/03-workerlet.md §4.
//
// It follows the K8s scheduler: sandbox requests are summed against the
// Pod's requests minus Workerlet's reserve; limits are not summed and may
// overcommit, but one sandbox's limit cannot exceed the Pod's limits minus the
// reserve (all sandbox cgroups sit in one parent capped there).
package admission

import (
	"slices"
	"strings"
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
	// unschedulable: why new sandboxes are refused (empty: they are not).
	unschedulable []string
}

// New computes allocatable from the configured capacity.
func New(c config.Capacity) *Ledger {
	limitCPU, limitMem := c.SandboxLimits()
	return &Ledger{
		allocatable: workerapi.Resources{
			CPUMilli:  c.CPURequestMilli - c.ReservedCPUMilli,
			MemoryMiB: c.MemoryRequestMiB - c.ReservedMemoryMiB,
			Sandboxes: c.MaxSandboxes,
		},
		// A larger sandbox limit could never be reached.
		maxLimit:    workerapi.Resources{CPUMilli: limitCPU, MemoryMiB: limitMem},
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
	if len(l.unschedulable) > 0 {
		return workerapi.Errorf(workerapi.ReasonInsufficientCapacity, "worker takes no new sandboxes for now: %s", strings.Join(l.unschedulable, ", "))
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

// SetUnschedulable adds (on) or removes a reason to refuse new sandboxes and
// reports whether that changed anything. They are refused while any is set.
func (l *Ledger) SetUnschedulable(reason string, on bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.Index(l.unschedulable, reason)
	if (i >= 0) == on {
		return false
	}
	if on {
		l.unschedulable = append(l.unschedulable, reason)
	} else {
		l.unschedulable = slices.Delete(l.unschedulable, i, i+1)
	}
	l.observedAt++
	return true
}

func (l *Ledger) Status() workerapi.WorkerStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return workerapi.WorkerStatus{Allocatable: l.allocatable, Allocated: l.allocated, MaxLimit: l.maxLimit, UnschedulableReasons: slices.Clone(l.unschedulable), ObservedAt: l.observedAt}
}
