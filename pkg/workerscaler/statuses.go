package workerscaler

import (
	"sync"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// workerStatuses keeps the latest WorkerStatus this replica pulled from each
// Worker (ObserveWorker). Scheduling uses it when
// it is newer than the Lease's (WorkerStatus.Newer): the Lease write is
// asynchronous and reaches the informer a moment later.
type workerStatuses struct {
	mu sync.RWMutex
	m  map[string]observedStatus
}

type observedStatus struct {
	at     time.Time
	status workerapi.WorkerStatus
}

func newWorkerStatuses() *workerStatuses { return &workerStatuses{m: map[string]observedStatus{}} }

func (h *workerStatuses) record(worker string, at time.Time, st workerapi.WorkerStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, ok := h.m[worker]; !ok || st.Newer(cur.status) {
		h.m[worker] = observedStatus{at: at, status: st}
	}
}

// overlay replaces a Worker's Lease view with the local one when it is newer.
// StatusAt goes with it: the Lease's write time does not date a status the
// Lease does not hold yet (trackEmpty starts the empty clock from it).
func (h *workerStatuses) overlay(w *registry.Worker) {
	h.mu.RLock()
	hb, ok := h.m[w.Name]
	h.mu.RUnlock()
	if ok && (!w.HasLease || hb.status.Newer(w.Status)) {
		w.Status, w.StatusAt, w.HasLease = hb.status, hb.at, true
	}
}

func (h *workerStatuses) forget(worker string) {
	h.mu.Lock()
	delete(h.m, worker)
	h.mu.Unlock()
}

// get returns the latest status seen from worker.
func (h *workerStatuses) get(worker string) (workerapi.WorkerStatus, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	hb, ok := h.m[worker]
	return hb.status, ok
}
