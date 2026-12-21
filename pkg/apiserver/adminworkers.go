package apiserver

import (
	"context"
	"net/http"
	"sort"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// AdminWorkerMetrics is one Worker's usage in GET /admin/v1/workers/metrics
// (docs/05-api.md §5.2): its latest sample, or why there is none.
type AdminWorkerMetrics struct {
	Worker  string                   `json:"worker"`
	Metrics *workerapi.WorkerMetrics `json:"metrics,omitempty"`
	Error   string                   `json:"error,omitempty"`
}

// adminWorkerMetricsParallel bounds the requests to Workers in flight.
const adminWorkerMetricsParallel = 16

// adminWorkerMetrics asks every Worker for its usage, in parallel. Nothing
// is stored: each call reads the Workerlets' latest samples (taken every
// workerapi.WorkerMetricsInterval).
func (s *Server) adminWorkerMetrics(w http.ResponseWriter, r *http.Request) {
	workers := s.reg.Workers()
	out := make([]AdminWorkerMetrics, len(workers))
	sem := make(chan struct{}, adminWorkerMetricsParallel)
	done := make(chan struct{})
	for i, wk := range workers {
		out[i].Worker = wk.Name
		go func() {
			defer func() { done <- struct{}{} }()
			if !wk.Routable() {
				out[i].Error = "not running"
				return
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			c, cancel := context.WithTimeout(r.Context(), s.conf().WorkerTimeout.Duration)
			defer cancel()
			m, err := s.client.WorkerMetrics(c, wk.Endpoint())
			if err != nil {
				out[i].Error = err.Error() // a Workerlet older than the API: status 404
				return
			}
			out[i].Metrics = m
		}()
	}
	for range workers {
		<-done
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Worker < out[j].Worker })
	writeJSON(w, http.StatusOK, map[string]any{"workers": out})
}
