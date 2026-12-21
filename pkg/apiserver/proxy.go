package apiserver

import (
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// newDataPlaneProxy serves /sandboxes/router/{id}/{port}/{rest...} by
// forwarding to the Worker encoded in the ID (no lookup), which dials the port
// inside the sandbox (docs/01-architecture.md §4.2). Path routing is what the patched SDK uses.
func newDataPlaneProxy(reg *registry.Registry, token string, life *lifecycle) http.Handler {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// <id>/<port>[/<rest>]
		// Split the escaped path: rest goes on exactly as the client escaped
		// it (e.g. %2F inside a file name must not become a separator).
		parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), routerBase), "/", 3)
		if len(parts) < 2 {
			writeE2BError(w, http.StatusNotFound, "expected "+routerBase+"{sandboxID}/{port}/...")
			return
		}
		id, portStr, rawRest := parts[0], parts[1], ""
		if len(parts) == 3 {
			rawRest = parts[2]
		}
		rest, err := url.PathUnescape(rawRest)
		if err != nil {
			writeE2BError(w, http.StatusBadRequest, "invalid path")
			return
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			writeE2BError(w, http.StatusBadRequest, "invalid port "+portStr)
			return
		}
		parsed, err := sandboxid.Parse(id)
		if err != nil {
			writeE2BError(w, http.StatusNotFound, "sandbox "+id+" not found")
			return
		}
		worker, ok := reg.ByShortID(parsed.WorkerShortID)
		if !ok {
			// Its Worker is not there: drop the record if there is one.
			safe.Go("lostOnAccess "+id, func() { life.lostOnAccess(id, LostWorkerNotFound, "") })
			writeE2BError(w, http.StatusNotFound, "sandbox "+id+" not found")
			return
		}
		if !worker.Routable() {
			writeE2BError(w, http.StatusBadGateway, "sandbox unreachable")
			return
		}
		target := strings.TrimPrefix(string(worker.Endpoint()), "http://")
		life.touch(id) // data-plane traffic counts as activity (idle timeout)
		rp := &httputil.ReverseProxy{
			Transport:     transport,
			FlushInterval: -1, // envd connect-rpc streams
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme = "http"
				pr.Out.URL.Host = target
				pr.Out.URL.Path = workerapi.PathProxy + id + "/" + portStr + "/" + rest
				pr.Out.URL.RawPath = workerapi.PathProxy + id + "/" + portStr + "/" + rawRest
				pr.Out.Header.Set(workerapi.TokenHeader, token)
			},
			// The Workerlet's own NotFound (HeaderError; a sandbox app's 404
			// never carries it): the sandbox is gone, drop its record.
			ModifyResponse: func(resp *http.Response) error {
				if resp.Header.Get(workerapi.HeaderError) == string(workerapi.ReasonNotFound) {
					exit := resp.Header.Get(workerapi.HeaderExit)
					safe.Go("lostOnAccess "+id, func() { life.lostOnAccess(id, LostNotFound, exit) })
				}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				logFrom(r.Context()).Info("data-plane proxy error", "sandboxID", id, "worker", worker.Name, "port", port, "err", err)
				writeE2BError(w, http.StatusBadGateway, "sandbox unreachable")
			},
		}
		rp.ServeHTTP(w, r)
	})
}
