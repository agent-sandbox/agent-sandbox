package workerscaler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	corev1 "k8s.io/api/core/v1"
)

// DefaultTargetUtilization keeps 40% of a pool's capacity free.
const DefaultTargetUtilization = 60

// cordonSettle: a cordoned Worker still empty this long after the cordon is
// deleted (after the drain handshake confirms it, scaler.drainAndDelete):
// time for creates already on their way to reach the Workerlet and show up
// in the capacity written after them.
const cordonSettle = 10 * time.Second

// poolView is one pool as seen from the Worker view (docs/06-workerscaler.md §3 step 1).
type poolView struct {
	ready       []*registry.Worker // schedulable: Ready, capacity known, not cordoned
	pending     []*registry.Worker // starting: not Ready yet, or Ready but capacity not fetched yet
	cordoned    []*registry.Worker
	failed      []*registry.Worker // Pod Failed/Succeeded
	deleting    int
	allocatable workerapi.Resources // Σ over ready
	allocated   workerapi.Resources // Σ over ready
	// unusable: free capacity of ready Workers that refuse new sandboxes for
	// now, whatever the reason (the scheduler skips them too). Counted as used
	// when sizing the pool, so each such Worker counts as full. refusing: how
	// many; refusingWhy: their reasons, sorted, each once.
	unusable    workerapi.Resources
	refusing    int
	refusingWhy []string
	perWorker   workerapi.Resources // average allocatable of a ready Worker
	// waiting: requests of creates that found no room and wait for capacity;
	// demand on top of allocated (scale up for them, from zero too).
	waiting workerapi.Resources
}

// classify sorts a pool's Workers by state. A Worker that is not Ready
// (Kubernetes Pod Ready condition) or whose capacity is not known yet is
// pending however long that takes: WorkerScaler waits for it and does not
// create another in its place; one not Ready for long gets an Event
// (notReadyEventAfter).
func classify(ws []*registry.Worker) poolView {
	var v poolView
	for _, w := range ws {
		switch {
		case w.Deleting:
			v.deleting++
		case w.Phase == corev1.PodFailed || w.Phase == corev1.PodSucceeded:
			v.failed = append(v.failed, w)
		case w.Cordoned:
			v.cordoned = append(v.cordoned, w)
		case w.Schedulable():
			v.ready = append(v.ready, w)
			v.allocatable = v.allocatable.Add(w.Status.Allocatable)
			v.allocated = v.allocated.Add(w.Status.Allocated)
			if why := w.Status.UnschedulableReasons; len(why) > 0 {
				v.refusing++
				v.refusingWhy = append(v.refusingWhy, why...)
				v.unusable = v.unusable.Add(w.Status.Free())
			}
		default:
			v.pending = append(v.pending, w)
		}
	}
	slices.Sort(v.refusingWhy)
	v.refusingWhy = slices.Compact(v.refusingWhy)
	if n := int64(len(v.ready)); n > 0 {
		a := v.allocatable
		v.perWorker = workerapi.Resources{CPUMilli: a.CPUMilli / n, MemoryMiB: a.MemoryMiB / n, Sandboxes: a.Sandboxes / n}
	}
	return v
}

// capacity: ready Workers plus pending ones counted at the average size.
func (v poolView) capacity() workerapi.Resources {
	c := v.allocatable
	for range v.pending {
		c = c.Add(v.perWorker)
	}
	return c
}

// utilization in percent per dimension, against capacity().
func (v poolView) utilization() (cpu, mem, sbx float64) {
	c := v.capacity()
	pct := func(a, b int64) float64 {
		if b <= 0 {
			return 0
		}
		return float64(a) * 100 / float64(b)
	}
	return pct(v.allocated.CPUMilli, c.CPUMilli), pct(v.allocated.MemoryMiB, c.MemoryMiB), pct(v.allocated.Sandboxes, c.Sandboxes)
}

func targetOf(pool *config.WorkerPool) int {
	if t := pool.TargetUtilization; t > 0 && t <= 100 {
		return t
	}
	return DefaultTargetUtilization
}

