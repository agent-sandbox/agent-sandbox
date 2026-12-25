// Package cgroup prepares the Worker Pod's cgroups for per-sandbox limits,
// on cgroup v1 and v2 alike (docs/03-workerlet.md §3). In both
// cases the cgroup mounts inside the container are rooted at the Pod's own
// cgroup, so runsc nests sandbox cgroups (cgroupsPath "/sbx-<id>") inside it.
package cgroup

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SandboxParent is the cgroup (under the Pod's own) that holds every sandbox
// cgroup; it is capped at the Pod's limits minus Workerlet's reserve.
const SandboxParent = "sandboxes"

// Mount is one cgroup mount from /proc/self/mountinfo.
type Mount struct {
	Point   string
	Options []string // per-mount options, e.g. ro, nosuid
	FSType  string   // "cgroup" (v1) or "cgroup2"
}

func (m Mount) ReadOnly() bool {
	for _, o := range m.Options {
		if o == "ro" {
			return true
		}
	}
	return false
}

// Mounts lists the cgroup mounts of this process.
func Mounts() ([]Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseMountinfo(f)
}

// mountinfo: id parent major:minor root point options [optional...] - fstype source superoptions
func parseMountinfo(r io.Reader) ([]Mount, error) {
	var out []Mount
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		sep := -1
		for i, v := range f {
			if v == "-" {
				sep = i
				break
			}
		}
		if sep < 6 || sep+1 >= len(f) {
			continue
		}
		if t := f[sep+1]; t == "cgroup" || t == "cgroup2" {
			out = append(out, Mount{Point: f[4], Options: strings.Split(f[5], ","), FSType: t})
		}
	}
	return out, sc.Err()
}

// Version reports 1 or 2; cgroup v1 wins when both are mounted (hybrid).
func Version(mounts []Mount) int {
	v := 0
	for _, m := range mounts {
		if m.FSType == "cgroup" {
			return 1
		}
		v = 2
	}
	return v
}

// RemoveLeaves removes leftover sandbox cgroups named prefix* in every
// hierarchy. runsc silently joins an existing cgroup without applying the
// new limits, so a stale leaf would leave a new sandbox unlimited (substrate
// removeStaleSandboxLeaf). Call only after all sandboxes are gone.
func RemoveLeaves(mounts []Mount, prefix string) error {
	var errs []error
	for _, m := range mounts {
		leaves, _ := filepath.Glob(filepath.Join(m.Point, prefix+"*"))
		for _, leaf := range leaves {
			// A cgroup emptied a moment ago may still be dying (EBUSY on
			// v2): retry with backoff for about two seconds.
			var err error
			for i, wait := 0, 50*time.Millisecond; i < 6; i, wait = i+1, wait*2 {
				if err = removeTree(leaf); err == nil {
					break
				}
				slog.Debug("stale cgroup busy, retrying", "path", leaf, "attempt", i+1, "err", err)
				time.Sleep(wait)
			}
			if err != nil {
				errs = append(errs, err)
			} else {
				slog.Info("removed stale cgroup", "path", leaf)
			}
		}
	}
	return errors.Join(errs...)
}

// killTimeout bounds how long KillSandbox waits for killed processes to exit.
const killTimeout = 5 * time.Second

// KillSandbox kills every process left in the cgroup of one sandbox
// (SandboxParent/<name>) and removes the cgroup, in every hierarchy. It
// returns how many processes it found; normally runsc has removed the cgroup
// and there is nothing to do.
func KillSandbox(mounts []Mount, name string) (int, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return 0, fmt.Errorf("invalid sandbox cgroup name %q", name)
	}
	found := map[int]bool{}
	deadline := time.Now().Add(killTimeout)
	for wait := 5 * time.Millisecond; ; wait = min(wait*2, 200*time.Millisecond) {
		var errs []error
		for _, m := range mounts {
			dir := filepath.Join(m.Point, SandboxParent, name)
			procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
			if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENODEV) { // else: removed
				errs = append(errs, err)
			}
			for _, f := range bytes.Fields(procs) {
				// 0 is a process outside this PID namespace; never signal it
				// (kill(0) is our own process group).
				pid, err := strconv.Atoi(string(f))
				if err != nil || pid <= 1 {
					continue
				}
				found[pid] = true
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					errs = append(errs, fmt.Errorf("kill %d: %w", pid, err))
				}
			}
			// v2 since Linux 5.14: all at once, including processes forked
			// meanwhile. Elsewhere the next round catches those.
			if err := writeExisting(filepath.Join(dir, "cgroup.kill"), []byte("1")); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENODEV) {
				errs = append(errs, err)
			}
			if err := removeTree(dir); err != nil {
				errs = append(errs, err) // EBUSY until the killed processes are gone
			}
		}
		if len(errs) == 0 {
			return len(found), nil
		}
		if time.Now().After(deadline) {
			return len(found), errors.Join(errs...)
		}
		time.Sleep(wait)
	}
}

// removeTree rmdirs a cgroup and its children, deepest first (cgroupfs only
// allows rmdir on empty cgroups; their control files go with them).
func removeTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := removeTree(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rmdir %s: %w", dir, err)
	}
	return nil
}

// NoSwap keeps the cgroup at rel (under the Pod's cgroup) from using swap,
// as Kubernetes does for containers: on a node with swap (e.g. zram) a
// cgroup over its memory limit would otherwise be swapped out instead of
// OOM-killed, and the memory limit would not hold. v1 sets
// memory.memsw.limit_in_bytes to memory.limit_in_bytes (memsw is not
// hierarchical: every sandbox cgroup needs it); v2 sets memory.swap.max to 0.
// ok is false when the kernel does not account swap (no such file): then
// swap cannot be limited.
func NoSwap(mounts []Mount, version int, rel string) (ok bool, err error) {
	if version == 2 {
		root := ""
		for _, m := range mounts {
			if m.FSType == "cgroup2" {
				root = m.Point
			}
		}
		err := writeExisting(filepath.Join(root, rel, "memory.swap.max"), []byte("0"))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	for _, m := range mounts {
		if m.FSType != "cgroup" || !slices.Contains(strings.Split(filepath.Base(m.Point), ","), "memory") {
			continue
		}
		dir := filepath.Join(m.Point, rel)
		memsw := filepath.Join(dir, "memory.memsw.limit_in_bytes")
		if _, err := os.Stat(memsw); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		limit, err := os.ReadFile(filepath.Join(dir, "memory.limit_in_bytes"))
		if err != nil {
			return false, err
		}
		if err := os.WriteFile(memsw, bytes.TrimSpace(limit), 0); err != nil {
			return false, fmt.Errorf("%s: %w", memsw, err)
		}
		return true, nil
	}
	return false, fmt.Errorf("no memory cgroup")
}

// writeExisting writes an existing cgroup file; unlike os.WriteFile it never
// creates one (ErrNotExist when the kernel does not provide it).
func writeExisting(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
