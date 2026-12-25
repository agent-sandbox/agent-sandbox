// Package workerlet manages the sandboxes of one Worker.
// See docs/03-workerlet.md.
package workerlet

import (
	"context"
	"errors"
	"fmt"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"github.com/agent-sandbox/agent-sandbox/pkg/version"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/admission"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/imagecache"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/network"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/sandboxlog"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Images is the template image cache (imagecache.Store).
type Images interface {
	// Acquire returns the image, pulled if needed, pinned until Unpin.
	Acquire(ctx context.Context, ref string) (*imagecache.Image, error)
	Unpin(digest string)
	List() []imagecache.Image
	Usage() (used, max int64)
}

type Manager struct {
	cfg         *config.Workerlet
	workerShort string
	ledger      *admission.Ledger
	rt          runtime.Runtime
	net         network.Network
	images      Images // nil: the fake runtime needs no image

	// imageSig and imageGen: the image part of the last status (cache
	// usage, cached and skipped images) and how often it changed. Status
	// adds imageGen to the ledger's ObservedAt, so a status whose image part
	// changed is newer and reaches the Worker Lease (docs/03-workerlet.md §4).
	imageMu  sync.Mutex
	imageSig string
	imageGen uint64

	mu        sync.Mutex
	sandboxes map[string]*sandbox
	draining  bool // WorkerScaler is about to delete this Worker: no new sandboxes
	bootTime  time.Time

	// Host facts for info and metrics (SetHost; zero with the fake runtime).
	runscVersion string
	cgMounts     []cgroup.Mount
	cgVersion    int
	// wm and sbxMetrics are the latest samples of the Worker and of each
	// running sandbox (RunWorkerMetrics), replaced as a whole every round.
	wmMu       sync.Mutex
	wm         *workerapi.WorkerMetrics
	sbxMetrics map[string]workerapi.SandboxMetrics

	// exited remembers sandboxes that exited on their own, for a while: a
	// later request learns how they ended (NotFound with Exit).
	prefetch *Prefetcher // nil: no image cache (SetPrefetcher)
	// anomalies: what WorkerScaler pulls with the status (sandbox exits, ...).
	anomalies *Anomalies

	exitMu sync.Mutex
	exited map[string]exitRecord
}

type exitRecord struct {
	at     time.Time
	exit   string
	detail string // for the message; optional
}

// exitMemory: how long a sandbox that exited on its own or was evicted is
// remembered.
const exitMemory = time.Hour

// notFound is the NotFound error for id, with how it ended if it exited
// on its own recently.
func (m *Manager) notFound(id string) error {
	m.exitMu.Lock()
	rec, ok := m.exited[id]
	m.exitMu.Unlock()
	if ok {
		return &workerapi.Error{Reason: workerapi.ReasonNotFound, Exit: rec.exit,
			Message: workerapi.ExitMessage(id, rec.exit) + rec.detail + " at " + rec.at.UTC().Format(time.RFC3339)}
	}
	return workerapi.Errorf(workerapi.ReasonNotFound, "sandbox %s not found", id)
}

func (m *Manager) rememberExit(id, exit, detail string) {
	now := time.Now()
	m.exitMu.Lock()
	defer m.exitMu.Unlock()
	if m.exited == nil {
		m.exited = map[string]exitRecord{}
	}
	for k, r := range m.exited {
		if now.Sub(r.at) > exitMemory {
			delete(m.exited, k)
		}
	}
	m.exited[id] = exitRecord{at: now, exit: exit, detail: detail}
}

// SetHost records what info and metrics need: the runsc version and the
// cgroup mounts (cmd/workerlet, after preparing the host).
func (m *Manager) SetHost(runscVersion string, mounts []cgroup.Mount, version int) {
	m.runscVersion, m.cgMounts, m.cgVersion = runscVersion, mounts, version
}

// SetPrefetcher lets Status report images skipped for lack of cache space.
func (m *Manager) SetPrefetcher(p *Prefetcher) { m.prefetch = p }

// Info describes this Workerlet (GET /internal/v1/info).
func (m *Manager) Info() workerapi.WorkerInfo {
	f := []string{workerapi.FeatureLogs, workerapi.FeatureDrain, workerapi.FeatureStatus, workerapi.FeatureWorkerMetrics}
	if m.cgVersion != 0 {
		f = append(f, workerapi.FeatureMetrics)
	}
	if m.images != nil {
		f = append(f, workerapi.FeatureImages)
	}
	return workerapi.WorkerInfo{Version: version.Version, RunscVersion: m.runscVersion, CgroupVersion: m.cgVersion,
		BootTime: m.bootTime, Features: f}
}

// allocatedBytes sums the allocated blocks under dir (sparse files count
// for what they use).
func allocatedBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				n += int64(st.Blocks) * 512
			} else {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

type sandbox struct {
	mu        sync.Mutex
	info      workerapi.Sandbox
	inst      runtime.Instance
	ep        network.Endpoint
	transport *http.Transport
	image     string // pinned image digest, released on destroy
	// cancel aborts a create in progress (destroy, or the sandbox exiting).
	cancel context.CancelCauseFunc
	// startDone is closed once start() has returned; destroy waits for it.
	startDone chan struct{}
	// removed is set by destroy. Resources that start() attaches after it
	// are released by start() itself, since destroy runs only once.
	removed  bool
	teardown sync.Once
}

var (
	errRemoved = workerapi.Errorf(workerapi.ReasonNotFound, "sandbox was deleted while being created")
	errExited  = workerapi.Errorf(workerapi.ReasonInternal, "sandbox exited while being created (see the Workerlet log for its output)")
)

func NewManager(cfg *config.Workerlet, ledger *admission.Ledger, rt runtime.Runtime, net network.Network, images Images) *Manager {
	return &Manager{
		cfg:         cfg,
		workerShort: workerShort(cfg.PodName),
		ledger:      ledger,
		rt:          rt,
		net:         net,
		images:      images,
		sandboxes:   map[string]*sandbox{},
		bootTime:    time.Now().UTC().Truncate(time.Millisecond),
		anomalies:   NewAnomalies(),
	}
}

// Anomalies is this Worker's anomaly log (shared with the Prefetcher).
func (m *Manager) Anomalies() *Anomalies { return m.anomalies }

// StatusSince is GET /internal/v1/status: the status, and the anomalies
// after since if boot is this process's BootTime (else all retained ones).
func (m *Manager) StatusSince(boot time.Time, since uint64) workerapi.StatusResponse {
	if !boot.Equal(m.bootTime) {
		since = 0
	}
	return workerapi.StatusResponse{Status: m.Status(), Anomalies: m.anomalies.Since(since)}
}

func workerShort(podName string) string {
	id, _ := sandboxid.WorkerShortID(podName) // checked at startup (cmd/workerlet)
	return id
}

// Cleanup removes state left by a previous Workerlet process. A restarted
// Workerlet container has lost all its sandboxes (docs/03-workerlet.md §3).
func (m *Manager) Cleanup(ctx context.Context) error {
	if err := m.rt.Cleanup(ctx); err != nil {
		return err
	}
	if err := m.net.Init(ctx); err != nil {
		return err
	}
	if err := os.RemoveAll(m.cfg.StateDir); err != nil {
		return err
	}
	return os.MkdirAll(m.cfg.StateDir, 0o700)
}

// maxReportedImages bounds WorkerStatus.Images (it is copied into the
// Worker Lease after every interaction).
const maxReportedImages = 50

func (m *Manager) Status() workerapi.WorkerStatus {
	st := m.ledger.Status()
	st.BootTime = m.bootTime
	if m.images != nil {
		used, max := m.images.Usage()
		st.ImageCache = &workerapi.ImageCacheStatus{UsedBytes: used, MaxBytes: max}
		if m.prefetch != nil {
			st.ImageCache.Skipped = m.prefetch.Skipped()
		}
		for _, img := range m.images.List() {
			for _, ref := range img.Refs {
				if len(st.Images) < maxReportedImages {
					st.Images = append(st.Images, ref)
				}
			}
		}
	}
	st.ObservedAt += m.imageChanges(st)
	return st
}

// imageChanges counts the changes of the status's image part, as seen by
// successive Status calls. With the ledger's counter it keeps ObservedAt
// monotonic: both only grow.
func (m *Manager) imageChanges(st workerapi.WorkerStatus) uint64 {
	sig := fmt.Sprint(st.Images)
	if c := st.ImageCache; c != nil {
		sig += fmt.Sprint(c.UsedBytes, c.MaxBytes, c.Skipped)
	}
	m.imageMu.Lock()
	defer m.imageMu.Unlock()
	if sig != m.imageSig {
		m.imageSig = sig
		m.imageGen++
	}
	return m.imageGen
}

func (m *Manager) validate(req *workerapi.CreateSandboxRequest) error {
	id, err := sandboxid.Parse(req.SandboxID)
	if err != nil {
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "%v", err)
	}
	if id.WorkerShortID != m.workerShort {
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "sandbox %s does not belong to worker %s", req.SandboxID, m.workerShort)
	}
	if req.Owner == "" || req.Template == "" {
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "owner and template are required")
	}
	if err := req.SandboxResources.Validate(); err != nil {
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "%v", err)
	}
	for _, p := range req.ReadyPorts {
		if p < 1 || p > 65535 {
			return workerapi.Errorf(workerapi.ReasonInvalidArgument, "invalid ready port %d", p)
		}
	}
	if m.images != nil && req.Image == "" {
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "image is required")
	}
	return nil
}

