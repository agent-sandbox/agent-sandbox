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
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/agent-sandbox/agent-sandbox/pkg/auth"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandbox"
	"k8s.io/klog/v2"
)

const (
	defaultEventsLimit = 10
	maxEventsLimit     = 100
)

// ListSandboxesEvents serves E2B GET /events/sandboxes: lifecycle events of all the caller's sandboxes.
func (a *Handler) ListSandboxesEvents(w http.ResponseWriter, r *http.Request) {
	a.listLifecycleEvents(w, r, "")
}

// ListSandboxEvents serves E2B GET /events/sandboxes/{sandboxID}. The sandbox may already be
// killed: its events are looked up by id (still scoped to the caller), not via the sandbox.
func (a *Handler) ListSandboxEvents(w http.ResponseWriter, r *http.Request) {
	sandboxID := r.PathValue("sandboxID")
	if sandboxID == "" {
		sendAPIError(w, http.StatusBadRequest, "sandboxID is required")
		return
	}
	a.listLifecycleEvents(w, r, sandboxID)
}

func (a *Handler) listLifecycleEvents(w http.ResponseWriter, r *http.Request, sandboxID string) {
	user := auth.GetUserTokenFromContext(r.Context())
	if user == "" {
		sendAPIError(w, http.StatusBadRequest, "User not found, api key may be invalid")
		return
	}
	q, perr := parseEventsQuery(r)
	if perr != "" {
		sendAPIError(w, http.StatusBadRequest, perr)
		return
	}
	q.Caller = user
	q.SandboxID = sandboxID

	events, err := a.controller.ListLifecycleEvents(q)
	if err != nil {
		klog.Errorf("Failed to list lifecycle events, sandbox %q: %v", sandboxID, err)
		sendAPIError(w, http.StatusInternalServerError, fmt.Sprintf("failed to list events: %v", err))
		return
	}
	sendAPIOK(w, http.StatusOK, events)
}

// parseEventsQuery reads offset, limit, orderAsc and types (repeatable); perr is a client error message.
func parseEventsQuery(r *http.Request) (q sandbox.LifecycleQuery, perr string) {
	v := r.URL.Query()
	q.Limit = defaultEventsLimit
	if s := v.Get("offset"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return q, "invalid offset, must be a non-negative integer"
		}
		q.Offset = n
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxEventsLimit {
			return q, fmt.Sprintf("invalid limit, must be between 1 and %d", maxEventsLimit)
		}
		q.Limit = n
	}
	if s := v.Get("orderAsc"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return q, "invalid orderAsc, must be true or false"
		}
		q.OrderAsc = b
	}
	for _, t := range v["types"] {
		if !slices.Contains(sandbox.LifecycleEventTypes, t) {
			return q, fmt.Sprintf("invalid type %q", t)
		}
		q.Types = append(q.Types, t)
	}
	return q, ""
}
