// Package workerscaler is responsible for the Workers. It keeps the Worker
// view (Pods, Leases and the statuses pulled from Workerlets: ObserveWorker),
// writes Worker Leases, records Worker events and anomalies, hands Workers the
// template image list, and keeps each WorkerPool at the right size: scale up
// when utilization passes the target (or free capacity falls below minFree),
// remove Workers that stayed empty for ScaleDownUnneededTime (like the
// cluster autoscaler), delete failed Pods. It runs inside the ApiServer
// process (one Deployment), but ApiServer only talks to sandboxes' users and
// Workerlets about sandboxes; every replica observes, only the leader acts.
// See docs/06-workerscaler.md.
package workerscaler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/kuberetry"
	"github.com/agent-sandbox/agent-sandbox/pkg/leaderstate"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

// Source is what WorkerScaler needs from the ApiServer: the current
// configuration, read on every use so that a hot reload applies at once
// (enabled, interval, pools, templates), the demand of creates waiting for
// capacity, and its event writer.
type Source interface {
	Config() *config.APIServer
	// Waiting: requests of creates on this replica waiting for capacity.
	Waiting() workerapi.Resources
	// WorkerEvent records a Kubernetes Event about a Worker; a non-empty key
	// names it (<worker>.<key>), and an Event of that name is written once.
	WorkerEvent(typ, worker, key string, data map[string]any)
	// DeleteSandboxesByWorker drops the records of all sandboxes on a
	// Worker that went away, recording each as killed for reason, and
	// returns how many. Deleting none is not an error.
	DeleteSandboxesByWorker(worker, reason string) (int, error)
}

// StateStore keeps what only the leader produces (leaderstate.Store): the
// action history is written there so that it survives a leader change and
// every replica can show it.
type StateStore interface {
	Get(ctx context.Context) (map[string]string, error)
	Update(ctx context.Context, key string, fn func(old string) (string, error)) error
}

// LeaderChecker reports whether this replica may act.
type LeaderChecker interface{ IsLeader() bool }

type Scaler struct {
	kube     kubernetes.Interface
	reg      *registry.Registry
	client   *workerclient.Client
	src      Source
	elector  LeaderChecker
	kick     chan struct{}
	statuses *workerStatuses
	leases   *LeaseWriter

	pullMu sync.Mutex
	pulls  map[string]*pullState

	mu sync.Mutex
	// emptySince records, per Worker, since when it has hosted no sandbox.
	emptySince map[string]time.Time
	actions    []Action // this replica's, most recent last
	dirty      bool     // actions not yet written to the state Lease
	state      StateStore
	imagesSent []string // template images last sent to the Workers (leader)
	wasLeader  bool
	evictRetry map[string]bool // Workers whose eviction failed (leader retries)
	// notReadySent: per Worker, the key of the last not-Ready Event (leader).
	notReadySent map[string]string
	// Periodic Worker sync (leader, sync.go): the steps run per Worker,
	// whether a round is running, and when the last one started.
	syncSteps []func(worker string)
	syncing   bool
	lastSync  time.Time
}

// notReadyEventAfter: a Worker not Ready for this long gets a Warning
// Event whose reason and message are the Pod's, as Kubernetes reports them
// (Unschedulable, ImagePullBackOff, ...). WorkerScaler keeps waiting for it.
const notReadyEventAfter = 5 * time.Minute

// Action is one change the scaler made (shown by the status API).
type Action struct {
	Time   time.Time `json:"time"`
	Pool   string    `json:"pool"`
	Kind   string    `json:"kind"` // create | cordon | uncordon | retire | delete | cleanup
	Worker string    `json:"worker,omitempty"`
	Reason string    `json:"reason,omitempty"`
	Error  string    `json:"error,omitempty"`
}

// maxActions is how many recent actions are kept (and shown).
const maxActions = 100