// Create admits, starts and initializes a sandbox; it returns once envd is ready.
func (m *Manager) Create(ctx context.Context, req *workerapi.CreateSandboxRequest) (*workerapi.Sandbox, error) {
	if err := m.validate(req); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	sb := &sandbox{cancel: cancel, startDone: make(chan struct{}), info: workerapi.Sandbox{
		SandboxID:        req.SandboxID,
		Owner:            req.Owner,
		Template:         req.Template,
		Image:            req.Image,
		SandboxResources: req.SandboxResources,
		Metadata:         req.Metadata,
		EnvdAccessToken:  req.EnvdAccessToken,
		State:            workerapi.StateCreating,
	}}
	m.mu.Lock()
	if m.draining {
		m.mu.Unlock()
		return nil, workerapi.Errorf(workerapi.ReasonInsufficientCapacity, "worker is draining (being scaled down)")
	}
	if _, ok := m.sandboxes[req.SandboxID]; ok {
		m.mu.Unlock()
		return nil, workerapi.Errorf(workerapi.ReasonAlreadyExists, "sandbox %s exists", req.SandboxID)
	}
	m.sandboxes[req.SandboxID] = sb
	m.mu.Unlock()

	log := slog.With("sandboxID", req.SandboxID, "template", req.Template)
	if err := m.ledger.Reserve(req.SandboxID, req.SandboxResources); err != nil {
		m.forget(req.SandboxID)
		close(sb.startDone)
		log.Info("create sandbox rejected", "err", err, "allocated", m.ledger.Status().Allocated)
		return nil, err
	}
	log.Debug("create sandbox admitted", "image", req.Image,
		"cpu", fmt.Sprintf("%dm/%dm", req.CPURequestMilli, req.CPULimitMilli),
		"memoryMiB", fmt.Sprintf("%d/%d", req.MemoryRequestMiB, req.MemoryLimitMiB),
		"diskMiB", req.EphemeralStorageLimitMiB, "readyPorts", req.ReadyPorts)

	ph := &phases{start: time.Now()}
	// A panic while starting becomes an ordinary failure, so that the
	// failure path below releases the capacity, network and image.
	err := safe.Call("create "+req.SandboxID, func() error { return m.start(cctx, sb, req, ph) })
	close(sb.startDone)
	if err != nil {
		// A cause set by destroy (deleted, exited) says more than "context canceled".
		if cause := context.Cause(cctx); ctx.Err() == nil && cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		// The sandbox's last output usually says why (runsc errors, an
		// entrypoint that exits): read it before destroy removes the dir.
		if tail := m.outputTail(req.SandboxID, 20); tail != "" {
			err = fmt.Errorf("%w; last sandbox output:\n%s", err, tail)
		}
		log.Error("create sandbox failed", append([]any{"err", err}, ph.attrs()...)...)
		m.destroy(context.WithoutCancel(ctx), sb, "create failed")
		var werr *workerapi.Error
		if errors.As(err, &werr) {
			return nil, werr
		}
		if ctx.Err() != nil {
			return nil, workerapi.Errorf(workerapi.ReasonInternal, "create sandbox: request ended: %v", err)
		}
		return nil, workerapi.Errorf(workerapi.ReasonInternal, "create sandbox: %v", err)
	}
	info := sb.snapshot()
	log.Info("sandbox created", append([]any{"ip", info.IP, "link", info.Link}, ph.attrs()...)...)
	return &info, nil
}