// desired is how many active (ready + pending) Workers the pool needs: enough
// that allocated requests stay within the target utilization and the free
// capacity stays above minFree, in every dimension; at least minWorkers.
// Workers that refuse new sandboxes count as full.
// The second value says which rule decided it.
func desired(v poolView, pool *config.WorkerPool) (int, string) {
	n, why := pool.MinWorkers, fmt.Sprintf("minWorkers %d", pool.MinWorkers)
	p := v.perWorker
	if p == (workerapi.Resources{}) { // no ready Worker yet: size unknown
		active := len(v.ready) + len(v.pending)
		if active > n {
			return active, "Worker size unknown until one is ready"
		}
		if v.waiting.Sandboxes > 0 && n < 1 {
			return 1, fmt.Sprintf("%d creates waiting, no Worker", v.waiting.Sandboxes)
		}
		return n, why
	}
	used := v.allocated.Add(v.unusable).Add(v.waiting)
	target := int64(targetOf(pool))
	type dim struct {
		name      string
		used, per int64
		floor     int64
	}
	for _, d := range []dim{
		{"cpu", used.CPUMilli, p.CPUMilli, pool.MinFree.CPUMilli},
		{"memory", used.MemoryMiB, p.MemoryMiB, pool.MinFree.MemoryMiB},
		{"sandboxes", used.Sandboxes, p.Sandboxes, pool.MinFree.Sandboxes},
	} {
		if d.per <= 0 {
			continue
		}
		if k := ceilDiv(d.used*100, d.per*target); k > n {
			n, why = k, fmt.Sprintf("%s utilization target %d%%", d.name, target)
			if v.waiting.Sandboxes > 0 {
				why += fmt.Sprintf(" (%d creates waiting)", v.waiting.Sandboxes)
			}
		}
		if d.floor > 0 {
			if k := ceilDiv(d.used+d.floor, d.per); k > n {
				n, why = k, fmt.Sprintf("%s minFree %d", d.name, d.floor)
			}
		}
	}
	if v.refusing > 0 {
		why += fmt.Sprintf(" (%d counted as full: %s)", v.refusing, strings.Join(v.refusingWhy, ", "))
	}
	return n, why
}

func ceilDiv(a, b int64) int {
	if a <= 0 {
		return 0
	}
	return int((a + b - 1) / b)
}

// templateHash identifies a pool's podTemplate (docs/06-workerscaler.md §8): the first 10 hex
// digits of the sha256 of its JSON encoding. The parsed template is hashed,
// so key order, formatting and equivalent quantities ("8", "8000m") do not
// change it. Worker Pods carry it (LabelTemplateHash); the live Pod spec is
// not compared, since Kubernetes and admission webhooks change it.
func templateHash(pool *config.WorkerPool) string {
	b, _ := json.Marshal(pool.PodTemplate)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:10]
}

// plan is one reconcile pass's decisions.
type plan struct {
	desired  int
	reason   string
	create   int
	uncordon []*registry.Worker // cordoned but needed again, or got a sandbox meanwhile
	cordon   []*registry.Worker // empty long enough: stop scheduling, delete next pass
	retire   []*registry.Worker // outdated template: stop scheduling, delete once empty
	delete   []*registry.Worker // cordoned and confirmed empty
	// stale: not Ready, from an outdated podTemplate, never had a Lease (so
	// never hosted a sandbox): deleted at once (e.g. the old template's image
	// did not pull and the template was fixed); waiting for it would only
	// block scale-up and rollover. One that had a Lease may hold sandboxes
	// its stale count misses: it waits, and is retired once Ready.
	stale     []*registry.Worker
	cleanup   []*registry.Worker // Failed/Succeeded Pods
	atMaximum bool               // wanted more, capped by maxWorkers
	// rolloverBlocked: an outdated Worker waits for a replacement that
	// maxWorkers does not allow (it is retired once it is empty).
	rolloverBlocked bool
	// replaces: the outdated Worker the created one replaces (rollover).
	replaces string
}

