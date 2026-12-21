// Package workerclient is ApiServer's client for the Workerlet internal API.
package workerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

type Client struct {
	token string
	http  *http.Client
}

// New returns a client; every call is bounded by its context (callers set
// the timeout from the current configuration).
func New(token string) *Client {
	return &Client{token: token, http: &http.Client{Transport: &http.Transport{
		// A Worker that does not answer the dial within 2s is treated as down
		// (another Worker is tried) instead of eating the whole create deadline.
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}}}
}

// NewWithTransport is New with its own transport (tests: a fake Workerlet).
func NewWithTransport(token string, rt http.RoundTripper) *Client {
	return &Client{token: token, http: &http.Client{Transport: rt}}
}

type requestIDKey struct{}

// WithRequestID makes calls with ctx carry X-Request-Id, so Workerlet logs
// can be matched with the ApiServer request that caused them.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// Endpoint is the base URL of one Workerlet, e.g. http://10.0.0.12:9090.
type Endpoint string

func (c *Client) Create(ctx context.Context, ep Endpoint, req *workerapi.CreateSandboxRequest) (*workerapi.CreateSandboxResponse, error) {
	var out workerapi.CreateSandboxResponse
	return &out, c.do(ctx, http.MethodPost, ep, workerapi.PathSandboxes, req, &out)
}

func (c *Client) List(ctx context.Context, ep Endpoint) (*workerapi.ListSandboxesResponse, error) {
	var out workerapi.ListSandboxesResponse
	return &out, c.do(ctx, http.MethodGet, ep, workerapi.PathSandboxes, nil, &out)
}

func (c *Client) Get(ctx context.Context, ep Endpoint, id string) (*workerapi.Sandbox, error) {
	var out workerapi.Sandbox
	return &out, c.do(ctx, http.MethodGet, ep, workerapi.PathSandboxes+"/"+url.PathEscape(id), nil, &out)
}

func (c *Client) Delete(ctx context.Context, ep Endpoint, id string) error {
	return c.do(ctx, http.MethodDelete, ep, workerapi.PathSandboxes+"/"+url.PathEscape(id), nil, nil)
}

// Status returns the Worker's status and its anomalies after since; boot is
// the BootTime since was counted in (zero: all retained anomalies).
func (c *Client) Status(ctx context.Context, ep Endpoint, boot time.Time, since uint64) (*workerapi.StatusResponse, error) {
	var out workerapi.StatusResponse
	var nanos int64
	if !boot.IsZero() {
		nanos = boot.UnixNano()
	}
	path := workerapi.PathStatus + "?since=" + strconv.FormatUint(since, 10) + "&boot=" + strconv.FormatInt(nanos, 10)
	return &out, c.do(ctx, http.MethodGet, ep, path, nil, &out)
}

// Info describes a Workerlet (version, features).
func (c *Client) Info(ctx context.Context, ep Endpoint) (*workerapi.WorkerInfo, error) {
	var out workerapi.WorkerInfo
	return &out, c.do(ctx, http.MethodGet, ep, workerapi.PathInfo, nil, &out)
}

// Metrics samples one sandbox's usage.
func (c *Client) Metrics(ctx context.Context, ep Endpoint, id string) (*workerapi.SandboxMetrics, error) {
	var out workerapi.SandboxMetrics
	return &out, c.do(ctx, http.MethodGet, ep, workerapi.PathSandboxes+"/"+url.PathEscape(id)+"/metrics", nil, &out)
}

// WorkerMetrics returns the Worker's own latest usage sample.
func (c *Client) WorkerMetrics(ctx context.Context, ep Endpoint) (*workerapi.WorkerMetrics, error) {
	var out workerapi.WorkerMetrics
	return &out, c.do(ctx, http.MethodGet, ep, workerapi.PathWorkerMetrics, nil, &out)
}

// SetImages hands a Workerlet the full list of images to keep cached.
func (c *Client) SetImages(ctx context.Context, ep Endpoint, images []string) (*workerapi.ImagesStatus, error) {
	var out workerapi.ImagesStatus
	return &out, c.do(ctx, http.MethodPut, ep, workerapi.PathImages, &workerapi.ImagesRequest{Images: images}, &out)
}

