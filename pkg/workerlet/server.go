package workerlet

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/sandboxlog"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// NewHandler serves the internal API and the data-plane proxy (docs/05-api.md §4).
// prefetch may be nil (fake runtime: no image cache).
func NewHandler(m *Manager, prefetch *Prefetcher, token string) http.Handler {
	s := &server{m: m, prefetch: prefetch}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+workerapi.PathSandboxes, s.create)
	mux.HandleFunc("GET "+workerapi.PathSandboxes, s.list)
	mux.HandleFunc("GET "+workerapi.PathSandboxes+"/{id}", s.get)
	mux.HandleFunc("DELETE "+workerapi.PathSandboxes+"/{id}", s.delete)
	mux.HandleFunc("POST "+workerapi.PathDrain, s.drain)
	mux.HandleFunc("GET "+workerapi.PathSandboxes+"/{id}/logs", s.logs)
	mux.HandleFunc("GET "+workerapi.PathSandboxes+"/{id}/metrics", s.metrics)
	mux.HandleFunc("GET "+workerapi.PathSandboxesMetrics, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, m.MetricsAll())
	})
	mux.HandleFunc("GET "+workerapi.PathWorkerMetrics, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, m.WorkerMetrics())
	})
	mux.HandleFunc("GET "+workerapi.PathInfo, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, m.Info())
	})
	mux.HandleFunc("GET "+workerapi.PathStatus, s.status)
	mux.HandleFunc("PUT "+workerapi.PathImages, s.setImages)
	mux.HandleFunc("GET "+workerapi.PathImages, s.images)
	mux.HandleFunc(workerapi.PathProxy+"{id}/{port}/{rest...}", s.proxy)
	mux.HandleFunc(workerapi.PathHealthz, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return accessLog(authenticate(token, mux))
}

// accessLog logs every internal API call (Info for changes, Debug for reads
// and the data plane, which is high volume; the status poll only on 5xx).
// X-Request-Id from ApiServer ties
// the line to the ApiServer's own log of the request.
func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == workerapi.PathHealthz {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == workerapi.PathStatus && rec.status < 500 {
			return // polled by WorkerScaler every pass
		}
		level := slog.LevelDebug
		if r.Method != http.MethodGet && !strings.HasPrefix(r.URL.Path, workerapi.PathProxy) || rec.status >= 500 {
			level = slog.LevelInfo
		}
		slog.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"took", time.Since(start).Round(time.Millisecond).String(), "requestID", r.Header.Get("X-Request-Id"), "remote", r.RemoteAddr)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush and Unwrap keep streaming and Upgrade working through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func authenticate(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != workerapi.PathHealthz &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get(workerapi.TokenHeader)), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type server struct {
	m        *Manager
	prefetch *Prefetcher
}

// status: ?since=<seq>&boot=<unix nanos of the BootTime the seq is from>.
func (s *server) status(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, _ := strconv.ParseUint(q.Get("since"), 10, 64)
	bootNanos, _ := strconv.ParseInt(q.Get("boot"), 10, 64)
	writeJSON(w, http.StatusOK, s.m.StatusSince(time.Unix(0, bootNanos), since))
}

func (s *server) metrics(w http.ResponseWriter, r *http.Request) {
	mt, err := s.m.Metrics(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mt)
}

func (s *server) setImages(w http.ResponseWriter, r *http.Request) {
	if s.prefetch == nil {
		writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "no image cache (fake runtime)"))
		return
	}
	var req workerapi.ImagesRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "decode: %v", err))
		return
	}
	s.prefetch.Set(req.Images)
	writeJSON(w, http.StatusOK, s.prefetch.Status())
}

func (s *server) images(w http.ResponseWriter, _ *http.Request) {
	if s.prefetch == nil {
		writeJSON(w, http.StatusOK, workerapi.ImagesStatus{Desired: []workerapi.ImageState{}, Cached: []string{}})
		return
	}
	writeJSON(w, http.StatusOK, s.prefetch.Status())
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var req workerapi.CreateSandboxRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "decode: %v", err))
		return
	}
	sb, err := s.m.Create(r.Context(), &req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, workerapi.CreateSandboxResponse{Sandbox: *sb})
}

func (s *server) list(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, workerapi.ListSandboxesResponse{Sandboxes: s.m.List()})
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	sb, err := s.m.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sb)
}

func (s *server) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.m.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// logs serves the end of a sandbox's output as text/plain: ?maxBytes=N
// (default 256KiB, at most 8MiB). Header X-Log-Truncated: older output left out.
func (s *server) logs(w http.ResponseWriter, r *http.Request) {
	maxBytes := int64(256 << 10)
	if v := r.URL.Query().Get("maxBytes"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "invalid maxBytes %q", v))
			return
		}
		maxBytes = min(n, 8<<20)
	}
	b, truncated, err := s.m.Logs(r.PathValue("id"), maxBytes)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set(workerapi.HeaderLogTruncated, strconv.FormatBool(truncated))
	if fi, err := os.Stat(filepath.Join(s.m.cfg.StateDir, r.PathValue("id"), sandboxlog.FileName)); err == nil {
		w.Header().Set("Last-Modified", fi.ModTime().UTC().Format(http.TimeFormat))
	}
	_, _ = w.Write(b)
}

func (s *server) drain(w http.ResponseWriter, r *http.Request) {
	var req workerapi.DrainRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "decode: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, s.m.Drain(req.Drain))
}

// proxy forwards /proxy/{id}/{port}/{rest...} to port inside the sandbox.
// Streaming (envd connect-rpc) and Upgrade (WebSocket) pass through.
func (s *server) proxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeErr(w, workerapi.Errorf(workerapi.ReasonInvalidArgument, "invalid port %q", r.PathValue("port")))
		return
	}
	tr, ok := s.m.transportFor(id)
	if !ok {
		writeErr(w, s.m.notFound(id))
		return
	}
	// Forward the path as the client escaped it (e.g. %2F in a file name).
	rest, rawRest := r.PathValue("rest"), ""
	prefix := workerapi.PathProxy + url.PathEscape(id) + "/" + r.PathValue("port") + "/"
	if esc := r.URL.EscapedPath(); strings.HasPrefix(esc, prefix) {
		rawRest = esc[len(prefix):]
	}
	rp := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "sandbox:" + strconv.Itoa(port)
			pr.Out.URL.Path = "/" + rest
			pr.Out.URL.RawPath = ""
			if rawRest != "" {
				pr.Out.URL.RawPath = "/" + rawRest // ignored by net/url unless it matches Path
			}
			pr.Out.Header.Del(workerapi.TokenHeader)
		},
		// Only the Workerlet's own errors carry HeaderError: a sandbox app
		// must not be able to make ApiServer think its sandbox is gone.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(workerapi.HeaderError)
			resp.Header.Del(workerapi.HeaderExit)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Debug("proxy error", "sandboxID", id, "port", port, "err", err)
			http.Error(w, "sandbox port unreachable: "+err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var werr *workerapi.Error
	if !errors.As(err, &werr) {
		werr = workerapi.Errorf(workerapi.ReasonInternal, "%v", err)
	}
	w.Header().Set(workerapi.HeaderError, string(werr.Reason))
	if werr.Exit != "" {
		w.Header().Set(workerapi.HeaderExit, werr.Exit)
	}
	writeJSON(w, werr.Reason.HTTPStatus(), werr)
}