// New builds a Scaler on the registry (before it starts); pool defaults
// come from config.ApplyDefaults.
func New(kube kubernetes.Interface, namespace string, reg *registry.Registry, client *workerclient.Client, src Source, elector LeaderChecker) *Scaler {
	s := &Scaler{
		kube:         kube,
		reg:          reg,
		client:       client,
		src:          src,
		elector:      elector,
		kick:         make(chan struct{}, 1),
		statuses:     newWorkerStatuses(),
		leases:       NewLeaseWriter(kube, namespace, reg),
		pulls:        map[string]*pullState{},
		emptySince:   map[string]time.Time{},
		evictRetry:   map[string]bool{},
		notReadySent: map[string]string{},
	}
	// Sync steps, in order; sandbox state is meant to join them later.
	s.syncSteps = []func(string){s.observeWait}
	// A Worker's status changes after every create/delete on any replica:
	// a pass at once, wherever the request landed (docs/06-workerscaler.md §3.1).
	reg.OnStatusChange(func(string) { s.Kick() })
	reg.OnPodChange(s.onPodChange)
	return s
}

// SetState makes the action history durable (see StateStore). Without it
// the history lives in memory only.
func (s *Scaler) SetState(st StateStore) { s.state = st }

// Workers is the Worker view: Pods and Leases from the registry, with the
// newer statuses this replica pulled applied (the Lease write is
// asynchronous and reaches the informer a moment later). ApiServer
// schedules on it.
func (s *Scaler) Workers() []*registry.Worker {
	ws := s.reg.Workers()
	for _, w := range ws {
		s.statuses.overlay(w)
	}
	return ws
}

// Kick asks for a pass now; ApiServer calls it before each create. Kicks
// coalesce: many while a pass runs yield one more pass. It never blocks.
func (s *Scaler) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// minKickSpacing bounds how often kicks can trigger passes (Worker status
// changes arrive with every create/delete).
const minKickSpacing = time.Second

// Run loops until ctx is done: every interval, and on every Kick.
func (s *Scaler) Run(ctx context.Context) {
	for {
		start := time.Now()
		// A panic must not end the loop: the leader would keep renewing
		// while nothing scales any more.
		_ = safe.Call("workerscaler pass", func() error { s.pass(ctx); return nil })
		t := time.NewTimer(s.src.Config().WorkerScaler.Interval.Duration)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-s.kick:
			t.Stop()
			if wait := minKickSpacing - time.Since(start); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
	}
}

// pass observes every pool (all replicas, so emptySince is ready if this one
// becomes leader) and acts only on the leader. The leader also pulls Ready
// Workers whose capacity is unknown (e.g. they became Ready while there was
// no leader), keeps the Workers' image list current and syncs every Worker's
// status once per interval (sync.go), whether or not scaling is enabled.
func (s *Scaler) pass(ctx context.Context) {
	now := time.Now()
	cfg := s.src.Config()
	all := s.Workers()
	byPool := map[string][]*registry.Worker{}
	for _, w := range all {
		byPool[w.Pool] = append(byPool[w.Pool], w)
	}
	leader := s.elector.IsLeader()
	s.mu.Lock()
	elected := leader && !s.wasLeader
	s.wasLeader = leader
	var retry []string
	for w := range s.evictRetry {
		retry = append(retry, w)
	}
	s.mu.Unlock()
	if elected {
		s.onElected(all)
	}
	if leader {
		for _, w := range retry {
			s.evictDeleted(w)
		}
		for _, w := range all {
			if w.Ready && w.Routable() && !w.HasLease {
				s.ObserveWorker(w.Name)
			}
		}
		s.syncImages(all)
		s.syncWorkers(all, now)
		s.reportNotReady(all, now)
	} else {
		s.mu.Lock()
		s.imagesSent = nil
		s.mu.Unlock()
	}
	act := cfg.WorkerScaler.Enabled && leader
	s.pruneEmpty(byPool)
	for i := range cfg.WorkerScaler.Pools {
		pool := &cfg.WorkerScaler.Pools[i]
		s.trackEmpty(byPool[pool.Name], now)
		v := s.view(cfg, i, byPool[pool.Name], now)
		s.mu.Lock()
		p := makePlan(v, pool, s.emptySince, now)
		s.mu.Unlock()
		if act {
			if p.create > 0 || len(p.cordon)+len(p.uncordon)+len(p.retire)+len(p.delete)+len(p.cleanup)+len(p.stale) > 0 {
				slog.Info("workerscaler pass", "pool", pool.Name, "ready", len(v.ready), "pending", len(v.pending),
					"cordoned", len(v.cordoned), "allocated", v.allocated,
					"waiting", v.waiting, "desired", p.desired, "reason", p.reason, "plan", p.describe())
			}
			s.apply(ctx, pool, p)
		}
	}
	if leader {
		s.flushActions(ctx)
	}
}

