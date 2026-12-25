package workerscaler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

var now = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

// worker: 1000m / 2000MiB allocatable, `used` sandboxes of 100m / 200MiB each.
func worker(name string, used int64) *registry.Worker {
	return &registry.Worker{
		Name: name, UID: "uid-" + name, ShortID: "abcdefghijkl", PodIP: "10.0.0.1", Ready: true, HasLease: true, Phase: corev1.PodRunning,
		TemplateHash: templateHash(pool()), // created from the current template
		Status: workerapi.WorkerStatus{
			Allocatable: workerapi.Resources{CPUMilli: 1000, MemoryMiB: 2000, Sandboxes: 1000},
			Allocated:   workerapi.Resources{CPUMilli: 100 * used, MemoryMiB: 200 * used, Sandboxes: used},
		},
	}
}

func pool() *config.WorkerPool {
	return &config.WorkerPool{Name: "p", MinWorkers: 1, MaxWorkers: 10, TargetUtilization: 60,
		ScaleDownUnneededTime: config.Duration{Duration: 10 * time.Minute}}
}

func planFor(ws []*registry.Worker, p *config.WorkerPool, empty map[string]time.Time) plan {
	if empty == nil {
		empty = map[string]time.Time{}
	}
	return makePlan(classify(ws), p, empty, now)
}

func TestScaleUpToTargetUtilization(t *testing.T) {
	// 2 Workers, 14 sandboxes = 1400m of 2000m = 70% > 60%: need ceil(1400/600) = 3.
	p := planFor([]*registry.Worker{worker("a", 7), worker("b", 7)}, pool(), nil)
	if p.desired != 3 || p.create != 1 {
		t.Fatalf("desired %d create %d (%s)", p.desired, p.create, p.reason)
	}
	// 12 sandboxes = 60%: exactly at target, nothing to do.
	if p := planFor([]*registry.Worker{worker("a", 6), worker("b", 6)}, pool(), nil); p.create != 0 || p.desired != 2 {
		t.Fatalf("at target: desired %d create %d", p.desired, p.create)
	}
}

func TestPendingCountsAsCapacity(t *testing.T) {
	pending := &registry.Worker{Name: "c", Phase: corev1.PodPending, TemplateHash: templateHash(pool())}
	p := planFor([]*registry.Worker{worker("a", 7), worker("b", 7), pending}, pool(), nil)
	if p.create != 0 {
		t.Fatalf("pending Worker not counted: create %d", p.create)
	}
}

func TestMinWorkersMinFreeAndMax(t *testing.T) {
	pl := pool()
	pl.MinWorkers = 3
	if p := planFor([]*registry.Worker{worker("a", 0)}, pl, nil); p.create != 2 {
		t.Fatalf("minWorkers: create %d", p.create)
	}
	pl = pool()
	pl.MinFree = config.PoolWatermark{MemoryMiB: 3000} // 2 Workers * 2000 - 1000 used = 3000 free: needs (1000+3000)/2000 = 2
	if p := planFor([]*registry.Worker{worker("a", 5)}, pl, nil); p.desired != 2 || p.create != 1 {
		t.Fatalf("minFree: desired %d create %d (%s)", p.desired, p.create, p.reason)
	}
	pl = pool()
	pl.MaxWorkers = 2
	p := planFor([]*registry.Worker{worker("a", 10), worker("b", 10)}, pl, nil) // 100%: wants 4
	if p.create != 0 || !p.atMaximum {
		t.Fatalf("maxWorkers: create %d atMaximum %v", p.create, p.atMaximum)
	}
}

func TestNoReadyWorkerYet(t *testing.T) {
	if p := planFor(nil, pool(), nil); p.create != 1 {
		t.Fatalf("empty pool should start minWorkers: create %d", p.create)
	}
	pending := &registry.Worker{Name: "c", Phase: corev1.PodPending, TemplateHash: templateHash(pool())}
	if p := planFor([]*registry.Worker{pending}, pool(), nil); p.create != 0 {
		t.Fatalf("pending Worker should satisfy minWorkers: create %d", p.create)
	}
}

