package workerlet

import (
	"log/slog"
	"sync"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// maxAnomalies bounds the anomalies kept in memory.
const maxAnomalies = 1000

// Anomalies keeps this Worker's recent anomalies (workerapi.WorkerAnomaly)
// for WorkerScaler to pull (GET /internal/v1/status). Recording one also
// logs it. Nothing is pushed: the Workerlet has no Kubernetes access.
type Anomalies struct {
	mu   sync.Mutex
	seq  uint64
	list []workerapi.WorkerAnomaly // oldest first
}

func NewAnomalies() *Anomalies { return &Anomalies{} }

// Record adds an anomaly (Seq and Time are set here). Safe on a nil receiver.
func (a *Anomalies) Record(an workerapi.WorkerAnomaly) {
	if a == nil {
		return
	}
	slog.Warn("worker anomaly", "kind", an.Kind, "sandboxID", an.SandboxID, "image", an.Image, "message", an.Message)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	an.Seq, an.Time = a.seq, time.Now()
	a.list = append(a.list, an)
	a.prune(an.Time)
}

// Since returns the anomalies with Seq > since, oldest first.
func (a *Anomalies) Since(since uint64) []workerapi.WorkerAnomaly {
	out := []workerapi.WorkerAnomaly{}
	if a == nil {
		return out
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune(time.Now())
	for _, an := range a.list {
		if an.Seq > since {
			out = append(out, an)
		}
	}
	return out
}

func (a *Anomalies) prune(now time.Time) {
	i := 0
	for i < len(a.list) && (len(a.list)-i > maxAnomalies || now.Sub(a.list[i].Time) > workerapi.AnomalyRetention) {
		i++
	}
	if i > 0 {
		a.list = append([]workerapi.WorkerAnomaly(nil), a.list[i:]...)
	}
}