// phases records how long each step of one create took (logged on success
// and on failure; the first place to look when creates are slow).
type phases struct {
	start                     time.Time
	image, net, runtime, envd time.Duration
	ports                     time.Duration
	imagePulled               bool
	digest                    string
	last                      string // last step started
}

func (p *phases) step(name string) func(*time.Duration) {
	p.last = name
	t0 := time.Now()
	return func(d *time.Duration) { *d = time.Since(t0) }
}

func (p *phases) attrs() []any {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	return []any{
		"step", p.last, "totalMs", ms(time.Since(p.start)),
		"imageMs", ms(p.image), "imagePulled", p.imagePulled, "digest", p.digest,
		"networkMs", ms(p.net), "runtimeMs", ms(p.runtime), "envdMs", ms(p.envd), "portsMs", ms(p.ports),
	}
}

func (m *Manager) start(ctx context.Context, sb *sandbox, req *workerapi.CreateSandboxRequest, ph *phases) error {
	dir := filepath.Join(m.cfg.StateDir, req.SandboxID)
	// The image first: a cold pull takes the longest and needs nothing else.
	proc := runtime.Spec{Args: m.cfg.SandboxArgs, Env: m.cfg.SandboxEnv}
	envVars := req.EnvVars
	if m.images != nil {
		done := ph.step("image")
		img, err := m.images.Acquire(ctx, req.Image)
		done(&ph.image)
		if err != nil {
			return imageError(req.Image, err)
		}
		ph.imagePulled, ph.digest = img.Pulled, img.Digest
		sb.mu.Lock()
		sb.image = img.Digest
		removed := sb.removed
		sb.mu.Unlock()
		if removed { // destroy ran during the pull and could not unpin
			m.images.Unpin(img.Digest)
			return errRemoved
		}
		proc = processFromImage(img, m.cfg)
		// envd starts commands with the /init envVars, not its own
		// environment: hand it the image ENV too (e.g. TZ), so commands see
		// what a container of the image would; create's envVars win.
		envVars = withImageEnv(img.Config.Env, req.EnvVars)
	}
	done := ph.step("network")
	ep, err := m.net.Setup(ctx, req.SandboxID, network.Limits{IngressBps: req.IngressBandwidthBps, EgressBps: req.EgressBandwidthBps})
	done(&ph.net)
	if err != nil {
		return fmt.Errorf("network: %w", err)
	}
	sb.mu.Lock()
	if sb.removed {
		sb.mu.Unlock()
		_ = ep.Close()
		return errRemoved
	}
	sb.ep = ep
	sb.transport = newSandboxTransport(ep)
	sb.info.IP, sb.info.Link = ep.IP(), ep.Link()
	sb.mu.Unlock()

	done = ph.step("runtime")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	logFile, err := sandboxlog.Create(dir)
	if err != nil {
		return fmt.Errorf("sandbox log: %w", err)
	}
	inst, err := m.rt.Start(ctx, runtime.Spec{
		ID:              req.SandboxID,
		RootFS:          proc.RootFS,
		Args:            proc.Args,
		Env:             proc.Env,
		Cwd:             proc.Cwd,
		CPURequestMilli: req.CPURequestMilli,
		CPULimitMilli:   req.CPULimitMilli,
		MemoryLimitMiB:  req.MemoryLimitMiB,
		DiskLimitMiB:    req.EphemeralStorageLimitMiB,
		Dir:             dir,
		NetNSPath:       ep.NetNSPath(),
		Files:           ep.Files(),
		Output:          logFile,
	})
	logFile.Close() // the sandbox holds its own descriptor
	done(&ph.runtime)
	sb.mu.Lock()
	removed := sb.removed
	if err == nil && !removed {
		sb.inst = inst
	}
	sb.mu.Unlock()
	if removed {
		// destroy did not see inst. It waits for us (startDone), then
		// removes dir.
		if inst != nil {
			if derr := inst.Destroy(context.WithoutCancel(ctx)); derr != nil {
				slog.Warn("destroy sandbox runtime after delete", "sandboxID", req.SandboxID, "err", derr)
			}
		}
		return errRemoved
	}
	if err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	safe.Go("watchExit "+req.SandboxID, func() { m.watchExit(sb, inst) })

	if !m.cfg.SkipEnvdInit {
		done = ph.step("envd")
		envd := &envdClient{transport: sb.transport}
		err := envd.waitReady(ctx, m.cfg.EnvdReadyWait.Duration)
		if err == nil {
			err = envd.init(ctx, req.EnvdAccessToken, envVars)
		}
		done(&ph.envd)
		if err != nil {
			return err
		}
	}
	done = ph.step("ports")
	err = waitPorts(ctx, ep, req.ReadyPorts, m.cfg.ReadyPortsWait.Duration)
	done(&ph.ports)
	if err != nil {
		return err
	}

	// No timer: timeouts are ApiServer's (docs/11-sandbox-lifecycle.md §3.4);
	// the sandbox runs until it is deleted or exits.
	sb.mu.Lock()
	if sb.removed {
		sb.mu.Unlock()
		return errRemoved
	}
	sb.info.State = workerapi.StateRunning
	sb.info.StartedAt = time.Now()
	sb.mu.Unlock()
	ph.last = "done"
	return nil
}

