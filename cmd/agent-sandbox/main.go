// Command agent-sandbox is the E2B-compatible ApiServer. It also runs
// WorkerScaler in-process (one Deployment, one leader).
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/logging"
)

func main() {
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig for out-of-cluster development")
	namespace := flag.String("namespace", envOr("POD_NAMESPACE", "agent-sandbox"), "namespace of the Workers, Leases and the ConfigMap")
	configMap := flag.String("configmap", "agent-sandbox-apiserver", "ConfigMap holding the configuration and credentials (docs/config); required")
	// client-go's defaults (5 QPS, burst 10) throttle every create and delete
	// (each writes a sandbox Lease, an Event and the Worker Lease): 200
	// concurrent kills took 7 s each in a load test.
	qps := flag.Float64("kube-api-qps", 100, "QPS to the Kubernetes API (client-side limit)")
	burst := flag.Int("kube-api-burst", 300, "burst to the Kubernetes API (client-side limit)")
	uiDir := flag.String("ui-dir", "ui/dist", "built web console, served at /ui/ (the image has it at /ui/dist; the working directory is /)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	kube, err := kubeClient(*kubeconfig, float32(*qps), *burst)
	if err != nil {
		fatal("kubernetes client", err)
	}
	// Configuration = program defaults + the ConfigMap, watched: an edit
	// applies within moments (docs/config/README.md). Changes that arrive before the server
	// exists are kept and applied once it does.
	keys := apiserver.NewKeyStore()
	var (
		srvp    atomic.Pointer[apiserver.Server]
		pending atomic.Pointer[config.APIServer]
	)
	cfg, err := config.WatchConfigMap(ctx, kube, *namespace, *configMap, func(c *config.APIServer) {
		pending.Store(c)
		logging.SetLevel(c.LogLevel)
		keys.Set(c.APIKeys)
		if s := srvp.Load(); s != nil {
			s.Reload(c)
		}
	})
	if err != nil {
		fatal("load config", err)
	}
	logging.Setup("apiserver", cfg.LogLevel)
	// API keys (apiKeys.json) apply on every change; the internal token
	// (server.json) at restart: Workerlets read it at startup too.
	keys.Set(cfg.APIKeys)
	token := cfg.InternalToken

	identity, _ := os.Hostname()
	elector := leader.New(kube, cfg.Namespace, cfg.LeaderLeaseName, identity)
	electorDone := make(chan struct{})
	go func() { elector.Run(ctx); close(electorDone) }()

	srv := apiserver.New(cfg, kube, keys, token, elector)
	srv.SetConfigStore(config.NewStore(kube, *namespace, *configMap))
	srv.SetUIDir(*uiDir)
	if err := srv.Start(ctx); err != nil {
		fatal("start", err)
	}
	srvp.Store(srv)
	if c := pending.Load(); c != nil {
		srv.Reload(c) // edited while the server was starting
	}

	httpSrv := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		// Graceful shutdown: turn unready so the Service (and Ingress) stop
		// sending new requests, then let the ones in progress finish; a create
		// may take up to createTimeout. terminationGracePeriodSeconds in the
		// Deployment must cover both (deploy/agent-sandbox.yaml: 180s).
		srv.SetDraining()
		slog.Info("shutting down: not ready, waiting for endpoints to drop", "wait", endpointDrain.String())
		time.Sleep(endpointDrain)
		wait := srv.Config().CreateTimeout.Duration + 10*time.Second
		shutdown, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if err := httpSrv.Shutdown(shutdown); err != nil {
			slog.Warn("shutdown: requests still running were cut", "err", err)
		} else {
			slog.Info("shutdown: all requests finished")
		}
	}()
	slog.Info("apiserver listening", "addr", cfg.Listen, "namespace", cfg.Namespace, "configmap", *configMap,
		"templates", len(cfg.Templates), "workerScaler", cfg.WorkerScaler.Enabled, "pools", len(cfg.WorkerScaler.Pools),
		"createTimeout", cfg.CreateTimeout.Duration.String(), "identity", identity)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatal("serve", err)
	}
	// Let the elector release the leader Lease before exiting. Otherwise the
	// next replica waits a full LeaseDuration (15s): client-go only trusts its
	// own clock, so it cannot take over a Lease that still names a holder.
	select {
	case <-electorDone:
	case <-time.After(5 * time.Second):
	}
}

// endpointDrain: time for the endpoints controller and the Ingress to drop
// this replica after it turned unready (readiness probe period 2s).
const endpointDrain = 5 * time.Second

func kubeClient(kubeconfig string, qps float32, burst int) (kubernetes.Interface, error) {
	var rc *rest.Config
	var err error
	if kubeconfig != "" {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		rc, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	rc.QPS, rc.Burst = qps, burst
	return kubernetes.NewForConfig(rc)
}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
