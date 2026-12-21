package apiserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/scheduler"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/e2b"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

func (s *Server) createSandbox(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	log := logFrom(r.Context())
	cfg := s.conf() // one configuration for the whole request (hot reload)
	// Second trigger of WorkerScaler (besides its timer): check before the
	// create (pool may already be at its limit) and after it (now counting
	// the new sandbox). Non-blocking and coalesced; the leader acts (docs/06-workerscaler.md §3).
	s.scaler.Kick()
	defer s.scaler.Kick()
	var req e2b.NewSandbox
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err == nil {
		err = json.NewDecoder(bytes.NewReader(body)).Decode(&req)
	}
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	// Every parameter the client sent (ignored ones too), for later
	// troubleshooting; envVars values are cut like credential headers.
	log.Info("create sandbox request", "owner", p.Name, "params", createParams(body))
	tplName := req.TemplateID
	if tplName == "" {
		tplName = cfg.DefaultTemplate
	}
	tpl, ok := cfg.Templates[tplName]
	if !ok {
		log.Info("create sandbox: unknown template", "template", tplName, "owner", p.Name)
		writeE2BError(w, http.StatusBadRequest, "unknown template "+tplName)
		return
	}
	idle, err := idleTimeoutOf(req.Metadata)
	if err == nil {
		err = checkMax("metadata idleTimeout", idle, cfg.MaxTimeoutSeconds)
	}
	var timeout int64 // 0: permanent
	if err == nil {
		timeout, err = createTimeoutOf(req.Timeout, idle, cfg.DefaultTimeoutSeconds, cfg.MaxTimeoutSeconds)
	}
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, err.Error())
		return
	}
	size, err := tpl.Resources() // validated at startup
	if err != nil {
		writeE2BError(w, http.StatusInternalServerError, "template "+tplName+": "+err.Error())
		return
	}

	token, err := randomToken()
	if err != nil {
		writeE2BError(w, http.StatusInternalServerError, err.Error())
		return
	}
	creq := &workerapi.CreateSandboxRequest{
		Owner:            p.Owner,
		Template:         tplName,
		Image:            tpl.Image,
		SandboxResources: size,
		EnvVars:          req.EnvVars,
		Metadata:         req.Metadata,
		EnvdAccessToken:  token,
		ReadyPorts:       tpl.ReadyPorts,
	}
	start := time.Now()
	worker, sb, err := s.scheduleAndCreate(r.Context(), cfg, p, creq)
	took := time.Since(start).Round(time.Millisecond).String()
	if err != nil {
		if errors.Is(err, scheduler.ErrNoCapacity) || workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity) {
			log.Warn("create sandbox: no capacity", "template", tplName, "owner", p.Name, "took", took, "err", err)
			// 503, not 429: SDKs map 429 to a rate-limit error (docs/05-api.md §2.12).
			writeE2BError(w, http.StatusServiceUnavailable, "no worker has enough capacity, retry later")
			return
		}
		if errors.Is(err, errClientGone) {
			log.Info("create sandbox: client went away", "template", tplName, "owner", p.Name, "took", took)
			return
		}
		status := http.StatusInternalServerError
		if workerapi.IsReason(err, workerapi.ReasonInvalidArgument) {
			status = http.StatusBadRequest
		}
		log.Error("create sandbox failed", "template", tplName, "owner", p.Name, "took", took, "err", err)
		writeE2BError(w, status, "create sandbox: "+err.Error())
		return
	}
	// The record makes the sandbox exist for ApiServer (docs/11-sandbox-lifecycle.md §3.1). The
	// sandbox's StartedAt is the Workerlet's clock, the same one its BootTime
	// uses (lost detection); EndAt is ours (the timeout scan's clock).
	now := time.Now()
	var endAt time.Time // zero: permanent (no timeout, only the idle timeout)
	if timeout > 0 {
		endAt = now.Add(time.Duration(timeout) * time.Second)
	}
	rec := &SandboxRecord{
		SandboxID: sb.SandboxID, Owner: p.Owner, KeyName: p.KeyShort, Template: tplName, Image: tpl.Image,
		Worker: worker.Name, SandboxResources: size, Metadata: req.Metadata, EnvdAccessToken: token,
		State: workerapi.StateRunning, StartedAt: sb.StartedAt, IdleTimeoutSeconds: idle,
		EndAt: endAt, LastActiveAt: now,
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	if err := s.records.Create(c, rec); err != nil {
		log.Error("create sandbox: writing its record failed, rolling back", "sandboxID", sb.SandboxID, "worker", worker.Name, "err", err)
		s.bestEffortDelete(worker, sb.SandboxID)
		writeE2BError(w, http.StatusInternalServerError, "create sandbox: record: "+err.Error())
		return
	}
	s.events.Sandbox(EventSandboxCreated, rec, map[string]any{
		"took_ms": time.Since(start).Milliseconds(), "source": sourceOf(w, r), "worker": worker.Name})
	log.Info("sandbox created", "sandboxID", sb.SandboxID, "template", tplName, "worker", worker.Name, "owner", p.Name,
		"took", took, "timeoutSeconds", timeout, "idleTimeoutSeconds", idle)
	writeJSON(w, http.StatusCreated, s.toE2B(rec))
}

