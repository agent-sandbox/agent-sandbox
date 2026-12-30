package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Workerlet reads no file and takes no flags: every setting is an
// environment variable of its container, set in the pool's podTemplate
// (docs/config/env.md), like K8s workloads. A variable that is unset or empty
// leaves the default.

// Workerlet is the Workerlet configuration. See docs/03-workerlet.md.
type Workerlet struct {
	Listen            string
	LogLevel          string
	InternalTokenFile string

	// Runtime: "runsc" in production, "fake" for control-plane development.
	Runtime string
	// Network: "sandbox" (per-sandbox netns, Linux) or "dev" (dial DevTarget).
	Network   string
	DevTarget string
	// SandboxSubnet is split into one /30 per sandbox (docs/04-network.md).
	SandboxSubnet string
	// DeniedCIDRs are added to the built-in egress deny list.
	DeniedCIDRs []string
	// AllowedPrivateTCP lists exact RFC 1918 destinations for the whole Worker.
	AllowedPrivateTCP string
	// SandboxDNS: upstream nameservers of Workerlet's DNS relay for
	// sandboxes (default: the Pod's, docs/04-network.md §5).
	SandboxDNS []string

	RunscPath string
	RunscRoot string
	StateDir  string // per-sandbox bundle + overlay (disk)
	RunDir    string // netns mounts, resolv.conf, ...
	// ImageCache: template images pulled and unpacked on this Worker.
	ImageCache ImageCache
	// SandboxArgs is used only for an image without Entrypoint and Cmd.
	// SandboxEnv is the base environment; the image's ENV overrides it.
	SandboxArgs   []string
	SandboxEnv    []string
	SkipEnvdInit  bool
	EnvdReadyWait Duration
	// ReadyPortsWait bounds the wait for a template's ready ports after envd.
	ReadyPortsWait Duration
	// SandboxLogMaxMiB caps a sandbox's output file in its state dir; above
	// it the file is rotated once (so at most 2x per sandbox). docs/03-workerlet.md §9.
	SandboxLogMaxMiB int64

	// AllowSuid (default false) lets a setuid/setgid binary in a sandbox
	// raise the process's IDs (runsc --allow-suid): sudo and su then work for
	// a non-root user. Inside gVisor's kernel only; see docs/03-workerlet.md §6.
	AllowSuid bool

	Capacity Capacity

	// SandboxSysAdmin: env SANDBOX_SYS_ADMIN=true (default false) gives
	// sandboxes CAP_SYS_ADMIN inside gVisor (runtime.Runsc.SysAdmin).
	SandboxSysAdmin bool

	// Pod identity, from the Downward API environment.
	PodName string
	PodUID  string
}

// Capacity follows the K8s scheduler (docs/03-workerlet.md §4): the sum of
// sandbox requests stays within the Pod's requests minus Reserved*; each
// sandbox's limits must fit the Pod's limits, and limits may overcommit.
// ImageCache configures how template images are pulled and kept.
type ImageCache struct {
	Dir string // on the Worker's state volume (emptyDir)
	// MaxGiB caps the unpacked images (default 200); least recently used ones that no
	// sandbox uses are removed above it. The Worker Pod has no
	// ephemeral-storage limit: cache and writable layers use the node's disk.
	MaxGiB      int64
	PullTimeout Duration
	// Insecure: reach registries over plain HTTP (test registries only).
	Insecure bool
}

