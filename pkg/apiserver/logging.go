package apiserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

type logKey struct{}

// logFrom returns the request's logger (carries requestID), or the default.
func logFrom(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(logKey{}).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

const requestIDHeader = "X-Request-Id"

// quietPaths are polled endpoints (admin UI) whose successful GETs are not logged.
var quietPaths = map[string]bool{"/admin/v1/workerscaler": true}

// accessLog gives every request an ID (the Ingress's X-Request-Id if set),
// returns it in the response, passes it on to Workerlets, and logs the
// request when it ends: Info for E2B API changes and every 5xx, Debug for
// reads and the data plane (high volume). Every line carries the request
// headers, credentials cut (maskedHeader). Polling reads (quietPaths) log
// only on 5xx.
func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		id := r.Header.Get(requestIDHeader)
		if id == "" || len(id) > 64 {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			id = hex.EncodeToString(b)
		}
		w.Header().Set(requestIDHeader, id)
		log := slog.With("requestID", id)
		ctx := context.WithValue(r.Context(), logKey{}, log)
		ctx = workerclient.WithRequestID(ctx, id)
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r.WithContext(ctx))
		if quietPaths[r.URL.Path] && r.Method == http.MethodGet && rec.status < 500 {
			return
		}
		level := slog.LevelDebug
		dataPlane := strings.HasPrefix(r.URL.Path, routerBase)
		if (!dataPlane && r.Method != http.MethodGet) || rec.status >= 500 {
			level = slog.LevelInfo
		}
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status,
			"took", time.Since(start).Round(time.Millisecond).String(), "remote", r.RemoteAddr, "userAgent", r.UserAgent()}
		if dataPlane {
			attrs = append(attrs, auditAttrs(r, rec.Header())...)
		} else if len(r.Header) > 0 {
			attrs = append(attrs, "header", maskedHeader(r.Header))
		}
		log.Log(ctx, level, "request", attrs...)
	})
}

// auditAttrs are the extra fields of a data-plane request log (weak audit):
// type=network, the sandbox, the protocol, every request header (the value of
// a credential header cut to its first third), and the declared body size.
func auditAttrs(r *http.Request, respHeader http.Header) []any {
	attrs := []any{"type", "network"}
	if id, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, routerBase), "/"); id != "" {
		attrs = append(attrs, "sandboxID", id)
	}
	attrs = append(attrs, "proto", requestProto(r, respHeader))
	if len(r.Header) > 0 {
		attrs = append(attrs, "header", maskedHeader(r.Header))
	}
	if r.ContentLength >= 0 { // -1: unknown (chunked/streaming), not logged
		attrs = append(attrs, "bodySize", r.ContentLength)
	}
	return attrs
}

// requestProto tells the kind of data-plane request: websocket, sse, grpc,
// connect (Connect RPC, what envd speaks) or plain http.
func requestProto(r *http.Request, respHeader http.Header) string {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	switch {
	case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return "websocket"
	case strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream"),
		strings.HasPrefix(strings.ToLower(respHeader.Get("Content-Type")), "text/event-stream"):
		return "sse"
	case strings.HasPrefix(ct, "application/grpc"):
		return "grpc"
	case strings.HasPrefix(ct, "application/connect+"):
		return "connect"
	}
	return "http"
}

// maskedHeader is a request's headers as logged: every header, the value of
// a credential header (sensitiveHeader) cut to its first third.
func maskedHeader(hdr http.Header) map[string]string {
	h := make(map[string]string, len(hdr))
	for k, v := range hdr {
		h[k] = strings.Join(v, ", ")
		if sensitiveHeader(k) {
			h[k] = firstThird(h[k])
		}
	}
	return h
}

// sensitiveHeader: the header carries a credential, judging by its name.
func sensitiveHeader(name string) bool {
	n := strings.ToLower(name)
	for _, w := range []string{"auth", "token", "cookie", "secret", "password", "key", "credential", "session"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// firstThird keeps the first third (rounded down, by characters) of s and
// marks the cut with "..."; an empty value stays empty.
func firstThird(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return ""
	}
	return string(r[:len(r)/3]) + "..."
}

// createParams is a create request's body as logged, one JSON string (one
// log field however many keys the client chose): every field as the client
// sent it, except that each envVars value is cut to its first third (values
// often carry credentials under any name). "" if the body is no JSON object.
func createParams(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	if env, ok := m["envVars"].(map[string]any); ok {
		for k, v := range env {
			s, ok := v.(string)
			if !ok {
				s = fmt.Sprint(v)
			}
			env[k] = firstThird(s)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush and Unwrap keep streaming and Upgrade (WebSocket) working.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
