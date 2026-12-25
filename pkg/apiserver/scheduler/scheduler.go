// Package scheduler picks a Worker for a new sandbox from Lease capacity
// hints. It may be wrong (stale Leases); Workerlet admission is the authority
// and a rejection leads to a retry elsewhere.
// See docs/02-scheduling-lease.md §5.
package scheduler

import (
	"errors"
	"math/rand/v2"
	"sort"
	"sync"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

var ErrNoCapacity = errors.New("no worker has enough capacity")

type Strategy string

const (
	// MostAllocated packs sandboxes so whole Workers become empty and can be scaled down.
	MostAllocated Strategy = "MostAllocated"
	// LeastAllocated spreads sandboxes.
	LeastAllocated Strategy = "LeastAllocated"
)

// Candidate is a Worker that already passed the non-capacity filters
// (ready, fresh Lease, not cordoned, has the template).
type Candidate struct {
	Name   string
	Status workerapi.WorkerStatus
	// Cached: the template image is on the Worker already. Such Workers are
	// preferred over the strategy's score: a cold pull costs seconds to
	// minutes, far more than a slightly worse packing.
	Cached bool
}

type Request struct {
	Cost workerapi.Resources // the sandbox's requests
	// Limits must fit the Worker's MaxLimit (Workerlet rejects it otherwise).
	Limits  workerapi.SandboxResources
	Exclude map[string]bool
}

type Scheduler struct {
	pickMu   sync.Mutex // Reserve: pick and record in-flight cost as one step
	mu       sync.RWMutex
	strategy Strategy
	topK     int
	inflight *Inflight
}

// SetPolicy changes strategy and topK (configuration hot reload).
func (s *Scheduler) SetPolicy(strategy Strategy, topK int) {
	if topK < 1 {
		topK = 1
	}
	s.mu.Lock()
	s.strategy, s.topK = strategy, topK
	s.mu.Unlock()
}

func New(strategy Strategy, topK int) *Scheduler {
	if topK < 1 {
		topK = 1
	}
	return &Scheduler{strategy: strategy, topK: topK, inflight: NewInflight()}
}

func (s *Scheduler) Inflight() *Inflight { return s.inflight }

// Reserve picks a Worker and records the sandbox's cost on it as in flight,
// in one step: concurrent creates on this replica each see the others'
// reservations and do not all pick the same nearly full Worker.
// release must be called once the Worker answered (or the attempt failed).
func (s *Scheduler) Reserve(cands []Candidate, req Request) (name string, release func(), err error) {
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	name, err = s.Pick(cands, req)
	if err != nil {
		return "", nil, err
	}
	return name, s.inflight.Add(name, req.Cost), nil
}

// Pick returns the chosen Worker name.
// With the image cached on some fitting Worker, only those are picked from
// (topK is capped to the cached tier): a random pick among the top K must
// not land on a Worker that has to pull.
func (s *Scheduler) Pick(cands []Candidate, req Request) (string, error) {
	s.mu.RLock()
	strategy, topK := s.strategy, s.topK
	s.mu.RUnlock()
	type scored struct {
		name  string
		score float64
	}
	var fits []scored
	for _, c := range cands {
		if req.Exclude[c.Name] || !req.Limits.LimitsWithin(c.Status.MaxLimit) {
			continue
		}
		if len(c.Status.UnschedulableReasons) > 0 {
			continue // its Workerlet refuses new sandboxes
		}
		allocated := c.Status.Allocated.Add(s.inflight.Get(c.Name))
		free := c.Status.Allocatable.Sub(allocated)
		if !free.Fits(req.Cost) {
			continue
		}
		after := allocated.Add(req.Cost)
		util := (ratio(after.CPUMilli, c.Status.Allocatable.CPUMilli) + ratio(after.MemoryMiB, c.Status.Allocatable.MemoryMiB)) / 2
		if strategy == LeastAllocated {
			util = 1 - util
		}
		if c.Cached {
			util += 1 // util is within [0, 1]: cached Workers always rank first
		}
		fits = append(fits, scored{c.Name, util})
	}
	if len(fits) == 0 {
		return "", ErrNoCapacity
	}
	sort.Slice(fits, func(i, j int) bool {
		if fits[i].score != fits[j].score {
			return fits[i].score > fits[j].score
		}
		return fits[i].name < fits[j].name
	})
	k := min(topK, len(fits))
	if fits[0].score >= 1 { // cached tier
		cached := 0
		for cached < len(fits) && fits[cached].score >= 1 {
			cached++
		}
		k = min(k, cached)
	}
	return fits[rand.IntN(k)].name, nil
}

func ratio(a, b int64) float64 {
	if b <= 0 {
		return 1
	}
	return float64(a) / float64(b)
}

// Inflight tracks capacity of create requests this replica has sent but not
// yet seen answered, so concurrent requests do not all land on one Worker.
type Inflight struct {
	mu sync.Mutex
	m  map[string]workerapi.Resources
}

func NewInflight() *Inflight { return &Inflight{m: map[string]workerapi.Resources{}} }

// Add records cost on worker until the returned release func is called.
func (f *Inflight) Add(worker string, cost workerapi.Resources) (release func()) {
	f.mu.Lock()
	f.m[worker] = f.m[worker].Add(cost)
	f.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			left := f.m[worker].Sub(cost)
			if left == (workerapi.Resources{}) {
				delete(f.m, worker)
			} else {
				f.m[worker] = left
			}
		})
	}
}

func (f *Inflight) Get(worker string) workerapi.Resources {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[worker]
}
