package workerscaler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// EventWorkerAnomaly is the type of the Kubernetes Event recorded for each
// WorkerAnomaly (eventData.kind tells which).
const EventWorkerAnomaly = "worker.anomaly"

// pullState coalesces pulls of one Worker: at most one running and one
// more asked for while it runs.
type pullState struct {
	running, again bool
	// The last anomaly seen: its Workerlet (BootTime) and Seq.
	boot time.Time
	seq  uint64
}

// ObserveWorker asks WorkerScaler to refresh a Worker after an interaction
// with it (create, delete, drain, a sandbox found gone): it pulls the
// Workerlet's status and anomalies (GET /internal/v1/status) in the
// background, updates the Worker view and Lease, and records the anomalies.
// Any replica calls it, for the interactions it had. It never blocks.
func (s *Scaler) ObserveWorker(worker string) {
	if st := s.claimPull(worker, true); st != nil {
		safe.Go("observe "+worker, func() { s.pullLoop(worker, st) })
	}
}

// observeWait pulls a Worker in the caller's goroutine (the periodic sync).
// A Worker already being pulled is left to that pull.
func (s *Scaler) observeWait(worker string) {
	if st := s.claimPull(worker, false); st != nil {
		s.pullLoop(worker, st)
	}
}

// claimPull marks a pull of worker as running and returns its state, or nil
// when one is running already; again asks that pull for one more round.
func (s *Scaler) claimPull(worker string, again bool) *pullState {
	s.pullMu.Lock()
	defer s.pullMu.Unlock()
	st := s.pulls[worker]
	if st == nil {
		st = &pullState{}
		s.pulls[worker] = st
	}
	if st.running {
		st.again = st.again || again
		return nil
	}
	st.running = true
	return st
}

func (s *Scaler) pullLoop(worker string, st *pullState) {
	for {
		s.pullMu.Lock()
		st.again = false
		boot, seq := st.boot, st.seq
		s.pullMu.Unlock()

		boot, seq = s.pull(worker, boot, seq)

		s.pullMu.Lock()
		st.boot, st.seq = boot, seq
		if !st.again {
			st.running = false
			s.pullMu.Unlock()
			return
		}
		s.pullMu.Unlock()
	}
}

// pull fetches one Worker's status and the anomalies after (boot, seq) and
// returns the new position.
func (s *Scaler) pull(worker string, boot time.Time, seq uint64) (time.Time, uint64) {
	w, ok := s.reg.Get(worker)
	if !ok || !w.Routable() {
		return boot, seq
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.src.Config().WorkerTimeout.Duration)
	defer cancel()
	resp, err := s.client.Status(ctx, w.Endpoint(), boot, seq)
	if err != nil {
		slog.Warn("pull worker status failed", "worker", worker, "err", err)
		return boot, seq
	}
	st := resp.Status
	s.statuses.record(worker, time.Now(), st)
	s.leases.Publish(worker, st)
	if !st.BootTime.Equal(boot) {
		boot, seq = st.BootTime, 0
	}
	for _, a := range resp.Anomalies {
		s.recordAnomaly(worker, st.BootTime, a)
		seq = max(seq, a.Seq)
	}
	return boot, seq
}

// recordAnomaly writes a Warning Event on the Worker Pod. Its name is
// derived from the Worker, the Workerlet's BootTime and the Seq, so pulls by
// several replicas (each with its own position) produce one Event.
func (s *Scaler) recordAnomaly(worker string, boot time.Time, a workerapi.WorkerAnomaly) {
	data := map[string]any{"kind": a.Kind, "seq": a.Seq, "time": a.Time, "boot_time": boot}
	for k, v := range map[string]string{"sandbox_id": a.SandboxID, "image": a.Image, "message": a.Message} {
		if v != "" {
			data[k] = v
		}
	}
	s.src.WorkerEvent(EventWorkerAnomaly, worker, fmt.Sprintf("%x.%d", boot.UnixMilli(), a.Seq), data)
}

