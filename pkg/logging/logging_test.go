package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

// client-go logs through klog: its lines must be JSON with component too, and
// klog.V(n>0) stays hidden even at debug.
func TestKlogIsJSON(t *testing.T) {
	var buf bytes.Buffer
	setup(&buf, "apiserver", "debug")
	klog.Infof("Attempting to acquire leader lease %s...", "ns/lock")
	klog.InfoS("Successfully acquired lease", "lock", "ns/lock")
	klog.ErrorS(errors.New("boom"), "error retrieving resource lock")
	klog.V(1).InfoS("Starting reflector")
	klog.V(4).InfoS("Failed to acquire lease")
	slog.Debug("own debug")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 lines, got %d:\n%s", len(lines), buf.String())
	}
	want := []struct{ level, msg string }{
		{"INFO", "Attempting to acquire leader lease ns/lock..."},
		{"INFO", "Successfully acquired lease"},
		{"ERROR", "error retrieving resource lock"},
		{"DEBUG", "own debug"},
	}
	for i, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %d not JSON: %s", i, l)
		}
		if m["component"] != "apiserver" || m["level"] != want[i].level || m["msg"] != want[i].msg {
			t.Errorf("line %d: %s", i, l)
		}
	}

	buf.Reset()
	SetLevel("warn")
	klog.InfoS("Successfully acquired lease")
	klog.ErrorS(errors.New("boom"), "error retrieving resource lock")
	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Errorf("at warn want only the klog error, got:\n%s", buf.String())
	}
}
