// Package registry is the in-memory view of Workers: their Pods (address,
// readiness, cordon, restarts) merged with their Leases (capacity, written
// after interactions; docs/11-sandbox-lifecycle.md §4). See docs/02-scheduling-lease.md §2–§3.
package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	coordlisters "k8s.io/client-go/listers/coordination/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

const shortIDIndex = "shortID"

// Worker is a Worker Pod merged with its Lease.
type Worker struct {
	Name    string
	UID     string
	ShortID string
	PodIP   string
	Pool    string
	Created time.Time
	// TemplateHash: the pool podTemplate it was created from (empty: unknown).
	TemplateHash string

	Node  string
	Phase corev1.PodPhase

	Ready bool // Running, Ready, has an IP
	// NotReady: why the Pod is not Ready, as Kubernetes reports it (empty
	// when Ready); NotReadySince: since when (the Ready condition's last
	// transition, or the Pod's creation).
	NotReady      PodNotReady
	NotReadySince time.Time
	Deleting      bool
	// DeletionRequested is the Pod's deletionTimestamp (zero: not deleting).
	DeletionRequested time.Time
	// Cordoned: WorkerScaler is draining it (no new sandboxes); CordonedAt
	// is when, from the annotation value (RFC3339).
	Cordoned   bool
	CordonedAt time.Time
	// ShortIDConflict: another live Worker has the same ShortID and is older.
	ShortIDConflict bool

	// Restarts is the Workerlet container's restart count.
	Restarts int32

	// HasLease: the Worker Lease holds a status (capacity). It is written
	// after each interaction with the Worker and when it becomes Ready or
	// restarts, and by the leader's periodic sync when newer; it is no liveness
	// heartbeat (docs/11-sandbox-lifecycle.md §4).
	HasLease bool
	Status   workerapi.WorkerStatus
	// StatusAt is when the Lease status was last written (zero: unknown).
	StatusAt time.Time
}

func (w *Worker) Endpoint() workerclient.Endpoint {
	return workerclient.Endpoint("http://" + net.JoinHostPort(w.PodIP, strconv.Itoa(workerapi.DefaultPort)))
}

// Routable: data-plane and internal requests may be sent to it. Readiness
// is not required: a Worker briefly NotReady (a slow probe) still runs its
// sandboxes, so their traffic keeps flowing; an unreachable one answers 502.
func (w *Worker) Routable() bool {
	return w.PodIP != "" && w.ShortID != "" && !w.ShortIDConflict && w.Phase == corev1.PodRunning
}

// Schedulable: new sandboxes may be placed on it: the Pod is Ready (its
// availability is the Pod's, not the Lease's), not draining, and its
// capacity is known.
func (w *Worker) Schedulable() bool {
	return w.Ready && w.Routable() && !w.Deleting && !w.Cordoned && w.HasLease
}

// workerSelector: Pods labelled agent-sandbox.github.io/role=worker. The informers
// only watch this namespace and these labels (and the Leases with the same
// label), so no other Pod ever reaches the cache.
var workerSelector = labels.SelectorFromSet(labels.Set{workerapi.LabelRole: workerapi.RoleWorker})

type Registry struct {
	factory  informers.SharedInformerFactory
	pods     cache.SharedIndexInformer
	leaseInf cache.SharedIndexInformer
	podList  corelisters.PodLister
	leases   coordlisters.LeaseLister
}

func New(client kubernetes.Interface, namespace string) *Registry {
	selector := workerSelector.String()
	f := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *v1.ListOptions) { o.LabelSelector = selector }))
	pods := f.Core().V1().Pods()
	leases := f.Coordination().V1().Leases()
	r := &Registry{factory: f, pods: pods.Informer(), podList: pods.Lister(), leases: leases.Lister()}
	_ = r.pods.AddIndexers(cache.Indexers{shortIDIndex: func(obj any) ([]string, error) {
		pod, ok := obj.(*corev1.Pod)
		if !ok {
			return nil, nil
		}
		if id, ok := sandboxid.WorkerShortID(pod.Name); ok {
			return []string{id}, nil
		}
		return nil, nil
	}})
	r.leaseInf = leases.Informer() // register before Start
	return r
}