func TestScaleDownLikeClusterAutoscaler(t *testing.T) {
	ws := []*registry.Worker{worker("a", 3), worker("b", 0), worker("c", 0)}
	// b empty for 11 minutes, c only for 5: only b qualifies.
	empty := map[string]time.Time{"b": now.Add(-11 * time.Minute), "c": now.Add(-5 * time.Minute)}
	p := planFor(ws, pool(), empty)
	if len(p.cordon) != 1 || p.cordon[0].Name != "b" {
		t.Fatalf("cordon %v", names(p.cordon))
	}
	// Both long empty, but 300m used needs 1 Worker at 60%: keep a + one more? No:
	// desired = max(minWorkers 1, ceil(300/600)=1) -> both b and c can go.
	empty["c"] = now.Add(-20 * time.Minute)
	if p := planFor(ws, pool(), empty); len(p.cordon) != 2 || p.cordon[0].Name != "c" {
		t.Fatalf("cordon %v (oldest-empty first)", names(p.cordon))
	}
	// Never below what the target needs: a carries 700m, b/c empty -> desired 2.
	ws = []*registry.Worker{worker("a", 7), worker("b", 0), worker("c", 0)}
	empty = map[string]time.Time{"b": now.Add(-time.Hour), "c": now.Add(-time.Hour)}
	if p := planFor(ws, pool(), empty); len(p.cordon) != 1 {
		t.Fatalf("cordon %v, want exactly one (desired %d)", names(p.cordon), p.desired)
	}
}

func TestCordonedWorkers(t *testing.T) {
	cordoned := func(name string, used int64, ago time.Duration) *registry.Worker {
		w := worker(name, used)
		w.Cordoned, w.CordonedAt = true, now.Add(-ago)
		return w
	}
	ws := []*registry.Worker{
		worker("a", 1),
		cordoned("confirmed", 0, time.Minute),   // cordoned long enough ago, still empty
		cordoned("unconfirmed", 0, time.Second), // settle time not over yet
		cordoned("got-one", 1, time.Minute),     // a create slipped in before the cordon
	}
	p := planFor(ws, pool(), nil)
	if fmt.Sprint(names(p.delete)) != "[confirmed]" || fmt.Sprint(names(p.uncordon)) != "[got-one]" {
		t.Fatalf("delete %v uncordon %v", names(p.delete), names(p.uncordon))
	}
	// Short of capacity: take a cordoned empty Worker back instead of creating one.
	ws = []*registry.Worker{worker("a", 10), cordoned("idle", 0, 5*time.Second)}
	p = planFor(ws, pool(), nil)
	if fmt.Sprint(names(p.uncordon)) != "[idle]" || len(p.delete) != 0 {
		t.Fatalf("uncordon %v delete %v create %d", names(p.uncordon), names(p.delete), p.create)
	}
}

// Regressions seen in the cluster: a pool flapping create/delete at minWorkers 1.
func TestNoFlappingAroundNewWorkers(t *testing.T) {
	// Pod Ready, first heartbeat not in yet: starting.
	fresh := &registry.Worker{Name: "new", Ready: true, Phase: corev1.PodRunning}
	v := classify([]*registry.Worker{fresh})
	if len(v.pending) != 1 {
		t.Fatalf("pending %v", names(v.pending))
	}
	if p := planFor([]*registry.Worker{fresh}, pool(), nil); p.create != 0 {
		t.Fatalf("replaced a starting Worker: create %d", p.create)
	}
	// One ready Worker idle for long, one still starting, desired 1: keep the
	// ready one; the starting one is reclaimed later if it stays idle.
	starting := &registry.Worker{Name: "starting", Phase: corev1.PodPending, TemplateHash: templateHash(pool())}
	empty := map[string]time.Time{"a": now.Add(-time.Hour)}
	if p := planFor([]*registry.Worker{worker("a", 0), starting}, pool(), empty); len(p.cordon) != 0 {
		t.Fatalf("cordoned %v while the other Worker is still starting", names(p.cordon))
	}
}

