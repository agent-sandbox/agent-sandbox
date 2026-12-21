package apiserver

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// Admin sandboxes API (docs/05-api.md §5.2): every sandbox of every API key,
// authenticated with the internal token like the other /admin/v1 APIs.
const (
	adminBase            = "/admin/v1"
	adminDefaultPageSize = 30
	adminMaxPageSize     = 100
)

// KillAdmin: the sandbox was deleted through the admin API.
const KillAdmin = "admin"

// AdminSandbox is a sandbox as an administrator sees it. The owner hash and
// the envd access token are not included.
type AdminSandbox struct {
	SandboxID          string                     `json:"sandboxID"`
	KeyName            string                     `json:"keyName"`
	Template           string                     `json:"template"`
	Image              string                     `json:"image"`
	Worker             string                     `json:"worker"`
	Resources          workerapi.SandboxResources `json:"resources"`
	State              workerapi.SandboxState     `json:"state"`
	StartedAt          time.Time                  `json:"startedAt"`
	EndAt              *time.Time                 `json:"endAt,omitempty"` // nil: permanent
	LastActiveAt       time.Time                  `json:"lastActiveAt"`
	IdleTimeoutSeconds int64                      `json:"idleTimeoutSeconds,omitempty"`
	Metadata           map[string]string          `json:"metadata,omitempty"`
}

// AdminSandboxList is one page of the list.
type AdminSandboxList struct {
	Items    []AdminSandbox `json:"items"`
	Total    int            `json:"total"` // matching the filters, all pages
	Page     int            `json:"page"`
	PageSize int            `json:"pageSize"`
}

func (s *Server) registerAdminAPI(mux *http.ServeMux) {
	auth := s.requireInternalToken
	mux.HandleFunc("GET "+adminBase+"/sandboxes", auth(s.adminListSandboxes))
	mux.HandleFunc("GET "+adminBase+"/sandboxes/{id}", auth(s.adminGetSandbox))
	mux.HandleFunc("DELETE "+adminBase+"/sandboxes/{id}", auth(s.adminDeleteSandbox))
	mux.HandleFunc("GET "+adminBase+"/workers/metrics", auth(s.adminWorkerMetrics))
}

func toAdmin(rec *SandboxRecord) AdminSandbox {
	a := AdminSandbox{
		SandboxID: rec.SandboxID, KeyName: rec.KeyName, Template: rec.Template, Image: rec.Image,
		Worker: rec.Worker, Resources: rec.SandboxResources, State: rec.State, StartedAt: rec.StartedAt,
		LastActiveAt: rec.LastActiveAt, IdleTimeoutSeconds: rec.IdleTimeoutSeconds, Metadata: rec.Metadata,
	}
	if !rec.EndAt.IsZero() {
		t := rec.EndAt
		a.EndAt = &t
	}
	return a
}

// boundedInt reads a positive integer query parameter (def when absent).
func boundedInt(q url.Values, name string, def, max int) (int, bool) {
	v := q.Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= max
}

func (s *Server) adminListSandboxes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageSize, ok := boundedInt(q, "pageSize", adminDefaultPageSize, adminMaxPageSize)
	if !ok {
		writeE2BError(w, http.StatusBadRequest, "pageSize must be 1.."+strconv.Itoa(adminMaxPageSize))
		return
	}
	page, ok := boundedInt(q, "page", 1, 1<<30)
	if !ok {
		writeE2BError(w, http.StatusBadRequest, "page must be a positive integer")
		return
	}
	md, err := url.ParseQuery(q.Get("metadata"))
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, "invalid metadata filter")
		return
	}
	states := map[string]bool{}
	for _, v := range q["state"] {
		for _, st := range strings.Split(v, ",") {
			states[strings.TrimSpace(st)] = true
		}
	}
	match := func(rec *SandboxRecord) bool {
		return (q.Get("worker") == "" || rec.Worker == q.Get("worker")) &&
			(q.Get("keyName") == "" || rec.KeyName == q.Get("keyName")) &&
			(q.Get("template") == "" || rec.Template == q.Get("template")) &&
			(len(states) == 0 || states[string(rec.State)]) &&
			matchMetadata(rec.Metadata, md)
	}
	recs := s.records.List(match)
	sort.Slice(recs, func(i, j int) bool {
		if !recs[i].StartedAt.Equal(recs[j].StartedAt) {
			return recs[i].StartedAt.Before(recs[j].StartedAt)
		}
		return recs[i].SandboxID < recs[j].SandboxID
	})
	out := AdminSandboxList{Items: []AdminSandbox{}, Total: len(recs), Page: page, PageSize: pageSize}
	if start := (page - 1) * pageSize; start < len(recs) {
		end := min(start+pageSize, len(recs))
		for _, rec := range recs[start:end] {
			out.Items = append(out.Items, toAdmin(rec))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// adminLookup reads a record (not the cache) and answers 404/502 itself.
func (s *Server) adminLookup(w http.ResponseWriter, r *http.Request) *SandboxRecord {
	id := r.PathValue("id")
	rec, err := s.records.Get(r.Context(), id)
	if err != nil {
		writeE2BError(w, http.StatusBadGateway, "get sandbox: "+err.Error())
		return nil
	}
	if rec == nil {
		writeE2BError(w, http.StatusNotFound, "sandbox "+id+" not found")
	}
	return rec
}

func (s *Server) adminGetSandbox(w http.ResponseWriter, r *http.Request) {
	if rec := s.adminLookup(w, r); rec != nil {
		writeJSON(w, http.StatusOK, toAdmin(rec))
	}
}

func (s *Server) adminDeleteSandbox(w http.ResponseWriter, r *http.Request) {
	rec := s.adminLookup(w, r)
	if rec == nil {
		return
	}
	if err := s.life.kill(r.Context(), rec, KillAdmin, sourceOf(w, r)); err != nil {
		writeE2BError(w, http.StatusBadGateway, "delete sandbox: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
