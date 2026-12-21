package cgroup

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// WorkerLeaf is the v2 cgroup that Workerlet and every other process of the
// Pod are moved into, so that the Pod cgroup can delegate controllers to the
// sandbox cgroups next to it.
const WorkerLeaf = "workerlet"

// Prepare detects the cgroup version and makes the Pod's cgroup usable as
// the parent of per-sandbox cgroups (docs/03-workerlet.md §3):
//
//	v1: bind-remount every controller mount read-write.
//	v2: needs a private cgroup namespace; remount read-write, move all Pod
//	    processes into WorkerLeaf, enable controllers for children (like
//	    substrate's cgroup.Delegate).
func Prepare(mounts []Mount) (int, error) {
	switch v := Version(mounts); v {
	case 1:
		return v, prepareV1(mounts)
	case 2:
		return v, prepareV2(mounts)
	default:
		return 0, errors.New("no cgroup filesystem mounted")
	}
}

func prepareV1(mounts []Mount) error {
	for _, m := range mounts {
		if m.FSType == "cgroup" {
			if err := remountRW(m); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareV2(mounts []Mount) error {
	var root *Mount
	for i := range mounts {
		if mounts[i].FSType == "cgroup2" {
			root = &mounts[i]
			break
		}
	}
	// Without a private cgroupns, "/" would be the node's root cgroup:
	// refuse rather than touch the node. CRI runtimes use a private cgroupns
	// on v2 by default (containerd, CRI-O).
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	// "0::/workerlet": an earlier Workerlet in this container already moved
	// the Pod's processes (and so this one) into the leaf.
	if cur := strings.TrimSpace(string(self)); cur != "0::/" && cur != "0::/"+WorkerLeaf {
		return fmt.Errorf("cgroup v2 needs a private cgroup namespace; /proc/self/cgroup is %q", cur)
	}
	if err := remountRW(*root); err != nil {
		return err
	}

	// "No internal processes": a cgroup that hands controllers to children
	// must not contain processes itself. Retry, since processes may fork
	// while we move them.
	leaf := filepath.Join(root.Point, WorkerLeaf)
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		return err
	}
	// Loop until the root is empty: processes may fork while we move them
	// (bounded like substrate's moveProcs).
	moved := 0
	for pass := 0; ; pass++ {
		procs, err := os.ReadFile(filepath.Join(root.Point, "cgroup.procs"))
		if err != nil {
			return err
		}
		pids := bytes.Fields(procs)
		if len(pids) == 0 {
			slog.Info("cgroup v2: pod processes moved into leaf", "leaf", leaf, "moved", moved, "passes", pass)
			break
		}
		if pass == 100 {
			return fmt.Errorf("cgroup v2: processes keep appearing in the root cgroup after %d passes: %s", pass, bytes.Join(pids, []byte(" ")))
		}
		for _, pid := range pids {
			// ESRCH: the process has exited meanwhile.
			if err := os.WriteFile(filepath.Join(leaf, "cgroup.procs"), pid, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("move pid %s into %s: %w", pid, leaf, err)
			}
			moved++
		}
	}

	avail, err := os.ReadFile(filepath.Join(root.Point, "cgroup.controllers"))
	if err != nil {
		return err
	}
	var enabled []string
	for _, c := range strings.Fields(string(avail)) {
		if err := os.WriteFile(filepath.Join(root.Point, "cgroup.subtree_control"), []byte("+"+c), 0); err != nil {
			slog.Warn("cgroup v2: cannot delegate controller", "controller", c, "err", err)
			continue
		}
		enabled = append(enabled, c)
	}
	for _, need := range []string{"cpu", "memory"} {
		if !slices.Contains(enabled, need) {
			return fmt.Errorf("cgroup v2: controller %q not available for sandboxes (enabled: %v)", need, enabled)
		}
	}
	slog.Info("cgroup v2 delegated", "path", root.Point, "controllers", enabled)
	return nil
}

// remountRW clears the read-only flag of a cgroup mount (needs SYS_ADMIN and
// AppArmor unconfined). A bind remount must keep the locked per-mount flags.
func remountRW(m Mount) error {
	if !m.ReadOnly() {
		return nil
	}
	flags := uintptr(unix.MS_REMOUNT | unix.MS_BIND)
	for _, o := range m.Options {
		switch o {
		case "nosuid":
			flags |= unix.MS_NOSUID
		case "nodev":
			flags |= unix.MS_NODEV
		case "noexec":
			flags |= unix.MS_NOEXEC
		case "relatime":
			flags |= unix.MS_RELATIME
		case "noatime":
			flags |= unix.MS_NOATIME
		case "nodiratime":
			flags |= unix.MS_NODIRATIME
		case "strictatime":
			flags |= unix.MS_STRICTATIME
		}
	}
	if err := unix.Mount("none", m.Point, "", flags, ""); err != nil {
		return fmt.Errorf("remount %s rw: %w", m.Point, err)
	}
	slog.Info("cgroup remounted rw", "path", m.Point)
	return nil
}

// LimitSandboxes creates SandboxParent, the cgroup that holds every sandbox
// cgroup, and caps it at cpuMilli / memMiB: the Pod's limits minus what is
// reserved for Workerlet. Sandbox limits may overcommit, but together they can
// never take Workerlet's share (docs/03-workerlet.md §4). Idempotent.
func LimitSandboxes(mounts []Mount, version int, cpuMilli, memMiB int64) error {
	if cpuMilli <= 0 || memMiB <= 0 {
		return fmt.Errorf("sandbox cgroup limits must be > 0 (cpu %dm, memory %dMiB): reserved capacity exceeds the Pod's limits", cpuMilli, memMiB)
	}
	quota := []byte(strconv.FormatInt(cpuMilli*cpuPeriod/1000, 10))
	mem := []byte(strconv.FormatInt(memMiB<<20, 10))
	if version == 2 {
		root := ""
		for _, m := range mounts {
			if m.FSType == "cgroup2" {
				root = m.Point
				break
			}
		}
		dir := filepath.Join(root, SandboxParent)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		// Hand the controllers enabled at the root on to the sandbox cgroups.
		enabled, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
		if err != nil {
			return err
		}
		for _, c := range strings.Fields(string(enabled)) {
			if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("+"+c), 0); err != nil {
				return fmt.Errorf("%s: enable %s: %w", dir, c, err)
			}
		}
		if err := writeAll(dir, map[string][]byte{
			"cpu.max":    []byte(string(quota) + " " + strconv.Itoa(cpuPeriod)),
			"memory.max": mem,
		}); err != nil {
			return err
		}
		// No swap for sandboxes on swap-enabled nodes; hierarchical on v2,
		// so this covers every sandbox cgroup.
		noSwap, err := NoSwap(mounts, version, SandboxParent)
		if err != nil {
			return err
		}
		slog.Info("sandboxes cgroup capped", "path", dir, "cpuQuota", string(quota), "memoryBytes", string(mem), "noSwap", noSwap)
		return nil
	}
	for _, m := range mounts {
		if m.FSType != "cgroup" {
			continue
		}
		dir := filepath.Join(m.Point, SandboxParent)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		ctrls := strings.Split(filepath.Base(m.Point), ",")
		// A mount may combine controllers (e.g. "cpuset,cpu"): handle each.
		if slices.Contains(ctrls, "cpuset") {
			// A new v1 cpuset cgroup starts with no CPUs or memory nodes and
			// cannot take tasks; copy them from the parent.
			for _, f := range []string{"cpuset.cpus", "cpuset.mems"} {
				v, err := os.ReadFile(filepath.Join(m.Point, f))
				if err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(dir, f), v, 0); err != nil {
					return fmt.Errorf("%s/%s: %w", dir, f, err)
				}
			}
		}
		if slices.Contains(ctrls, "memory") {
			// Without hierarchy the cap on sandboxes/ would not bound its
			// children; it is on by default, but say so if not.
			if v, err := os.ReadFile(filepath.Join(dir, "memory.use_hierarchy")); err == nil && strings.TrimSpace(string(v)) != "1" {
				if err := os.WriteFile(filepath.Join(dir, "memory.use_hierarchy"), []byte("1"), 0); err != nil {
					slog.Warn("cgroup v1: memory.use_hierarchy is 0; the sandboxes cap may not apply", "err", err)
				}
			}
			if err := writeAll(dir, map[string][]byte{"memory.limit_in_bytes": mem}); err != nil {
				return err
			}
		}
		if slices.Contains(ctrls, "cpu") {
			if err := writeAll(dir, map[string][]byte{
				"cpu.cfs_period_us": []byte(strconv.Itoa(cpuPeriod)),
				"cpu.cfs_quota_us":  quota,
			}); err != nil {
				return err
			}
		}
	}
	// No swap for all sandboxes together; each sandbox cgroup gets its own
	// limit at create (memsw is not hierarchical on v1).
	noSwap, err := NoSwap(mounts, version, SandboxParent)
	if err != nil {
		return err
	}
	if !noSwap {
		slog.Warn("cgroup v1: no swap accounting (memory.memsw.*); on a node with swap, sandboxes over their memory limit are swapped out instead of OOM-killed")
	}
	slog.Info("sandboxes cgroup capped", "version", 1, "cpuQuota", string(quota), "memoryBytes", string(mem), "noSwap", noSwap)
	return nil
}

const cpuPeriod = 100000

func writeAll(dir string, files map[string][]byte) error {
	for name, v := range files {
		if err := os.WriteFile(filepath.Join(dir, name), v, 0); err != nil {
			return fmt.Errorf("%s/%s: %w", dir, name, err)
		}
	}
	return nil
}