// checkMax rejects a timeout above maxTimeoutSeconds: it is not cut down
// silently, the caller learns the limit.
func checkMax(name string, seconds, max int64) error {
	if seconds > max {
		return fmt.Errorf("%s %d is above the maximum of %d seconds", name, seconds, max)
	}
	return nil
}

// createTimeoutOf validates the create's timeout. A negative one means
// permanent (returned as 0: no timeout), which requires an idle timeout so
// that an unused sandbox is still removed (later: paused). 0 is an error.
func createTimeoutOf(given *int64, idle, def, max int64) (int64, error) {
	if given != nil && *given < 0 {
		if idle <= 0 {
			return 0, fmt.Errorf("a permanent sandbox (timeout %d) needs metadata idleTimeout > 0", *given)
		}
		return 0, nil
	}
	return timeoutOf("timeout", given, def, max)
}

// timeoutOf validates a timeout field: not given (nil) gives def (def 0:
// the field is required); given, it must be in 1..max. An explicit 0 or a
// negative value is an error, not "never expire": there is no such thing.
func timeoutOf(name string, given *int64, def, max int64) (int64, error) {
	if given == nil {
		if def <= 0 {
			return 0, fmt.Errorf("%s is required", name)
		}
		return def, nil
	}
	if *given <= 0 {
		return 0, fmt.Errorf("%s must be > 0 seconds (got %d)", name, *given)
	}
	return *given, checkMax(name, *given, max)
}

// idleTimeoutOf reads metadata.idleTimeout (seconds; 0 or absent: none).
func idleTimeoutOf(md map[string]string) (int64, error) {
	v, ok := md["idleTimeout"]
	if !ok || strings.TrimSpace(v) == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("metadata idleTimeout %q: want a whole number of seconds >= 0", v)
	}
	return n, nil
}

// capacityPoll: how often a create waiting for capacity looks again.
const capacityPoll = 500 * time.Millisecond

var errClientGone = errors.New("client went away")

