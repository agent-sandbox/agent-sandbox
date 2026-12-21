// Package e2b holds the subset of the E2B control-plane API types that
// ApiServer implements (field names follow E2B's OpenAPI spec, as in
// agent-sandbox v1 pkg/api/e2b/api/types.go).
package e2b

import "time"

type NewSandbox struct {
	TemplateID string `json:"templateID"`
	// Timeout in seconds. Pointers here tell "not given" (nil: the
	// default applies) from an explicit 0 (rejected: there is no "never").
	Timeout   *int64            `json:"timeout,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	EnvVars   map[string]string `json:"envVars,omitempty"`
	AutoPause *bool             `json:"autoPause,omitempty"`
	Secure    *bool             `json:"secure,omitempty"`
	// AllowInternetAccess, Network, Mcp, AutoResume: accepted and ignored for now.
}

type SandboxState string

const (
	StateRunning SandboxState = "running"
	StatePaused  SandboxState = "paused"
)

type Sandbox struct {
	SandboxID          string  `json:"sandboxID"`
	TemplateID         string  `json:"templateID"`
	ClientID           string  `json:"clientID"`
	Alias              *string `json:"alias,omitempty"`
	EnvdVersion        string  `json:"envdVersion"`
	EnvdAccessToken    string  `json:"envdAccessToken,omitempty"`
	TrafficAccessToken *string `json:"trafficAccessToken"`
	Domain             *string `json:"domain"`
}

type ListedSandbox struct {
	SandboxID   string            `json:"sandboxID"`
	TemplateID  string            `json:"templateID"`
	ClientID    string            `json:"clientID"`
	Alias       *string           `json:"alias,omitempty"`
	CPUCount    int64             `json:"cpuCount"`
	MemoryMB    int64             `json:"memoryMB"`
	DiskSizeMB  int64             `json:"diskSizeMB"`
	EnvdVersion string            `json:"envdVersion"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	StartedAt   time.Time         `json:"startedAt"`
	EndAt       time.Time         `json:"endAt"`
	State       SandboxState      `json:"state"`
}

type SandboxDetail struct {
	ListedSandbox
	EnvdAccessToken string  `json:"envdAccessToken,omitempty"`
	Domain          *string `json:"domain"`
}

type TimeoutRequest struct {
	Timeout *int64 `json:"timeout"` // required
}

type RefreshRequest struct {
	Duration *int64 `json:"duration"` // nil: the default timeout
}

type ConnectRequest struct {
	Timeout *int64 `json:"timeout"` // nil: the timeout stays as it is
}

type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// SandboxEvent is one lifecycle event (GET /events/sandboxes[/{id}]).
type SandboxEvent struct {
	Version            string         `json:"version"`
	ID                 string         `json:"id"`
	Type               string         `json:"type"`
	EventData          map[string]any `json:"eventData"`
	SandboxBuildID     string         `json:"sandboxBuildId"`
	SandboxExecutionID string         `json:"sandboxExecutionId"`
	SandboxID          string         `json:"sandboxId"`
	SandboxTeamID      string         `json:"sandboxTeamId"`
	SandboxTemplateID  string         `json:"sandboxTemplateId"`
	Timestamp          time.Time      `json:"timestamp"`
}

// SandboxMetric is one usage sample (GET /sandboxes/{id}/metrics).
type SandboxMetric struct {
	Timestamp     time.Time `json:"timestamp"`
	TimestampUnix int64     `json:"timestampUnix"`
	CPUCount      int64     `json:"cpuCount"`
	CPUUsedPct    float64   `json:"cpuUsedPct"`
	MemUsed       int64     `json:"memUsed"`
	MemTotal      int64     `json:"memTotal"`
	MemCache      int64     `json:"memCache"`
	DiskUsed      int64     `json:"diskUsed"`
	DiskTotal     int64     `json:"diskTotal"`
}

// SandboxesWithMetrics is GET /sandboxes/metrics.
type SandboxesWithMetrics struct {
	Sandboxes map[string]SandboxMetric `json:"sandboxes"`
}
