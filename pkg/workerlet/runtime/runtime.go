// Package runtime starts and stops sandbox instances.
package runtime

import (
	"context"
	"os"
)

// Spec describes one sandbox instance.
type Spec struct {
	ID string
	// RootFS is the read-only base filesystem (the unpacked template image);
	// Args, Env and Cwd come from the image config (docs/03-workerlet.md §6.1).
	RootFS string
	Args   []string
	Env    []string
	Cwd    string
	// CPURequestMilli sets the CPU weight (shares) like kubelet; the limits
	// set the CPU quota and the memory limit. A memory request needs no cgroup
	// setting (kubelet sets none either): it only counts in admission.
	CPURequestMilli int64
	CPULimitMilli   int64
	MemoryLimitMiB  int64
	// DiskLimitMiB caps the writable layer (0 = runsc default); writes past
	// it fail with ENOSPC inside the sandbox.
	DiskLimitMiB int64
	// Dir is the per-sandbox state directory (bundle, overlay).
	Dir string
	// NetNSPath is the runtime netns the sandbox joins ("" = runtime default).
	NetNSPath string
	// Files bind-mounted read-only into the sandbox, guest path -> host path
	// (e.g. /etc/resolv.conf).
	Files map[string]string
	// Output is the file the sandbox writes its main process's stdout and
	// stderr to, directly (Workerlet never copies it; sandboxlog). nil: discarded.
	Output *os.File
}

// Instance is a started sandbox.
type Instance interface {
	// Done is closed when the sandbox has exited for any reason.
	Done() <-chan struct{}
	// Destroy force-stops the sandbox and removes its runtime state. Idempotent.
	Destroy(ctx context.Context) error
}

type Runtime interface {
	// Start creates and starts the sandbox; it returns once the init process runs.
	Start(ctx context.Context, spec Spec) (Instance, error)
	// Cleanup removes leftovers of a previous Workerlet process (startup only).
	Cleanup(ctx context.Context) error
}