// scheduleAndCreate places and creates the sandbox (docs/02-scheduling-lease.md
// §5.3). When no Worker has room it waits for capacity (WorkerScaler is kicked
// and counts this create as demand, new Workers join, or other sandboxes end)
// instead of failing, until the create deadline: createTimeout (default 120s)
// covers that wait, the image pull and the start. A size that no Worker could
// hold even empty fails at once.
func (s *Server) scheduleAndCreate(parent context.Context, cfg *config.APIServer, p Principal, creq *workerapi.CreateSandboxRequest) (*registry.Worker, *workerapi.Sandbox, error) {
	log := logFrom(parent)
	ctx, cancel := context.WithTimeout(parent, cfg.CreateTimeout.Duration)
	defer cancel()
	start := time.Now()
	waiting := false
	defer func() {
		if waiting {
			s.addWaiting(creq.Requests(), -1)
		}
	}()
	// Workers that did not answer stay excluded for the whole create; a
	// capacity rejection is retried in later rounds (capacity changes).
	suspect := map[string]bool{}
	for round := 0; ; round++ {
		worker, sb, noRoom, err := s.tryCreate(ctx, cfg, p, creq, suspect)
		// A created sandbox is kept even if the client just went away: the
		// caller writes its record (detached from the request), so the
		// timeout or idle timeout reaps it. Dropping it here would leave it
		// running with no record (an orphan nothing deletes).
		if err != nil && parent.Err() != nil {
			return nil, nil, errClientGone
		}
		if !noRoom {
			if waiting && err == nil {
				log.Info("capacity became available", "sandboxID", sb.SandboxID, "worker", worker.Name, "waited", time.Since(start).Round(time.Millisecond).String(), "rounds", round+1)
			}
			return worker, sb, err
		}
		if s.neverFits(creq.SandboxResources) {
			log.Info("sandbox size fits no Worker even when empty", "template", creq.Template, "requests", creq.Requests())
			return nil, nil, scheduler.ErrNoCapacity
		}
		if !waiting {
			waiting = true
			s.addWaiting(creq.Requests(), +1)
			log.Info("no capacity, waiting for a Worker", "template", creq.Template, "requests", creq.Requests(),
				"deadline", cfg.CreateTimeout.Duration.String(), "lastErr", err, "suspect", len(suspect))
		} else if round%20 == 0 { // every ~10s
			log.Info("still waiting for capacity", "template", creq.Template, "waited", time.Since(start).Round(time.Second).String())
		}
		s.scaler.Kick()
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil, nil, errClientGone
			}
			log.Warn("no capacity before the create deadline", "template", creq.Template, "waited", time.Since(start).Round(time.Millisecond).String())
			return nil, nil, scheduler.ErrNoCapacity
		case <-time.After(capacityPoll):
		}
	}
}

// tryCreate is one round over the current Workers (up to maxAttempts).
// noRoom: nothing could take the sandbox now; waiting may help.
func (s *Server) tryCreate(ctx context.Context, cfg *config.APIServer, p Principal, creq *workerapi.CreateSandboxRequest, suspect map[string]bool) (*registry.Worker, *workerapi.Sandbox, bool, error) {
	log := logFrom(ctx)
	cost := creq.Requests()
	exclude := map[string]bool{}
	for n := range suspect {
		exclude[n] = true
	}
	var lastErr error = scheduler.ErrNoCapacity
	for attempt := 0; attempt < cfg.Scheduler.MaxAttempts; attempt++ {
		cands, byName := s.candidates(cfg, creq.Image)
		name, release, err := s.sched.Reserve(cands, scheduler.Request{Cost: cost, Limits: creq.SandboxResources, Exclude: exclude})
		if err != nil {
			if attempt == 0 {
				log.Debug("no Worker fits", "candidates", len(cands), "excluded", len(exclude), "requests", cost)
			}
			break
		}
		worker := byName[name]
		id, err := sandboxid.New(p.KeyShort, worker.ShortID)
		if err != nil {
			release()
			return nil, nil, false, err
		}
		creq.SandboxID = id
		log.Debug("scheduled", "sandboxID", id, "worker", name, "attempt", attempt+1, "cached", slices.Contains(worker.Status.Images, creq.Image),
			"candidates", len(cands), "allocated", worker.Status.Allocated, "allocatable", worker.Status.Allocatable)

		t0 := time.Now()
		resp, err := s.client.Create(ctx, worker.Endpoint(), creq) // bounded by the create deadline
		if err == nil || !errors.As(err, new(*workerclient.RequestError)) {
			s.scaler.ObserveWorker(name) // it answered: its capacity changed or it has news
		}

		var reqErr *workerclient.RequestError
		switch {
		case err == nil:
			// The in-flight cost goes now; the Worker's new capacity follows
			// with the pull. A pick in between may send one create too many
			// there: the Workerlet rejects it and another Worker is tried.
			release()
			log.Debug("worker created sandbox", "sandboxID", id, "worker", name, "took", time.Since(t0).Round(time.Millisecond).String())
			return worker, &resp.Sandbox, false, nil
		case workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity),
			workerapi.IsReason(err, workerapi.ReasonAlreadyExists):
			release()
			log.Info("worker rejected sandbox, retrying elsewhere", "sandboxID", id, "worker", name, "err", err)
		case errors.As(err, &reqErr):
			release()
			if reqErr.Sent {
				// Outcome unknown: the sandbox may exist. Best-effort delete;
				// if that fails too it is an orphan (the Workerlet has no timer).
				go s.bestEffortDelete(worker, id)
			}
			if ctx.Err() != nil {
				return nil, nil, false, scheduler.ErrNoCapacity
			}
			suspect[name] = true
			log.Warn("worker request failed, retrying elsewhere", "sandboxID", id, "worker", name, "sent", reqErr.Sent, "err", err)
		default:
			release()
			return nil, nil, false, err
		}
		exclude[name] = true
		lastErr = err
	}
	if errors.Is(lastErr, scheduler.ErrNoCapacity) || workerapi.IsReason(lastErr, workerapi.ReasonInsufficientCapacity) ||
		workerapi.IsReason(lastErr, workerapi.ReasonAlreadyExists) {
		return nil, nil, true, lastErr
	}
	var reqErr *workerclient.RequestError
	if errors.As(lastErr, &reqErr) {
		return nil, nil, true, lastErr // Workers unreachable: wait, they may recover or be replaced
	}
	return nil, nil, false, lastErr
}

