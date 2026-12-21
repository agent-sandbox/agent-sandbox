package workerscaler

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/kuberetry"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// LeaseWriter copies each WorkerStatus pulled from a Worker into its Lease
// (docs/11-sandbox-lifecycle.md §4). A status older than the one in the Lease
// (WorkerStatus.Newer) is not written, so replicas writing concurrently
// never move it back. A conflict is retried on a fresh read, a transient
// API error after a short backoff (kuberetry); other failures drop the
// write (the next pull corrects it). At most one write per Worker is in
// flight; newer statuses replace queued ones. The Lease is created on first
// write, owned by the Worker Pod (deleted with it).
type LeaseWriter struct {
	client    kubernetes.Interface
	namespace string
	reg       *registry.Registry

	mu    sync.Mutex
	state map[string]*leaseState
}

type leaseState struct {
	running bool
	next    *workerapi.WorkerStatus
	last    *coordv1.Lease // our last successful write, fresher than the informer
}

func NewLeaseWriter(client kubernetes.Interface, namespace string, reg *registry.Registry) *LeaseWriter {
	return &LeaseWriter{client: client, namespace: namespace, reg: reg, state: map[string]*leaseState{}}
}

func (w *LeaseWriter) Publish(worker string, u workerapi.WorkerStatus) {
	w.mu.Lock()
	st := w.state[worker]
	if st == nil {
		st = &leaseState{}
		w.state[worker] = st
	}
	if st.next != nil && st.next.Newer(u) {
		return // a newer one is already queued
	}
	st.next = &u
	if st.running {
		w.mu.Unlock()
		return
	}
	st.running = true
	w.mu.Unlock()
	go w.drain(worker, st)
}

func (w *LeaseWriter) drain(worker string, st *leaseState) {
	for {
		w.mu.Lock()
		u := st.next
		st.next = nil
		if u == nil {
			st.running = false
			w.mu.Unlock()
			return
		}
		base := st.last
		w.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var written *coordv1.Lease
		err := kuberetry.Do(ctx, func(ctx context.Context, attempt int) error {
			var err error
			written, err = w.write(ctx, worker, *u, base)
			if (apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)) && attempt < 3 {
				// Another replica wrote (or created) it: read it fresh and try again
				// (write skips it if that one is already as new).
				if base, err = w.client.CoordinationV1().Leases(w.namespace).Get(ctx, worker, metav1.GetOptions{}); err == nil {
					return apierrors.NewServiceUnavailable("lease conflict, retry") // retried by kuberetry
				}
			}
			return err
		})
		cancel()

		w.mu.Lock()
		st.last = written
		if err != nil {
			st.last = nil // fall back to the informer copy next time
			slog.Warn("lease write failed", "worker", worker, "err", err)
		}
		w.mu.Unlock()
	}
}

func (w *LeaseWriter) write(ctx context.Context, worker string, u workerapi.WorkerStatus, base *coordv1.Lease) (*coordv1.Lease, error) {
	raw, err := json.Marshal(u)
	if err != nil {
		return nil, err
	}

	if base == nil {
		cur, err := w.reg.Lease(w.namespace, worker)
		if apierrors.IsNotFound(err) {
			return w.create(ctx, worker, string(raw))
		}
		if err != nil {
			return nil, err
		}
		base = cur
	}
	if cur, ok := registry.ParseStatus(base); ok && !u.Newer(cur) {
		return base, nil // the Lease already has this or a later status
	}
	l := base.DeepCopy()
	if l.Annotations == nil {
		l.Annotations = map[string]string{}
	}
	l.Annotations[workerapi.AnnotationWorkerStatus] = string(raw)
	now := metav1.NewMicroTime(time.Now())
	l.Spec.RenewTime = &now // when the status was last written (informational)
	return w.client.CoordinationV1().Leases(w.namespace).Update(ctx, l, metav1.UpdateOptions{})
}

func (w *LeaseWriter) create(ctx context.Context, worker, status string) (*coordv1.Lease, error) {
	pod, err := w.reg.Pod(w.namespace, worker)
	if err != nil {
		return nil, err
	}
	now := metav1.NewMicroTime(time.Now())
	l := &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      worker,
			Namespace: w.namespace,
			Labels: map[string]string{
				workerapi.LabelRole: workerapi.RoleWorker,
				workerapi.LabelPool: pod.Labels[workerapi.LabelPool],
			},
			Annotations: map[string]string{workerapi.AnnotationWorkerStatus: status},
			// Garbage-collected with the Worker Pod.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
			}},
		},
		Spec: coordv1.LeaseSpec{
			HolderIdentity: ptr.To(worker),
			RenewTime:      &now,
		},
	}
	return w.client.CoordinationV1().Leases(w.namespace).Create(ctx, l, metav1.CreateOptions{})
}