// view classifies a pool's Workers. Creates waiting for capacity count as
// demand of the first pool (a sandbox fits any pool; with one pool, which is
// the usual case, that is exact).
func (s *Scaler) view(cfg *config.APIServer, i int, ws []*registry.Worker, now time.Time) poolView {
	v := classify(ws)
	if i == 0 {
		v.waiting = s.src.Waiting()
	}
	return v
}

// pruneEmpty forgets Workers that are gone.
func (s *Scaler) pruneEmpty(byPool map[string][]*registry.Worker) {
	live := map[string]bool{}
	for _, ws := range byPool {
		for _, w := range ws {
			live[w.Name] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.emptySince {
		if !live[name] {
			delete(s.emptySince, name)
		}
	}
	for name := range s.notReadySent {
		if !live[name] {
			delete(s.notReadySent, name)
		}
	}
}

// reportNotReady records a Warning Event for each Worker not Ready for
// notReadyEventAfter: once per reason per not-Ready period (the Event name
// carries both, so several replicas write it once).
func (s *Scaler) reportNotReady(ws []*registry.Worker, now time.Time) {
	for _, w := range ws {
		if w.Ready || w.Deleting || w.NotReady.Reason == "" || now.Sub(w.NotReadySince) < notReadyEventAfter {
			continue
		}
		key := fmt.Sprintf("notready.%x.%s", w.NotReadySince.Unix(), strings.ToLower(w.NotReady.Reason))
		s.mu.Lock()
		sent := s.notReadySent[w.Name] == key
		s.notReadySent[w.Name] = key
		s.mu.Unlock()
		if sent {
			continue
		}
		s.src.WorkerEvent(w.NotReady.Reason, w.Name, key, map[string]any{
			"pool": w.Pool, "node": w.Node, "reason": w.NotReady.Reason, "message": w.NotReady.Message,
			"not_ready_since": w.NotReadySince.UTC().Format(time.RFC3339),
		})
	}
}

func (s *Scaler) byPool() map[string][]*registry.Worker {
	m := map[string][]*registry.Worker{}
	for _, w := range s.Workers() {
		m[w.Pool] = append(m[w.Pool], w)
	}
	return m
}

// trackEmpty updates emptySince from the Workers' latest capacity.
func (s *Scaler) trackEmpty(ws []*registry.Worker, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range ws {
		empty := w.HasLease && w.Status.Allocated.Sandboxes == 0 && !w.Deleting
		if _, ok := s.emptySince[w.Name]; empty && !ok {
			// First seen empty by this replica. The Lease status was last
			// written when the Worker's allocation last changed (or later:
			// image changes also write it), so it bounds how long it has been
			// empty and a restarted ApiServer does not restart the clock.
			since := now
			if !w.StatusAt.IsZero() && w.StatusAt.Before(now) {
				since = w.StatusAt
			}
			s.emptySince[w.Name] = since
		} else if !empty {
			delete(s.emptySince, w.Name)
		}
	}
}

func (s *Scaler) apply(ctx context.Context, pool *config.WorkerPool, p plan) {
	pods := s.kube.CoreV1().Pods(s.src.Config().Namespace)
	del := func(w *registry.Worker) error {
		uid := types.UID(w.UID) // never delete a newer Pod that reused the name
		return kuberetry.Do(ctx, func(ctx context.Context, _ int) error {
			err := pods.Delete(ctx, w.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		})
	}
	// Leadership can be lost during a pass: check before every change.
	leader := func() bool {
		if s.elector.IsLeader() {
			return true
		}
		slog.Warn("workerscaler: lost leadership during a pass, stopping", "pool", pool.Name)
		return false
	}
	for _, w := range p.cleanup {
		if !leader() {
			return
		}
		s.record(pool.Name, "cleanup", w.Name, "pod "+string(w.Phase), del(w))
	}
	for _, w := range p.stale {
		if !leader() {
			return
		}
		reason := fmt.Sprintf("not Ready (%s), outdated podTemplate (%s, current %s)", w.NotReady.Reason, orUnknown(w.TemplateHash), templateHash(pool))
		s.record(pool.Name, "delete", w.Name, reason, del(w))
	}
	for _, w := range p.uncordon {
		if !leader() {
			return
		}
		s.uncordon(ctx, pool, w, "needed again or got a sandbox")
	}
	hash := templateHash(pool)
	for _, w := range p.delete {
		if !leader() {
			return
		}
		s.drainAndDelete(ctx, pool, w, w.TemplateHash != hash, del)
	}
	for _, w := range p.retire {
		if !leader() {
			return
		}
		now := time.Now().UTC().Format(time.RFC3339)
		reason := fmt.Sprintf("outdated podTemplate (%s, current %s); deleted once empty (%d sandboxes)",
			orUnknown(w.TemplateHash), hash, w.Status.Allocated.Sandboxes)
		s.record(pool.Name, "retire", w.Name, reason, s.annotate(ctx, w.Name, &now))
	}
	for _, w := range p.cordon {
		if !leader() {
			return
		}
		now := time.Now().UTC().Format(time.RFC3339)
		reason := fmt.Sprintf("empty for %s; desired %d (%s)", pool.ScaleDownUnneededTime.Duration, p.desired, p.reason)
		s.record(pool.Name, "cordon", w.Name, reason, s.annotate(ctx, w.Name, &now))
	}
	for range p.create {
		if !leader() {
			return
		}
		pod, err := s.newPod(pool)
		name := ""
		if err == nil {
			name = pod.Name
			err = kuberetry.Do(ctx, func(ctx context.Context, attempt int) error {
				_, err := pods.Create(ctx, pod, metav1.CreateOptions{})
				if apierrors.IsAlreadyExists(err) && attempt > 1 {
					return nil // an earlier attempt created it (random name)
				}
				return err
			})
		}
		reason := fmt.Sprintf("desired %d (%s)", p.desired, p.reason)
		if p.replaces != "" {
			reason = "replacement for " + p.replaces + " (outdated podTemplate)"
		}
		s.record(pool.Name, "create", name, reason, err)
		if err == nil {
			s.src.WorkerEvent("worker.lifecycle.created", name, "", map[string]any{"pool": pool.Name, "reason": reason})
		}
	}
	if p.atMaximum {
		slog.Warn("workerscaler: pool at maxWorkers", "pool", pool.Name, "maxWorkers", pool.MaxWorkers, "desired", p.desired)
	}
	if p.rolloverBlocked {
		slog.Warn("workerscaler: template rollover waits: no room under maxWorkers for a replacement, and the outdated Workers still have sandboxes",
			"pool", pool.Name, "maxWorkers", pool.MaxWorkers)
	}
}

func orUnknown(hash string) string {
	if hash == "" {
		return "unknown"
	}
	return hash
}

// drainAndDelete closes the last race of scale-down: a create that another
// replica sent after the cordon settled. The Workerlet is switched to
// drain mode (rejects creates) and reports its sandbox count under the same
// lock admission takes; only at 0 is the Pod deleted. Otherwise drain is
// switched off again and the Worker uncordoned, unless it is retired
// (outdated template): then it stays cordoned until its sandboxes are gone.
// A Worker that does not answer is never deleted on its last known
// capacity: it stays cordoned and is tried again next pass.
func (s *Scaler) drainAndDelete(ctx context.Context, pool *config.WorkerPool, w *registry.Worker, retired bool, del func(*registry.Worker) error) {
	n, err := s.drain(ctx, w, true)
	switch {
	case err != nil:
		slog.Warn("workerscaler: drain failed, keeping the Worker cordoned and retrying next pass", "pool", pool.Name, "worker", w.Name, "err", err)
		s.record(pool.Name, "delete", w.Name, "drain failed, retrying next pass", err)
		return
	case n > 0 && retired:
		// Stays cordoned; drain mode stays on too (it takes no new sandboxes).
		slog.Info("workerscaler: retired worker still has sandboxes, waiting", "pool", pool.Name, "worker", w.Name, "sandboxes", n)
		return
	case n > 0:
		s.uncordon(ctx, pool, w, fmt.Sprintf("drain found %d sandboxes", n))
		return
	}
	s.record(pool.Name, "delete", w.Name, "still empty after cordon (drained)", del(w))
}

// uncordon switches the Workerlet's drain mode off, then removes the cordon.
// If drain cannot be switched off the Worker stays cordoned (and is tried
// again next pass): uncordoned while draining, it would look schedulable
// but reject every create.
func (s *Scaler) uncordon(ctx context.Context, pool *config.WorkerPool, w *registry.Worker, reason string) {
	if _, err := s.drain(ctx, w, false); err != nil {
		slog.Warn("workerscaler: undrain failed, keeping the Worker cordoned", "pool", pool.Name, "worker", w.Name, "err", err)
		s.record(pool.Name, "uncordon", w.Name, reason+"; undrain failed, retrying next pass", err)
		return
	}
	s.record(pool.Name, "uncordon", w.Name, reason, s.annotate(ctx, w.Name, nil))
}

// drain switches a Workerlet's drain mode (on: it rejects creates) and
// returns how many sandboxes it still has; then the Worker is pulled.
func (s *Scaler) drain(ctx context.Context, w *registry.Worker, on bool) (int, error) {
	c, cancel := context.WithTimeout(ctx, s.src.Config().WorkerTimeout.Duration)
	defer cancel()
	resp, err := s.client.Drain(c, w.Endpoint(), on)
	if err != nil {
		return 0, err
	}
	s.ObserveWorker(w.Name)
	return resp.Sandboxes, nil
}

// annotate sets (value != nil) or removes the cordon annotation.
func (s *Scaler) annotate(ctx context.Context, name string, value *string) error {
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{workerapi.AnnotationCordoned: value}}})
	return kuberetry.Do(ctx, func(ctx context.Context, _ int) error {
		_, err := s.kube.CoreV1().Pods(s.src.Config().Namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
}

// newPod builds a Worker Pod from the pool template (docs/06-workerscaler.md §2), named
// <pool>-<12 random chars>: the random part is the Worker segment of its
// sandbox IDs (docs/sandbox-id.md). K8s generateName adds only 5 chars.
func (s *Scaler) newPod(pool *config.WorkerPool) (*corev1.Pod, error) {
	name, err := sandboxid.NewWorkerName(pool.Name)
	if err != nil {
		return nil, err
	}
	t := pool.PodTemplate.DeepCopy()
	pod := &corev1.Pod{ObjectMeta: t.ObjectMeta, Spec: t.Spec}
	pod.Name = name
	pod.GenerateName = ""
	pod.Namespace = s.src.Config().Namespace
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[workerapi.LabelRole] = workerapi.RoleWorker
	pod.Labels[workerapi.LabelPool] = pool.Name
	pod.Labels[workerapi.LabelTemplateHash] = templateHash(pool)
	if pod.Spec.RestartPolicy == "" {
		pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	}
	return pod, nil
}

func (s *Scaler) record(pool, kind, worker, reason string, err error) {
	a := Action{Time: time.Now(), Pool: pool, Kind: kind, Worker: worker, Reason: reason}
	if err != nil {
		a.Error = err.Error()
		slog.Error("workerscaler", "pool", pool, "action", kind, "worker", worker, "err", err)
	} else {
		slog.Info("workerscaler", "pool", pool, "action", kind, "worker", worker, "reason", reason)
	}
	s.mu.Lock()
	s.actions = append(s.actions, a)
	if len(s.actions) > maxActions {
		s.actions = s.actions[len(s.actions)-maxActions:]
	}
	s.dirty = true
	s.mu.Unlock()
	// A Kubernetes Event for what has none yet: create and (successful)
	// delete are recorded as worker.lifecycle.created/deleted already.
	if worker != "" && (err != nil || kind != "create" && kind != "delete") {
		data := map[string]any{"pool": pool, "reason": reason}
		if err != nil {
			data["error"] = err.Error()
		}
		s.src.WorkerEvent(EventScalerPrefix+kind, worker, "", data)
	}
}

// EventScalerPrefix starts the Event type of a scaling action that has no
// worker.lifecycle.* Event: worker.scaler.cordon, uncordon, retire, cleanup,
// and any action that failed (its eventData has "error").
const EventScalerPrefix = "worker.scaler."

// flushActions writes this replica's actions to the state Lease, merged into
// what is there (a former leader's), keeping the latest maxActions.
func (s *Scaler) flushActions(ctx context.Context) {
	if s.state == nil {
		return
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	mine := append([]Action{}, s.actions...)
	s.dirty = false
	s.mu.Unlock()
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.state.Update(c, leaderstate.KeyScalerActions, func(old string) (string, error) {
		b, err := json.Marshal(mergeActions(parseActions(old), mine, maxActions))
		return string(b), err
	})
	if err != nil {
		slog.Warn("workerscaler: write action history failed", "err", err)
		s.mu.Lock()
		s.dirty = true // retried after the next pass
		s.mu.Unlock()
	}
}

func parseActions(raw string) []Action {
	var a []Action
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &a)
	}
	return a
}

// mergeActions joins two histories without duplicates, oldest first, keeping the last max.
func mergeActions(a, b []Action, max int) []Action {
	type key struct {
		t          int64
		pool, kind string
		worker     string
	}
	seen := map[key]bool{}
	out := make([]Action, 0, len(a)+len(b))
	for _, list := range [][]Action{a, b} {
		for _, x := range list {
			k := key{x.Time.UnixNano(), x.Pool, x.Kind, x.Worker}
			if !seen[k] {
				seen[k] = true
				out = append(out, x)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

// history is the persisted action history joined with this replica's own
// (not yet written) ones: the same on every replica.
func (s *Scaler) history(ctx context.Context) []Action {
	s.mu.Lock()
	mine := append([]Action{}, s.actions...)
	s.mu.Unlock()
	if s.state == nil {
		return mine
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ann, err := s.state.Get(c)
	if err != nil {
		slog.Warn("workerscaler: read action history failed", "err", err)
		return mine
	}
	return mergeActions(parseActions(ann[leaderstate.KeyScalerActions]), mine, maxActions)
}

// Status is the scaler's view for GET /admin/v1/workerscaler (docs/05-api.md §5.1).
type Status struct {
	Enabled bool `json:"enabled"`
	// Leader: only the leader acts; any replica can report the status.
	Leader bool         `json:"leader"`
	Pools  []PoolStatus `json:"pools"`
	// RecentActions made by the leader (the last 100, kept in the state Lease), oldest first.
	RecentActions []Action `json:"recentActions"`
}

type PoolStatus struct {
	Name string `json:"name"`
	// Config is nil for a pool label that is not in the configuration.
	Config *PoolConfigStatus `json:"config,omitempty"`
	// Workers counts Pods by state; only "ready" ones take new sandboxes.
	Workers map[string]int `json:"workers"`
	// Capacity: ready Workers, plus pending ones at the average size. All in requests.
	Capacity  workerapi.Resources `json:"capacity"`
	Allocated workerapi.Resources `json:"allocated"`
	Free      workerapi.Resources `json:"free"`
	// Waiting: creates waiting for capacity (requests), counted as demand.
	Waiting     workerapi.Resources `json:"waiting"`
	Utilization map[string]float64  `json:"utilizationPercent"`
	// DesiredWorkers (ready + pending) and the rule that set it.
	DesiredWorkers int    `json:"desiredWorkers"`
	DesiredReason  string `json:"desiredReason"`
	// Plan: what the next pass does ("steady" if nothing).
	Plan string `json:"plan"`
	// TemplateHash of the pool's current podTemplate; Workers with another
	// one are outdated and replaced one at a time (docs/06-workerscaler.md §8).
	TemplateHash string         `json:"templateHash,omitempty"`
	WorkerList   []WorkerStatus `json:"workerList"`
}

type PoolConfigStatus struct {
	MinWorkers            int                  `json:"minWorkers"`
	MaxWorkers            int                  `json:"maxWorkers"`
	TargetUtilization     int                  `json:"targetUtilizationPercent"`
	MinFree               config.PoolWatermark `json:"minFree"`
	ScaleDownUnneededTime string               `json:"scaleDownUnneededTime"`
}

type WorkerStatus struct {
	Name  string `json:"name"`
	Node  string `json:"node"`
	State string `json:"state"` // ready | pending | cordoned | failed | deleting
	// Created: the Pod's creationTimestamp.
	Created     time.Time           `json:"created"`
	Allocatable workerapi.Resources `json:"allocatable"`
	Allocated   workerapi.Resources `json:"allocated"`
	// UnschedulableReasons: why it refuses new sandboxes for now, as its
	// Workerlet reports it; its State stays as it is.
	UnschedulableReasons []string `json:"unschedulableReasons,omitempty"`
	Restarts             int32    `json:"restarts"`
	// TemplateHash it was created from; Outdated: not the pool's current one.
	TemplateHash string `json:"templateHash,omitempty"`
	Outdated     bool   `json:"outdated,omitempty"`
	// ImageCache: usage and images skipped for lack of space (from the Lease).
	ImageCache *workerapi.ImageCacheStatus `json:"imageCache,omitempty"`
	// Images cached on the Worker, most recently used first (from the Lease, at most 50).
	Images   []string `json:"images,omitempty"`
	EmptyFor string   `json:"emptyFor,omitempty"`
}

// Status reports every configured pool, and any other pool label seen.
func (s *Scaler) Status(ctx context.Context) Status {
	now := time.Now()
	byPool := s.byPool()
	cfg := s.src.Config()
	st := Status{Enabled: cfg.WorkerScaler.Enabled, Leader: s.elector.IsLeader(), Pools: []PoolStatus{}}
	seen := map[string]bool{}
	for i := range cfg.WorkerScaler.Pools {
		pool := &cfg.WorkerScaler.Pools[i]
		seen[pool.Name] = true
		st.Pools = append(st.Pools, s.poolStatus(cfg, pool.Name, pool, s.view(cfg, i, byPool[pool.Name], now), byPool[pool.Name], now))
	}
	var others []string
	for name := range byPool {
		if !seen[name] {
			others = append(others, name)
		}
	}
	sort.Strings(others)
	for _, name := range others {
		st.Pools = append(st.Pools, s.poolStatus(cfg, name, nil, classify(byPool[name]), byPool[name], now))
	}
	st.RecentActions = s.history(ctx)
	return st
}

func (s *Scaler) poolStatus(cfg *config.APIServer, name string, pool *config.WorkerPool, v poolView, ws []*registry.Worker, now time.Time) PoolStatus {
	cpu, mem, sbx := v.utilization()
	ps := PoolStatus{
		Name: name,
		Workers: map[string]int{"total": len(ws), "ready": len(v.ready), "pending": len(v.pending), "outdated": 0,
			"cordoned": len(v.cordoned), "failed": len(v.failed), "deleting": v.deleting},
		Capacity:    v.capacity(),
		Allocated:   v.allocated,
		Waiting:     v.waiting,
		Utilization: map[string]float64{"cpu": round1(cpu), "memory": round1(mem), "sandboxes": round1(sbx)},
		WorkerList:  []WorkerStatus{},
	}
	ps.Free = ps.Capacity.Sub(ps.Allocated)
	state := map[*registry.Worker]string{}
	for st, list := range map[string][]*registry.Worker{"ready": v.ready, "pending": v.pending, "cordoned": v.cordoned, "failed": v.failed} {
		for _, w := range list {
			state[w] = st
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pool != nil {
		ps.Config = &PoolConfigStatus{
			MinWorkers: pool.MinWorkers, MaxWorkers: pool.MaxWorkers, TargetUtilization: pool.TargetUtilization,
			MinFree: pool.MinFree, ScaleDownUnneededTime: pool.ScaleDownUnneededTime.Duration.String(),
		}
		p := makePlan(v, pool, s.emptySince, now)
		ps.DesiredWorkers, ps.DesiredReason, ps.Plan = p.desired, p.reason, p.describe()
		ps.TemplateHash = templateHash(pool)
		if !cfg.WorkerScaler.Enabled {
			ps.Plan = "disabled (would: " + ps.Plan + ")"
		}
	} else {
		ps.Plan = "not managed: pool not in workerScaler.pools"
	}
	for _, w := range ws {
		wst := WorkerStatus{Name: w.Name, Node: w.Node, State: state[w], Created: w.Created, Allocatable: w.Status.Allocatable, Allocated: w.Status.Allocated}
		if w.Deleting {
			wst.State = "deleting"
		}
		wst.Restarts = w.Restarts
		wst.UnschedulableReasons = w.Status.UnschedulableReasons
		wst.TemplateHash = w.TemplateHash
		if pool != nil && w.TemplateHash != ps.TemplateHash {
			wst.Outdated = true
			ps.Workers["outdated"]++
		}
		wst.ImageCache = w.Status.ImageCache
		wst.Images = w.Status.Images
		if since, ok := s.emptySince[w.Name]; ok {
			wst.EmptyFor = now.Sub(since).Round(time.Second).String()
		}
		ps.WorkerList = append(ps.WorkerList, wst)
	}
	return ps
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

// describe summarizes a plan for humans.
func (p plan) describe() string {
	var parts []string
	if p.create > 0 {
		create := fmt.Sprintf("create %d", p.create)
		if p.replaces != "" {
			create += " (replaces outdated " + p.replaces + ")"
		}
		parts = append(parts, create)
	}
	if p.atMaximum {
		parts = append(parts, "capped by maxWorkers")
	}
	if p.rolloverBlocked {
		parts = append(parts, "template rollover waits for room under maxWorkers")
	}
	for kind, list := range map[string][]*registry.Worker{"cordon": p.cordon, "uncordon": p.uncordon, "retire": p.retire, "delete": p.delete, "cleanup": p.cleanup, "delete not-Ready outdated": p.stale} {
		if len(list) > 0 {
			names := make([]string, len(list))
			for i, w := range list {
				names[i] = w.Name
			}
			parts = append(parts, kind+" "+strings.Join(names, ","))
		}
	}
	if len(parts) == 0 {
		return "steady"
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}