// imageError tells the caller's mistakes (bad reference, no access, no such
// image: retrying elsewhere cannot help) from registry or cache failures.
func imageError(ref string, err error) error {
	var bad *name.ErrBadName
	var terr *transport.Error
	switch {
	case errors.As(err, &bad):
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "image %s: %v", ref, err)
	case errors.As(err, &terr) && (terr.StatusCode == http.StatusUnauthorized || terr.StatusCode == http.StatusForbidden || terr.StatusCode == http.StatusNotFound):
		return workerapi.Errorf(workerapi.ReasonInvalidArgument, "image %s: registry answered %d: %v", ref, terr.StatusCode, err)
	}
	return fmt.Errorf("image %s: %w", ref, err)
}

// watchExit cleans up a sandbox that exits on its own (OOM, init exit).
func (m *Manager) watchExit(sb *sandbox, inst runtime.Instance) {
	<-inst.Done()
	sb.mu.Lock()
	state, removed := sb.info.State, sb.removed
	sb.mu.Unlock()
	id := sb.info.SandboxID
	exit := workerapi.ExitExited
	if !removed {
		// Read the cgroup before destroy removes it.
		if m.cgVersion != 0 {
			if n, err := cgroup.OOMKills(m.cgMounts, m.cgVersion, runtime.CgroupLeaf(id)); err == nil && n > 0 {
				exit = workerapi.ExitOOMKilled
			}
		}
		slog.Warn("sandbox exited on its own", "sandboxID", id, "state", state, "exit", exit,
			"lastOutput", m.outputTail(id, 20))
	}
	if !removed {
		// Before destroy: a request during teardown gets NotFound with how
		// it ended, not a bare NotFound.
		m.rememberExit(id, exit, "")
	}
	m.destroy(context.Background(), sb, "exited")
	if !removed {
		// One that exits while being created fails its create: ApiServer
		// knows. A running one is news to it.
		if state == workerapi.StateRunning {
			kind := workerapi.AnomalySandboxExited
			if exit == workerapi.ExitOOMKilled {
				kind = workerapi.AnomalySandboxOOMKilled
			}
			m.anomalies.Record(workerapi.WorkerAnomaly{Kind: kind, SandboxID: id, Message: "sandbox exited on its own (" + exit + ")"})
		}
	}
}

