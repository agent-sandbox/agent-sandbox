/*
 * Copyright 2025 The https://github.com/agent-sandbox/agent-sandbox Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package e2b

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/api/e2b/api"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandbox"
	v1core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

const (
	defaultLogsLimit = 1000
	maxLogsLimit     = 5000
	// maxLogsBytes bounds what is read from the kubelet when start is given (no tail limit applies then).
	maxLogsBytes int64 = 10 << 20
)

// GetSandboxLogs serves E2B GET /sandboxes/{sandboxID}/logs from the sandbox container's logs.
//   - start (ms): the first limit lines logged at or after start, oldest first (what pollers such as
//     the e2b CLI use to follow logs);
//   - no start: the last limit lines.
//
// A sandbox without a pod (e.g. paused) has no logs to read and returns empty logs.
func (a *Handler) GetSandboxLogs(w http.ResponseWriter, r *http.Request) {
	sandboxID := r.PathValue("sandboxID")
	if sandboxID == "" {
		sendAPIError(w, http.StatusBadRequest, "sandboxID is required")
		return
	}

	start, limit, perr := parseLogsParams(r)
	if perr != "" {
		sendAPIError(w, http.StatusBadRequest, perr)
		return
	}

	sb := a.getOwnedSandbox(w, r, sandboxID)
	if sb == nil {
		return
	}

	opts := v1core.PodLogOptions{Timestamps: true}
	if start != nil {
		// SinceTime has second precision; lines before start are dropped below
		since := metav1.NewTime(start.Truncate(time.Second))
		opts.SinceTime = &since
		maxBytes := maxLogsBytes
		opts.LimitBytes = &maxBytes
	} else {
		tail := int64(limit)
		opts.TailLines = &tail
	}

	_, raw, err := a.controller.ReadSandboxLogs(sb.Name, opts)
	if errors.Is(err, sandbox.ErrSandboxNoPods) {
		raw, err = nil, nil
	}
	if err != nil {
		klog.Errorf("Failed to read logs of sandbox %s: %v", sb.Name, err)
		sendAPIError(w, http.StatusInternalServerError, fmt.Sprintf("failed to read logs of sandbox %s: %v", sandboxID, err))
		return
	}

	sendAPIOK(w, http.StatusOK, toE2BLogs(string(raw), start, limit))
}

// parseLogsParams reads the start (ms since epoch) and limit query params; perr is a client error message.
func parseLogsParams(r *http.Request) (start *time.Time, limit int, perr string) {
	q := r.URL.Query()
	limit = defaultLogsLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, 0, "invalid limit, must be a positive integer"
		}
		limit = min(n, maxLogsLimit)
	}
	if v := q.Get("start"); v != "" {
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms < 0 {
			return nil, 0, "invalid start, must be a timestamp in milliseconds"
		}
		t := time.UnixMilli(ms).UTC()
		start = &t
	}
	return start, limit, ""
}

// toE2BLogs converts kubelet logs with timestamps ("<RFC3339Nano> <line>" per line) into E2B
// SandboxLogs, keeping lines at or after start (when set), at most limit of them.
func toE2BLogs(raw string, start *time.Time, limit int) *api.SandboxLogs {
	out := &api.SandboxLogs{Logs: []api.SandboxLog{}, LogEntries: []api.SandboxLogEntry{}}
	for _, line := range strings.Split(raw, "\n") {
		if len(out.Logs) >= limit {
			break
		}
		if line == "" {
			continue
		}
		ts, msg, ok := strings.Cut(line, " ")
		t, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			// not a timestamped line, e.g. one cut by LimitBytes; keep it unless filtering by time
			if start != nil {
				continue
			}
			t, msg = time.Time{}, line
		}
		if start != nil && t.Before(*start) {
			continue
		}
		out.Logs = append(out.Logs, api.SandboxLog{Timestamp: t, Line: msg})
		// container logs carry no level; E2B levels are debug/info/warn/error
		out.LogEntries = append(out.LogEntries, api.SandboxLogEntry{
			Timestamp: t, Level: "info", Message: msg, Fields: map[string]string{},
		})
	}
	return out
}