// Drain switches a Workerlet's drain mode: while on, it rejects creates
// (InsufficientCapacity). It returns how many sandboxes the Worker still has,
// creates in progress included (WorkerScaler deletes a Worker only at 0).
func (c *Client) Drain(ctx context.Context, ep Endpoint, on bool) (*workerapi.DrainResponse, error) {
	var out workerapi.DrainResponse
	return &out, c.do(ctx, http.MethodPost, ep, workerapi.PathDrain, &workerapi.DrainRequest{Drain: on}, &out)
}

// Logs returns up to maxBytes of the end of a sandbox's output and whether
// older output was left out.
// The time is when the output was last written (zero if unknown).
func (c *Client) Logs(ctx context.Context, ep Endpoint, id string, maxBytes int64) ([]byte, bool, time.Time, error) {
	path := workerapi.PathSandboxes + "/" + url.PathEscape(id) + "/logs?maxBytes=" + strconv.FormatInt(maxBytes, 10)
	data, hdr, err := c.roundTrip(ctx, http.MethodGet, ep, path, nil, maxBytes+1<<10)
	if err != nil {
		return nil, false, time.Time{}, err
	}
	mod, _ := http.ParseTime(hdr.Get("Last-Modified"))
	return data, hdr.Get(workerapi.HeaderLogTruncated) == "true", mod, nil
}

// RequestError means the request may not have reached the Workerlet or its
// outcome is unknown (connection refused, timeout, broken connection).
type RequestError struct {
	Err error
	// Sent is false only when the connection could not be established, i.e.
	// the Workerlet certainly did not act on the request.
	Sent bool
}

func (e *RequestError) Error() string { return "workerlet request: " + e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

func (c *Client) do(ctx context.Context, method string, ep Endpoint, path string, in, out any) error {
	data, _, err := c.roundTrip(ctx, method, ep, path, in, 64<<20)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// retryDelay: pause before the one retry of a call that may be repeated.
const retryDelay = 200 * time.Millisecond

// roundTrip sends one request (in as JSON, if any) and returns the body (at
// most limit bytes) and headers of a 2xx response. Errors: *workerapi.Error
// for a Workerlet error body, *RequestError when the outcome is unknown.
//
// A network failure (*RequestError) is retried once, after retryDelay and
// within ctx, so that a blip does not fail the call: always when the request
// was not sent, and for every call but create when it was (they are
// idempotent: get, list, delete, status, info, metrics, logs, images, drain).
func (c *Client) roundTrip(ctx context.Context, method string, ep Endpoint, path string, in any, limit int64) ([]byte, http.Header, error) {
	data, hdr, err := c.roundTripOnce(ctx, method, ep, path, in, limit)
	var reqErr *RequestError
	if err == nil || !errors.As(err, &reqErr) || ctx.Err() != nil {
		return data, hdr, err
	}
	create := method == http.MethodPost && path == workerapi.PathSandboxes
	if reqErr.Sent && create {
		return data, hdr, err // outcome unknown: the caller decides
	}
	select {
	case <-ctx.Done():
		return data, hdr, err
	case <-time.After(retryDelay):
	}
	return c.roundTripOnce(ctx, method, ep, path, in, limit)
}

func (c *Client) roundTripOnce(ctx context.Context, method string, ep Endpoint, path string, in any, limit int64) ([]byte, http.Header, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, string(ep)+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set(workerapi.TokenHeader, c.token)
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		req.Header.Set("X-Request-Id", id)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	sent := false
	req = req.WithContext(withConnTrace(req.Context(), &sent))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, &RequestError{Err: err, Sent: sent}
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, nil, &RequestError{Err: err, Sent: true}
	}
	if resp.StatusCode >= 300 {
		var werr workerapi.Error
		if json.Unmarshal(data, &werr) == nil && werr.Reason != "" {
			return nil, nil, &werr
		}
		err := fmt.Errorf("workerlet %s %s: status %d: %.200s", method, path, resp.StatusCode, data)
		if resp.StatusCode >= 500 {
			// Not a Workerlet error body (a proxy, a crash mid-request): the
			// outcome is unknown, like a broken connection.
			return nil, nil, &RequestError{Err: err, Sent: true}
		}
		return nil, nil, err
	}
	return data, resp.Header, nil
}
