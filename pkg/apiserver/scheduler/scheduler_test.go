package scheduler

import (
	"errors"
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func cand(name string, allocMem int64) Candidate {
	return Candidate{Name: name, Status: workerapi.WorkerStatus{
		Allocatable: workerapi.Resources{CPUMilli: 8000, MemoryMiB: 8192, Sandboxes: 10},
		Allocated:   workerapi.Resources{CPUMilli: allocMem / 1024 * 1000, MemoryMiB: allocMem, Sandboxes: allocMem / 1024},
	}}
}

var oneGi = workerapi.Resources{CPUMilli: 1000, MemoryMiB: 1024, Sandboxes: 1}

func TestMostAllocatedPrefersFullest(t *testing.T) {
	s := New(MostAllocated, 1)
	got, err := s.Pick([]Candidate{cand("a", 1024), cand("b", 6144), cand("c", 2048)}, Request{Cost: oneGi})
	if err != nil || got != "b" {
		t.Fatalf("got %q %v, want b", got, err)
	}
}

func TestLeastAllocatedPrefersEmptiest(t *testing.T) {
	s := New(LeastAllocated, 1)
	got, _ := s.Pick([]Candidate{cand("a", 1024), cand("b", 6144), cand("c", 0)}, Request{Cost: oneGi})
	if got != "c" {
		t.Fatalf("got %q, want c", got)
	}
}

func TestFiltersFullAndExcluded(t *testing.T) {
	s := New(MostAllocated, 1)
	cands := []Candidate{cand("full", 8192), cand("b", 4096), cand("c", 1024)}
	got, _ := s.Pick(cands, Request{Cost: oneGi, Exclude: map[string]bool{"b": true}})
	if got != "c" {
		t.Fatalf("got %q, want c", got)
	}
	_, err := s.Pick([]Candidate{cand("full", 8192)}, Request{Cost: oneGi})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("got %v, want ErrNoCapacity", err)
	}
}

func TestInflightCountsAgainstFree(t *testing.T) {
	s := New(MostAllocated, 1)
	cands := []Candidate{cand("a", 7168), cand("b", 0)}
	release := s.Inflight().Add("a", oneGi) // a is now full
	got, _ := s.Pick(cands, Request{Cost: oneGi})
	if got != "b" {
		t.Fatalf("got %q, want b while a is full with inflight", got)
	}
	release()
	release() // idempotent
	if got, _ := s.Pick(cands, Request{Cost: oneGi}); got != "a" {
		t.Fatalf("got %q, want a after release", got)
	}
	if s.Inflight().Get("a") != (workerapi.Resources{}) {
		t.Fatal("inflight not cleared")
	}
}

func TestTopKSpreadsAmongBest(t *testing.T) {
	s := New(MostAllocated, 2)
	cands := []Candidate{cand("a", 6144), cand("b", 5120), cand("c", 0)}
	seen := map[string]bool{}
	for range 200 {
		got, _ := s.Pick(cands, Request{Cost: oneGi})
		seen[got] = true
	}
	if !seen["a"] || !seen["b"] || seen["c"] {
		t.Fatalf("picked %v, want only a and b", seen)
	}
}

func TestLimitsMustFitWorkerLimits(t *testing.T) {
	small, big := cand("small", 6144), cand("big", 0) // MostAllocated would pick "small"
	small.Status.MaxLimit = workerapi.Resources{CPUMilli: 2000, MemoryMiB: 4096}
	big.Status.MaxLimit = workerapi.Resources{CPUMilli: 8000, MemoryMiB: 16384}
	limits := workerapi.SandboxResources{CPURequestMilli: 200, CPULimitMilli: 4000, MemoryRequestMiB: 256, MemoryLimitMiB: 1024}
	s := New(MostAllocated, 1)
	if got, _ := s.Pick([]Candidate{small, big}, Request{Cost: limits.Requests(), Limits: limits}); got != "big" {
		t.Fatalf("got %q, want big (4c limit exceeds small's 2c)", got)
	}
	limits.CPULimitMilli = 16000
	if _, err := s.Pick([]Candidate{small, big}, Request{Cost: limits.Requests(), Limits: limits}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("got %v, want ErrNoCapacity", err)
	}
}

func TestSkipsUnschedulable(t *testing.T) {
	s := New(MostAllocated, 1)
	low := cand("low", 6144)
	low.Status.UnschedulableReasons = []string{workerapi.UnschedulableMemoryPressure}
	if got, err := s.Pick([]Candidate{low, cand("b", 1024)}, Request{Cost: oneGi}); err != nil || got != "b" {
		t.Fatalf("got %q %v, want b", got, err)
	}
	if _, err := s.Pick([]Candidate{low}, Request{Cost: oneGi}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("got %v, want ErrNoCapacity", err)
	}
}
