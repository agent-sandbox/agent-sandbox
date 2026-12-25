package config

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// APIServer is the ApiServer configuration, one part per key of the
// ConfigMap agent-sandbox-apiserver (configmap.go):
//
//	server.json        Server: read at startup only
//	runtime.json       Runtime: applied on every edit
//	templates.json     Templates
//	workerScaler.json  WorkerScaler
//	apiKeys.json       APIKeys
//
// See docs/02-scheduling-lease.md §6 and docs/config.
type APIServer struct {
	Server
	Runtime
	Templates    map[string]Template
	WorkerScaler WorkerScaler // runs in the ApiServer process under the same leader
	APIKeys      []APIKey

	// Namespace comes from the Pod (POD_NAMESPACE), not from the ConfigMap.
	Namespace string

	source []byte // ConfigMap content it was loaded from (WatchConfigMap)
}

// Server holds the settings read once at startup: an edit is logged and
// takes effect at the next restart.
type Server struct {
	Listen          string `json:"listen"`
	LeaderLeaseName string `json:"leaderLeaseName"`
	// InternalToken authenticates the ApiServer to the Workerlets, which read
	// the same file (server.json mounted into the Worker Pods) at startup.
	InternalToken string `json:"internalToken"`
}

// Runtime holds the settings applied on every edit, without a restart.
type Runtime struct {
	LogLevel string `json:"logLevel"`

	WorkerTimeout Duration `json:"workerTimeout"` // per internal request, except create and delete
	// CreateTimeout bounds a whole create: waiting for capacity (a new
	// Worker), the image pull, the sandbox start and its ready ports.
	CreateTimeout Duration `json:"createTimeout"`

	Scheduler Scheduler `json:"scheduler"`

	DefaultTemplate       string `json:"defaultTemplate"`
	DefaultTimeoutSeconds int64  `json:"defaultTimeoutSeconds"`
	// MaxTimeoutSeconds caps timeout and metadata.idleTimeout (default 1h).
	MaxTimeoutSeconds int64  `json:"maxTimeoutSeconds"`
	EnvdVersion       string `json:"envdVersion"`
}

// APIKey is one E2B API key. Name starts the IDs of the key's sandboxes.
type APIKey struct {
	Name string `json:"name"`
	Key  string `json:"key"`
	// Metadata is free-form and not interpreted, for future use.
	Metadata map[string]string `json:"metadata,omitempty"`
}

type Scheduler struct {
	Strategy    string `json:"strategy"` // MostAllocated | LeastAllocated
	TopK        int    `json:"topK"`
	MaxAttempts int    `json:"maxAttempts"`
}

