// Package workerapi defines the internal API between ApiServer and Workerlet,
// and the Kubernetes labels/annotations both sides agree on.
// See docs/05-api.md §4.
package workerapi

import (
	"fmt"
	"time"
)

// Kubernetes labels and annotations on Worker Pods and Worker Leases.
const (
	LabelRole  = "agent-sandbox.github.io/role"
	RoleWorker = "worker"
	LabelPool  = "agent-sandbox.github.io/pool"
	// LabelTemplateHash: hash of the pool's podTemplate a Worker was created
	// from; WorkerScaler replaces Workers whose hash is not the current one.
	LabelTemplateHash = "agent-sandbox.github.io/template-hash"

	// AnnotationCordoned marks a Worker being drained by WorkerScaler; the
	// value is the cordon time (RFC3339).
	AnnotationCordoned = "agent-sandbox.github.io/cordoned"
	// AnnotationWorkerStatus holds the JSON-encoded WorkerStatus on a Worker Lease.
	AnnotationWorkerStatus = "agent-sandbox.github.io/worker-status"

	// Sandbox records: one Lease per sandbox, named by the sandbox ID
	// (docs/11-sandbox-lifecycle.md §2).
	RoleSandbox  = "sandbox"
	LabelWorker  = "agent-sandbox.github.io/worker"
	LabelKey     = "agent-sandbox.github.io/key"
	LabelSandbox = "agent-sandbox.github.io/sandbox"
	// LabelOwner: the first 32 hex digits of the owner (sha256 of the API
	// key) on sandbox records and events, to select one key's objects.
	LabelOwner = "agent-sandbox.github.io/owner"
	// AnnotationSandbox holds the record's immutable part (JSON);
	// AnnotationEndAt and AnnotationLastActive the two fields that change,
	// each patched alone so concurrent writers do not overwrite each other.
	AnnotationSandbox    = "agent-sandbox.github.io/sandbox"
	AnnotationEndAt      = "agent-sandbox.github.io/end-at"
	AnnotationLastActive = "agent-sandbox.github.io/last-active-at"
	// LabelEventType on the Kubernetes Events of sandboxes and Workers.
	LabelEventType = "agent-sandbox.github.io/event-type"
)

// Workerlet endpoints.
const (
	DefaultPort = 9090
	EnvdPort    = 49983

	// TokenHeader carries the internal token. Authorization is not used because
	// data-plane requests are forwarded to envd, which reads Authorization itself.
	TokenHeader = "X-Agent-Sandbox-Token"

	PathSandboxes = "/internal/v1/sandboxes"
	PathDrain     = "/internal/v1/drain"
	PathInfo      = "/internal/v1/info"
	PathImages    = "/internal/v1/images"
	// PathSandboxesMetrics: GET returns the SandboxMetrics of every running
	// sandbox; PathWorkerMetrics: GET returns WorkerMetrics, the Worker's own
	// usage. Both serve Workerlet's latest background round.
	PathSandboxesMetrics = "/internal/v1/sandboxes/metrics"
	PathWorkerMetrics    = "/internal/v1/worker/metrics"
	// PathStatus: GET ?since=<seq>&boot=<unix nanos> returns StatusResponse
	// (WorkerScaler pulls it after each interaction with the Worker).
	PathStatus = "/internal/v1/status"
	// HeaderError is set (to the Reason) on the Workerlet's own error
	// responses, also on the data-plane proxy, so that ApiServer can tell
	// "no such sandbox on this Worker" from a 404 the sandbox's app returned.
	HeaderError = "X-Agent-Sandbox-Error"
	// HeaderExit carries Error.Exit next to HeaderError.
	HeaderExit = "X-Agent-Sandbox-Exit"
	// HeaderLogTruncated on GET .../{id}/logs: older output was left out.
	HeaderLogTruncated = "X-Log-Truncated"
	PathProxy          = "/proxy/"
	PathHealthz        = "/healthz"
)

// Resources is an amount of Worker capacity. In WorkerStatus Allocatable and
// Allocated it counts sandbox *requests* (K8s semantics, docs/03-workerlet.md §4).
type Resources struct {
	CPUMilli  int64 `json:"cpuMilli"`
	MemoryMiB int64 `json:"memoryMiB"`
	Sandboxes int64 `json:"sandboxes"`
}

