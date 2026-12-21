package workerscaler

import (
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
)

// The sync visits Ready Workers one at a time, at most once per interval,
// and a round still running makes the next one skip.
func TestSyncWorkersSequential(t *testing.T) {
	cfg := config.DefaultAPIServer()
	s := newScaler(fakeKube(), &fakeSource{cfg: cfg}, true)

	var mu sync.Mutex
	var visited []string
	var inFlight, maxInFlight atomic.Int32
	release := make(chan struct{})
	s.syncSteps = []func(string){func(w string) {
		n := inFlight.Add(1)
		if n > maxInFlight.Load() {
			maxInFlight.Store(n)
		}
		<-release
		mu.Lock()
		visited = append(visited, w)
		mu.Unlock()
		inFlight.Add(-1)
	}}
	notReady := worker("c", 0)
	notReady.Ready = false
	deleting := worker("d", 0)
	deleting.Deleting = true
	ws := []*registry.Worker{worker("a", 0), worker("b", 1), notReady, deleting}

	now := time.Now()
	s.syncWorkers(ws, now)
	s.syncWorkers(ws, now.Add(time.Hour)) // round still running: skipped
	release <- struct{}{}
	release <- struct{}{}
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return !s.syncing })
	mu.Lock()
	got := append([]string(nil), visited...)
	mu.Unlock()
	if !reflect.DeepEqual(got, []string{"a", "b"}) || maxInFlight.Load() != 1 {
		t.Fatalf("visited %v, max in flight %d", got, maxInFlight.Load())
	}

	// Within the interval of the last round (kicks run passes more often): skipped.
	s.syncWorkers(ws, now.Add(time.Second))
	if s.mu.Lock(); s.syncing {
		t.Fatal("synced again within the interval")
	}
	s.mu.Unlock()
	// Due again: runs.
	s.syncWorkers(ws[:1], now.Add(cfg.WorkerScaler.Interval.Duration))
	release <- struct{}{}
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return !s.syncing })
	mu.Lock()
	defer mu.Unlock()
	if len(visited) != 3 {
		t.Fatalf("second round: visited %v", visited)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out")
}
