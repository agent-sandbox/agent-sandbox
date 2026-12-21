package workerscaler

import (
	"testing"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	corev1 "k8s.io/api/core/v1"
)

func TestWorkerStatusOverlay(t *testing.T) {
	boot := time.Now().Add(-time.Hour)
	h := newWorkerStatuses()
	st := func(obs uint64) workerapi.WorkerStatus {
		return workerapi.WorkerStatus{Allocatable: workerapi.Resources{CPUMilli: 1000}, BootTime: boot, ObservedAt: obs}
	}
	worker := func() *registry.Worker {
		return &registry.Worker{Name: "w", Ready: true, PodIP: "10.0.0.1", ShortID: "abcdefghijkl", Phase: corev1.PodRunning}
	}

	// No Lease yet (new Worker): a status this replica received is enough.
	w := worker()
	if w.Schedulable() {
		t.Fatal("schedulable without a known capacity")
	}
	h.record("w", time.Now(), st(5))
	h.overlay(w)
	if !w.Schedulable() || w.Status.ObservedAt != 5 {
		t.Fatalf("local status not applied: %+v", w)
	}

	// A newer Lease wins over an older local status; an older record is ignored.
	h.record("w", time.Now(), st(3))
	w2 := worker()
	w2.HasLease, w2.Status = true, st(9)
	h.overlay(w2)
	if w2.Status.ObservedAt != 9 {
		t.Fatalf("newer lease replaced: %+v", w2.Status)
	}

	// After a Workerlet restart its counter starts again, but BootTime orders it.
	restarted := workerapi.WorkerStatus{BootTime: boot.Add(time.Minute), ObservedAt: 1}
	if !restarted.Newer(st(9)) || st(9).Newer(restarted) {
		t.Fatal("a restarted Workerlet's status must be newer")
	}
	h.forget("w")
	w3 := worker()
	if h.overlay(w3); w3.HasLease {
		t.Fatal("forgotten status still applied")
	}
}