func (r Resources) Add(o Resources) Resources {
	return Resources{r.CPUMilli + o.CPUMilli, r.MemoryMiB + o.MemoryMiB, r.Sandboxes + o.Sandboxes}
}

func (r Resources) Sub(o Resources) Resources {
	return Resources{r.CPUMilli - o.CPUMilli, r.MemoryMiB - o.MemoryMiB, r.Sandboxes - o.Sandboxes}
}

// Fits reports whether req fits into r on every dimension.
func (r Resources) Fits(req Resources) bool {
	return req.CPUMilli <= r.CPUMilli && req.MemoryMiB <= r.MemoryMiB && req.Sandboxes <= r.Sandboxes
}

// UnschedulableMemoryPressure: the sandboxes have used almost all memory they
// may use together (docs/03-workerlet.md §4.2).
const UnschedulableMemoryPressure = "MemoryPressure"

// WorkerStatus is a Worker's capacity as reported by its Workerlet, the only
// authority on it. ApiServer copies it into the Worker Lease as a scheduling hint.
type WorkerStatus struct {
	// Allocatable: Pod requests minus reserved. Allocated: sum of sandbox requests.
	Allocatable Resources `json:"allocatable"`
	Allocated   Resources `json:"allocated"`
	// MaxLimit is the largest limit a single sandbox may have: the Pod's
	// limits (Sandboxes unused). Limits are not summed and may overcommit.
	MaxLimit Resources `json:"maxLimit"`
	// Images are the template images cached on this Worker (references as
	// requested), most recently used first: the scheduler prefers a Worker
	// that need not pull.
	Images []string `json:"images,omitempty"`
	// ImageCache is the template image cache's usage (nil without one).
	ImageCache *ImageCacheStatus `json:"imageCache,omitempty"`
	// UnschedulableReasons: why the Workerlet refuses new sandboxes for now
	// (UnschedulableMemoryPressure); empty: it takes them. The scheduler
	// skips the Worker whatever the reason. Not the cordon, which is
	// WorkerScaler's decision and an annotation on the Pod.
	UnschedulableReasons []string `json:"unschedulableReasons,omitempty"`
	// BootTime is when this Workerlet process started. A sandbox created
	// before it is gone (a restarted Workerlet loses its sandboxes).
	BootTime time.Time `json:"bootTime"`
	// ObservedAt is a per-Workerlet-process monotonic counter bumped on
	// every change; with BootTime it orders status updates (Newer).
	ObservedAt uint64 `json:"observedAt"`
}

// Newer reports whether s is a later observation than o.
func (s WorkerStatus) Newer(o WorkerStatus) bool {
	if !s.BootTime.Equal(o.BootTime) {
		return s.BootTime.After(o.BootTime)
	}
	return s.ObservedAt > o.ObservedAt
}

func (s WorkerStatus) Free() Resources { return s.Allocatable.Sub(s.Allocated) }

type SandboxState string

const (
	StateCreating SandboxState = "creating"
	StateRunning  SandboxState = "running"
)

// SandboxResources is a sandbox's size, as in a K8s container: requests are
// reserved on the Worker (their sum stays within the Pod's requests), limits
// are the sandbox cgroup caps and may overcommit (each within the Pod's limits).
type SandboxResources struct {
	CPURequestMilli  int64 `json:"cpuRequestMilli"`
	CPULimitMilli    int64 `json:"cpuLimitMilli"`
	MemoryRequestMiB int64 `json:"memoryRequestMiB"`
	MemoryLimitMiB   int64 `json:"memoryLimitMiB"`

	// Safety caps only, never used for admission or scheduling. 0 = none.
	// EphemeralStorageLimitMiB caps the sandbox's writable layer (ENOSPC inside).
	EphemeralStorageLimitMiB int64 `json:"ephemeralStorageLimitMiB,omitempty"`
	// Bandwidth in bits/s, as kubernetes.io/{ingress,egress}-bandwidth:
	// ingress is traffic into the sandbox, egress out of it.
	IngressBandwidthBps int64 `json:"ingressBandwidthBps,omitempty"`
	EgressBandwidthBps  int64 `json:"egressBandwidthBps,omitempty"`
}

