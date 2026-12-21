package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/agent-sandbox/agent-sandbox/pkg/e2b"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// sandboxEvents serves GET /events/sandboxes and /events/sandboxes/{id}
// (E2B lifecycle events API): the caller's sandbox events, from the
// Kubernetes Events ApiServer wrote (docs/11-sandbox-lifecycle.md §5), kept as long as the cluster's
// event TTL. Query: offset (default 0), limit (1–100, default 10),
// orderAsc (default false: newest first), types (repeatable).
func (s *Server) sandboxEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, err1 := intParam(q.Get("offset"), 0)
	limit, err2 := intParam(q.Get("limit"), 10)
	if err1 != nil || err2 != nil || offset < 0 || limit < 1 || limit > 100 {
		writeE2BError(w, http.StatusBadRequest, "offset must be >= 0 and limit 1-100")
		return
	}
	asc := q.Get("orderAsc") == "true"
	types := map[string]bool{}
	for _, v := range q["types"] {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types[t] = true
			}
		}
	}
	owner := principalFrom(r.Context()).Owner
	sel := workerapi.LabelOwner + "=" + workerapi.OwnerLabel(owner)
	id := r.PathValue("id")
	if id != "" {
		sel += "," + workerapi.LabelSandbox + "=" + id
	}
	c, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	// ResourceVersion "0": served from the API server's cache, not etcd.
	list, err := s.kube.CoreV1().Events(s.conf().Namespace).List(c, metav1.ListOptions{LabelSelector: sel, ResourceVersion: "0"})
	if err != nil {
		writeE2BError(w, http.StatusBadGateway, "read events: "+err.Error())
		return
	}
	out := []e2b.SandboxEvent{}
	for _, ev := range list.Items {
		var le LifecycleEvent
		if json.Unmarshal([]byte(ev.Message), &le) != nil || (len(types) > 0 && !types[le.Type]) {
			continue
		}
		out = append(out, e2b.SandboxEvent{
			Version: le.Version, ID: le.ID, Type: le.Type, EventData: le.EventData,
			SandboxID: le.SandboxID, SandboxExecutionID: le.SandboxID, SandboxTeamID: le.SandboxTeamID,
			SandboxTemplateID: le.SandboxTemplateID, Timestamp: le.Timestamp,
		})
	}
	if id != "" && len(out) == 0 {
		if rec, code := s.lookup(r.Context(), owner, id); code != 0 || rec == nil {
			writeE2BError(w, http.StatusNotFound, "sandbox "+id+" not found")
			return
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if asc {
			return out[i].Timestamp.Before(out[j].Timestamp)
		}
		return out[i].Timestamp.After(out[j].Timestamp)
	})
	if offset >= len(out) {
		out = out[:0]
	} else {
		out = out[offset:min(len(out), offset+limit)]
	}
	writeJSON(w, http.StatusOK, out)
}

func intParam(v string, def int) (int, error) {
	if v == "" {
		return def, nil
	}
	return strconv.Atoi(v)
}
