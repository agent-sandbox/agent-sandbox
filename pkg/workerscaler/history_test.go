package workerscaler

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leaderstate"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func TestMergeActionsDedupesOrdersAndCaps(t *testing.T) {
	t0 := time.Unix(1000, 0)
	mk := func(i int) Action {
		return Action{Time: t0.Add(time.Duration(i) * time.Second), Pool: "p", Kind: "create", Worker: fmt.Sprint("w", i)}
	}
	var a, b []Action
	for i := 0; i < 150; i++ {
		a = append(a, mk(i))
	}
	for i := 100; i < 160; i++ { // 100..149 overlap
		b = append(b, mk(i))
	}
	got := mergeActions(b, a, maxActions)
	if len(got) != maxActions {
		t.Fatalf("len %d", len(got))
	}
	if got[0].Worker != "w60" || got[len(got)-1].Worker != "w159" {
		t.Fatalf("first %s last %s", got[0].Worker, got[len(got)-1].Worker)
	}
	for i := 1; i < len(got); i++ {
		if !got[i].Time.After(got[i-1].Time) {
			t.Fatalf("order/dup at %d", i)
		}
	}
}

// The history is written to the state Lease, so a replica that never acted
// (and a leader after a restart) shows what the former leader did.
func TestActionHistorySurvivesLeaderChange(t *testing.T) {
	kube := fakeKube()
	cfg := config.DefaultAPIServer()
	pl := pool()
	pl.MinWorkers = 2
	cfg.WorkerScaler = config.WorkerScaler{Enabled: true, Interval: config.Duration{Duration: time.Second}, Pools: []config.WorkerPool{*pl}}
	cfg.ApplyDefaults()

	a := newScaler(kube, &fakeSource{cfg: cfg}, true)
	a.SetState(leaderstate.New(kube, cfg.Namespace, "leader-state"))
	a.pass(context.Background())
	if n := len(a.Status(context.Background()).RecentActions); n != 2 {
		t.Fatalf("leader sees %d actions", n)
	}

	// A fresh replica: no memory of its own.
	b := newScaler(kube, &fakeSource{cfg: cfg}, false)
	b.SetState(leaderstate.New(kube, cfg.Namespace, "leader-state"))
	got := b.Status(context.Background()).RecentActions
	if len(got) != 2 || got[0].Kind != "create" {
		t.Fatalf("follower sees %+v", got)
	}

	// A new leader's actions are added to the old ones, not written over them.
	b.record("p", "cordon", "w-x", "test", nil)
	b.flushActions(context.Background())
	c := newScaler(kube, &fakeSource{cfg: cfg}, false)
	c.SetState(leaderstate.New(kube, cfg.Namespace, "leader-state"))
	if got := c.Status(context.Background()).RecentActions; len(got) != 3 || got[2].Kind != "cordon" {
		t.Fatalf("after handover %+v", got)
	}
}

func TestRecordWritesEventsForActionsWithoutOne(t *testing.T) {
	cfg := config.DefaultAPIServer()
	src := &fakeSource{cfg: cfg}
	s := newScaler(fakeKube(), src, true)
	s.record("p", "cordon", "w1", "empty", nil)
	s.record("p", "create", "w2", "scale up", nil)              // worker.lifecycle.created covers it
	s.record("p", "delete", "w3", "empty", nil)                 // worker.lifecycle.deleted covers it
	s.record("p", "delete", "w4", "empty", fmt.Errorf("boom"))  // failures are always an event
	s.record("p", "create", "", "scale up", fmt.Errorf("boom")) // no Pod to attach it to
	got := strings.Join(src.events, "|")
	want := "worker.scaler.cordon w1 empty <nil>|worker.scaler.delete w4 empty <nil>"
	if got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}

// A Worker already empty when this replica first sees it is empty since its
// Lease status was last written, not since now (an ApiServer restart must not
// restart the scale-down clock).
func TestTrackEmptySeedsFromLeaseStatusTime(t *testing.T) {
	s := newScaler(fakeKube(), &fakeSource{cfg: config.DefaultAPIServer()}, false)
	now := time.Now()
	old := &registry.Worker{Name: "old", HasLease: true, StatusAt: now.Add(-10 * time.Minute)}
	fresh := &registry.Worker{Name: "fresh", HasLease: true}
	s.trackEmpty([]*registry.Worker{old, fresh}, now)
	if got := now.Sub(s.emptySince["old"]); got != 10*time.Minute {
		t.Fatalf("old empty for %v", got)
	}
	if !s.emptySince["fresh"].Equal(now) {
		t.Fatalf("fresh: %v", s.emptySince["fresh"])
	}
}

// A Worker whose last sandbox was just deleted: this replica's pull already
// says empty, the Lease (written an hour ago, one sandbox) not yet. The empty
// clock starts at the pull, not at the old Lease write.
func TestTrackEmptyUsesOverlaidStatusTime(t *testing.T) {
	s := newScaler(fakeKube(), &fakeSource{cfg: config.DefaultAPIServer()}, false)
	now := time.Now()
	boot := now.Add(-2 * time.Hour)
	w := &registry.Worker{Name: "w", HasLease: true, StatusAt: now.Add(-time.Hour),
		Status: workerapi.WorkerStatus{BootTime: boot, ObservedAt: 1, Allocated: workerapi.Resources{Sandboxes: 1}}}
	s.statuses.record("w", now.Add(-time.Second), workerapi.WorkerStatus{BootTime: boot, ObservedAt: 2})
	s.statuses.overlay(w)
	s.trackEmpty([]*registry.Worker{w}, now)
	if got := now.Sub(s.emptySince["w"]); got != time.Second {
		t.Fatalf("empty for %v, want 1s (since the pull)", got)
	}
}
