package apiserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"

	"github.com/agent-sandbox/agent-sandbox/pkg/kuberetry"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerscaler"
)

// Event types: E2B's sandbox lifecycle events, and the same shape for
// Workers (written by WorkerScaler: worker.lifecycle.created/deleted/
// restarted, worker.anomaly).
const (
	EventSandboxCreated   = "sandbox.lifecycle.created"
	EventSandboxUpdated   = "sandbox.lifecycle.updated"
	EventSandboxKilled    = "sandbox.lifecycle.killed"
	eventWorkerCreated    = "worker.lifecycle.created"
	eventComponent        = "agent-sandbox-apiserver"
	lifecycleEventVersion = "v1"
)

// Kill reasons (eventData.kill_reason): E2B's request/timeout, plus ours.
const (
	KillRequest     = "request"
	KillTimeout     = "timeout"
	KillIdleTimeout = "idle_timeout"
	KillLost        = "lost" // found missing; detail: not_found, sandbox_exited, worker_not_found
	// KillWorkerDeleted: its Worker Pod is being deleted (WorkerScaler,
	// workerscaler.ReasonWorkerDeleted).
	KillWorkerDeleted = workerscaler.ReasonWorkerDeleted
)

// LifecycleEvent is the message of a Kubernetes Event, shaped like an E2B
// lifecycle event (docs.e2b.dev/sandbox/lifecycle-events-api; docs/11-sandbox-lifecycle.md §5).
type LifecycleEvent struct {
	Version           string         `json:"version"`
	ID                string         `json:"id"`
	Type              string         `json:"type"`
	Timestamp         time.Time      `json:"timestamp"`
	SandboxID         string         `json:"sandboxId,omitempty"`
	SandboxTemplateID string         `json:"sandboxTemplateId,omitempty"`
	SandboxTeamID     string         `json:"sandboxTeamId,omitempty"`
	EventData         map[string]any `json:"eventData,omitempty"`
}

// EventSource is who or what caused an event (eventData.source).
type EventSource struct {
	ClientIP  string `json:"client_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// Events writes Kubernetes Events (core/v1); Kubernetes keeps them for its
// event TTL. Writes are asynchronous and best effort: a failed write is logged.
type Events struct {
	client    kubernetes.Interface
	namespace string
}

func NewEvents(client kubernetes.Interface, namespace string) *Events {
	return &Events{client: client, namespace: namespace}
}

// Sandbox records an event about a sandbox (involved object: its record Lease).
func (e *Events) Sandbox(typ string, r *SandboxRecord, data map[string]any) {
	ev := LifecycleEvent{
		SandboxID: r.SandboxID, SandboxTemplateID: r.Template, SandboxTeamID: "default", EventData: data,
	}
	labels := map[string]string{workerapi.LabelSandbox: r.SandboxID, workerapi.LabelWorker: r.Worker,
		workerapi.LabelKey: r.KeyName, workerapi.LabelOwner: workerapi.OwnerLabel(r.Owner)}
	ref := corev1.ObjectReference{APIVersion: "coordination.k8s.io/v1", Kind: "Lease", Namespace: e.namespace, Name: r.SandboxID}
	e.emit(typ, "", ev, ref, labels, typ == EventSandboxKilled && data["kill_reason"] == KillLost)
}

// Worker records an event about a Worker (involved object: its Pod). A
// non-empty key names the Event <worker>.<key>: it is written once however
// many replicas record it (WorkerScaler's anomalies).
func (e *Events) Worker(typ, worker, key string, data map[string]any) {
	labels := map[string]string{workerapi.LabelWorker: worker}
	ref := corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: e.namespace, Name: worker}
	// Normal: a Worker created, a scaling action that went through; the rest
	// (anomalies, not-Ready, failed actions) are warnings.
	_, failed := data["error"]
	normal := typ == eventWorkerCreated || strings.HasPrefix(typ, workerscaler.EventScalerPrefix)
	e.emit(typ, key, LifecycleEvent{EventData: data}, ref, labels, !normal || failed)
}

func (e *Events) emit(typ, key string, ev LifecycleEvent, ref corev1.ObjectReference, labels map[string]string, warning bool) {
	now := time.Now().UTC()
	ev.Version, ev.ID, ev.Type, ev.Timestamp = lifecycleEventVersion, string(uuid.NewUUID()), typ, now
	name := ref.Name + "." + strings.ReplaceAll(ev.ID, "-", "")[:16]
	if key != "" {
		name = ref.Name + "." + key
		ev.ID = name
	}
	msg, err := json.Marshal(ev)
	if err != nil {
		return
	}
	labels[workerapi.LabelEventType] = strings.ReplaceAll(typ, ".lifecycle.", "-") // label values: no "." needed
	kind := corev1.EventTypeNormal
	if warning {
		kind = corev1.EventTypeWarning
	}
	k8sEv := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: e.namespace, Labels: labels},
		InvolvedObject: ref,
		Reason:         typ,
		Message:        string(msg),
		Type:           kind,
		Source:         corev1.EventSource{Component: eventComponent},
		FirstTimestamp: metav1.NewTime(now),
		LastTimestamp:  metav1.NewTime(now),
		Count:          1,
		// Legacy-style Event (no EventTime/ReportingController): its message
		// is not held to the 1KB note limit of new-style events.
	}
	safe.Go("event "+typ, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := kuberetry.Do(ctx, func(ctx context.Context, _ int) error {
			_, err := e.client.CoreV1().Events(e.namespace).Create(ctx, k8sEv, metav1.CreateOptions{})
			return err
		})
		switch {
		case err == nil:
			slog.Info("event", "type", typ, "object", ref.Name, "eventData", ev.EventData)
		case apierrors.IsAlreadyExists(err):
			// A keyed event another replica (or an earlier pull) wrote.
		default:
			slog.Warn("write event failed", "type", typ, "object", ref.Name, "eventData", ev.EventData, "err", err)
		}
	})
}
