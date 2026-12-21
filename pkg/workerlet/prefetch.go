package workerlet

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/imagecache"
)

// A failed prefetch is retried with a growing delay, like the kubelet's image
// pull back-off: 10s, 20s, ... up to 5 minutes, only for the failed images,
// until they succeed or a new list arrives (which starts over). Nothing runs
// on a timer otherwise: rounds start when a list arrives.
const (
	retryFirst = 10 * time.Second
	retryMax   = 5 * time.Minute
)

// Prefetcher keeps the images ApiServer lists (PUT /internal/v1/images:
// every template's image) cached on this Worker, in the background: one
// pull at a time; a create that needs an image being prefetched joins that
// pull (the cache merges pulls of one digest); listed images are never
// evicted; it stops pulling when the cache is at its cap. Around each round
// it removes what the list no longer wants and no sandbox uses
// (imagecache.RemoveUnwanted): before, to make room; after, the old version
// of a tag that now points elsewhere. It never blocks readiness or creates.
type Prefetcher struct {
	store     *imagecache.Store
	anomalies *Anomalies
	wake      chan struct{}
	retry     [2]time.Duration // first and maximum retry delay

	mu       sync.Mutex
	desired  []string
	state    map[string]*workerapi.ImageState
	resolved map[string]string // ref -> digest it resolved to in the last round
}

// NewPrefetcher: images that cannot be prefetched (cache full, pull failed)
// are recorded in anomalies, once per change of their state.
func NewPrefetcher(store *imagecache.Store, anomalies *Anomalies) *Prefetcher {
	return &Prefetcher{store: store, anomalies: anomalies, wake: make(chan struct{}, 1), retry: [2]time.Duration{retryFirst, retryMax}, state: map[string]*workerapi.ImageState{}, resolved: map[string]string{}}
}

// Set replaces the list (idempotent: sending the same list again is harmless).
func (p *Prefetcher) Set(images []string) {
	seen := map[string]bool{}
	var list []string
	for _, r := range images {
		if r != "" && !seen[r] {
			seen[r] = true
			list = append(list, r)
		}
	}
	p.mu.Lock()
	p.desired = list
	state := map[string]*workerapi.ImageState{}
	for _, r := range list {
		if st, ok := p.state[r]; ok {
			state[r] = st
		} else {
			state[r] = &workerapi.ImageState{Ref: r, State: "pending"}
		}
	}
	p.state = state
	for r := range p.resolved {
		if !seen[r] {
			delete(p.resolved, r)
		}
	}
	p.mu.Unlock()
	p.updateKeep()
	slog.Info("prefetch list set", "images", len(list))
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Prefetcher) Status() workerapi.ImagesStatus {
	used, max := p.store.Usage()
	st := workerapi.ImagesStatus{CacheBytes: used, MaxBytes: max, Desired: []workerapi.ImageState{}, Cached: []string{}}
	p.mu.Lock()
	for _, r := range p.desired {
		st.Desired = append(st.Desired, *p.state[r])
	}
	p.mu.Unlock()
	for _, img := range p.store.List() {
		st.Cached = append(st.Cached, img.Refs...)
	}
	return st
}

func (p *Prefetcher) Run(ctx context.Context) {
	var retry <-chan time.Time // set while images are failed
	delay := p.retry[0]
	for {
		failedOnly := false
		select {
		case <-ctx.Done():
			return
		case <-p.wake: // a new list: all of it, backoff starts over
			delay = p.retry[0]
		case <-retry:
			failedOnly = true
		}
		retry = nil
		_ = safe.Call("prefetch", func() error { p.round(ctx, failedOnly); return nil })
		if p.hasFailed() {
			retry = time.After(delay)
			delay = min(delay*2, p.retry[1])
		}
	}
}

func (p *Prefetcher) hasFailed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.desired {
		if p.state[r].State == "failed" {
			return true
		}
	}
	return false
}

// round pulls the listed images that are missing; with failedOnly, only those
// that failed in an earlier round (a retry).
func (p *Prefetcher) round(ctx context.Context, failedOnly bool) {
	p.mu.Lock()
	list := append([]string{}, p.desired...)
	p.mu.Unlock()
	p.store.RemoveUnwanted() // before: room for the listed images
	defer func() {
		p.updateKeep() // tags may resolve to new digests now
		p.store.RemoveUnwanted()
	}()
	for _, ref := range list {
		if ctx.Err() != nil {
			return
		}
		if failedOnly && !p.is(ref, "failed") {
			continue
		}
		prev := p.set(ref, "pulling", "")
		if used, max := p.store.Usage(); max > 0 && used >= max && !p.cached(ref) {
			p.set(ref, "skipped", "image cache at its cap")
			msg := fmt.Sprintf("image cache at its cap (%d/%d MiB)", used>>20, max>>20)
			if prev != "skipped" {
				p.anomalies.Record(workerapi.WorkerAnomaly{Kind: workerapi.AnomalyImageCacheFull, Image: ref, Message: msg})
			} else {
				slog.Debug("prefetch still skipped: image cache at its cap", "ref", ref)
			}
			continue
		}
		t0 := time.Now()
		img, err := p.store.Ensure(ctx, ref) // joins a pull already running for a create
		if err != nil {
			p.set(ref, "failed", err.Error())
			if prev != "failed" {
				p.anomalies.Record(workerapi.WorkerAnomaly{Kind: workerapi.AnomalyImagePrefetchFail, Image: ref, Message: err.Error()})
			} else {
				slog.Warn("prefetch failed again", "ref", ref, "err", err)
			}
			continue
		}
		p.set(ref, "cached", "")
		p.mu.Lock()
		p.resolved[ref] = img.Digest
		p.mu.Unlock()
		if img.Pulled {
			slog.Info("prefetched", "ref", ref, "digest", img.Digest, "took", time.Since(t0).Round(time.Millisecond).String())
		}
	}
}

// Skipped lists the images not pulled because the cache is at its cap.
func (p *Prefetcher) Skipped() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, r := range p.desired {
		if p.state[r].State == "skipped" {
			out = append(out, r)
		}
	}
	return out
}

// updateKeep tells the cache what the list wants: the resolved digests,
// and by name the refs not resolved yet.
func (p *Prefetcher) updateKeep() {
	p.mu.Lock()
	var digests, unresolved []string
	for _, r := range p.desired {
		if d, ok := p.resolved[r]; ok {
			digests = append(digests, d)
		} else {
			unresolved = append(unresolved, r)
		}
	}
	p.mu.Unlock()
	p.store.SetKeep(digests, unresolved)
}

func (p *Prefetcher) cached(ref string) bool {
	for _, img := range p.store.List() {
		for _, r := range img.Refs {
			if r == ref {
				return true
			}
		}
	}
	return false
}

func (p *Prefetcher) is(ref, state string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.state[ref]
	return ok && st.State == state
}

// set changes ref's state and returns the previous one.
func (p *Prefetcher) set(ref, state, errMsg string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.state[ref]
	if !ok {
		return ""
	}
	prev := st.State
	st.State, st.Error = state, errMsg
	return prev
}
