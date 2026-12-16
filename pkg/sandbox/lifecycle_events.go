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

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/activator"
	"github.com/agent-sandbox/agent-sandbox/pkg/auth"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/telemetry"
	corev1 "k8s.io/api/core/v1"
	v1meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// E2B lifecycle event types (https://e2b.dev/docs/sandbox/lifecycle-events-api).
const (
	LifecycleCreated      = "sandbox.lifecycle.created"
	LifecycleKilled       = "sandbox.lifecycle.killed"
	LifecycleUpdated      = "sandbox.lifecycle.updated"
	LifecyclePaused       = "sandbox.lifecycle.paused"
	LifecycleResumed      = "sandbox.lifecycle.resumed"
	LifecycleCheckpointed = "sandbox.lifecycle.checkpointed"
)

// LifecycleEventTypes lists the supported types, for validating a types filter.
var LifecycleEventTypes = []string{
	LifecycleCreated, LifecycleKilled, LifecycleUpdated, LifecyclePaused, LifecycleResumed, LifecycleCheckpointed,
}

// Lifecycle events are K8s Events on the sandbox ReplicaSet (the same ones the events page shows),
// with their structured data in these Event annotations. Kept in the API server, every controller
// replica reads the same events; they last as long as the cluster's event TTL (kube-apiserver
// --event-ttl, 1h by default), and still exist after the sandbox is deleted.
const (
	annotationLifecycleType = "agent-sandbox.github.io/lifecycle-event"
	annotationLifecycleID   = "agent-sandbox.github.io/sandbox-id"
	annotationLifecycleUser = "agent-sandbox.github.io/sandbox-user"
	annotationLifecycleTpl  = "agent-sandbox.github.io/sandbox-template"
	annotationLifecycleData = "agent-sandbox.github.io/event-data"
	lifecycleEventVersion   = "v1"
)

// LifecycleEvent is an E2B sandbox lifecycle event, as GET /events/sandboxes returns it.
type LifecycleEvent struct {
	Version            string          `json:"version"`
	ID                 string          `json:"id"`
	Type               string          `json:"type"`
	EventData          json.RawMessage `json:"eventData"`
	SandboxBuildID     string          `json:"sandboxBuildId"`
	SandboxExecutionID string          `json:"sandboxExecutionId"`
	SandboxID          string          `json:"sandboxId"`
	SandboxTeamID      string          `json:"sandboxTeamId"`
	SandboxTemplateID  string          `json:"sandboxTemplateId"`
	Timestamp          time.Time       `json:"timestamp"`
}

// LifecycleQuery selects lifecycle events. Caller is the API key: only its sandboxes' events are
// returned (all for the admin). SandboxID and Types are optional filters.
type LifecycleQuery struct {
	Caller    string
	SandboxID string
	Types     []string
	Offset    int
	Limit     int
	OrderAsc  bool
}

// recordLifecycle records a lifecycle event of sb; data becomes eventData (nil: null).
// Pool sandboxes (not yet handed to a user) have no lifecycle events.
func (s *Controller) recordLifecycle(sb *Sandbox, eventType, reason, message string, data map[string]any) {
	if sb == nil || sb.ID == "" || sb.IsPool {
		return
	}
	anns := map[string]string{
		annotationLifecycleType: eventType,
		annotationLifecycleID:   sb.ID,
		annotationLifecycleUser: sb.User,
		annotationLifecycleTpl:  sb.Template,
	}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			klog.Errorf("Failed to encode %s event data of sandbox %s: %v", eventType, sb.Name, err)
		} else {
			anns[annotationLifecycleData] = string(raw)
		}
	}
	activator.RecordAnnotatedEvent(s.recorder, anns, corev1.EventTypeNormal, sb.Name, reason, message)
}

// executionData describes the sandbox's current run (since create or the last resume), like
// E2B's execution object. vCPU and memory are not reported.
func executionData(sb *Sandbox, end time.Time) map[string]any {
	started := sb.CreatedAt
	if sb.ReplicaSet != nil {
		if t, err := time.Parse(time.RFC3339, sb.ReplicaSet.Annotations[AnnotationResumedAt]); err == nil && t.After(started) {
			started = t
		}
	}
	if started.IsZero() {
		return nil
	}
	return map[string]any{
		"started_at":     started.UTC().Format(time.RFC3339),
		"execution_time": end.Sub(started).Milliseconds(),
	}
}

// killReason maps a delete reason to an E2B kill_reason.
func killReason(reason string) string {
	switch reason {
	case telemetry.ReasonTimeout, telemetry.ReasonIdleTimeout:
		return "timeout"
	case telemetry.ReasonAPIRequest, telemetry.ReasonMCP, telemetry.ReasonE2BSDK:
		return "request"
	case telemetry.ReasonAdmin, telemetry.ReasonTemplateCleanup:
		return "admin"
	case telemetry.ReasonPauseFailedFallback:
		// the sandbox could not be paused, so it was killed
		return "seal_failed"
	default:
		return "unknown"
	}
}

func (s *Controller) lifecycleCreated(sb *Sandbox) {
	s.recordLifecycle(sb, LifecycleCreated, "SandboxCreated",
		fmt.Sprintf("Sandbox created, name %s", sb.Name), nil)
}

func (s *Controller) lifecycleKilled(sb *Sandbox, reason string) {
	data := map[string]any{"kill_reason": killReason(reason)}
	if exec := executionData(sb, time.Now()); exec != nil {
		data["execution"] = exec
	}
	if md := userMetadata(sb.Metadata); len(md) > 0 {
		data["sandbox_metadata"] = md
	}
	s.recordLifecycle(sb, LifecycleKilled, "SandboxKilled",
		fmt.Sprintf("Sandbox killed, name %s, reason %s", sb.Name, reason), data)
}