func TestCleanupFailed(t *testing.T) {
	failed := &registry.Worker{Name: "f", Phase: corev1.PodFailed}
	p := planFor([]*registry.Worker{worker("a", 0), failed}, pool(), nil)
	if fmt.Sprint(names(p.cleanup)) != "[f]" {
		t.Fatalf("cleanup %v", names(p.cleanup))
	}
}

type fakeLeader bool

func (f fakeLeader) IsLeader() bool { return bool(f) }

// fakeSource serves a swappable configuration.
type fakeSource struct {
	cfg     *config.APIServer
	waiting workerapi.Resources

	mu        sync.Mutex
	sandboxes map[string]int // worker -> sandboxes DeleteSandboxesByWorker drops
	failEvict bool
	evicted   []string // reason per DeleteSandboxesByWorker call
	events    []string // "<type> <worker> <reason> <sandboxes>"
}

func (f *fakeSource) Config() *config.APIServer    { return f.cfg }
func (f *fakeSource) Waiting() workerapi.Resources { return f.waiting }
func (f *fakeSource) WorkerEvent(typ, worker, _ string, data map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, fmt.Sprint(typ, " ", worker, " ", data["reason"], " ", data["sandboxes"]))
}

func (f *fakeSource) DeleteSandboxesByWorker(worker, reason string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failEvict {
		return 0, fmt.Errorf("injected")
	}
	f.evicted = append(f.evicted, reason)
	n := f.sandboxes[worker]
	delete(f.sandboxes, worker)
	return n, nil
}

// newScaler builds a Scaler on an empty (not started) registry.
func newScaler(kube *fake.Clientset, src *fakeSource, leader bool) *Scaler {
	ns := src.cfg.Namespace
	return New(kube, ns, registry.New(kube, ns), workerclient.New("t"), src, fakeLeader(leader))
}

// fakeKube fills in generateName like the real API server does.
func fakeKube() *fake.Clientset {
	kube := fake.NewSimpleClientset()
	n := 0
	kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if pod.Name == "" {
			n++
			pod.Name = fmt.Sprintf("%s%05d", pod.GenerateName, n)
		}
		return false, nil, nil
	})
	return kube
}

func TestApplyCreatesPodsFromTemplate(t *testing.T) {
	kube := fakeKube()
	cfg := config.DefaultAPIServer()
	pl := pool()
	pl.MinWorkers = 2
	pl.PodTemplate.Labels = map[string]string{"team": "x"}
	pl.PodTemplate.Spec.Containers = []corev1.Container{{Name: "workerlet", Image: "img"}}
	cfg.WorkerScaler = config.WorkerScaler{Enabled: true, Interval: config.Duration{Duration: time.Second}, Pools: []config.WorkerPool{*pl}}
	cfg.ApplyDefaults()
	s := newScaler(kube, &fakeSource{cfg: cfg}, true)
	s.pass(context.Background())
	pods, _ := kube.CoreV1().Pods(cfg.Namespace).List(context.Background(), metav1.ListOptions{})
	if len(pods.Items) != 2 {
		t.Fatalf("created %d pods", len(pods.Items))
	}
	p := pods.Items[0]
	if _, ok := sandboxid.WorkerShortID(p.Name); !ok || !strings.HasPrefix(p.Name, "p-") || p.Labels[workerapi.LabelRole] != workerapi.RoleWorker || p.Labels[workerapi.LabelPool] != "p" || p.Labels[workerapi.LabelTemplateHash] != templateHash(pl) ||
		p.Labels["team"] != "x" || p.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Fatalf("pod %+v", p.ObjectMeta)
	}
	if env := p.Spec.Containers[0].Env; len(env) != 0 {
		t.Fatalf("unexpected env %+v: images are pulled on first use, not at startup", env)
	}
	if st := s.Status(context.Background()); len(st.RecentActions) != 2 || st.RecentActions[0].Kind != "create" {
		t.Fatalf("actions %+v", st.RecentActions)
	}
	// A follower observes but never acts.
	kube2 := fakeKube()
	newScaler(kube2, &fakeSource{cfg: cfg}, false).pass(context.Background())
	if pods, _ := kube2.CoreV1().Pods(cfg.Namespace).List(context.Background(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("follower created pods")
	}
}

