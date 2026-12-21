package workerlet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/network"
)

// newSandboxTransport dials into the sandbox for any "host:port" URL; only the
// port is used. Shared by the envd client and the data-plane proxy.
func newSandboxTransport(ep network.Endpoint) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			_, p, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.Atoi(p)
			if err != nil {
				return nil, err
			}
			return ep.DialSandbox(ctx, port)
		},
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
}

func sandboxURL(port int, path string) string {
	return "http://sandbox:" + strconv.Itoa(port) + path
}

// waitPorts waits until every port accepts a TCP connection inside the
// sandbox: services the template starts next to envd (docs/03-workerlet.md §6).
func waitPorts(ctx context.Context, ep network.Endpoint, ports []int, wait time.Duration) error {
	if len(ports) == 0 {
		return nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for _, port := range ports {
		for {
			c, cancelDial := context.WithTimeout(ctx, time.Second)
			conn, err := ep.DialSandbox(c, port)
			cancelDial()
			if err == nil {
				conn.Close()
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("port %d not ready within %v: %v", port, wait, err)
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	slog.Debug("sandbox ports ready", "ports", ports, "wait", time.Since(start).String())
	return nil
}

type envdClient struct{ transport *http.Transport }

// waitReady polls envd /health until it answers 2xx.
func (c *envdClient) waitReady(ctx context.Context, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	client := &http.Client{Transport: c.transport, Timeout: time.Second}
	var lastErr error
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, sandboxURL(workerapi.EnvdPort, "/health"), nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 300 {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("envd not ready within %v: %v", wait, lastErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// init sends envd its access token and env vars (POST /init). envd ignores the
// container environment and, without a token, accepts any request.
// Same contract as agent-sandbox v1 pkg/sandbox/envd_init.go.
func (c *envdClient) init(ctx context.Context, token string, envVars map[string]string) error {
	body, err := json.Marshal(map[string]any{"envVars": envVars, "accessToken": token})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sandboxURL(workerapi.EnvdPort, "/init"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// envd 0.2.10 authenticates repeated /init by header, newer versions by body.
	req.Header.Set("X-Access-Token", token)
	resp, err := (&http.Client{Transport: c.transport}).Do(req)
	if err != nil {
		return fmt.Errorf("envd init: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("envd init: status %d: %s", resp.StatusCode, b)
	}
	return nil
}
