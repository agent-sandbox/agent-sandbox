package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	coordclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	coordlisters "k8s.io/client-go/listers/coordination/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/agent-sandbox/agent-sandbox/pkg/kuberetry"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// SandboxRecord is ApiServer's record of one sandbox, kept in a Lease named
// by the sandbox ID (docs/11-sandbox-lifecycle.md §2). ApiServer owns it: it is
// written on create, patched by set_timeout and activity, deleted on delete.
type SandboxRecord struct {
	SandboxID string `json:"sandboxID"`
	Owner     string `json:"owner"`   // sha256 hex of the API key
	KeyName   string `json:"keyName"` // the key's name (sandbox ID prefix)
	Template  string `json:"template"`
	Image     string `json:"image"`
	Worker    string `json:"worker"`
	workerapi.SandboxResources
	Metadata           map[string]string      `json:"metadata,omitempty"`
	EnvdAccessToken    string                 `json:"envdAccessToken,omitempty"`
	State              workerapi.SandboxState `json:"state"`
	StartedAt          time.Time              `json:"startedAt"`
	IdleTimeoutSeconds int64                  `json:"idleTimeoutSeconds,omitempty"`

	// Mutable, each in its own annotation (patched alone). EndAt is zero
	// for a permanent sandbox (created with a negative timeout; only its
	// idle timeout applies): the annotation is then empty.
	EndAt        time.Time `json:"-"`
	LastActiveAt time.Time `json:"-"`
}

// maxMetadataBytes bounds a record's metadata (a Lease is at most 1.5MB).
const maxMetadataBytes = 64 << 10

var sandboxSelector = labels.SelectorFromSet(labels.Set{workerapi.LabelRole: workerapi.RoleSandbox})

// RecordStore keeps sandbox records in Leases; every replica caches all of
// them with an informer. Reads by ID go to the API (fresh: another replica
// may have just created or changed the record); list uses the cache. Every
// API call is retried on transient errors (kuberetry): all of them are
// idempotent.
type RecordStore struct {
	client    kubernetes.Interface
	namespace string
	factory   informers.SharedInformerFactory
	informer  cache.SharedIndexInformer
	lister    coordlisters.LeaseLister
}

func NewRecordStore(client kubernetes.Interface, namespace string) *RecordStore {
	f := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = sandboxSelector.String() }))
	l := f.Coordination().V1().Leases()
	return &RecordStore{client: client, namespace: namespace, factory: f, informer: l.Informer(), lister: l.Lister()}
}

func (s *RecordStore) Start(ctx context.Context) error {
	s.factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), s.informer.HasSynced) {
		return fmt.Errorf("sandbox record cache sync failed")
	}
	return nil
}

func (s *RecordStore) leases() coordclient.LeaseInterface {
	return s.client.CoordinationV1().Leases(s.namespace)
}

// Create writes a new record.
func (s *RecordStore) Create(ctx context.Context, r *SandboxRecord) error {
	if b, _ := json.Marshal(r.Metadata); len(b) > maxMetadataBytes {
		return fmt.Errorf("metadata is %d bytes, at most %d", len(b), maxMetadataBytes)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	l := &coordv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: r.SandboxID, Namespace: s.namespace,
		Labels: map[string]string{
			workerapi.LabelRole: workerapi.RoleSandbox, workerapi.LabelWorker: r.Worker, workerapi.LabelKey: r.KeyName,
			workerapi.LabelOwner: workerapi.OwnerLabel(r.Owner),
		},
		Annotations: map[string]string{
			workerapi.AnnotationSandbox:    string(raw),
			workerapi.AnnotationEndAt:      formatTime(r.EndAt),
			workerapi.AnnotationLastActive: r.LastActiveAt.UTC().Format(time.RFC3339Nano),
		},
	}}
	return kuberetry.Do(ctx, func(ctx context.Context, attempt int) error {
		_, err := s.leases().Create(ctx, l, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) && attempt > 1 {
			return nil // an earlier attempt created it; its answer was lost
		}
		return err
	})
}

// Get reads a record from the API (not the cache): per-ID operations see
// changes other replicas made a moment ago. nil, nil when it does not exist.
func (s *RecordStore) Get(ctx context.Context, id string) (*SandboxRecord, error) {
	var l *coordv1.Lease
	err := kuberetry.Do(ctx, func(ctx context.Context, _ int) error {
		var err error
		l, err = s.leases().Get(ctx, id, metav1.GetOptions{})
		return err
	})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseRecord(l)
}

// Cached returns a record from the cache (activity tracking, data plane).
func (s *RecordStore) Cached(id string) (*SandboxRecord, bool) {
	l, err := s.lister.Leases(s.namespace).Get(id)
	if err != nil {
		return nil, false
	}
	r, err := parseRecord(l)
	return r, err == nil
}

// List returns the cached records, filtered by keep (nil: all), by ID.
func (s *RecordStore) List(keep func(*SandboxRecord) bool) []*SandboxRecord {
	ls, err := s.lister.Leases(s.namespace).List(sandboxSelector)
	if err != nil {
		return nil
	}
	out := make([]*SandboxRecord, 0, len(ls))
	for _, l := range ls {
		if r, err := parseRecord(l); err == nil && (keep == nil || keep(r)) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SandboxID < out[j].SandboxID })
	return out
}

// SetEndAt and SetLastActive patch one mutable field each.
func (s *RecordStore) SetEndAt(ctx context.Context, id string, t time.Time) error {
	return s.patchAnnotation(ctx, id, workerapi.AnnotationEndAt, t)
}

func (s *RecordStore) SetLastActive(ctx context.Context, id string, t time.Time) error {
	return s.patchAnnotation(ctx, id, workerapi.AnnotationLastActive, t)
}

func (s *RecordStore) patchAnnotation(ctx context.Context, id, key string, t time.Time) error {
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{key: t.UTC().Format(time.RFC3339Nano)}}})
	return kuberetry.Do(ctx, func(ctx context.Context, _ int) error {
		_, err := s.leases().Patch(ctx, id, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
}

// Delete removes a record; a missing one is not an error.
func (s *RecordStore) Delete(ctx context.Context, id string) error {
	_, err := s.Remove(ctx, id)
	return err
}

// Remove deletes a record and reports whether this call deleted it (false:
// it was already gone, e.g. another replica or an earlier call dropped it),
// so that its killed event is recorded once. NotFound on a retry counts as
// deleted by this call (the first attempt may have succeeded).
func (s *RecordStore) Remove(ctx context.Context, id string) (bool, error) {
	removed := false
	err := kuberetry.Do(ctx, func(ctx context.Context, attempt int) error {
		err := s.leases().Delete(ctx, id, metav1.DeleteOptions{})
		switch {
		case err == nil:
			removed = true
		case apierrors.IsNotFound(err):
			removed = attempt > 1
			return nil
		}
		return err
	})
	return removed, err
}

// formatTime: RFC3339Nano, or "" for the zero time.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseRecord(l *coordv1.Lease) (*SandboxRecord, error) {
	var r SandboxRecord
	if err := json.Unmarshal([]byte(l.Annotations[workerapi.AnnotationSandbox]), &r); err != nil {
		return nil, fmt.Errorf("sandbox record %s: %w", l.Name, err)
	}
	r.EndAt, _ = time.Parse(time.RFC3339Nano, l.Annotations[workerapi.AnnotationEndAt])
	r.LastActiveAt, _ = time.Parse(time.RFC3339Nano, l.Annotations[workerapi.AnnotationLastActive])
	return &r, nil
}