func names(ws []*registry.Worker) []string {
	out := []string{}
	for _, w := range ws {
		out = append(out, w.Name)
	}
	return out
}

func TestReloadedConfigAppliesNextPass(t *testing.T) {
	kube := fakeKube()
	cfg := config.DefaultAPIServer()
	pl := pool()
	pl.MinWorkers = 1
	pl.PodTemplate.Spec.Containers = []corev1.Container{{Name: "workerlet", Image: "img"}}
	cfg.WorkerScaler = config.WorkerScaler{Enabled: false, Pools: []config.WorkerPool{*pl}}
	cfg.ApplyDefaults()
	src := &fakeSource{cfg: cfg}
	s := newScaler(kube, src, true)
	count := func() int {
		pods, _ := kube.CoreV1().Pods(cfg.Namespace).List(context.Background(), metav1.ListOptions{})
		return len(pods.Items)
	}
	s.pass(context.Background())
	if count() != 0 {
		t.Fatal("disabled scaler acted")
	}
	next := *cfg // a reloaded configuration: enabled, minWorkers 2
	next.WorkerScaler.Enabled = true
	next.WorkerScaler.Pools = []config.WorkerPool{*pl}
	next.WorkerScaler.Pools[0].MinWorkers = 2
	src.cfg = &next
	s.pass(context.Background())
	if count() != 2 {
		t.Fatalf("after reload: %d pods, want 2", count())
	}
}

func TestWaitingDemandScalesUp(t *testing.T) {
	pool := &config.WorkerPool{Name: "p", MaxWorkers: 10, TargetUtilization: 100}
	// No Worker at all: one is created for a waiting create.
	v := poolView{waiting: workerapi.Resources{CPUMilli: 100, MemoryMiB: 512, Sandboxes: 1}}
	if p := makePlan(v, pool, nil, time.Now()); p.create != 1 {
		t.Fatalf("scale from zero: %+v", p)
	}
	// One full Worker and demand for another Worker's worth.
	full := workerapi.Resources{CPUMilli: 4000, MemoryMiB: 8192, Sandboxes: 40}
	w := &registry.Worker{Name: "w", Status: workerapi.WorkerStatus{Allocatable: full, Allocated: full}}
	v = poolView{ready: []*registry.Worker{w}, allocatable: full, allocated: full, perWorker: full,
		waiting: workerapi.Resources{CPUMilli: 1000, MemoryMiB: 512, Sandboxes: 10}}
	if p := makePlan(v, pool, nil, time.Now()); p.create != 1 {
		t.Fatalf("waiting demand: %+v", p)
	}
}

func TestTemplateHash(t *testing.T) {
	a, b := pool(), pool()
	b.MinWorkers = 5 // not part of the template
	if templateHash(a) != templateHash(b) || len(templateHash(a)) != 10 {
		t.Fatal("hash depends on more than the podTemplate")
	}
	b.PodTemplate.Spec.Containers = []corev1.Container{{Name: "workerlet", Image: "img:2"}}
	if templateHash(a) == templateHash(b) {
		t.Fatal("template change not seen")
	}
}

// outdated: a ready Worker created from another podTemplate.
func outdated(name string, used int64) *registry.Worker {
	w := worker(name, used)
	w.TemplateHash = "0123456789"
	return w
}