// neverFits: even an empty Worker of every size seen could not hold the
// sandbox (its requests above a Worker's allocatable, or its limits above a
// Worker's maxLimit), so new Workers from the same pools would not either.
// With no Worker known yet, wait: the pool's first Worker is coming.
func (s *Server) neverFits(r workerapi.SandboxResources) bool {
	known := false
	for _, w := range s.Workers() {
		st := w.Status
		if !w.HasLease || st.Allocatable == (workerapi.Resources{}) {
			continue
		}
		known = true
		if st.Allocatable.Fits(r.Requests()) && r.LimitsWithin(st.MaxLimit) {
			return false
		}
	}
	return known
}

// candidates: every schedulable Worker (any Worker runs any template; it
// pulls the image on first use). Cached tells whether the image is already
// there, which the scheduler prefers.
func (s *Server) candidates(cfg *config.APIServer, image string) ([]scheduler.Candidate, map[string]*registry.Worker) {
	byName := map[string]*registry.Worker{}
	var cands []scheduler.Candidate
	for _, w := range s.Workers() {
		if !w.Schedulable() {
			continue
		}
		byName[w.Name] = w
		cands = append(cands, scheduler.Candidate{Name: w.Name, Status: w.Status, Cached: slices.Contains(w.Status.Images, image)})
	}
	return cands, byName
}

func (s *Server) bestEffortDelete(w *registry.Worker, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.conf().WorkerTimeout.Duration)
	defer cancel()
	if err := s.client.Delete(ctx, w.Endpoint(), id); err != nil && !workerapi.IsReason(err, workerapi.ReasonNotFound) {
		slog.Warn("best-effort delete failed", "sandboxID", id, "worker", w.Name, "err", err)
		return
	}
	slog.Info("best-effort delete done", "sandboxID", id, "worker", w.Name)
	s.scaler.ObserveWorker(w.Name)
}

// lookup reads an owned sandbox's record from the API (fresh: another
// replica may have changed it a moment ago). Anything not owned by the
// caller is reported as not found.
func (s *Server) lookup(ctx context.Context, owner, id string) (*SandboxRecord, int) {
	if _, err := sandboxid.Parse(id); err != nil {
		return nil, http.StatusNotFound
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rec, err := s.records.Get(c, id)
	if err != nil {
		logFrom(ctx).Warn("read sandbox record failed", "sandboxID", id, "err", err)
		return nil, http.StatusBadGateway
	}
	if rec == nil || rec.Owner != owner {
		return nil, http.StatusNotFound
	}
	s.life.touch(id)
	return rec, 0
}

// verify asks the sandbox's Workerlet whether it still exists (connect,
// set_timeout): a sandbox that exited on its own is found here (docs/11-sandbox-lifecycle.md §3.6).
// On failure it returns the status code and the error message.
func (s *Server) verify(ctx context.Context, rec *SandboxRecord) (int, string) {
	id := rec.SandboxID
	worker, ok := s.reg.Get(rec.Worker)
	if !ok {
		s.life.lostOnAccess(id, LostWorkerNotFound, "")
		return http.StatusNotFound, goneMessage(id, "")
	}
	if !worker.Routable() {
		return http.StatusBadGateway, "worker of sandbox " + id + " unreachable"
	}
	c, cancel := context.WithTimeout(ctx, s.conf().WorkerTimeout.Duration)
	defer cancel()
	if _, err := s.client.Get(c, worker.Endpoint(), id); err != nil {
		if workerapi.IsReason(err, workerapi.ReasonNotFound) {
			exit := workerapi.ExitOf(err)
			s.life.lostOnAccess(id, LostNotFound, exit)
			return http.StatusNotFound, goneMessage(id, exit)
		}
		return http.StatusBadGateway, "worker of sandbox " + id + " unreachable: " + err.Error()
	}
	return 0, ""
}

func (s *Server) getSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return
	}
	writeJSON(w, http.StatusOK, s.toDetail(rec))
}

