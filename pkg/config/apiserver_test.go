package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func TestTemplateResources(t *testing.T) {
	c := DefaultAPIServer()
	if err := json.Unmarshal([]byte(`{
"small": {"image": "img", "requests": {"cpu": "200m", "memory": "256Mi"}, "limits": {"cpu": "1", "memory": "1Gi", "ephemeralStorage": "2Gi"}, "bandwidth": {"ingress": "20M"}},
"same":  {"image": "img", "limits": {"cpu": "1500m", "memory": "1.5Gi"}},
"bad":   {"image": "img", "requests": {"cpu": "2"}, "limits": {"cpu": "1", "memory": "1Gi"}}}`), &c.Templates); err != nil {
		t.Fatal(err)
	}
	// Disk defaults to 5Gi; bandwidth caps apply only where the template sets them.
	for name, want := range map[string]workerapi.SandboxResources{
		"small": {CPURequestMilli: 200, CPULimitMilli: 1000, MemoryRequestMiB: 256, MemoryLimitMiB: 1024,
			EphemeralStorageLimitMiB: 2048, IngressBandwidthBps: 20_000_000},
		"same": {CPURequestMilli: 1500, CPULimitMilli: 1500, MemoryRequestMiB: 1536, MemoryLimitMiB: 1536, EphemeralStorageLimitMiB: 5120}, // requests default to limits
		"base": {CPURequestMilli: 1000, CPULimitMilli: 1000, MemoryRequestMiB: 1024, MemoryLimitMiB: 1024, EphemeralStorageLimitMiB: 5120}, // built-in default
	} {
		got, err := c.Templates[name].Resources()
		if err != nil || got != want {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, err, want)
		}
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "templates.json: bad") {
		t.Fatalf("Validate: got %v, want an error about bad", err)
	}
}