func TestRolloverCreatesReplacementFirst(t *testing.T) {
	// The only Worker is outdated (minWorkers 1): a replacement first.
	p := planFor([]*registry.Worker{outdated("old", 0)}, pool(), nil)
	if p.create != 1 || p.replaces != "old" || len(p.retire) != 0 {
		t.Fatalf("plan %+v", p)
	}
	// While it starts, nothing more, however long it stays not Ready
	// (2026-12-03: an unschedulable replacement got a new one every 5 minutes).
	for _, age := range []time.Duration{0, time.Hour} {
		starting := &registry.Worker{Name: "new", Phase: corev1.PodPending, Created: now.Add(-age), TemplateHash: templateHash(pool())}
		if p := planFor([]*registry.Worker{outdated("old", 0), starting}, pool(), nil); p.create != 0 || len(p.retire) != 0 {
			t.Fatalf("while starting (%v): %+v", age, p)
		}
	}
	// Replacement ready: the outdated one is retired, the emptiest first.
	p = planFor([]*registry.Worker{outdated("busy", 3), outdated("idle", 0), worker("new", 0), worker("new2", 0)}, pool(), nil)
	if fmt.Sprint(names(p.retire)) != "[idle]" || p.create != 0 {
		t.Fatalf("retire %v create %d", names(p.retire), p.create)
	}
	// No scale-down of idle current Workers during a rollover.
	empty := map[string]time.Time{"new": now.Add(-time.Hour), "new2": now.Add(-time.Hour)}
	if p := planFor([]*registry.Worker{outdated("busy", 3), worker("new", 0), worker("new2", 0)}, pool(), empty); len(p.cordon) != 0 {
		t.Fatalf("scale-down during rollover: %v", names(p.cordon))
	}
}

func TestRolloverAtMaxWorkers(t *testing.T) {
	pl := pool()
	pl.MaxWorkers = 1
	// No room for a replacement: an empty outdated Worker is retired anyway.
	if p := planFor([]*registry.Worker{outdated("old", 0)}, pl, nil); fmt.Sprint(names(p.retire)) != "[old]" {
		t.Fatalf("empty at max: %+v", p)
	}
	// A busy one waits.
	if p := planFor([]*registry.Worker{outdated("old", 2)}, pl, nil); len(p.retire) != 0 || !p.rolloverBlocked {
		t.Fatalf("busy at max: %+v", p)
	}
}

func TestRetiredWorkerIsNeverTakenBack(t *testing.T) {
	retired := outdated("old", 2)
	retired.Cordoned, retired.CordonedAt = true, now.Add(-time.Minute)
	// It has sandboxes and capacity is short: still not uncordoned, a new one is created.
	p := planFor([]*registry.Worker{retired}, pool(), nil)
	if len(p.uncordon) != 0 || len(p.delete) != 0 || p.create != 1 {
		t.Fatalf("plan %+v", p)
	}
	// Empty: deleted.
	retired.Status.Allocated = workerapi.Resources{}
	if p := planFor([]*registry.Worker{retired, worker("new", 0)}, pool(), nil); fmt.Sprint(names(p.delete)) != "[old]" {
		t.Fatalf("delete %v", names(p.delete))
	}
}

// A Worker that never becomes Ready is waited for: no other Worker is created
// in its place; after notReadyEventAfter one Warning Event with the Pod's
// own reason and message is recorded.
func TestNotReadyWaitsAndRecordsEvent(t *testing.T) {
	// Scale-up: 2 needed, one ready, one not Ready for an hour: nothing more.
	stuck := &registry.Worker{Name: "stuck", Pool: "p", Phase: corev1.PodPending, Created: now.Add(-time.Hour), TemplateHash: templateHash(pool()),
		NotReady:      registry.PodNotReady{Reason: "Unschedulable", Message: "0/7 nodes are available"},
		NotReadySince: now.Add(-time.Hour)}
	if p := planFor([]*registry.Worker{worker("a", 9), stuck}, pool(), nil); p.desired != 2 || p.create != 0 {
		t.Fatalf("desired %d create %d", p.desired, p.create)
	}

	cfg := config.DefaultAPIServer()
	src := &fakeSource{cfg: cfg}
	s := newScaler(fakeKube(), src, true)
	young := &registry.Worker{Name: "young", Phase: corev1.PodPending, Created: now.Add(-time.Minute),
		NotReady: registry.PodNotReady{Reason: "ContainerCreating"}, NotReadySince: now.Add(-time.Minute)}
	for range 3 {
		s.reportNotReady([]*registry.Worker{worker("a", 0), stuck, young}, now)
	}
	if fmt.Sprint(src.events) != "[Unschedulable stuck Unschedulable <nil>]" {
		t.Fatalf("events %v", src.events)
	}
	// Another reason later in the same not-Ready period: one more Event.
	stuck.NotReady = registry.PodNotReady{Reason: "ImagePullBackOff"}
	s.reportNotReady([]*registry.Worker{stuck}, now)
	if len(src.events) != 2 || !strings.HasPrefix(src.events[1], "ImagePullBackOff stuck") {
		t.Fatalf("events %v", src.events)
	}
}