func (s *Server) listSandboxes(w http.ResponseWriter, r *http.Request) {
	owner := principalFrom(r.Context()).Owner
	filter, err := url.ParseQuery(r.URL.Query().Get("metadata"))
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, "invalid metadata filter")
		return
	}
	// state may repeat (state=running&state=paused) or be comma-separated;
	// only running sandboxes exist for now.
	if states := r.URL.Query()["state"]; len(states) > 0 {
		running := false
		for _, v := range states {
			for _, st := range strings.Split(v, ",") {
				running = running || strings.TrimSpace(st) == string(e2b.StateRunning)
			}
		}
		if !running {
			writeJSON(w, http.StatusOK, []e2b.ListedSandbox{})
			return
		}
	}
	q := r.URL.Query()
	tpl := q.Get("template")
	var after time.Time
	if v := q.Get("startedAfter"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeE2BError(w, http.StatusBadRequest, "invalid startedAfter "+v)
			return
		}
		after = t
	}
	recs := s.records.List(func(rec *SandboxRecord) bool {
		return rec.Owner == owner && matchMetadata(rec.Metadata, filter) &&
			(tpl == "" || rec.Template == tpl) && (after.IsZero() || rec.StartedAt.After(after))
	})
	w.Header().Set("X-Total-Running", strconv.Itoa(len(recs)))
	// v2 order: startedAt, newest first unless order=asc; then by ID.
	asc := q.Get("order") == "asc"
	sort.Slice(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.After(b.StartedAt) != asc
		}
		return a.SandboxID < b.SandboxID
	})
	// Pages (v2, or when asked): limit 1–100 (default 100), nextToken is
	// the last sandbox ID of the previous page.
	if strings.HasPrefix(r.URL.Path, e2bBase+"/v2/") || q.Has("limit") || q.Has("nextToken") {
		limit := 100
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				writeE2BError(w, http.StatusBadRequest, "limit must be 1-100")
				return
			}
			limit = n
		}
		if tok := q.Get("nextToken"); tok != "" {
			for i, rec := range recs {
				if rec.SandboxID == tok {
					recs = recs[i+1:]
					break
				}
			}
		}
		if len(recs) > limit {
			recs = recs[:limit]
			w.Header().Set("X-Next-Token", recs[limit-1].SandboxID)
		}
	}
	out := make([]e2b.ListedSandbox, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.toListed(rec))
	}
	writeJSON(w, http.StatusOK, out)
}

func matchMetadata(md map[string]string, filter url.Values) bool {
	for k := range filter {
		if md[k] != filter.Get(k) {
			return false
		}
	}
	return true
}