// OnStatusChange calls fn whenever a Worker's status annotation changes:
// a create or delete on any replica republishes it (docs/02-scheduling-lease.md §4), so the leader's
// WorkerScaler reacts at once wherever the request landed. Renewals that
// leave the status unchanged do not call fn.
// fn receives the Worker (Lease) name.
func (r *Registry) OnStatusChange(fn func(worker string)) {
	name := func(obj any) string {
		if l, ok := obj.(*coordv1.Lease); ok {
			return l.Name
		}
		return ""
	}
	_, _ = r.leaseInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { fn(name(obj)) },
		UpdateFunc: func(oldObj, newObj any) {
			o, ok1 := oldObj.(*coordv1.Lease)
			n, ok2 := newObj.(*coordv1.Lease)
			if !ok1 || !ok2 || o.Annotations[workerapi.AnnotationWorkerStatus] != n.Annotations[workerapi.AnnotationWorkerStatus] {
				fn(name(newObj))
			}
		},
		DeleteFunc: func(obj any) { fn(name(obj)) },
	})
}

// Start runs the informers and waits for the initial sync.
func (r *Registry) Start(ctx context.Context) error {
	r.factory.Start(ctx.Done())
	for typ, ok := range r.factory.WaitForCacheSync(ctx.Done()) {
		if !ok {
			return fmt.Errorf("informer cache sync failed for %v", typ)
		}
	}
	return nil
}

// Workers returns all Workers, oldest first.
func (r *Registry) Workers() []*Worker {
	// The cache holds Worker Pods only (see workerSelector); filter again so
	// that stays true even if the informer setup changes.
	pods, err := r.podList.List(workerSelector)
	if err != nil {
		return nil
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].CreationTimestamp.Before(&pods[j].CreationTimestamp) })
	seen := map[string]bool{}
	out := make([]*Worker, 0, len(pods))
	for _, p := range pods {
		w := r.build(p)
		if seen[w.ShortID] {
			w.ShortIDConflict = true
			slog.Debug("worker shortID conflict, worker excluded", "worker", w.Name, "shortID", w.ShortID)
		}
		seen[w.ShortID] = true
		out = append(out, w)
	}
	return out
}

// Get returns one Worker by Pod name.
func (r *Registry) Get(name string) (*Worker, bool) {
	for _, w := range r.Workers() {
		if w.Name == name {
			return w, true
		}
	}
	return nil, false
}

// ByShortID resolves the Worker segment of a sandbox ID (data-plane routing).
// With a conflict the oldest Pod wins, matching Workers().
func (r *Registry) ByShortID(shortID string) (*Worker, bool) {
	objs, err := r.pods.GetIndexer().ByIndex(shortIDIndex, shortID)
	if err != nil || len(objs) == 0 {
		return nil, false
	}
	var oldest *corev1.Pod
	for _, o := range objs {
		p := o.(*corev1.Pod)
		if oldest == nil || p.CreationTimestamp.Before(&oldest.CreationTimestamp) {
			oldest = p
		}
	}
	return r.build(oldest), true
}

// Pod and Lease give the Lease writer the raw objects.
func (r *Registry) Pod(namespace, name string) (*corev1.Pod, error) {
	return r.podList.Pods(namespace).Get(name)
}

func (r *Registry) Lease(namespace, name string) (*coordv1.Lease, error) {
	return r.leases.Leases(namespace).Get(name)
}

// shortID is the Worker segment of sandbox IDs, from the Pod name
// (<pool>-<12 random chars>); "" for a Pod not named that way, which then
// takes no sandboxes (docs/sandbox-id.md).
func shortID(podName string) string {
	id, ok := sandboxid.WorkerShortID(podName)
	if !ok {
		slog.Warn("worker pod name does not end in 12 [a-z0-9] chars; it gets no sandboxes", "worker", podName)
	}
	return id
}

