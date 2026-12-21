// Package apiserver implements the E2B-compatible ApiServer: authentication,
// scheduling with retries, the sandbox cache, Lease updates and the data-plane
// proxy. See docs/01-architecture.md.
package apiserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"net/http"
	"sync"
	"sync/atomic"

	"k8s.io/client-go/kubernetes"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/scheduler"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/e2b"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/leaderstate"
	"github.com/agent-sandbox/agent-sandbox/pkg/version"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerscaler"
)

const (
	e2bBase    = "/api/e2b"
	routerBase = "/sandboxes/router/"
)

type Server struct {
	cfgp     atomic.Pointer[config.APIServer] // swapped by Reload (hot reload)
	keys     *KeyStore
	reg      *registry.Registry
	sched    *scheduler.Scheduler
	client   *workerclient.Client
	records  *RecordStore
	events   *Events
	life     *lifecycle
	elector  *leader.Elector
	state    *leaderstate.Store // what only the leader produces (action history, last scan)
	kube     kubernetes.Interface
	cfgStore *config.Store // config API writes; nil: read-only
	uiDir    string        // built web console, served at /ui/ (ui.go)
	proxy    http.Handler
	token    string
	// scaler is WorkerScaler, responsible for the Workers (their view,
	// Leases, events, images, pool sizes). ApiServer schedules on its view
	// and tells it after each interaction with a Worker (ObserveWorker).
	scaler *workerscaler.Scaler

	reloadMu sync.Mutex
	draining atomic.Bool // shutting down: /readyz fails, the Service drops this replica

	waitMu  sync.Mutex
	waiting workerapi.Resources // requests of creates waiting for capacity (WorkerScaler demand)
}

func New(cfg *config.APIServer, kube kubernetes.Interface, keys *KeyStore, internalToken string, elector *leader.Elector) *Server {
	reg := registry.New(kube, cfg.Namespace)
	s := &Server{
		keys:    keys,
		reg:     reg,
		sched:   scheduler.New(scheduler.Strategy(cfg.Scheduler.Strategy), cfg.Scheduler.TopK),
		client:  workerclient.New(internalToken), // timeouts per call, from the current config
		token:   internalToken,
		records: NewRecordStore(kube, cfg.Namespace),
		events:  NewEvents(kube, cfg.Namespace),
		elector: elector,
		state:   leaderstate.New(kube, cfg.Namespace, leaderstate.Name(cfg.LeaderLeaseName)),
		kube:    kube,
	}
	s.cfgp.Store(cfg)
	s.scaler = workerscaler.New(kube, cfg.Namespace, reg, s.client, s, elector)
	s.scaler.SetState(s.state)
	s.life = newLifecycle(s)
	s.proxy = newDataPlaneProxy(reg, internalToken, s.life)
	return s
}

// Start syncs the informers (Workers, their Leases, sandbox records) and
// runs the lifecycle loop (docs/11-sandbox-lifecycle.md) and WorkerScaler until
// ctx is done. WorkerScaler pulls a Worker after each interaction with it,
// when it becomes Ready, and (leader) in its sequential periodic sync.
func (s *Server) Start(ctx context.Context) error {
	if err := s.reg.Start(ctx); err != nil {
		return err
	}
	if err := s.records.Start(ctx); err != nil {
		return err
	}
	safe.Go("lifecycle", func() { s.life.run(ctx) })
	// Always running: it observes (status API), keeps the Worker view and
	// acts on pool sizes only when workerScaler.enabled.
	safe.Go("workerscaler", func() { s.scaler.Run(ctx) })
	return nil
}

// DeleteSandboxesByWorker drops the records of the sandboxes on a Worker
// that went away (WorkerScaler decides; docs/06-workerscaler.md §7).
func (s *Server) DeleteSandboxesByWorker(worker, reason string) (int, error) {
	return s.life.deleteByWorker(worker, reason)
}

// WorkerEvent records a Kubernetes Event about a Worker (WorkerScaler).
func (s *Server) WorkerEvent(typ, worker, key string, data map[string]any) {
	s.events.Worker(typ, worker, key, data)
}

// Workers is WorkerScaler's Worker view, which scheduling uses.
func (s *Server) Workers() []*registry.Worker { return s.scaler.Workers() }

// Config is the current configuration. Read it on every use, not once:
// Reload swaps it while the server runs.
func (s *Server) Config() *config.APIServer { return s.cfgp.Load() }

func (s *Server) conf() *config.APIServer { return s.cfgp.Load() }

// Reload applies a new configuration (config.WatchAPIServer): templates,
// scheduler policy, timeouts and WorkerScaler settings take
// effect at once; restart-only settings are reported by the watcher.
func (s *Server) Reload(cfg *config.APIServer) {
	s.reloadMu.Lock() // config and scheduler policy change together
	defer s.reloadMu.Unlock()
	s.cfgp.Store(cfg)
	s.sched.SetPolicy(scheduler.Strategy(cfg.Scheduler.Strategy), cfg.Scheduler.TopK)
	// WorkerScaler applies pool changes and sends changed template images
	// to the Workers on its next pass: now.
	s.scaler.Kick()
}

