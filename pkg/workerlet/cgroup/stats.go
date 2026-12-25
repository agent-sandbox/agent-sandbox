package cgroup

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Stats is a cgroup's resource usage: a sandbox's (metrics API), or the
// Worker Pod's and all sandboxes' together (Worker metrics).
type Stats struct {
	CPUUsageNanos uint64 // cumulative CPU time
	MemoryBytes   int64  // current usage, page cache included
	CacheBytes    int64  // page cache part of MemoryBytes
	InactiveFile  int64  // inactive page cache: MemoryBytes − InactiveFile is the working set
	MemoryLimit   int64  // 0: none
	// CFS bandwidth control, cumulative: periods with runnable tasks, and
	// how many of them were throttled (0 without a CPU limit).
	CPUPeriods   uint64
	CPUThrottled uint64
}

// WorkingSet is the memory that cannot be reclaimed easily, as kubelet and
// kubectl top count it: usage minus inactive page cache.
func (s Stats) WorkingSet() int64 { return max(s.MemoryBytes-s.InactiveFile, 0) }

// SandboxStats reads the cgroup of one sandbox (cgroupsPath
// "/sandboxes/<name>" under the Pod's cgroup).
func SandboxStats(mounts []Mount, version int, name string) (Stats, error) {
	return readStats(mounts, version, filepath.Join(SandboxParent, name))
}

// PodStats reads the Worker Pod's own cgroup (the root of the cgroup mounts
// inside the container): Workerlet and every sandbox.
func PodStats(mounts []Mount, version int) (Stats, error) {
	return readStats(mounts, version, "")
}

// SandboxesStats reads the parent cgroup of all sandboxes.
func SandboxesStats(mounts []Mount, version int) (Stats, error) {
	return readStats(mounts, version, SandboxParent)
}

// SandboxMemory is the memory one sandbox holds (memoryHeld).
func SandboxMemory(mounts []Mount, version int, name string) (int64, error) {
	return memoryHeld(mounts, version, filepath.Join(SandboxParent, name))
}

// SandboxesMemory is the memory all sandboxes hold together (memoryHeld).
func SandboxesMemory(mounts []Mount, version int) (int64, error) {
	return memoryHeld(mounts, version, SandboxParent)
}

// memoryHeld is a cgroup's memory usage minus its page cache of files, active
// and inactive: what the kernel cannot reclaim before it OOM-kills. Guest
// memory is shared memory (gVisor's memory file), which is not in the
// *_file counters and so counts as held.
func memoryHeld(mounts []Mount, version int, rel string) (int64, error) {
	for _, m := range mounts {
		dir, usage := filepath.Join(m.Point, rel), ""
		switch {
		case version == 2 && m.FSType == "cgroup2":
			usage = "memory.current"
		case version == 1 && m.FSType == "cgroup" && slices.Contains(strings.Split(filepath.Base(m.Point), ","), "memory"):
			usage = "memory.usage_in_bytes"
		default:
			continue
		}
		used, err := readInt(filepath.Join(dir, usage))
		if err != nil {
			return 0, err
		}
		stat, err := statFields(filepath.Join(dir, "memory.stat"))
		if err != nil {
			return 0, err
		}
		return max(used-total(stat, "active_file")-total(stat, "inactive_file"), 0), nil
	}
	return 0, fmt.Errorf("no memory cgroup")
}

// readStats reads the cgroup at rel under the mounts. v1 memory counters are
// the hierarchical total_* ones (the same as the local ones in a leaf).
func readStats(mounts []Mount, version int, rel string) (Stats, error) {
	var st Stats
	if version == 2 {
		root := v2Root(mounts)
		if root == "" {
			return st, fmt.Errorf("no cgroup2 mount")
		}
		dir := filepath.Join(root, rel)
		cpu, err := statFields(filepath.Join(dir, "cpu.stat"))
		if err != nil {
			return st, err
		}
		usec, ok := cpu["usage_usec"]
		if !ok {
			return st, fmt.Errorf("%s: no usage_usec", filepath.Join(dir, "cpu.stat"))
		}
		st.CPUUsageNanos = uint64(usec) * 1000
		st.CPUPeriods, st.CPUThrottled = uint64(cpu["nr_periods"]), uint64(cpu["nr_throttled"])
		if st.MemoryBytes, err = readInt(filepath.Join(dir, "memory.current")); err != nil {
			return st, err
		}
		mem, _ := statFields(filepath.Join(dir, "memory.stat"))
		st.CacheBytes, st.InactiveFile = mem["file"], mem["inactive_file"]
		st.MemoryLimit, _ = readInt(filepath.Join(dir, "memory.max")) // "max": 0
		return st, nil
	}
	found := false
	for _, m := range mounts {
		if m.FSType != "cgroup" {
			continue
		}
		ctrls := strings.Split(filepath.Base(m.Point), ",")
		dir := filepath.Join(m.Point, rel)
		if slices.Contains(ctrls, "cpuacct") {
			n, err := readInt(filepath.Join(dir, "cpuacct.usage"))
			if err != nil {
				return st, err
			}
			st.CPUUsageNanos, found = uint64(n), true
		}
		if slices.Contains(ctrls, "cpu") {
			cpu, _ := statFields(filepath.Join(dir, "cpu.stat"))
			st.CPUPeriods, st.CPUThrottled = uint64(cpu["nr_periods"]), uint64(cpu["nr_throttled"])
		}
		if slices.Contains(ctrls, "memory") {
			var err error
			if st.MemoryBytes, err = readInt(filepath.Join(dir, "memory.usage_in_bytes")); err != nil {
				return st, err
			}
			mem, _ := statFields(filepath.Join(dir, "memory.stat"))
			st.CacheBytes, st.InactiveFile = total(mem, "cache"), total(mem, "inactive_file")
			st.MemoryLimit, _ = readInt(filepath.Join(dir, "memory.limit_in_bytes"))
		}
	}
	if !found {
		return st, fmt.Errorf("no cpuacct cgroup for %q", rel)
	}
	return st, nil
}

