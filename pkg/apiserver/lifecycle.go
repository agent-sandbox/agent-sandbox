package apiserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/leaderstate"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// lifecycleInterval: timeout and idle-timeout scans, and activity writes
// (docs/11-sandbox-lifecycle.md §3.4–3.5). Users' timeouts start at about 60s.
const lifecycleInterval = time.Minute

// lifecycle runs ApiServer's side of the sandbox lifecycle: timeouts,
// idle timeouts, activity, and sandboxes found missing on access (docs/11-sandbox-lifecycle.md §3).
// Whether a Worker is gone is WorkerScaler's call (DeleteSandboxesByWorker).
type lifecycle struct {
	s    *Server
	kick chan struct{}

	mu     sync.Mutex
	active map[string]time.Time // sandbox -> last access seen by this replica, not yet written
	// lastScanWrite: when the scan result was last written to the state Lease.
	lastScanWrite time.Time
}

// LifecycleScan is the leader's last timeout scan (admin API: lifecycleScan).
type LifecycleScan struct {
	At          time.Time `json:"at"`
	TookMs      int64     `json:"tookMs"`
	Records     int       `json:"records"`     // sandboxes checked
	TimedOut    int       `json:"timedOut"`    // deleted: endAt passed
	IdleDeleted int       `json:"idleDeleted"` // deleted: idle timeout
	Failed      int       `json:"failed"`      // deletions that failed (retried next scan)
}

// scanWriteEvery bounds how often a quiet scan is written (scans can be kicked).
const scanWriteEvery = 30 * time.Second

func newLifecycle(s *Server) *lifecycle {
	return &lifecycle{s: s, kick: make(chan struct{}, 1), active: map[string]time.Time{}}
}

// touch records an access to a sandbox (control or data plane). Only
// sandboxes with an idle timeout are tracked.
func (l *lifecycle) touch(id string) {
	if r, ok := l.s.records.Cached(id); !ok || r.IdleTimeoutSeconds <= 0 {
		return
	}
	now := time.Now()
	l.mu.Lock()
	l.active[id] = now
	l.mu.Unlock()
}

func (l *lifecycle) pendingActivity(id string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[id]
}

// Kick asks for a scan now.
func (l *lifecycle) Kick() {
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

func (l *lifecycle) run(ctx context.Context) {
	safe.Go("activity", func() { l.flushLoop(ctx) })
	t := time.NewTicker(lifecycleInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-l.kick:
		case <-l.s.elector.Elected():
		}
		if l.s.elector.IsLeader() {
			_ = safe.Call("lifecycle scan", func() error { l.scan(ctx); return nil })
		}
	}
}

// flushLoop writes this replica's activity every interval, only where it is
// newer than the record (so replicas never move it back; no locking needed).
func (l *lifecycle) flushLoop(ctx context.Context) {
	t := time.NewTicker(lifecycleInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		_ = safe.Call("activity flush", func() error { l.flush(ctx); return nil })
	}
}