// A not-Ready Worker from an outdated podTemplate (e.g. its image did not
// pull, then the template was fixed) is deleted, and no longer blocks
// scale-up or the rollover; a busy one is kept.
func TestStaleNotReadyOutdatedDeleted(t *testing.T) {
	stuck := func(name string) *registry.Worker {
		return &registry.Worker{Name: name, Phase: corev1.PodPending, Created: now.Add(-time.Hour), TemplateHash: "0123456789",
			NotReady: registry.PodNotReady{Reason: "ImagePullBackOff"}}
	}
	// Scale-up: 2 needed (900m of 1000m), the stuck ones do not count.
	p := planFor([]*registry.Worker{worker("a", 9), stuck("s1"), stuck("s2")}, pool(), nil)
	if fmt.Sprint(names(p.stale)) != "[s1 s2]" || p.create != 1 {
		t.Fatalf("stale %v create %d", names(p.stale), p.create)
	}
	// Rollover: an outdated ready Worker gets a replacement despite a stuck one.
	p = planFor([]*registry.Worker{outdated("old", 0), stuck("s1")}, pool(), nil)
	if fmt.Sprint(names(p.stale)) != "[s1]" || p.create != 1 || p.replaces != "old" {
		t.Fatalf("plan %+v", p)
	}
	// Current template, or it had a Lease (it ran; its count may be stale,
	// even 0): kept, waited for.
	cur := stuck("cur")
	cur.TemplateHash = templateHash(pool())
	busy := stuck("busy")
	busy.HasLease, busy.Status.Allocated.Sandboxes = true, 2
	ran := stuck("ran")
	ran.HasLease = true
	if p := planFor([]*registry.Worker{worker("a", 0), cur, busy, ran}, pool(), nil); len(p.stale) != 0 {
		t.Fatalf("stale %v", names(p.stale))
	}
}

// A Worker that refuses new sandboxes counts as full, whatever the reason: the
// pool grows although the requests alone would fit.
func TestUnschedulableCountsAsFull(t *testing.T) {
	a := worker("a", 2) // 20%
	if p := planFor([]*registry.Worker{a}, pool(), nil); p.create != 0 {
		t.Fatalf("schedulable: create %d", p.create)
	}
	for _, reasons := range [][]string{
		{workerapi.UnschedulableMemoryPressure},
		{"SomeLaterReason"},
		{workerapi.UnschedulableMemoryPressure, "SomeLaterReason"}, // counted once
	} {
		a.Status.UnschedulableReasons = reasons
		v := classify([]*registry.Worker{a})
		p := makePlan(v, pool(), map[string]time.Time{}, now)
		if want := "(1 counted as full: " + strings.Join(reasons, ", ") + ")"; p.desired != 2 || p.create != 1 || !strings.Contains(p.reason, want) {
			t.Fatalf("%v: desired %d create %d (%s)", reasons, p.desired, p.create, p.reason)
		}
		if v.allocated != a.Status.Allocated { // reported as is
			t.Fatalf("allocated %+v", v.allocated)
		}
	}
}