// Validate checks 0 < request <= limit for CPU and memory.
func (r SandboxResources) Validate() error {
	if r.CPURequestMilli <= 0 || r.MemoryRequestMiB <= 0 {
		return fmt.Errorf("cpu and memory requests must be > 0")
	}
	if r.EphemeralStorageLimitMiB < 0 || r.IngressBandwidthBps < 0 || r.EgressBandwidthBps < 0 {
		return fmt.Errorf("storage and bandwidth limits must be >= 0")
	}
	// Below this the tbf parameters overflow (or the rate rounds to 0).
	const minBandwidth = 64_000
	for _, bps := range []int64{r.IngressBandwidthBps, r.EgressBandwidthBps} {
		if bps > 0 && bps < minBandwidth {
			return fmt.Errorf("bandwidth must be at least 64k bit/s (got %d)", bps)
		}
	}
	if r.CPURequestMilli > r.CPULimitMilli || r.MemoryRequestMiB > r.MemoryLimitMiB {
		return fmt.Errorf("requests must not exceed limits (cpu %dm/%dm, memory %dMiB/%dMiB)",
			r.CPURequestMilli, r.CPULimitMilli, r.MemoryRequestMiB, r.MemoryLimitMiB)
	}
	return nil
}

// Requests is the Worker capacity the sandbox holds.
func (r SandboxResources) Requests() Resources {
	return Resources{CPUMilli: r.CPURequestMilli, MemoryMiB: r.MemoryRequestMiB, Sandboxes: 1}
}

// LimitsWithin reports whether both limits are within max (a WorkerStatus.MaxLimit).
func (r SandboxResources) LimitsWithin(max Resources) bool {
	return r.CPULimitMilli <= max.CPUMilli && r.MemoryLimitMiB <= max.MemoryMiB
}

// Sandbox is a sandbox as known by its Workerlet.
type Sandbox struct {
	SandboxID string `json:"sandboxID"`
	Owner     string `json:"owner"` // sha256 hex of the API key
	Template  string `json:"template"`
	Image     string `json:"image,omitempty"`
	SandboxResources
	Metadata        map[string]string `json:"metadata,omitempty"`
	EnvdAccessToken string            `json:"envdAccessToken,omitempty"`
	State           SandboxState      `json:"state"`
	// IP and Link (the Pod-side veth) are local to the Worker Pod: every
	// Worker uses the same sandboxSubnet, so they are only meaningful inside
	// it (troubleshooting; docs/10-operations.md §5). Not exposed by the E2B API.
	IP        string    `json:"ip,omitempty"`
	Link      string    `json:"link,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

type CreateSandboxRequest struct {
	SandboxID string `json:"sandboxID"`
	Owner     string `json:"owner"`
	Template  string `json:"template"`
	SandboxResources
	// Image is the template's OCI image; the Workerlet pulls and caches it
	// (docs/03-workerlet.md §6.1).
	Image           string            `json:"image"`
	EnvVars         map[string]string `json:"envVars,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	EnvdAccessToken string            `json:"envdAccessToken,omitempty"`
	// ReadyPorts: TCP ports the template serves besides envd (e.g. the code
	// interpreter on 49999); create returns only once all of them accept.
	ReadyPorts []int `json:"readyPorts,omitempty"`
}

type CreateSandboxResponse struct {
	Sandbox Sandbox `json:"sandbox"`
}

type ListSandboxesResponse struct {
	Sandboxes []Sandbox `json:"sandboxes"`
}

// StatusResponse is GET /internal/v1/status: the Worker's status and its
// anomalies after the given sequence number (all retained ones when boot
// is not this Workerlet's BootTime: it restarted, the numbers restarted).
type StatusResponse struct {
	Status    WorkerStatus    `json:"status"`
	Anomalies []WorkerAnomaly `json:"anomalies"`
}

// WorkerAnomaly is something unexpected that happened on a Worker which
// ApiServer did not cause and would not learn otherwise (a sandbox exited
// on its own, an image could not be prefetched, ...). The Workerlet keeps
// them in memory for at most AnomalyRetention; WorkerScaler pulls them and
// records them as Kubernetes Warning Events on the Worker Pod. Other
// runtime errors stay in the Workerlet's own log.
type WorkerAnomaly struct {
	// Seq increases by one per anomaly within one Workerlet process (BootTime).
	Seq       uint64    `json:"seq"`
	Time      time.Time `json:"time"`
	Kind      string    `json:"kind"`
	SandboxID string    `json:"sandboxID,omitempty"`
	Image     string    `json:"image,omitempty"`
	Message   string    `json:"message,omitempty"`
}