// flush writes the activity seen since the last flush.
func (l *lifecycle) flush(ctx context.Context) {
	l.mu.Lock()
	batch := l.active
	l.active = map[string]time.Time{}
	l.mu.Unlock()
	written := 0
	for id, at := range batch {
		r, ok := l.s.records.Cached(id)
		if !ok || !at.After(r.LastActiveAt) {
			continue
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := l.s.records.SetLastActive(c, id, at); err != nil {
			slog.Debug("write sandbox activity", "sandboxID", id, "err", err)
		} else {
			written++
		}
		cancel()
	}
	if written > 0 {
		slog.Debug("sandbox activity written", "count", written)
	}
}

// scan (leader) deletes sandboxes past their timeout or idle timeout. It
// does not check Workers: a Worker being deleted is WorkerScaler's
// (DeleteSandboxesByWorker), and a sandbox missing from its Worker is found
// on access or when it is deleted here (kill).
func (l *lifecycle) scan(ctx context.Context) {
	now := time.Now()
	var timedOut, idle, failed, checked int
	for _, r := range l.s.records.List(nil) {
		checked++
		switch {
		case !r.EndAt.IsZero() && !now.Before(r.EndAt): // zero: permanent
			if l.kill(ctx, r, KillTimeout, nil) == nil {
				timedOut++
			} else {
				failed++
			}
		case r.IdleTimeoutSeconds > 0:
			last := r.LastActiveAt
			if p := l.pendingActivity(r.SandboxID); p.After(last) {
				last = p
			}
			if now.Sub(last) >= time.Duration(r.IdleTimeoutSeconds)*time.Second {
				if l.kill(ctx, r, KillIdleTimeout, nil) == nil {
					idle++
				} else {
					failed++
				}
			}
		}
	}
	if timedOut+idle > 0 {
		slog.Info("lifecycle scan", "timeout", timedOut, "idleTimeout", idle, "took", time.Since(now).Round(time.Millisecond).String())
	}
	l.publishScan(ctx, LifecycleScan{At: now, TookMs: time.Since(now).Milliseconds(), Records: checked, TimedOut: timedOut, IdleDeleted: idle, Failed: failed})
}

// publishScan writes the scan result to the state Lease: always when it did
// something, otherwise every scanWriteEvery (it shows the scan is running).
func (l *lifecycle) publishScan(ctx context.Context, sc LifecycleScan) {
	if l.s.state == nil {
		return
	}
	busy := sc.TimedOut+sc.IdleDeleted+sc.Failed > 0
	if !busy && time.Since(l.lastScanWrite) < scanWriteEvery {
		return
	}
	l.lastScanWrite = time.Now()
	raw, err := json.Marshal(sc)
	if err != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := l.s.state.Update(c, leaderstate.KeyLifecycleScan, func(string) (string, error) { return string(raw), nil }); err != nil {
		slog.Debug("write lifecycle scan result failed", "err", err)
	}
}

// deleteTimeout bounds one delete call to a Workerlet, instead of
// workerTimeout: it answers once the sandbox's processes are gone. Usually
// well under 0.1s; up to about 15s when runsc delete hangs (e.g. GiBs of file
// data not on disk yet) and the leftovers are killed (docs/03-workerlet.md §6).
const deleteTimeout = 20 * time.Second

// kill deletes a sandbox: on its Worker (when routable), then its record;
// updates the Worker's capacity and records the event. A sandbox already
// gone (its Worker is not there, or answers "no such sandbox") is recorded
// as lost instead. If the Worker cannot be reached the record stays and the error
// is returned (the caller answers 502, or the next scan retries).
func (l *lifecycle) kill(ctx context.Context, r *SandboxRecord, reason string, src *EventSource) error {
	start := time.Now()
	s := l.s
	w, ok := s.reg.Get(r.Worker)
	if !ok {
		return l.lost(ctx, r, LostWorkerNotFound, "")
	}
	// Not routable (not Running, or no IP): only the record is left to
	// delete, as before.
	if w.Routable() {
		c, cancel := context.WithTimeout(ctx, deleteTimeout)
		err := s.client.Delete(c, w.Endpoint(), r.SandboxID)
		cancel()
		if workerapi.IsReason(err, workerapi.ReasonNotFound) {
			s.scaler.ObserveWorker(w.Name)
			return l.lost(ctx, r, LostNotFound, workerapi.ExitOf(err))
		}
		if err != nil {
			slog.Warn("delete sandbox on worker failed", "sandboxID", r.SandboxID, "worker", r.Worker, "reason", reason, "err", err)
			return err
		}
		s.scaler.ObserveWorker(w.Name)
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	removed, err := s.records.Remove(c, r.SandboxID)
	if err != nil {
		slog.Error("delete sandbox record failed", "sandboxID", r.SandboxID, "err", err)
		return err
	}
	l.forget(r.SandboxID)
	if !removed {
		return nil // dropped meanwhile (another replica): its event is recorded there
	}
	data := map[string]any{"kill_reason": reason, "took_ms": time.Since(start).Milliseconds(), "worker": r.Worker}
	if src != nil {
		data["source"] = src
	}
	s.events.Sandbox(EventSandboxKilled, r, data)
	return nil
}

// Details of KillLost: how a sandbox was found missing.
const (
	LostNotFound       = "not_found"        // its Workerlet answered "no such sandbox"
	LostSandboxExited  = "sandbox_exited"   // ... and remembered it exited on its own (exit tells how)
	LostWorkerNotFound = "worker_not_found" // its Worker Pod is not there
)

// lost drops the record of a sandbox found missing (docs/11-sandbox-lifecycle.md §3.6). exit
// (workerapi.Error.Exit) is set when the Workerlet told how the sandbox
// ended (it exited on its own); detail becomes sandbox_exited.
func (l *lifecycle) lost(ctx context.Context, r *SandboxRecord, detail, exit string) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	removed, err := l.s.records.Remove(c, r.SandboxID)
	if err != nil {
		slog.Error("delete lost sandbox record failed", "sandboxID", r.SandboxID, "err", err)
		return err
	}
	l.forget(r.SandboxID)
	if !removed {
		return nil // dropped meanwhile: recorded once, by whoever did it
	}
	slog.Warn("sandbox missing, record dropped", "sandboxID", r.SandboxID, "worker", r.Worker, "detail", detail, "exit", exit)
	data := map[string]any{"kill_reason": KillLost, "detail": detail, "worker": r.Worker}
	if exit != "" {
		data["detail"], data["exit"] = LostSandboxExited, exit
	}
	l.s.events.Sandbox(EventSandboxKilled, r, data)
	return nil
}

// goneMessage is the 404 message for a sandbox found missing on access: how
// it ended when its Workerlet remembers (exit), else a plain "not found".
func goneMessage(id, exit string) string {
	if exit != "" {
		return workerapi.ExitMessage(id, exit)
	}
	return "sandbox " + id + " not found"
}

// lostOnAccess handles a sandbox found missing while serving a request:
// its Worker is not there, or answered "no such sandbox" (detail). exit is
// how it ended when the Workerlet still remembers (exited, oom_killed, evicted).
func (l *lifecycle) lostOnAccess(id, detail, exit string) {
	// Only IDs with a record (the cache first: data-plane requests carry no
	// API key, so arbitrary IDs must not each cost a Kubernetes API call).
	if _, ok := l.s.records.Cached(id); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := l.s.records.Get(ctx, id)
	if err != nil || r == nil {
		return
	}
	_ = l.lost(ctx, r, detail, exit)
	if detail == LostNotFound {
		l.s.scaler.ObserveWorker(r.Worker)
	}
}

// deleteByWorker drops the records of every sandbox on a Worker that went
// away (WorkerScaler: DeleteSandboxesByWorker), recording each as killed
// for reason. It returns how many were dropped; the first error stops it
// (the caller retries; dropped ones are not found again).
func (l *lifecycle) deleteByWorker(worker, reason string) (int, error) {
	n := 0
	for _, r := range l.s.records.List(func(r *SandboxRecord) bool { return r.Worker == worker }) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		removed, err := l.s.records.Remove(ctx, r.SandboxID)
		cancel()
		if err != nil {
			return n, err
		}
		l.forget(r.SandboxID)
		if !removed {
			continue // already dropped (an earlier call, the cache not updated yet)
		}
		l.s.events.Sandbox(EventSandboxKilled, r, map[string]any{"kill_reason": reason, "worker": worker})
		n++
	}
	return n, nil
}

func (l *lifecycle) forget(id string) {
	l.mu.Lock()
	delete(l.active, id)
	l.mu.Unlock()
}

// sourceOf describes the client of a request (eventData.source).
func sourceOf(w http.ResponseWriter, r *http.Request) *EventSource {
	ip := r.Header.Get("X-Forwarded-For")
	if i := strings.IndexByte(ip, ','); i >= 0 {
		ip = ip[:i]
	}
	ip = strings.TrimSpace(ip)
	if ip == "" {
		ip, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	return &EventSource{ClientIP: ip, UserAgent: r.UserAgent(), RequestID: w.Header().Get(requestIDHeader)}
}