// onPodChange (docs/06-workerscaler.md §7): a Worker that became Ready (new, or its Workerlet
// restarted) is pulled and gets the image list; a Worker being deleted has
// its sandboxes evicted; Worker events. Leader only: one replica is enough.
// A Workerlet restart does not evict: the sandboxes it lost are found on
// access (or when their timeout deletes them), as any missing sandbox.
func (s *Scaler) onPodChange(worker string, change registry.PodChange) {
	// Sandboxes it had, as last known: the newer of the Lease (any replica
	// writes it) and this replica's own pull.
	last, _ := s.statuses.get(worker)
	if w, ok := s.reg.Get(worker); ok && w.HasLease && w.Status.Newer(last) {
		last = w.Status
	}
	if change == registry.PodDeleted {
		s.forget(worker)
	}
	if !s.elector.IsLeader() {
		return
	}
	switch change {
	case registry.PodBecameReady:
		s.ObserveWorker(worker)
		if w, ok := s.reg.Get(worker); ok {
			images := templateImages(s.src.Config())
			safe.Go("pushImages "+worker, func() { s.pushImages(w, images) })
		}
	case registry.PodRestarted:
		s.src.WorkerEvent("worker.lifecycle.restarted", worker, "", map[string]any{"reason": "workerlet_restarted", "sandboxes": last.Allocated.Sandboxes})
	case registry.PodDeleting:
		s.evictDeleted(worker)
	case registry.PodDeleted:
		s.evictDeleted(worker) // deleted at once (force): no PodDeleting seen
		s.src.WorkerEvent("worker.lifecycle.deleted", worker, "", map[string]any{"sandboxes": last.Allocated.Sandboxes})
	}
}

// EventWorkerSandboxesEvicted is recorded on a Worker when WorkerScaler
// has ApiServer drop the sandboxes that went away with it.
const EventWorkerSandboxesEvicted = "worker.sandboxes.evicted"

// ReasonWorkerDeleted: the Worker Pod is being deleted (deletionTimestamp),
// by WorkerScaler, by hand, or by an eviction (e.g. its node is lost).
const ReasonWorkerDeleted = "worker_deleted"

// evictDeleted has ApiServer delete the sandboxes of a Worker being
// deleted. Idempotent: called again (Deleting then Deleted, a new leader)
// it finds nothing left and records nothing. A failure is retried by the
// next leader pass.
func (s *Scaler) evictDeleted(worker string) {
	n, err := s.src.DeleteSandboxesByWorker(worker, ReasonWorkerDeleted)
	s.mu.Lock()
	if err != nil {
		s.evictRetry[worker] = true
	} else {
		delete(s.evictRetry, worker)
	}
	s.mu.Unlock()
	if err != nil {
		slog.Error("workerscaler: evicting the sandboxes of a deleted worker failed, retrying", "worker", worker, "err", err)
		return
	}
	if n == 0 {
		return
	}
	data := map[string]any{"reason": ReasonWorkerDeleted, "sandboxes": n}
	if w, ok := s.reg.Get(worker); ok && !w.DeletionRequested.IsZero() {
		data["deletion_requested_at"] = w.DeletionRequested.UTC().Format(time.RFC3339)
	}
	slog.Warn("workerscaler: worker deleted, its sandboxes evicted", "worker", worker, "sandboxes", n)
	s.src.WorkerEvent(EventWorkerSandboxesEvicted, worker, "", data)
}

// onElected runs when this replica becomes leader: Pod events seen while
// another replica (or none) led were not acted on. Workers being deleted
// have their sandboxes evicted; Ready ones are pulled (capacity, anomalies).
func (s *Scaler) onElected(all []*registry.Worker) {
	slog.Info("workerscaler: became leader, checking workers", "workers", len(all))
	for _, w := range all {
		switch {
		case w.Deleting:
			s.evictDeleted(w.Name)
		case w.Ready && w.Routable():
			s.ObserveWorker(w.Name)
		}
	}
}

func (s *Scaler) forget(worker string) {
	s.statuses.forget(worker)
	s.pullMu.Lock()
	if st := s.pulls[worker]; st != nil && !st.running {
		delete(s.pulls, worker)
	}
	s.pullMu.Unlock()
}