// SetDraining makes /readyz fail (graceful shutdown: stop getting new
// requests while the ones in progress finish).
func (s *Server) SetDraining() { s.draining.Store(true) }

// Waiting is the summed requests of creates on this replica that wait for
// capacity: WorkerScaler adds it to the demand, so a pool scales up (from
// zero too) for sandboxes that do not fit anywhere yet.
func (s *Server) Waiting() workerapi.Resources {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	return s.waiting
}

func (s *Server) addWaiting(r workerapi.Resources, sign int64) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if sign > 0 {
		s.waiting = s.waiting.Add(r)
	} else {
		s.waiting = s.waiting.Sub(r)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := s.keys.requireAPIKey
	mux.HandleFunc("POST "+e2bBase+"/sandboxes", auth(s.createSandbox))
	// SDKs since 2025 create and connect through /v2 (same fields; envd access is always secured).
	mux.HandleFunc("POST "+e2bBase+"/v2/sandboxes", auth(s.createSandbox))
	mux.HandleFunc("POST "+e2bBase+"/v2/sandboxes/{id}/connect", auth(s.connect))
	mux.HandleFunc("GET "+e2bBase+"/sandboxes", auth(s.listSandboxes))
	mux.HandleFunc("GET "+e2bBase+"/v2/sandboxes", auth(s.listSandboxes))
	mux.HandleFunc("GET "+e2bBase+"/sandboxes/{id}", auth(s.getSandbox))
	mux.HandleFunc("DELETE "+e2bBase+"/sandboxes/{id}", auth(s.deleteSandbox))
	mux.HandleFunc("POST "+e2bBase+"/sandboxes/{id}/timeout", auth(s.setTimeout))
	mux.HandleFunc("POST "+e2bBase+"/sandboxes/{id}/refreshes", auth(s.refresh))
	mux.HandleFunc("POST "+e2bBase+"/sandboxes/{id}/connect", auth(s.connect))
	mux.HandleFunc("GET "+e2bBase+"/sandboxes/{id}/logs", auth(s.sandboxLogs))
	mux.HandleFunc("GET "+e2bBase+"/sandboxes/{id}/metrics", auth(s.sandboxMetrics))
	mux.HandleFunc("GET "+e2bBase+"/sandboxes/metrics", auth(s.sandboxesMetrics))
	mux.HandleFunc("GET "+e2bBase+"/events/sandboxes", auth(s.sandboxEvents))
	mux.HandleFunc("GET "+e2bBase+"/events/sandboxes/{id}", auth(s.sandboxEvents))
	mux.HandleFunc("GET "+e2bBase+"/v2/sandboxes/{id}/logs", auth(s.sandboxLogs))
	for _, p := range []string{"/pause", "/resume", "/snapshots"} {
		mux.HandleFunc(e2bBase+"/sandboxes/{id}"+p, auth(notImplemented))
	}
	// Data plane: no API key (SDKs do not send it to envd); envd checks X-Access-Token.
	mux.Handle(routerBase, s.proxy)
	// Liveness; the body names the build (shown by the web console).
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version.Version})
	})
	// E2B's GET /health: 503 while draining (shutting down).
	mux.HandleFunc("GET "+e2bBase+"/health", func(w http.ResponseWriter, _ *http.Request) {
		if s.draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("Health check successful"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.draining.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	// Operators: same internal token as the Workerlets (docs/05-api.md §5).
	mux.HandleFunc("GET /admin/v1/workerscaler", s.requireInternalToken(s.scalerStatus))
	s.registerAdminAPI(mux)
	s.registerConfigAPI(mux)
	registerUI(mux, s.uiDir)
	return accessLog(mux)
}

func (s *Server) requireInternalToken(next http.HandlerFunc) http.HandlerFunc {
	want := []byte(s.token)
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(workerapi.TokenHeader)), want) != 1 {
			writeE2BError(w, http.StatusUnauthorized, "missing or invalid "+workerapi.TokenHeader)
			return
		}
		next(w, r)
	}
}

// scalerStatusResponse is the WorkerScaler status plus what the leader and
// its Lease say (docs/05-api.md §5.1).
type scalerStatusResponse struct {
	workerscaler.Status
	LeaderInfo    *leader.Info   `json:"leaderInfo,omitempty"`
	LifecycleScan *LifecycleScan `json:"lifecycleScan,omitempty"`
}

func (s *Server) scalerStatus(w http.ResponseWriter, r *http.Request) {
	resp := scalerStatusResponse{Status: s.scaler.Status(r.Context())}
	if info, err := s.elector.Info(r.Context()); err == nil {
		resp.LeaderInfo = info
	}
	if ann, err := s.state.Get(r.Context()); err == nil {
		var sc LifecycleScan
		if json.Unmarshal([]byte(ann[leaderstate.KeyLifecycleScan]), &sc) == nil && !sc.At.IsZero() {
			resp.LifecycleScan = &sc
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func notImplemented(w http.ResponseWriter, _ *http.Request) {
	writeE2BError(w, http.StatusNotImplemented, "pause/resume/snapshot are not supported yet")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeE2BError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, e2b.Error{Code: status, Message: msg})
}