func (s *Server) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return
	}
	if err := s.life.kill(r.Context(), rec, KillRequest, sourceOf(w, r)); err != nil {
		writeE2BError(w, http.StatusBadGateway, "delete sandbox: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setTimeout(w http.ResponseWriter, r *http.Request) {
	var req e2b.TimeoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeE2BError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	seconds, err := timeoutOf("timeout", req.Timeout, 0, s.conf().MaxTimeoutSeconds)
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.applyTimeout(w, r, seconds, false) != nil {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	var req e2b.RefreshRequest
	_ = json.NewDecoder(r.Body).Decode(&req) // body is optional
	cfg := s.conf()
	seconds, err := timeoutOf("duration", req.Duration, cfg.DefaultTimeoutSeconds, cfg.MaxTimeoutSeconds)
	if err != nil {
		writeE2BError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.applyTimeout(w, r, seconds, false) != nil {
		w.WriteHeader(http.StatusNoContent)
	}
}

// connect returns a running sandbox, optionally extending its timeout.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	var req e2b.ConnectRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Timeout != nil {
		seconds, err := timeoutOf("timeout", req.Timeout, 0, s.conf().MaxTimeoutSeconds)
		if err != nil {
			writeE2BError(w, http.StatusBadRequest, err.Error())
			return
		}
		if rec := s.applyTimeout(w, r, seconds, true); rec != nil {
			writeJSON(w, http.StatusOK, s.toE2B(rec))
		}
		return
	}
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return
	}
	if code, msg := s.verify(r.Context(), rec); code != 0 {
		writeE2BError(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, s.toE2B(rec))
}

// applyTimeout restarts the timeout from now (E2B semantics) with seconds
// validated by timeoutOf, and writes the error response itself; nil on
// failure. extendOnly (connect, as in E2B) never brings the end closer: a
// later end, or no end (permanent), stays. set_timeout and refresh may
// shorten it, and give a permanent sandbox an end.
func (s *Server) applyTimeout(w http.ResponseWriter, r *http.Request, seconds int64, extendOnly bool) *SandboxRecord {
	id := r.PathValue("id")
	rec, code := s.lookup(r.Context(), principalFrom(r.Context()).Owner, id)
	if code != 0 {
		writeE2BError(w, code, "sandbox "+id+" not found")
		return nil
	}
	if code, msg := s.verify(r.Context(), rec); code != 0 {
		writeE2BError(w, code, msg)
		return nil
	}
	endAt := time.Now().Add(time.Duration(seconds) * time.Second)
	if extendOnly && (rec.EndAt.IsZero() || !endAt.After(rec.EndAt)) {
		return rec
	}
	c, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.records.SetEndAt(c, id, endAt); err != nil {
		writeE2BError(w, http.StatusBadGateway, "set timeout: "+err.Error())
		return nil
	}
	rec.EndAt = endAt
	s.events.Sandbox(EventSandboxUpdated, rec, map[string]any{
		"set_timeout": endAt.UTC().Format(time.RFC3339), "source": sourceOf(w, r), "worker": rec.Worker})
	return rec
}

func (s *Server) toE2B(rec *SandboxRecord) e2b.Sandbox {
	id, _ := sandboxid.Parse(rec.SandboxID)
	return e2b.Sandbox{
		SandboxID:       rec.SandboxID,
		TemplateID:      rec.Template,
		ClientID:        id.WorkerShortID,
		EnvdVersion:     s.conf().EnvdVersion,
		EnvdAccessToken: rec.EnvdAccessToken,
	}
}

func (s *Server) toListed(rec *SandboxRecord) e2b.ListedSandbox {
	id, _ := sandboxid.Parse(rec.SandboxID)
	return e2b.ListedSandbox{
		SandboxID:   rec.SandboxID,
		TemplateID:  rec.Template,
		ClientID:    id.WorkerShortID,
		CPUCount:    (rec.CPULimitMilli + 999) / 1000, // vCPUs the sandbox sees (from the quota)
		MemoryMB:    rec.MemoryLimitMiB,
		DiskSizeMB:  rec.EphemeralStorageLimitMiB, // writable layer size (template, default 5Gi)
		EnvdVersion: s.conf().EnvdVersion,
		Metadata:    rec.Metadata,
		StartedAt:   rec.StartedAt,
		EndAt:       endAtOf(rec),
		State:       e2b.StateRunning,
	}
}

// permanentEndAt: the endAt shown for a permanent sandbox (SDKs require a
// time): far enough to read as "never".
const permanentEndAt = 100 * 365 * 24 * time.Hour

func endAtOf(rec *SandboxRecord) time.Time {
	if rec.EndAt.IsZero() {
		return rec.StartedAt.Add(permanentEndAt)
	}
	return rec.EndAt
}

func (s *Server) toDetail(rec *SandboxRecord) e2b.SandboxDetail {
	return e2b.SandboxDetail{ListedSandbox: s.toListed(rec), EnvdAccessToken: rec.EnvdAccessToken}
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