// userMetadata is metadata without the runtime keys RefreshRuntimeMetadata adds (the process
// snapshot holds process env); E2B's sandbox_metadata is the user's own metadata.
func userMetadata(md map[string]string) map[string]string {
	out := maps.Clone(md)
	for _, k := range []string{MetadataSnapshot, MetadataResumeStatus, MetadataResumedAt, MetadataResumeReason} {
		delete(out, k)
	}
	return out
}

func (s *Controller) lifecycleUpdated(sb *Sandbox) {
	var data map[string]any
	if deadline, ok := sb.TimeoutDeadline(); ok {
		data = map[string]any{"set_timeout": deadline.UTC().Format(time.RFC3339)}
	}
	s.recordLifecycle(sb, LifecycleUpdated, "SandboxUpdated",
		fmt.Sprintf("Sandbox timeout set to %ds, name %s", sb.Timeout, sb.Name), data)
}

func (s *Controller) lifecyclePaused(sb *Sandbox, reason string) {
	// Pausing scales the pod to zero: no memory is kept, resume boots again
	// (and restores the process snapshot, if the user took one).
	data := map[string]any{"pause_mode": "filesystem"}
	if exec := executionData(sb, time.Now()); exec != nil {
		data["execution"] = exec
	}
	s.recordLifecycle(sb, LifecyclePaused, "SandboxPaused",
		fmt.Sprintf("Sandbox paused, name %s, reason %s", sb.Name, reason), data)
}

func (s *Controller) lifecycleResumed(sb *Sandbox, reason string, snapshotRestored bool) {
	mode := "reboot"
	if snapshotRestored {
		mode = "restore"
	}
	s.recordLifecycle(sb, LifecycleResumed, "SandboxResume",
		fmt.Sprintf("Sandbox resume, name %s, reason %s", sb.Name, reason), map[string]any{"resume_mode": mode})
}

func (s *Controller) lifecycleCheckpointed(sb *Sandbox, message string) {
	s.recordLifecycle(sb, LifecycleCheckpointed, "SandboxSnapshotCreated", message, nil)
}

// ListLifecycleEvents returns the lifecycle events q selects, ordered by time (newest first
// unless q.OrderAsc), paged by q.Offset and q.Limit.
func (s *Controller) ListLifecycleEvents(q LifecycleQuery) ([]LifecycleEvent, error) {
	items, err := s.kclient.CoreV1().Events(config.Cfg.SandboxNamespace).List(context.TODO(), v1meta.ListOptions{
		FieldSelector: "involvedObject.kind=ReplicaSet",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list events: %w", err)
	}

	isAdmin := auth.IsAdmin(q.Caller)
	caller := auth.TrimUserName(q.Caller)
	selected := make([]*corev1.Event, 0)
	for i := range items.Items {
		e := &items.Items[i]
		anns := e.Annotations
		t := anns[annotationLifecycleType]
		if t == "" {
			continue
		}
		if !isAdmin && auth.TrimUserName(anns[annotationLifecycleUser]) != caller {
			continue
		}
		if q.SandboxID != "" && anns[annotationLifecycleID] != q.SandboxID {
			continue
		}
		if len(q.Types) > 0 && !slices.Contains(q.Types, t) {
			continue
		}
		selected = append(selected, e)
	}

	sort.SliceStable(selected, func(i, j int) bool {
		li, lj := lifecycleEventTime(selected[i]), lifecycleEventTime(selected[j])
		if li.Equal(lj) {
			// event names end with the hex creation nanos, ordering same-second events of a sandbox
			li, lj = selected[i].CreationTimestamp.Time, selected[j].CreationTimestamp.Time
			if li.Equal(lj) {
				return (selected[i].Name < selected[j].Name) == q.OrderAsc
			}
		}
		return li.Before(lj) == q.OrderAsc
	})

	out := make([]LifecycleEvent, 0, q.Limit)
	for i := q.Offset; i < len(selected) && len(out) < q.Limit; i++ {
		out = append(out, toLifecycleEvent(selected[i]))
	}
	return out, nil
}

func toLifecycleEvent(e *corev1.Event) LifecycleEvent {
	anns := e.Annotations
	data := json.RawMessage("null")
	if raw := anns[annotationLifecycleData]; raw != "" && json.Valid([]byte(raw)) {
		data = json.RawMessage(raw)
	}
	return LifecycleEvent{
		Version:           lifecycleEventVersion,
		ID:                string(e.UID),
		Type:              anns[annotationLifecycleType],
		EventData:         data,
		SandboxID:         anns[annotationLifecycleID],
		SandboxTeamID:     teamID(anns[annotationLifecycleUser]),
		SandboxTemplateID: anns[annotationLifecycleTpl],
		Timestamp:         lifecycleEventTime(e).UTC(),
	}
}

// lifecycleEventTime is when the event happened: FirstTimestamp, which (unlike LastTimestamp)
// does not move if the recorder folds a repeat into the event.
func lifecycleEventTime(e *corev1.Event) time.Time {
	if !e.FirstTimestamp.IsZero() {
		return e.FirstTimestamp.Time
	}
	return sandboxEventSortTime(*e)
}

// teamID is a stable, non-reversible id of the owner's API key: the key itself is never returned.
func teamID(user string) string {
	if user == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(auth.TrimUserName(user)))
	return hex.EncodeToString(sum[:16])
}