// total is a v1 memory.stat counter: total_<key> (hierarchical) when there.
func total(stat map[string]int64, key string) int64 {
	if v, ok := stat["total_"+key]; ok {
		return v
	}
	return stat[key]
}

func v2Root(mounts []Mount) string {
	root := ""
	for _, m := range mounts {
		if m.FSType == "cgroup2" {
			root = m.Point
		}
	}
	return root
}

// Pressure is the share of time (percent, average over the last 10 s) in
// which some, or all (full), runnable tasks of a cgroup were stalled on a
// resource (PSI, cgroup v2 <resource>.pressure).
type Pressure struct {
	Some float64 `json:"some"`
	Full float64 `json:"full"`
}

// PodPressure reads the PSI of the Worker Pod's cgroup for cpu, memory and
// io. ok is false on cgroup v1 or a kernel without PSI.
func PodPressure(mounts []Mount, version int) (cpu, memory, io Pressure, ok bool) {
	root := v2Root(mounts)
	if version != 2 || root == "" {
		return
	}
	var err error
	if cpu, err = readPressure(filepath.Join(root, "cpu.pressure")); err != nil {
		return
	}
	if memory, err = readPressure(filepath.Join(root, "memory.pressure")); err != nil {
		return
	}
	if io, err = readPressure(filepath.Join(root, "io.pressure")); err != nil {
		return
	}
	return cpu, memory, io, true
}

// readPressure parses "some avg10=1.50 avg60=... total=..." and the "full"
// line (absent for cpu on older kernels).
func readPressure(path string) (Pressure, error) {
	var p Pressure
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	seen := false
	for _, line := range strings.Split(string(b), "\n") {
		kind, rest, _ := strings.Cut(line, " ")
		for _, f := range strings.Fields(rest) {
			v, ok := strings.CutPrefix(f, "avg10=")
			if !ok {
				continue
			}
			x, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return p, fmt.Errorf("%s: %v", path, err)
			}
			switch kind {
			case "some":
				p.Some, seen = x, true
			case "full":
				p.Full = x
			}
		}
	}
	if !seen {
		return p, fmt.Errorf("%s: no some avg10", path)
	}
	return p, nil
}

func readInt(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	s := string(bytes.TrimSpace(b))
	if s == "max" {
		return 0, nil
	}
	return strconv.ParseInt(s, 10, 64)
}

// statFields reads every "key value" line of a cgroup stat file.
func statFields(path string) (map[string]int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			out[k] = n
		}
	}
	return out, nil
}

// statField reads "key value" from a cgroup stat file.
func statField(path, key string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if ok && k == key {
			return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, fmt.Errorf("%s: no %s", path, key)
}

// OOMKills returns how many processes the kernel OOM-killed in a sandbox's
// cgroup (v2 memory.events, v1 memory.oom_control; kernels without the
// counter return an error).
func OOMKills(mounts []Mount, version int, name string) (int64, error) {
	for _, m := range mounts {
		switch {
		case version == 2 && m.FSType == "cgroup2":
			return statField(filepath.Join(m.Point, SandboxParent, name, "memory.events"), "oom_kill")
		case version == 1 && m.FSType == "cgroup" && slices.Contains(strings.Split(filepath.Base(m.Point), ","), "memory"):
			return statField(filepath.Join(m.Point, SandboxParent, name, "memory.oom_control"), "oom_kill")
		}
	}
	return 0, fmt.Errorf("no memory cgroup")
}
