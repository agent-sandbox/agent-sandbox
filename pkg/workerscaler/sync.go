package workerscaler

import (
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
)

// syncWorkers (leader, at most once per interval) runs the sync steps for
// every Ready Worker, one Worker at a time, so the Worker view and Lease
// follow changes no interaction reports, such as an image prefetch
// finishing (docs/06-workerscaler.md §7.1). Sequential on purpose: one pull
// at a time, whatever the number of Workers. A round still running when the
// next one is due makes that one skip. Availability is not judged here: it
// stays the Pod's Ready condition, and a failed pull only waits for the next
// round.
func (s *Scaler) syncWorkers(ws []*registry.Worker, now time.Time) {
	interval := s.src.Config().WorkerScaler.Interval.Duration
	s.mu.Lock()
	if s.syncing || (!s.lastSync.IsZero() && now.Sub(s.lastSync) < interval) {
		s.mu.Unlock()
		return
	}
	s.syncing, s.lastSync = true, now
	steps := s.syncSteps
	s.mu.Unlock()

	var names []string
	for _, w := range ws {
		if w.Ready && w.Routable() && !w.Deleting {
			names = append(names, w.Name)
		}
	}
	safe.Go("sync workers", func() {
		defer func() {
			s.mu.Lock()
			s.syncing = false
			s.mu.Unlock()
		}()
		for _, name := range names {
			if !s.elector.IsLeader() {
				return
			}
			for _, step := range steps {
				step(name)
			}
		}
	})
}