type Capacity struct {
	// The Worker Pod's own resources, from the CPU_REQUEST, MEMORY_REQUEST,
	// CPU_LIMIT, MEMORY_LIMIT env (Downward API resourceFieldRef, divisor
	// 1m / 1Mi).
	CPURequestMilli  int64
	CPULimitMilli    int64
	MemoryRequestMiB int64
	MemoryLimitMiB   int64
	// Reserved for Workerlet itself (and the runsc CLI calls it makes), taken
	// off both the requests (admission) and the limits: all sandbox cgroups
	// sit in one parent capped at limits − reserved, so sandboxes can never
	// use it up at run time (docs/03-workerlet.md §4). Default 1 CPU / 4GiB:
	// Workerlet holds every sandbox's state in memory and its image pulls
	// (decompression, unpacked files in the page cache) run in this share.
	ReservedCPUMilli  int64
	ReservedMemoryMiB int64
	// SandboxOverheadMiB is added to each sandbox's memory request for
	// memory it uses outside its own cgroup. The gVisor sentry and gofer run
	// inside the sandbox cgroup, so this is 0 by default.
	SandboxOverheadMiB int64
	MaxSandboxes       int64
	// EvictionMemoryAvailablePercent: when less than this share of the
	// sandboxes' memory (limits − reserved) is available, Workerlet refuses
	// new sandboxes and evicts those that use more than their request
	// (docs/03-workerlet.md §4.2). Default 5; 0 turns it off.
	EvictionMemoryAvailablePercent int64
}

// SandboxLimits is what all sandboxes together may use at run time: the Pod's
// limits minus the reserve. The "sandboxes" cgroup is capped at it.
func (c Capacity) SandboxLimits() (cpuMilli, memoryMiB int64) {
	return c.CPULimitMilli - c.ReservedCPUMilli, c.MemoryLimitMiB - c.ReservedMemoryMiB
}

func DefaultWorkerlet() *Workerlet {
	return &Workerlet{
		Listen:            ":9090",
		LogLevel:          "info",
		InternalTokenFile: "/etc/agent-sandbox/apiserver/server.json",
		Runtime:           "runsc",
		Network:           "sandbox",
		SandboxSubnet:     "10.250.0.0/16",
		RunscPath:         "/usr/local/bin/runsc",
		RunscRoot:         "/run/agent-sandbox/runsc",
		StateDir:          "/var/lib/agent-sandbox/sandboxes",
		RunDir:            "/run/agent-sandbox",
		ImageCache: ImageCache{
			Dir:         "/var/lib/agent-sandbox/images",
			MaxGiB:      200,
			PullTimeout: Duration{10 * time.Minute},
		},
		SandboxArgs: []string{"/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"},
		SandboxEnv: []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
			//not in Firecracker, so envd does not poll MMDS and logs to stdout.
			"ENVD_EXTRA_ARGS=-isnotfc",
		},
		EnvdReadyWait:    Duration{10 * time.Second},
		ReadyPortsWait:   Duration{60 * time.Second},
		SandboxLogMaxMiB: 4,
		Capacity: Capacity{
			ReservedCPUMilli:  1000,
			ReservedMemoryMiB: 4096,
			MaxSandboxes:      1000,

			EvictionMemoryAvailablePercent: 5,
		},
	}
}