// Template is a sandbox size, written like a K8s container's resources. Its
// rootfs is built into the Worker image.
//
//	requests: reserved on the Worker; the sum over its sandboxes stays within
//	          the Worker Pod's requests. Defaults to limits (as in K8s).
//	limits:   the sandbox cgroup caps (CPU quota, memory limit); not summed, so
//	          they may overcommit, but each must fit the Worker Pod's limits.
//
// limits.ephemeralStorage (default DefaultEphemeralStorage) and bandwidth
// (default: none) are safety caps: never
// summed or used for scheduling, and not applied at all when unset.
type Template struct {
	// Image is the OCI image the sandbox runs (any registry the Workers can
	// pull from); its Entrypoint/Cmd, Env and WorkingDir apply, as in v1.
	// Several templates may share an image with different sizes.
	Image     string       `json:"image"`
	Requests  ResourceList `json:"requests"`
	Limits    ResourceList `json:"limits"`
	Bandwidth Bandwidth    `json:"bandwidth"`
	// ReadyPorts: ports the template serves besides envd; create waits until
	// they accept connections (v1: the startupProbe port), e.g. [49999] for
	// the code interpreter. Clients use them right after create.
	ReadyPorts []int `json:"readyPorts,omitempty"`
	// Metadata is free-form and not interpreted, for future use.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ResourceList holds K8s quantities, e.g. {cpu: 200m, memory: 512Mi}.
// ephemeralStorage is only read from limits (the writable layer's size).
type ResourceList struct {
	CPU              resource.Quantity `json:"cpu"`
	Memory           resource.Quantity `json:"memory"`
	EphemeralStorage resource.Quantity `json:"ephemeralStorage"`
}

// Bandwidth in bits per second, written like the kubernetes.io/ingress-bandwidth
// annotations (e.g. 100M): ingress into the sandbox, egress out of it.
type Bandwidth struct {
	Ingress resource.Quantity `json:"ingress"`
	Egress  resource.Quantity `json:"egress"`
}

// DefaultEphemeralStorage is a sandbox's writable layer size when its
// template sets no limits.ephemeralStorage: a safety cap so that one
// sandbox cannot fill the node's disk (Worker Pods set no ephemeral-storage
// limit and use the node's disk). Not used for scheduling.
var DefaultEphemeralStorage = resource.MustParse("5Gi")

// Resources converts the template to milli-CPU / MiB (memory rounded up).
func (t Template) Resources() (workerapi.SandboxResources, error) {
	if t.Limits.CPU.IsZero() || t.Limits.Memory.IsZero() {
		return workerapi.SandboxResources{}, fmt.Errorf("limits.cpu and limits.memory are required")
	}
	req := t.Requests
	if req.CPU.IsZero() {
		req.CPU = t.Limits.CPU
	}
	if req.Memory.IsZero() {
		req.Memory = t.Limits.Memory
	}
	if t.Limits.EphemeralStorage.IsZero() {
		t.Limits.EphemeralStorage = DefaultEphemeralStorage
	}
	r := workerapi.SandboxResources{
		CPURequestMilli:  req.CPU.MilliValue(),
		CPULimitMilli:    t.Limits.CPU.MilliValue(),
		MemoryRequestMiB: mib(req.Memory),
		MemoryLimitMiB:   mib(t.Limits.Memory),

		EphemeralStorageLimitMiB: mib(t.Limits.EphemeralStorage),
		IngressBandwidthBps:      value(t.Bandwidth.Ingress),
		EgressBandwidthBps:       value(t.Bandwidth.Egress),
	}
	return r, r.Validate()
}

func value(q resource.Quantity) int64 { return q.Value() }

func mib(q resource.Quantity) int64 { return (q.Value() + 1<<20 - 1) >> 20 }

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Validate checks settings that would otherwise fail on every request.
// Errors name the ConfigMap key and the field.
func (c *APIServer) Validate() error {
	if err := c.Runtime.validate(c.Templates); err != nil {
		return fmt.Errorf("%s: %w", RuntimeKey, err)
	}
	if err := validateTemplates(c.Templates); err != nil {
		return fmt.Errorf("%s: %w", TemplatesKey, err)
	}
	if err := c.WorkerScaler.validate(); err != nil {
		return fmt.Errorf("%s: %w", WorkerScalerKey, err)
	}
	if err := validateAPIKeys(c.APIKeys); err != nil {
		return fmt.Errorf("%s: %w", APIKeysKey, err)
	}
	return nil
}

// minTokenLen guards against a placeholder or a typo as the internal token.
const minTokenLen = 16

func (s *Server) validate() error {
	if len(s.InternalToken) < minTokenLen || strings.Contains(s.InternalToken, "REPLACE_ME") {
		return fmt.Errorf("internalToken: missing, a placeholder or shorter than %d chars (generate one: openssl rand -hex 32)", minTokenLen)
	}
	if s.Listen == "" || s.LeaderLeaseName == "" {
		return fmt.Errorf("listen and leaderLeaseName must not be empty")
	}
	return nil
}

func (r *Runtime) validate(templates map[string]Template) error {
	if _, err := ParseLogLevel(r.LogLevel); err != nil {
		return err
	}
	for name, d := range map[string]Duration{
		"workerTimeout": r.WorkerTimeout, "createTimeout": r.CreateTimeout,
	} {
		if d.Duration <= 0 {
			return fmt.Errorf("%s must be > 0", name)
		}
	}
	switch r.Scheduler.Strategy {
	case "MostAllocated", "LeastAllocated":
	default:
		return fmt.Errorf("scheduler.strategy %q: want MostAllocated or LeastAllocated", r.Scheduler.Strategy)
	}
	if r.Scheduler.TopK < 1 || r.Scheduler.MaxAttempts < 1 {
		return fmt.Errorf("scheduler.topK and scheduler.maxAttempts must be >= 1")
	}
	if r.DefaultTimeoutSeconds <= 0 || r.MaxTimeoutSeconds < r.DefaultTimeoutSeconds {
		return fmt.Errorf("need 0 < defaultTimeoutSeconds (%d) <= maxTimeoutSeconds (%d)", r.DefaultTimeoutSeconds, r.MaxTimeoutSeconds)
	}
	if _, ok := templates[r.DefaultTemplate]; !ok {
		return fmt.Errorf("defaultTemplate %q is not in %s", r.DefaultTemplate, TemplatesKey)
	}
	return nil
}

// ParseLogLevel maps debug|info|warn|error to a slog level.
func ParseLogLevel(level string) (slog.Level, error) {
	switch level {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("logLevel %q: want debug, info, warn or error", level)
}

func validateTemplates(templates map[string]Template) error {
	for name, t := range templates {
		if t.Image == "" {
			return fmt.Errorf("%s: image is required", name)
		}
		if _, err := t.Resources(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, p := range t.ReadyPorts {
			if p < 1 || p > 65535 {
				return fmt.Errorf("%s: invalid ready port %d", name, p)
			}
		}
	}
	return nil
}

func (ws *WorkerScaler) validate() error {
	pools := map[string]bool{}
	for i, p := range ws.Pools {
		switch {
		case p.Name == "":
			return fmt.Errorf("pools[%d]: name is required", i)
		case len(p.Name) > 50 || !dnsLabel.MatchString(p.Name):
			// Worker Pods are named <pool>-<12 chars>: a DNS label of at most 63.
			return fmt.Errorf("pools[%d]: name %q must be a DNS label of at most 50 chars", i, p.Name)
		case pools[p.Name]:
			return fmt.Errorf("pools: duplicate name %q", p.Name)
		case p.MinWorkers < 0 || p.MaxWorkers < 0:
			return fmt.Errorf("pools.%s: minWorkers/maxWorkers must be >= 0", p.Name)
		case p.MaxWorkers > 0 && p.MinWorkers > p.MaxWorkers:
			return fmt.Errorf("pools.%s: minWorkers %d > maxWorkers %d", p.Name, p.MinWorkers, p.MaxWorkers)
		}
		pools[p.Name] = true
	}
	return nil
}

// keyName is an API key's name: it starts the IDs of the key's sandboxes,
// so it uses the sandbox ID alphabet (sandboxid.KeySegment).
var keyName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,8}[a-z0-9])?$`)

// NormalizeKey strips the "e2b_" prefix E2B SDKs >= 2.27 force onto keys, so
// "e2b_X" and "X" are the same key (same rule as v1 auth.TrimUserName).
func NormalizeKey(key string) string { return strings.TrimPrefix(strings.TrimSpace(key), "e2b_") }

func validateAPIKeys(keys []APIKey) error {
	names, values := map[string]bool{}, map[string]bool{}
	for i, k := range keys {
		norm := NormalizeKey(k.Key)
		switch {
		case !keyName.MatchString(k.Name):
			return fmt.Errorf("[%d]: name %q must be 1-10 chars of [a-z0-9-], not starting or ending with '-'", i, k.Name)
		case names[k.Name]:
			return fmt.Errorf("duplicate name %q", k.Name)
		case norm == "" || strings.Contains(norm, "REPLACE_ME"):
			return fmt.Errorf("%s: key is missing or a placeholder", k.Name)
		case values[norm]:
			return fmt.Errorf("%s: the same key as another entry", k.Name) // never print the key
		}
		names[k.Name], values[norm] = true, true
	}
	return nil
}

func DefaultAPIServer() *APIServer {
	return &APIServer{
		Server: Server{Listen: ":10000", LeaderLeaseName: "agent-sandbox-apiserver-leader"},
		Runtime: Runtime{
			LogLevel:              "info",
			WorkerTimeout:         Duration{5 * time.Second},
			CreateTimeout:         Duration{120 * time.Second},
			Scheduler:             Scheduler{Strategy: "MostAllocated", TopK: 3, MaxAttempts: 3},
			DefaultTemplate:       "base",
			DefaultTimeoutSeconds: 300,
			MaxTimeoutSeconds:     3600,
			EnvdVersion:           "0.2.10",
		},
		Namespace: "agent-sandbox",
		Templates: map[string]Template{
			"base": {
				Image:  "ghcr.io/agent-sandbox/sandbox-base:1.0.0",
				Limits: ResourceList{CPU: resource.MustParse("1"), Memory: resource.MustParse("1Gi")},
			},
		},
		WorkerScaler: WorkerScaler{Interval: Duration{10 * time.Second}},
	}
}
