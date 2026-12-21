package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseLogLine(t *testing.T) {
	fb := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	e := parseLogLine([]byte(`{"level":"debug","logger":"envd","operation_id":"1","pid":5,"timestamp":"2026-12-01T10:57:00.847228954+08:00","message":"Setting 7 env vars"}`), fb)
	if e.Level != "debug" || e.Message != "Setting 7 env vars" || e.Fields["logger"] != "envd" || e.Fields["pid"] != "5" ||
		!e.Timestamp.Equal(time.Date(2026, 12, 1, 2, 57, 0, 847228954, time.UTC)) {
		t.Fatalf("%+v", e)
	}
	e = parseLogLine([]byte("entrypoint: started envd (pid=5) on port 49983"), fb)
	if e.Level != "info" || !e.Timestamp.Equal(fb) || e.Message != "entrypoint: started envd (pid=5) on port 49983" {
		t.Fatalf("%+v", e)
	}
}

func TestAuditAttrs(t *testing.T) {
	r := httptest.NewRequest("POST", routerBase+"sbx-1/49983/process.Process/Start", strings.NewReader("12345"))
	r.Header.Set("Content-Type", "application/connect+json")
	r.Header.Set("Authorization", "Basic dXNlcjo=") // "user:"
	r.Header.Set("X-Access-Token", "0123456789ab")
	got := map[string]any{}
	a := auditAttrs(r, http.Header{})
	for i := 0; i+1 < len(a); i += 2 {
		got[a[i].(string)] = a[i+1]
	}
	if got["type"] != "network" || got["sandboxID"] != "sbx-1" || got["proto"] != "connect" || got["bodySize"] != int64(5) {
		t.Fatalf("attrs: %v", got)
	}
	if h := got["header"].(map[string]string); h["Authorization"] != "Basi..." || h["X-Access-Token"] != "0123..." || h["Content-Type"] != "application/connect+json" {
		t.Fatalf("credential headers cut to a third, others whole: %v", h)
	}
	r.ContentLength = -1
	for _, x := range auditAttrs(r, nil) {
		if x == "bodySize" {
			t.Fatal("unknown length must not be logged")
		}
	}
}

func TestRequestProto(t *testing.T) {
	mk := func(k, v string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		if k != "" {
			r.Header.Set(k, v)
		}
		return r
	}
	for _, c := range []struct {
		r          *http.Request
		resp, want string
	}{
		{mk("Upgrade", "websocket"), "", "websocket"},
		{mk("Accept", "text/event-stream"), "", "sse"},
		{mk("", ""), "text/event-stream; charset=utf-8", "sse"},
		{mk("Content-Type", "application/grpc+proto"), "", "grpc"},
		{mk("Content-Type", "application/connect+proto"), "", "connect"},
		{mk("Content-Type", "application/json"), "", "http"},
	} {
		h := http.Header{}
		h.Set("Content-Type", c.resp)
		if got := requestProto(c.r, h); got != c.want {
			t.Errorf("%v %q: got %s want %s", c.r.Header, c.resp, got, c.want)
		}
	}
}

func TestCreateParams(t *testing.T) {
	s := createParams([]byte(`{"templateID":"base","timeout":300,"metadata":{"user":"u1"},` +
		`"envVars":{"OPENAI_KEY":"sk-123456789","EMPTY":"","N":12345},"allowInternetAccess":false}`))
	var got map[string]any
	if err := json.Unmarshal([]byte(s), &got); err != nil {
		t.Fatalf("params is one JSON string: %q: %v", s, err)
	}
	env := got["envVars"].(map[string]any)
	if env["OPENAI_KEY"] != "sk-1..." || env["EMPTY"] != "" || env["N"] != "1..." {
		t.Fatalf("every envVars value cut to a third: %v", env)
	}
	if got["templateID"] != "base" || got["timeout"] != float64(300) || got["metadata"].(map[string]any)["user"] != "u1" ||
		got["allowInternetAccess"] != false {
		t.Fatalf("other fields whole, ignored ones kept: %v", got)
	}
	if createParams([]byte(`not json`)) != "" {
		t.Fatal("invalid body: no params")
	}
}

func TestMaskedHeader(t *testing.T) {
	h := maskedHeader(http.Header{
		"X-Api-Key":             {"0123456789ab"},
		"X-Agent-Sandbox-Token": {"abcdefghi"},
		"User-Agent":            {"e2b-python-sdk/1.0"},
		"Accept":                {"a", "b"},
	})
	if h["X-Api-Key"] != "0123..." || h["X-Agent-Sandbox-Token"] != "abc..." || h["User-Agent"] != "e2b-python-sdk/1.0" || h["Accept"] != "a, b" {
		t.Fatalf("credential headers cut to a third, others whole: %v", h)
	}
}
