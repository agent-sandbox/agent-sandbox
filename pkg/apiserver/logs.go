package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// logsFetchBytes: how much of the end of the output is read from the
// Workerlet per request; limit then picks the last lines of it.
const logsFetchBytes = 4 << 20

// SandboxLogs is GET /sandboxes/{id}/logs, shaped like E2B's (v1) with
// our Truncated added; SandboxLogsV2 is GET /v2/sandboxes/{id}/logs.
//
// The sandbox writes its output straight to a file (docs/03-workerlet.md §9). envd's own
// lines are JSON (level, timestamp, message, logger, ...): they are parsed
// into level, timestamp, message and fields, like E2B's sandbox logs (which
// are envd's logs). Other lines (entrypoint, services) have no time of their
// own: timestamp is when the file was last written, level "info". Older
// output than returned was left out when Truncated (limit, or rotated away).
type SandboxLogs struct {
	Logs       []SandboxLogLine  `json:"logs"`
	LogEntries []SandboxLogEntry `json:"logEntries"`
	Truncated  bool              `json:"truncated"`
}

type SandboxLogLine struct {
	Timestamp time.Time `json:"timestamp"`
	Line      string    `json:"line"`
}

type SandboxLogEntry struct {
	Timestamp time.Time         `json:"timestamp"`
	Level     string            `json:"level"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields"`
}

type SandboxLogsV2 struct {
	Logs      []SandboxLogEntry `json:"logs"`
	Truncated bool              `json:"truncated"`
}

// sandboxLogs serves the output of the sandbox's main process (entrypoint,
// envd and what it starts), not of commands run through the SDK (those go to
// the client). ?limit=N lines (default 1000, at most 10000); ?format=text
// returns plain text.
func (s *Server) sandboxLogs(w http.ResponseWriter, r *http.Request) {
	limit := 1000
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeE2BError(w, http.StatusBadRequest, "invalid limit "+v)
			return
		}
		limit = min(n, 10000)
	}
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return
	}
	worker, ok := s.reg.Get(rec.Worker)
	if !ok {
		s.life.lostOnAccess(id, LostWorkerNotFound, "")
		writeE2BError(w, http.StatusNotFound, "sandbox "+id+" not found")
		return
	}
	c, cancel := context.WithTimeout(r.Context(), s.conf().WorkerTimeout.Duration)
	defer cancel()
	data, truncated, modTime, err := s.client.Logs(c, worker.Endpoint(), id, logsFetchBytes)
	if err != nil {
		if workerapi.IsReason(err, workerapi.ReasonNotFound) {
			exit := workerapi.ExitOf(err)
			s.life.lostOnAccess(id, LostNotFound, exit)
			writeE2BError(w, http.StatusNotFound, goneMessage(id, exit))
			return
		}
		writeE2BError(w, http.StatusBadGateway, "sandbox logs: "+err.Error())
		return
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	if len(data) == 0 {
		lines = nil
	}
	if len(lines) > limit {
		lines, truncated = lines[len(lines)-limit:], true
	}
	if r.URL.Query().Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set(workerapi.HeaderLogTruncated, strconv.FormatBool(truncated))
		for _, l := range lines {
			_, _ = w.Write(append(l, '\n'))
		}
		return
	}
	ts := time.Now().UTC()
	if !modTime.IsZero() {
		ts = modTime.UTC()
	}
	entries := make([]SandboxLogEntry, 0, len(lines))
	for _, l := range lines {
		entries = append(entries, parseLogLine(l, ts))
	}
	if strings.HasPrefix(r.URL.Path, e2bBase+"/v2/") {
		writeJSON(w, http.StatusOK, SandboxLogsV2{Logs: entries, Truncated: truncated})
		return
	}
	out := SandboxLogs{Logs: make([]SandboxLogLine, 0, len(lines)), LogEntries: entries, Truncated: truncated}
	for i, l := range lines {
		out.Logs = append(out.Logs, SandboxLogLine{Timestamp: entries[i].Timestamp, Line: string(l)})
	}
	writeJSON(w, http.StatusOK, out)
}

// parseLogLine turns one output line into a log entry: a JSON object (envd)
// gives level, timestamp, message and the rest as fields; anything else is
// an "info" message at the fallback time.
func parseLogLine(line []byte, fallback time.Time) SandboxLogEntry {
	e := SandboxLogEntry{Timestamp: fallback, Level: "info", Message: string(line), Fields: map[string]string{}}
	if len(line) == 0 || line[0] != '{' {
		return e
	}
	var m map[string]any
	if json.Unmarshal(line, &m) != nil {
		return e
	}
	for k, v := range m {
		str, isStr := v.(string)
		switch {
		case (k == "message" || k == "msg") && isStr:
			e.Message = str
		case k == "level" && isStr:
			e.Level = strings.ToLower(str)
		case (k == "timestamp" || k == "time") && isStr:
			if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
				e.Timestamp = t.UTC()
			}
		case isStr:
			e.Fields[k] = str
		default:
			b, _ := json.Marshal(v)
			e.Fields[k] = string(b)
		}
	}
	return e
}