// destroy tears a sandbox down once and releases its capacity.
func (m *Manager) destroy(ctx context.Context, sb *sandbox, reason string) {
	sb.teardown.Do(func() {
		t0 := time.Now()
		sb.mu.Lock()
		sb.removed = true
		id, state, started := sb.info.SandboxID, sb.info.State, sb.info.StartedAt
		inst, ep, tr, image := sb.inst, sb.ep, sb.transport, sb.image
		sb.image = ""
		sb.mu.Unlock()
		// A create still in progress stops waiting (envd, ports, image).
		if sb.cancel != nil {
			if reason == "exited" {
				sb.cancel(errExited)
			} else {
				sb.cancel(errRemoved)
			}
		}

		// Wait for it: it cleans up what it was starting, and the capacity
		// below must not be released while runsc still brings the sandbox up.
		if sb.startDone != nil {
			<-sb.startDone
		}

		// Teardown must finish even if the request that asked for it ends.
		ctx = context.WithoutCancel(ctx)
		log := slog.With("sandboxID", id, "reason", reason)
		var failed []string
		if inst != nil {
			if err := inst.Destroy(ctx); err != nil {
				log.Error("destroy sandbox runtime", "err", err)
				failed = append(failed, "runtime: "+err.Error())
			}
		}
		if tr != nil {
			tr.CloseIdleConnections()
		}
		if ep != nil {
			if err := ep.Close(); err != nil {
				log.Error("destroy sandbox network", "err", err)
				failed = append(failed, "network: "+err.Error())
			}
		}
		if err := os.RemoveAll(filepath.Join(m.cfg.StateDir, id)); err != nil {
			log.Error("remove sandbox dir", "err", err)
			failed = append(failed, "dir: "+err.Error())
		}
		m.ledger.Release(id)
		if image != "" && m.images != nil {
			m.images.Unpin(image)
		}
		m.forget(id)
		attrs := []any{"state", state, "took", time.Since(t0).Round(time.Millisecond).String()}
		if !started.IsZero() {
			attrs = append(attrs, "lived", time.Since(started).Round(time.Second).String())
		}
		if len(failed) > 0 {
			// Capacity is released anyway: keeping it would leak it for good;
			// what is left behind is cleaned up when the Workerlet restarts.
			log.Warn("sandbox removed, teardown incomplete", attrs...)
			m.anomalies.Record(workerapi.WorkerAnomaly{Kind: workerapi.AnomalyTeardownIncomplete, SandboxID: id,
				Message: strings.Join(failed, "; ")})
		} else {
			log.Info("sandbox removed", attrs...)
		}
	})
}