// Anomaly kinds.
const (
	AnomalySandboxExited      = "sandbox_exited"        // exited on its own (not OOM)
	AnomalySandboxOOMKilled   = "sandbox_oom_killed"    // exited on its own, OOM-killed
	AnomalySandboxEvicted     = "sandbox_evicted"       // removed by the Workerlet under memory pressure
	AnomalyTeardownIncomplete = "teardown_incomplete"   // removed, but something was left behind
	AnomalyImageCacheFull     = "image_cache_full"      // a listed image was not prefetched: cache at its cap
	AnomalyImagePrefetchFail  = "image_prefetch_failed" // a listed image could not be pulled
)

// AnomalyRetention bounds how long a Workerlet keeps an anomaly: about the
// Kubernetes event TTL, so pulls from several replicas collapse into one
// Event (its name is derived from the Worker, BootTime and Seq).
const AnomalyRetention = time.Hour

// DrainRequest switches drain mode: no new sandboxes while on.
type DrainRequest struct {
	Drain bool `json:"drain"`
}

type DrainResponse struct {
	Draining bool `json:"draining"`
	// Sandboxes on the Worker, creates in progress included.
	Sandboxes int `json:"sandboxes"`
}

// Features a Workerlet supports, in WorkerInfo.Features. ApiServer checks
// them before using an API a Worker of an older version may not have.
const (
	FeatureLogs    = "logs"
	FeatureDrain   = "drain"
	FeatureMetrics = "metrics"
	FeatureImages  = "images" // prefetch: PUT/GET /internal/v1/images
	FeatureStatus  = "status" // GET /internal/v1/status (status + anomalies)
	// FeatureWorkerMetrics: GET /internal/v1/worker/metrics.
	FeatureWorkerMetrics = "workerMetrics"
)

// WorkerInfo is GET /internal/v1/info.
type WorkerInfo struct {
	Version       string    `json:"version"`
	RunscVersion  string    `json:"runscVersion"`
	CgroupVersion int       `json:"cgroupVersion"`
	BootTime      time.Time `json:"bootTime"`
	Features      []string  `json:"features"`
}

// SandboxMetrics is one sample of a sandbox's usage, shaped like E2B's
// SandboxMetric. CPUUsedPct is over the time since the previous sample
// (or a short window on the first), relative to CPUCount cores.
type SandboxMetrics struct {
	SandboxID  string    `json:"sandboxID"`
	Timestamp  time.Time `json:"timestamp"`
	CPUCount   int64     `json:"cpuCount"`
	CPUUsedPct float64   `json:"cpuUsedPct"`
	MemUsed    int64     `json:"memUsed"`
	MemTotal   int64     `json:"memTotal"`
	MemCache   int64     `json:"memCache"`
	DiskUsed   int64     `json:"diskUsed"`
	DiskTotal  int64     `json:"diskTotal"` // 0: no cap
}

// WorkerMetrics is the Worker's own resource usage (GET
// /internal/v1/worker/metrics), sampled by Workerlet every
// WorkerMetricsInterval. Rates are averages over the interval before
// Timestamp. A part that cannot be read on this Worker is left out (CPU,
// memory: no cgroups with a fake runtime; pressure: cgroup v1 or no PSI).
type WorkerMetrics struct {
	Timestamp time.Time         `json:"timestamp"`
	CPU       *WorkerCPU        `json:"cpu,omitempty"`
	Memory    *WorkerMemory     `json:"memory,omitempty"`
	Disk      *WorkerDisk       `json:"disk,omitempty"`
	Network   *WorkerNetwork    `json:"network,omitempty"`
	Pressure  *WorkerPressure   `json:"pressure,omitempty"`
	Workerlet WorkerletProcess  `json:"workerlet"`
	Sandboxes WorkerSandboxSums `json:"sandboxes"`
}

// WorkerMetricsInterval is how often Workerlet samples WorkerMetrics.
const WorkerMetricsInterval = 10 * time.Second

// WorkerCPU: the whole Worker Pod (Workerlet and sandboxes) and the
// sandboxes' parent cgroup, in millicores.
type WorkerCPU struct {
	LimitMilli          int64 `json:"limitMilli"` // Pod limit
	UsedMilli           int64 `json:"usedMilli"`
	SandboxesLimitMilli int64 `json:"sandboxesLimitMilli"` // Pod limit − Workerlet reserve
	SandboxesUsedMilli  int64 `json:"sandboxesUsedMilli"`
	// SandboxesThrottledPct: share of CPU periods in which the sandboxes
	// together were held back by SandboxesLimitMilli.
	SandboxesThrottledPct float64 `json:"sandboxesThrottledPct"`
}