func (r *Registry) build(p *corev1.Pod) *Worker {
	w := &Worker{
		Name:         p.Name,
		UID:          string(p.UID),
		ShortID:      shortID(p.Name),
		PodIP:        p.Status.PodIP,
		Pool:         p.Labels[workerapi.LabelPool],
		TemplateHash: p.Labels[workerapi.LabelTemplateHash],
		Created:      p.CreationTimestamp.Time,
		Ready:        podReady(p),
		Deleting:     p.DeletionTimestamp != nil,
		DeletionRequested: func() time.Time {
			if p.DeletionTimestamp == nil {
				return time.Time{}
			}
			return p.DeletionTimestamp.Time
		}(),
		Node:     p.Spec.NodeName,
		Phase:    p.Status.Phase,
		Restarts: restarts(p),
	}
	if !w.Ready {
		w.NotReady, w.NotReadySince = podNotReady(p)
	}
	if v := p.Annotations[workerapi.AnnotationCordoned]; v != "" && v != "false" {
		w.Cordoned = true
		w.CordonedAt, _ = time.Parse(time.RFC3339, v)
	}
	if l, err := r.leases.Leases(p.Namespace).Get(p.Name); err == nil {
		if st, ok := ParseStatus(l); ok {
			w.HasLease = true
			w.Status = st
			if l.Spec.RenewTime != nil {
				w.StatusAt = l.Spec.RenewTime.Time
			}
		}
	}
	return w
}

// ParseStatus reads the WorkerStatus annotation of a Worker Lease.
func ParseStatus(l *coordv1.Lease) (workerapi.WorkerStatus, bool) {
	var st workerapi.WorkerStatus
	raw, ok := l.Annotations[workerapi.AnnotationWorkerStatus]
	if !ok || json.Unmarshal([]byte(raw), &st) != nil {
		return st, false
	}
	return st, true
}

func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, c := range p.Status.ContainerStatuses {
		n += c.RestartCount
	}
	return n
}

// PodChange is a change of a Worker Pod that ApiServer reacts to.
type PodChange int

const (
	PodBecameReady PodChange = iota // first time Ready, or Ready again
	PodRestarted                    // Workerlet container restarted (by the Pod's restart count)
	PodDeleting                     // deletionTimestamp set: the Worker and its sandboxes are going away
	PodDeleted                      // the Pod object is gone
)

// OnPodChange calls fn for Worker Pods that became Ready, restarted, are
// being deleted or were deleted (docs/06-workerscaler.md §7).
func (r *Registry) OnPodChange(fn func(worker string, change PodChange)) {
	_, _ = r.pods.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			p, ok := obj.(*corev1.Pod)
			if !ok {
				return
			}
			if p.DeletionTimestamp != nil {
				fn(p.Name, PodDeleting)
			} else if podReady(p) {
				fn(p.Name, PodBecameReady)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			o, ok1 := oldObj.(*corev1.Pod)
			n, ok2 := newObj.(*corev1.Pod)
			if !ok1 || !ok2 {
				return
			}
			if n.DeletionTimestamp != nil && o.DeletionTimestamp == nil {
				fn(n.Name, PodDeleting)
			}
			if restarts(n) > restarts(o) {
				fn(n.Name, PodRestarted)
			}
			if podReady(n) && !podReady(o) {
				fn(n.Name, PodBecameReady)
			}
		},
		DeleteFunc: func(obj any) {
			if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			if p, ok := obj.(*corev1.Pod); ok {
				fn(p.Name, PodDeleted)
			}
		},
	})
}

// PodNotReady is the Kubernetes reason and message of a Pod that is not
// Ready: the PodScheduled condition (Unschedulable), a waiting container
// (ImagePullBackOff, CrashLoopBackOff, ContainerCreating...), the Ready
// condition (ContainersNotReady), or else the Pod phase.
type PodNotReady struct {
	Reason  string
	Message string
}

func podNotReady(p *corev1.Pod) (PodNotReady, time.Time) {
	since := p.CreationTimestamp.Time
	var ready *corev1.PodCondition
	for i, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return PodNotReady{c.Reason, c.Message}, since
		}
		if c.Type == corev1.PodReady {
			ready = &p.Status.Conditions[i]
			if !c.LastTransitionTime.IsZero() {
				since = c.LastTransitionTime.Time
			}
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			return PodNotReady{cs.State.Waiting.Reason, cs.State.Waiting.Message}, since
		}
	}
	if ready != nil && ready.Reason != "" {
		return PodNotReady{ready.Reason, ready.Message}, since
	}
	return PodNotReady{Reason: string(p.Status.Phase)}, since
}

func podReady(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning || p.Status.PodIP == "" {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