// Environment variables of Workerlet (documented in docs/config/env.md;
// TestEnvDocumented keeps the two in step).
const (
	envPodName           = "POD_NAME"
	envPodUID            = "POD_UID"
	envLogLevel          = "WORKERLET_LOG_LEVEL"
	envListen            = "WORKERLET_LISTEN"
	envInternalTokenFile = "WORKERLET_INTERNAL_TOKEN_FILE"
	envRuntime           = "WORKERLET_RUNTIME"
	envNetwork           = "WORKERLET_NETWORK"
	envDevTarget         = "WORKERLET_DEV_TARGET"
	envRunscPath         = "WORKERLET_RUNSC_PATH"
	envRunscRoot         = "WORKERLET_RUNSC_ROOT"
	envStateDir          = "WORKERLET_STATE_DIR"
	envRunDir            = "WORKERLET_RUN_DIR"
	envImageCacheDir     = "WORKERLET_IMAGE_CACHE_DIR"
	envImageCacheMaxGiB  = "WORKERLET_IMAGE_CACHE_MAX_GIB"
	envImagePullTimeout  = "WORKERLET_IMAGE_PULL_TIMEOUT"
	envImageInsecure     = "WORKERLET_IMAGE_INSECURE"
	envSkipEnvdInit      = "WORKERLET_SKIP_ENVD_INIT"
	envEnvdReadyWait     = "WORKERLET_ENVD_READY_WAIT"
	envReadyPortsWait    = "WORKERLET_READY_PORTS_WAIT"
	envMaxSandboxes      = "WORKERLET_MAX_SANDBOXES"
	envReservedCPUMilli  = "WORKERLET_RESERVED_CPU_MILLI"
	envReservedMemMiB    = "WORKERLET_RESERVED_MEMORY_MIB"
	envEvictionMemPct    = "WORKERLET_EVICTION_MEMORY_AVAILABLE_PERCENT"
	envSandboxSubnet     = "SANDBOX_SUBNET"
	envSandboxDeniedCIDR = "SANDBOX_DENIED_CIDRS"
	envPrivateTCP        = "SANDBOX_ALLOWED_PRIVATE_TCP"
	envSandboxDNS        = "SANDBOX_DNS"
	envSandboxArgs       = "SANDBOX_ARGS"
	envSandboxEnv        = "SANDBOX_ENV"
	envSandboxLogMaxMiB  = "SANDBOX_LOG_MAX_MIB"
	envSandboxOverhead   = "SANDBOX_OVERHEAD_MIB"
	envSandboxSysAdmin   = "SANDBOX_SYS_ADMIN"
	envSandboxAllowSuid  = "SANDBOX_ALLOW_SUID"
	// The Worker Pod's own resources (Downward API resourceFieldRef, divisor
	// 1m / 1Mi); required.
	envCPURequest    = "CPU_REQUEST"
	envCPULimit      = "CPU_LIMIT"
	envMemoryRequest = "MEMORY_REQUEST"
	envMemoryLimit   = "MEMORY_LIMIT"
)

// WorkerletEnvNames lists every variable LoadWorkerlet reads.
var WorkerletEnvNames = []string{
	envPodName, envPodUID, envLogLevel, envListen, envInternalTokenFile, envRuntime, envNetwork,
	envDevTarget, envRunscPath, envRunscRoot, envStateDir, envRunDir, envImageCacheDir,
	envImageCacheMaxGiB, envImagePullTimeout, envImageInsecure, envSkipEnvdInit, envEnvdReadyWait,
	envReadyPortsWait, envMaxSandboxes, envReservedCPUMilli, envReservedMemMiB, envEvictionMemPct, envSandboxSubnet,
	envSandboxDeniedCIDR, envPrivateTCP, envSandboxDNS, envSandboxArgs, envSandboxEnv, envSandboxLogMaxMiB,
	envSandboxOverhead, envSandboxSysAdmin, envSandboxAllowSuid, envCPURequest, envCPULimit,
	envMemoryRequest, envMemoryLimit,
}

// maxEvictionPercent is the largest EvictionMemoryAvailablePercent.
const maxEvictionPercent = 25