// WorkerMemory: used is the working set (usage − inactive page cache, as
// kubelet counts it); cache is page cache, included in neither limit check.
type WorkerMemory struct {
	LimitBytes          int64 `json:"limitBytes"` // Pod limit
	UsedBytes           int64 `json:"usedBytes"`
	CacheBytes          int64 `json:"cacheBytes"`
	SandboxesLimitBytes int64 `json:"sandboxesLimitBytes"` // Pod limit − Workerlet reserve
	SandboxesUsedBytes  int64 `json:"sandboxesUsedBytes"`
}

// WorkerDisk: the node filesystem holding sandbox state and the image cache
// (shared with every Pod on the node), and what this Worker keeps on it.
type WorkerDisk struct {
	Path               string `json:"path"`
	TotalBytes         int64  `json:"totalBytes"`
	UsedBytes          int64  `json:"usedBytes"`
	AvailableBytes     int64  `json:"availableBytes"`
	InodesTotal        int64  `json:"inodesTotal"`
	InodesUsed         int64  `json:"inodesUsed"`
	ImageCacheBytes    int64  `json:"imageCacheBytes"`
	ImageCacheMaxBytes int64  `json:"imageCacheMaxBytes"`
	SandboxesUsedBytes int64  `json:"sandboxesUsedBytes"` // all writable layers
}

// WorkerNetwork: the Pod's interfaces (sandbox veths left out, so sandbox
// traffic counts once, where it leaves or enters the Pod). Byte counts are
// since the interfaces were created.
type WorkerNetwork struct {
	RxBytes       uint64  `json:"rxBytes"`
	TxBytes       uint64  `json:"txBytes"`
	RxBytesPerSec float64 `json:"rxBytesPerSec"`
	TxBytesPerSec float64 `json:"txBytesPerSec"`
}

// WorkerPressure is the PSI of the Worker Pod's cgroup: percent of time in
// the last 10 s in which some (or all) tasks waited for the resource.
type WorkerPressure struct {
	CPU    Pressure `json:"cpu"`
	Memory Pressure `json:"memory"`
	IO     Pressure `json:"io"`
}

type Pressure struct {
	Some float64 `json:"some"`
	Full float64 `json:"full"`
}

// WorkerletProcess is the Workerlet process itself.
type WorkerletProcess struct {
	Goroutines    int   `json:"goroutines"`
	HeapBytes     int64 `json:"heapBytes"`
	GoMemoryLimit int64 `json:"goMemoryLimitBytes"`
	OpenFDs       int   `json:"openFDs"`
	MaxFDs        int64 `json:"maxFDs"`
}

// WorkerSandboxSums counts the sandboxes on the Worker by state.
type WorkerSandboxSums struct {
	Running  int `json:"running"`
	Creating int `json:"creating"`
}

// ImagesRequest (PUT /internal/v1/images) is the full list of images this
// Worker should have cached: missing ones are pulled in the background, one
// at a time; listed ones are never evicted.
type ImagesRequest struct {
	Images []string `json:"images"`
}

// ImageState is one listed image's prefetch state.
type ImageState struct {
	Ref   string `json:"ref"`
	State string `json:"state"` // pending | pulling | cached | failed | skipped
	Error string `json:"error,omitempty"`
}

// ImagesStatus is GET /internal/v1/images (and the PUT response).
type ImagesStatus struct {
	Desired    []ImageState `json:"desired"`
	Cached     []string     `json:"cached"`
	CacheBytes int64        `json:"cacheBytes"`
	MaxBytes   int64        `json:"maxBytes"`
}

// OwnerLabel is the LabelOwner value of an owner (sha256 hex of an API key).
func OwnerLabel(owner string) string {
	if len(owner) > 32 {
		return owner[:32]
	}
	return owner
}

// ImageCacheStatus is a Worker's image cache usage in its WorkerStatus.
// Skipped lists prefetch images not pulled because the cache is at its cap.
type ImageCacheStatus struct {
	UsedBytes int64    `json:"usedBytes"`
	MaxBytes  int64    `json:"maxBytes"`
	Skipped   []string `json:"skipped,omitempty"`
}