// outputTail returns the last lines of a sandbox's output (diagnostics on
// failure only; bounded).
func (m *Manager) outputTail(id string, lines int) string {
	b, _, err := sandboxlog.Tail(filepath.Join(m.cfg.StateDir, id), 16<<10)
	if err != nil {
		return ""
	}
	return sandboxlog.LastLines(b, lines)
}

// Logs returns up to maxBytes of the end of a sandbox's output and whether
// older output was left out (docs/03-workerlet.md §9).
func (m *Manager) Logs(id string, maxBytes int64) ([]byte, bool, error) {
	sb, ok := m.lookup(id)
	if !ok {
		return nil, false, m.notFound(id)
	}
	sb.mu.Lock()
	removed := sb.removed
	sb.mu.Unlock()
	if removed {
		return nil, false, m.notFound(id)
	}
	b, truncated, err := sandboxlog.Tail(filepath.Join(m.cfg.StateDir, id), maxBytes)
	if err != nil {
		return nil, false, workerapi.Errorf(workerapi.ReasonInternal, "read sandbox log: %v", err)
	}
	return b, truncated, nil
}

// RotateLogs caps every sandbox's log file (one stat per sandbox).
func (m *Manager) RotateLogs(maxBytes int64) {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sandboxes))
	for id := range m.sandboxes {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if rotated, err := sandboxlog.Rotate(filepath.Join(m.cfg.StateDir, id), maxBytes); err != nil {
			slog.Debug("rotate sandbox log", "sandboxID", id, "err", err) // e.g. removed meanwhile
		} else if rotated {
			slog.Debug("sandbox log rotated", "sandboxID", id, "maxBytes", maxBytes)
		}
	}
}