// LoadWorkerlet returns the defaults overlaid with the environment.
func LoadWorkerlet() (*Workerlet, error) {
	c := DefaultWorkerlet()
	var errs []string
	str := func(dst *string, name string) {
		if v := os.Getenv(name); v != "" {
			*dst = v
		}
	}
	list := func(dst *[]string, name, sep string) {
		if v := os.Getenv(name); v != "" {
			*dst = nil
			for _, f := range strings.Split(v, sep) {
				if f = strings.TrimSpace(f); f != "" {
					*dst = append(*dst, f)
				}
			}
		}
	}
	boolean := func(dst *bool, name string) {
		if v := os.Getenv(name); v != "" {
			on, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s=%q: want true or false", name, v))
				return
			}
			*dst = on
		}
	}
	integer := func(dst *int64, name string) {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s=%q: want an integer", name, v))
				return
			}
			*dst = n
		}
	}
	dur := func(dst *Duration, name string) {
		if v := os.Getenv(name); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s=%q: want a duration like 30s or 5m", name, v))
				return
			}
			dst.Duration = d
		}
	}
	str(&c.LogLevel, envLogLevel)
	str(&c.Listen, envListen)
	str(&c.InternalTokenFile, envInternalTokenFile)
	str(&c.Runtime, envRuntime)
	str(&c.Network, envNetwork)
	str(&c.DevTarget, envDevTarget)
	str(&c.RunscPath, envRunscPath)
	str(&c.RunscRoot, envRunscRoot)
	str(&c.StateDir, envStateDir)
	str(&c.RunDir, envRunDir)
	str(&c.ImageCache.Dir, envImageCacheDir)
	integer(&c.ImageCache.MaxGiB, envImageCacheMaxGiB)
	dur(&c.ImageCache.PullTimeout, envImagePullTimeout)
	boolean(&c.ImageCache.Insecure, envImageInsecure)
	boolean(&c.SkipEnvdInit, envSkipEnvdInit)
	dur(&c.EnvdReadyWait, envEnvdReadyWait)
	dur(&c.ReadyPortsWait, envReadyPortsWait)
	integer(&c.Capacity.MaxSandboxes, envMaxSandboxes)
	integer(&c.Capacity.ReservedCPUMilli, envReservedCPUMilli)
	integer(&c.Capacity.ReservedMemoryMiB, envReservedMemMiB)
	integer(&c.Capacity.EvictionMemoryAvailablePercent, envEvictionMemPct)
	str(&c.SandboxSubnet, envSandboxSubnet)
	list(&c.DeniedCIDRs, envSandboxDeniedCIDR, ",")
	str(&c.AllowedPrivateTCP, envPrivateTCP)
	list(&c.SandboxDNS, envSandboxDNS, ",")
	list(&c.SandboxArgs, envSandboxArgs, " ")
	list(&c.SandboxEnv, envSandboxEnv, "\n")
	integer(&c.SandboxLogMaxMiB, envSandboxLogMaxMiB)
	integer(&c.Capacity.SandboxOverheadMiB, envSandboxOverhead)
	boolean(&c.SandboxSysAdmin, envSandboxSysAdmin)
	boolean(&c.AllowSuid, envSandboxAllowSuid)
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}

	// Pressure ends at twice the threshold: it must stay well below 100%.
	if p := c.Capacity.EvictionMemoryAvailablePercent; p < 0 || p > maxEvictionPercent {
		return nil, fmt.Errorf("%s=%d: want 0 (off) to %d", envEvictionMemPct, p, maxEvictionPercent)
	}

	c.PodName = os.Getenv(envPodName)
	if c.PodUID = os.Getenv(envPodUID); c.PodUID == "" {
		return nil, fmt.Errorf("POD_UID is required (Downward API metadata.uid)")
	}
	c2 := &c.Capacity
	for _, f := range []struct {
		v   *int64
		env string
	}{
		{&c2.CPURequestMilli, envCPURequest}, {&c2.CPULimitMilli, envCPULimit},
		{&c2.MemoryRequestMiB, envMemoryRequest}, {&c2.MemoryLimitMiB, envMemoryLimit},
	} {
		var err error
		if *f.v, err = envInt(f.env); err != nil {
			return nil, err
		}
	}
	if c2.CPURequestMilli <= c2.ReservedCPUMilli || c2.MemoryRequestMiB <= c2.ReservedMemoryMiB {
		return nil, fmt.Errorf("worker Pod requests (cpu %dm, memory %dMiB) must exceed the reserved capacity (cpu %dm, memory %dMiB); set resources.requests on the Pod",
			c2.CPURequestMilli, c2.MemoryRequestMiB, c2.ReservedCPUMilli, c2.ReservedMemoryMiB)
	}
	if c2.CPURequestMilli > c2.CPULimitMilli || c2.MemoryRequestMiB > c2.MemoryLimitMiB {
		return nil, fmt.Errorf("worker Pod requests exceed its limits")
	}
	if c2.CPULimitMilli <= c2.ReservedCPUMilli || c2.MemoryLimitMiB <= c2.ReservedMemoryMiB {
		return nil, fmt.Errorf("worker Pod limits (cpu %dm, memory %dMiB) must exceed the reserved capacity", c2.CPULimitMilli, c2.MemoryLimitMiB)
	}
	return c, nil
}

func envInt(name string) (int64, error) {
	v := os.Getenv(name)
	if v == "" {
		return 0, fmt.Errorf("%s is required (Downward API resourceFieldRef)", name)
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}
