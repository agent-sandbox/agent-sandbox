package workerscaler

import (
	"context"
	"reflect"
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
)

// A Worker being deleted has its sandboxes evicted once, with one event;
// a Workerlet restart only records the restart; a follower does nothing.
func TestEvictOnDeleting(t *testing.T) {
	cfg := config.DefaultAPIServer()
	src := &fakeSource{cfg: cfg, sandboxes: map[string]int{"w1": 3}}
	s := newScaler(fakeKube(), src, true)

	s.onPodChange("w1", registry.PodRestarted)
	s.onPodChange("w1", registry.PodDeleting)
	s.onPodChange("w1", registry.PodDeleted) // again: nothing left, no evicted event
	want := []string{
		"worker.lifecycle.restarted w1 workerlet_restarted 0",
		"worker.sandboxes.evicted w1 worker_deleted 3",
		"worker.lifecycle.deleted w1 <nil> 0",
	}
	if !reflect.DeepEqual(src.events, want) || len(src.evicted) != 2 || src.evicted[0] != ReasonWorkerDeleted {
		t.Fatalf("events %q evicted %q", src.events, src.evicted)
	}

	follower := &fakeSource{cfg: cfg, sandboxes: map[string]int{"w1": 3}}
	newScaler(fakeKube(), follower, false).onPodChange("w1", registry.PodDeleting)
	if len(follower.evicted)+len(follower.events) != 0 {
		t.Fatalf("follower acted: %q %q", follower.evicted, follower.events)
	}
}

// A failed eviction is retried by the next leader pass.
func TestEvictRetried(t *testing.T) {
	cfg := config.DefaultAPIServer()
	src := &fakeSource{cfg: cfg, sandboxes: map[string]int{"w1": 2}, failEvict: true}
	s := newScaler(fakeKube(), src, true)
	s.onPodChange("w1", registry.PodDeleting)
	if !s.evictRetry["w1"] || len(src.events) != 0 {
		t.Fatalf("retry %v events %q", s.evictRetry, src.events)
	}
	src.failEvict = false
	s.pass(context.Background())
	if s.evictRetry["w1"] || len(src.events) != 1 || src.events[0] != "worker.sandboxes.evicted w1 worker_deleted 2" {
		t.Fatalf("retry %v events %q", s.evictRetry, src.events)
	}
}

// On becoming leader, Workers already being deleted are evicted (their
// Pod events were seen while another replica led).
func TestElectedEvictsDeleting(t *testing.T) {
	cfg := config.DefaultAPIServer()
	src := &fakeSource{cfg: cfg, sandboxes: map[string]int{"gone": 1, "fine": 1}}
	s := newScaler(fakeKube(), src, true)
	s.onElected([]*registry.Worker{{Name: "gone", Deleting: true}, {Name: "fine"}})
	if len(src.evicted) != 1 || src.sandboxes["fine"] != 1 || src.sandboxes["gone"] != 0 {
		t.Fatalf("evicted %q left %v", src.evicted, src.sandboxes)
	}
}
