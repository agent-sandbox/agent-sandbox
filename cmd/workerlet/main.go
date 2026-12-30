// Command workerlet runs in each Worker Pod and manages its gVisor sandboxes.
// It never talks to the Kubernetes API or to ApiServer.
package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/logging"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/admission"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/imagecache"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/network"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
)

func main() {
	// Settings come from the environment only (docs/config/env.md): no file,
	// no ConfigMap, no flags.
	cfg, err := config.LoadWorkerlet()
	if err != nil {
		fatal("load config", err)
	}
	logging.Setup("workerlet", cfg.LogLevel)
	// Workerlet's share of the Pod is the reserve (the sandboxes' parent
	// cgroup gets the rest). A soft limit at 75% of it makes the Go GC work
	// harder long before the cgroup's OOM killer would act.
	memLimit := cfg.Capacity.ReservedMemoryMiB << 20 * 3 / 4
	if memLimit > 0 {
		debug.SetMemoryLimit(memLimit)
	}
	token, err := config.ReadTokenFile(cfg.InternalTokenFile)
	if err != nil {
		fatal("read internal token", err)
	}
	if _, ok := sandboxid.WorkerShortID(cfg.PodName); !ok {
		// The name's random suffix is the Worker segment of sandbox IDs.
		fatal("pod name", fmt.Errorf("%q must be <pool>-<12 [a-z0-9]> (WorkerScaler names Workers so; see docs/sandbox-id.md)", cfg.PodName))
	}
	if token == "" { // an empty token would let any caller in
		fatal("read internal token", fmt.Errorf("%s is empty", cfg.InternalTokenFile))
	}

	rt, err := newRuntime(cfg)
	if err != nil {
		fatal("runtime", err)
	}
	nw, err := newNetwork(cfg)
	if err != nil {
		fatal("network", err)
	}
	var cgMounts []cgroup.Mount
	runscVersion := ""
	cgVersion := 0
	if cfg.Runtime == "runsc" {
		if cgMounts, cgVersion, runscVersion, err = prepareHost(cfg); err != nil {
			fatal("prepare host", err)
		}
		if r, ok := rt.(*runtime.Runsc); ok {
			r.CgroupMounts, r.CgroupVersion = cgMounts, cgVersion
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ledger := admission.New(cfg.Capacity)
	var images workerlet.Images
	var store *imagecache.Store
	if cfg.Runtime == "runsc" {
		ic := cfg.ImageCache
		store, err = imagecache.New(ic.Dir, imagecache.Options{
			MaxBytes: ic.MaxGiB << 30, PullTimeout: ic.PullTimeout.Duration, Insecure: ic.Insecure,
		})
		if err != nil {
			fatal("image cache", err)
		}
		images = store
	}
	mgr := workerlet.NewManager(cfg, ledger, rt, nw, images)
	mgr.SetHost(runscVersion, cgMounts, cgVersion)
	t0 := time.Now()
	if err := mgr.Cleanup(ctx); err != nil {
		fatal("cleanup previous state", err)
	}
	slog.Info("previous state cleaned up", "took", time.Since(t0).Round(time.Millisecond).String())
	if store != nil {
		var n int
		var size int64
		for _, img := range store.List() {
			n++
			size += img.Size
		}
		slog.Info("image cache", "dir", cfg.ImageCache.Dir, "images", n, "sizeMiB", size>>20, "maxGiB", cfg.ImageCache.MaxGiB)
	}
	// Cap the sandboxes' parent cgroup only after Cleanup removed leftover
	// sandboxes: a cap below their usage would fail (EBUSY/EINVAL on v1).
	if cfg.Runtime == "runsc" {
		sbxCPU, sbxMem := cfg.Capacity.SandboxLimits()
		if err := cgroup.LimitSandboxes(cgMounts, cgVersion, sbxCPU, sbxMem); err != nil {
			fatal("limit sandboxes cgroup", err)
		}
	}
	var prefetch *workerlet.Prefetcher
	if store != nil {
		safe.Go("trimImages", func() { trimImages(ctx, store) })
		prefetch = workerlet.NewPrefetcher(store, mgr.Anomalies())
		mgr.SetPrefetcher(prefetch)
		safe.Go("prefetch", func() { prefetch.Run(ctx) })
	}
	safe.Go("rotateLogs", func() { rotateLogs(ctx, mgr, cfg.SandboxLogMaxMiB<<20) })
	safe.Go("workerMetrics", func() { mgr.RunWorkerMetrics(ctx) })

	if cfg.Runtime == "runsc" && cfg.Capacity.EvictionMemoryAvailablePercent > 0 {
		safe.Go("memoryEviction", func() { mgr.RunMemoryEviction(ctx) })
	}

	srv := &http.Server{Addr: cfg.Listen, Handler: workerlet.NewHandler(mgr, prefetch, token), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	st := ledger.Status()
	c := cfg.Capacity
	slog.Info("workerlet listening", "addr", cfg.Listen, "pod", cfg.PodName, "runtime", cfg.Runtime,
		"network", cfg.Network, "allocatable", st.Allocatable, "maxLimit", st.MaxLimit,
		"podCPU", fmt.Sprintf("%dm/%dm", c.CPURequestMilli, c.CPULimitMilli),
		"podMemoryMiB", fmt.Sprintf("%d/%d", c.MemoryRequestMiB, c.MemoryLimitMiB),
		"reserved", fmt.Sprintf("%dm/%dMiB", c.ReservedCPUMilli, c.ReservedMemoryMiB),
		"evictionMemoryAvailablePercent", c.EvictionMemoryAvailablePercent,
		"goMemoryLimitMiB", debug.SetMemoryLimit(-1)>>20, "sandboxOOMScoreAdj", runtime.SandboxOOMScoreAdj, "sandboxSysAdmin", cfg.SandboxSysAdmin, "allowSuid", cfg.AllowSuid)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatal("serve", err)
	}
}

func newRuntime(cfg *config.Workerlet) (runtime.Runtime, error) {
	switch cfg.Runtime {
	case "runsc":
		return &runtime.Runsc{
			Path:       cfg.RunscPath,
			Root:       cfg.RunscRoot,
			GoMaxProcs: int((cfg.Capacity.CPULimitMilli + 999) / 1000),
			SysAdmin:   cfg.SandboxSysAdmin,
			AllowSuid:  cfg.AllowSuid,
		}, nil
	case "fake":
		return runtime.Fake{}, nil
	}
	return nil, fmt.Errorf("unknown runtime %q", cfg.Runtime)
}

func newNetwork(cfg *config.Workerlet) (network.Network, error) {
	switch cfg.Network {
	case "sandbox":
		return &network.Sandbox{
			RunDir:            cfg.RunDir,
			Subnet:            cfg.SandboxSubnet,
			MaxSandboxes:      int(cfg.Capacity.MaxSandboxes),
			DeniedCIDRs:       cfg.DeniedCIDRs,
			AllowedPrivateTCP: cfg.AllowedPrivateTCP,
			DNS:               cfg.SandboxDNS,
		}, nil
	case "dev":
		return network.Dev{Target: cfg.DevTarget}, nil
	}
	return nil, fmt.Errorf("unknown network %q", cfg.Network)
}

// prepareHost checks the Pod and makes cgroups writable (docs/03-workerlet.md §3).
func prepareHost(cfg *config.Workerlet) ([]cgroup.Mount, int, string, error) {
	vctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, cfg.RunscPath, "--version").Output()
	if err != nil {
		return nil, 0, "", fmt.Errorf("runsc: %w", err)
	}
	mounts, err := cgroup.Mounts()
	if err != nil {
		return nil, 0, "", err
	}
	version, err := cgroup.Prepare(mounts)
	if err != nil {
		return nil, 0, "", err
	}
	for _, d := range []string{cfg.RunDir, cfg.RunscRoot, cfg.StateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, 0, "", err
		}
	}
	runscVersion, _, _ := strings.Cut(string(out), "\n")
	slog.Info("host ready", "runsc", runscVersion, "cgroup", version)
	return mounts, version, runscVersion, nil
}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

// rotateLogs caps the sandboxes' output files (docs/03-workerlet.md §9). The
// sandboxes write them directly; this only stats each one every 10s.
func rotateLogs(ctx context.Context, mgr *workerlet.Manager, maxBytes int64) {
	if maxBytes <= 0 {
		return
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = safe.Call("rotateLogs", func() error { mgr.RotateLogs(maxBytes); return nil }) // a panic skips one round only
		}
	}
}

// trimImages keeps the image cache within its cap. Images are pulled on
// first use, never at startup: the Worker is ready at once.
func trimImages(ctx context.Context, store *imagecache.Store) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = safe.Call("trimImages", func() error { store.GC(); return nil })
		}
	}
}