func makePlan(v poolView, pool *config.WorkerPool, emptySince map[string]time.Time, now time.Time) plan {
	p := plan{cleanup: v.failed}
	hash := templateHash(pool)
	var pending []*registry.Worker
	for _, w := range v.pending {
		if !w.Ready && w.TemplateHash != hash && !w.HasLease {
			p.stale = append(p.stale, w)
		} else {
			pending = append(pending, w)
		}
	}
	v.pending = pending
	p.desired, p.reason = desired(v, pool)
	active := len(v.ready) + len(v.pending)
	total := active + len(v.cordoned)

	// Cordoned Workers: delete once still empty cordonSettle after the
	// cordon; take them back if they got a sandbox, or if capacity is short
	// (cheaper than creating a new Worker). Retired ones (outdated template)
	// are never taken back: they are deleted once their sandboxes are gone.
	short := p.desired - active
	for _, w := range v.cordoned {
		confirmed := !now.Before(w.CordonedAt.Add(cordonSettle))
		switch {
		case w.TemplateHash != hash:
			if confirmed && w.Status.Allocated.Sandboxes == 0 {
				p.delete = append(p.delete, w)
			}
		case w.Status.Allocated.Sandboxes > 0:
			p.uncordon = append(p.uncordon, w)
		case short > 0:
			p.uncordon = append(p.uncordon, w)
			short--
		case confirmed:
			p.delete = append(p.delete, w)
		}
	}

	// Scale up.
	if short > 0 {
		room := pool.MaxWorkers - total
		if pool.MaxWorkers <= 0 {
			room = short
		}
		p.create = max(0, min(short, room))
		p.atMaximum = p.create < short
		return p
	}

	// Template rollover (docs/06-workerscaler.md §8), one Worker at a time, capacity first: a
	// ready Worker from an older podTemplate is retired (no new sandboxes,
	// deleted once empty) when the others cover the desired size without
	// it; otherwise a replacement is created first (one surge Worker, within
	// maxWorkers), and it is retired once the replacement is ready. At
	// maxWorkers an empty one is retired anyway (creates wait a moment for
	// its replacement); a busy one waits. No scale-down meanwhile: the
	// rollover removes Workers itself.
	var old []*registry.Worker
	for _, w := range v.ready {
		if w.TemplateHash != hash {
			old = append(old, w)
		}
	}
	if len(old) > 0 {
		if len(v.pending) > 0 {
			return p // a replacement is starting
		}
		sort.Slice(old, func(i, j int) bool {
			if a, b := old[i].Status.Allocated.Sandboxes, old[j].Status.Allocated.Sandboxes; a != b {
				return a < b // the emptiest first: it is gone soonest
			}
			return old[i].Created.Before(old[j].Created)
		})
		w := old[0]
		room := pool.MaxWorkers <= 0 || total < pool.MaxWorkers
		switch {
		case len(v.ready)-1 >= p.desired:
			p.retire = append(p.retire, w)
		case room:
			p.create, p.replaces = 1, w.Name
		case w.Status.Allocated.Sandboxes == 0:
			p.retire = append(p.retire, w)
		default:
			p.rolloverBlocked = true
		}
		return p
	}

	// Scale down, like the cluster autoscaler: Workers empty for
	// ScaleDownUnneededTime, oldest-empty first, while the ready ones left
	// still meet the desired size. Pending Workers do not count: never remove
	// a working Worker on the hope that a starting one comes up.
	excess := len(v.ready) - p.desired
	unneeded := pool.ScaleDownUnneededTime.Duration
	var idle []*registry.Worker
	for _, w := range v.ready {
		since, ok := emptySince[w.Name]
		if ok && w.Status.Allocated.Sandboxes == 0 && now.Sub(since) >= unneeded {
			idle = append(idle, w)
		}
	}
	sort.Slice(idle, func(i, j int) bool { return emptySince[idle[i].Name].Before(emptySince[idle[j].Name]) })
	for _, w := range idle {
		if excess <= 0 {
			break
		}
		p.cordon = append(p.cordon, w)
		excess--
	}
	return p
}