// Drain switches drain mode and returns the number of sandboxes, creates in
// progress included. Checked under the same lock as create admission, so a
// count of 0 with draining on means none can appear afterwards.
func (m *Manager) Drain(on bool) workerapi.DrainResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.draining != on {
		slog.Info("drain mode changed", "draining", on, "sandboxes", len(m.sandboxes))
	}
	m.draining = on
	return workerapi.DrainResponse{Draining: on, Sandboxes: len(m.sandboxes)}
}

func (m *Manager) forget(id string) {
	m.mu.Lock()
	delete(m.sandboxes, id)
	m.mu.Unlock()
}

func (m *Manager) lookup(id string) (*sandbox, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.sandboxes[id]
	return sb, ok
}

func (m *Manager) Delete(ctx context.Context, id string) error {
	sb, ok := m.lookup(id)
	if !ok {
		return m.notFound(id)
	}
	m.destroy(context.WithoutCancel(ctx), sb, "deleted")
	return nil
}

func (m *Manager) Get(id string) (*workerapi.Sandbox, error) {
	sb, ok := m.lookup(id)
	if !ok {
		return nil, m.notFound(id)
	}
	info := sb.snapshot()
	return &info, nil
}

func (m *Manager) List() []workerapi.Sandbox {
	m.mu.Lock()
	all := make([]*sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		all = append(all, sb)
	}
	m.mu.Unlock()
	out := make([]workerapi.Sandbox, 0, len(all))
	for _, sb := range all {
		out = append(out, sb.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SandboxID < out[j].SandboxID })
	return out
}

// transportFor returns the HTTP transport into a running sandbox (data plane).
func (m *Manager) transportFor(id string) (*http.Transport, bool) {
	sb, ok := m.lookup(id)
	if !ok {
		return nil, false
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.removed || sb.info.State != workerapi.StateRunning || sb.transport == nil {
		return nil, false
	}
	return sb.transport, true
}

func (sb *sandbox) snapshot() workerapi.Sandbox {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.info
}

// processFromImage derives the sandbox process from the image config, as a
// container runtime would: Entrypoint + Cmd (SandboxArgs if both are empty),
// the image ENV over Workerlet's base environment (which adds what v1 set,
// e.g. ENVD_EXTRA_ARGS), and WorkingDir. The process runs as root: envd starts
// commands as other users itself (docs/03-workerlet.md §6).
func processFromImage(img *imagecache.Image, cfg *config.Workerlet) runtime.Spec {
	args := append(append([]string{}, img.Config.Entrypoint...), img.Config.Cmd...)
	if len(args) == 0 {
		args = cfg.SandboxArgs
	}
	if len(img.Config.Entrypoint)+len(img.Config.Cmd) == 0 {
		slog.Debug("image has no Entrypoint/Cmd, using sandboxArgs", "digest", img.Digest)
	}
	return runtime.Spec{
		RootFS: img.RootFS,
		Args:   args,
		Env:    mergeEnv(cfg.SandboxEnv, img.Config.Env),
		Cwd:    img.Config.WorkingDir,
	}
}

// mergeEnv returns base with over applied: same key takes over's value, new
// keys are appended.
func mergeEnv(base, over []string) []string {
	idx := map[string]int{}
	out := make([]string, 0, len(base)+len(over))
	for _, kv := range append(append([]string{}, base...), over...) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := idx[k]; ok {
			out[i] = kv
			continue
		}
		idx[k] = len(out)
		out = append(out, kv)
	}
	return out
}

// withImageEnv returns the image ENV (KEY=VALUE list) overlaid with vars.
func withImageEnv(image []string, vars map[string]string) map[string]string {
	out := make(map[string]string, len(image)+len(vars))
	for _, kv := range image {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			out[k] = v
		}
	}
	for k, v := range vars {
		out[k] = v
	}
	return out
}
