package apiserver

import (
	"context"
	"net/http"
	"strings"

	"github.com/agent-sandbox/agent-sandbox/pkg/e2b"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// sandboxMetrics serves GET /sandboxes/{id}/metrics: E2B returns a time
// series; there is no metrics history here, so it is one current sample
// (start/end are accepted and ignored).
func (s *Server) sandboxMetrics(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return
	}
	m, code, msg := s.metricsOf(r.Context(), rec)
	if code != 0 {
		writeE2BError(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, []e2b.SandboxMetric{m})
}

// sandboxesMetrics serves GET /sandboxes/metrics?sandbox_ids=a,b (at most
// 100): a current sample of each of the caller's sandboxes; unknown or
// unreachable ones are left out.
func (s *Server) sandboxesMetrics(w http.ResponseWriter, r *http.Request) {
	var ids []string
	for _, v := range r.URL.Query()["sandbox_ids"] {
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 || len(ids) > 100 {
		writeE2BError(w, http.StatusBadRequest, "sandbox_ids: 1-100 sandbox IDs")
		return
	}
	owner := principalFrom(r.Context()).Owner
	out := e2b.SandboxesWithMetrics{Sandboxes: map[string]e2b.SandboxMetric{}}
	type res struct {
		id string
		m  e2b.SandboxMetric
		ok bool
	}
	ch := make(chan res, len(ids))
	for _, id := range ids {
		go func() {
			rec, ok := s.records.Cached(id)
			if !ok || rec.Owner != owner {
				ch <- res{}
				return
			}
			m, code, _ := s.metricsOf(r.Context(), rec)
			ch <- res{id: id, m: m, ok: code == 0}
		}()
	}
	for range ids {
		if x := <-ch; x.ok {
			out.Sandboxes[x.id] = x.m
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) metricsOf(ctx context.Context, rec *SandboxRecord) (e2b.SandboxMetric, int, string) {
	worker, ok := s.reg.Get(rec.Worker)
	if !ok {
		s.life.lostOnAccess(rec.SandboxID, LostWorkerNotFound, "")
		return e2b.SandboxMetric{}, http.StatusNotFound, "sandbox " + rec.SandboxID + " not found"
	}
	if !worker.Routable() {
		return e2b.SandboxMetric{}, http.StatusBadGateway, "worker of sandbox " + rec.SandboxID + " unreachable"
	}
	c, cancel := context.WithTimeout(ctx, s.conf().WorkerTimeout.Duration)
	defer cancel()
	m, err := s.client.Metrics(c, worker.Endpoint(), rec.SandboxID)
	if err != nil {
		if workerapi.IsReason(err, workerapi.ReasonNotFound) {
			exit := workerapi.ExitOf(err)
			s.life.lostOnAccess(rec.SandboxID, LostNotFound, exit)
			return e2b.SandboxMetric{}, http.StatusNotFound, goneMessage(rec.SandboxID, exit)
		}
		return e2b.SandboxMetric{}, http.StatusBadGateway, "sandbox metrics: " + err.Error()
	}
	return e2b.SandboxMetric{
		Timestamp: m.Timestamp, TimestampUnix: m.Timestamp.Unix(), CPUCount: m.CPUCount, CPUUsedPct: m.CPUUsedPct,
		MemUsed: m.MemUsed, MemTotal: m.MemTotal, MemCache: m.MemCache, DiskUsed: m.DiskUsed, DiskTotal: m.DiskTotal,
	}, 0, ""
}
