package workerlet

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/admission"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/cgroup"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/runtime"
)

// evictionManager has 1000 MiB for sandboxes (threshold 5%: 50 MiB) and a
// directory standing in for the cgroup v2 mount.
func evictionManager(t *testing.T) (m *Manager, setMemory func(name string, heldMiB, fileMiB int64)) {
	t.Helper()
	cfg := config.DefaultWorkerlet()
	cfg.StateDir = t.TempDir()
	cfg.Capacity.CPURequestMilli, cfg.Capacity.CPULimitMilli = 9000, 9000
	cfg.Capacity.MemoryRequestMiB, cfg.Capacity.MemoryLimitMiB = 5096, 5096
	m = NewManager(cfg, admission.New(cfg.Capacity), nil, nil, nil)
	root := t.TempDir()
	m.SetHost("", []cgroup.Mount{{Point: root, FSType: "cgroup2"}}, 2)
	return m, func(name string, held, file int64) {
		dir := filepath.Join(root, cgroup.SandboxParent, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mib := func(n int64) string { return strconv.FormatInt(n<<20, 10) }
		os.WriteFile(filepath.Join(dir, "memory.current"), []byte(mib(held+file)+"\n"), 0o644)
		// shmem is guest memory: part of "file", but not of the *_file counters.
		os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 0\nfile "+mib(held+file)+"\nshmem "+mib(held)+
			"\nactive_file "+mib(file)+"\ninactive_file 0\n"), 0o644)
	}
}

func addSandbox(t *testing.T, m *Manager, id string, requestMiB int64) {
	t.Helper()
	res := workerapi.SandboxResources{CPURequestMilli: 100, CPULimitMilli: 100, MemoryRequestMiB: requestMiB, MemoryLimitMiB: 900}
	if err := m.ledger.Reserve(id, res); err != nil {
		t.Fatal(err)
	}
	inst, _ := runtime.Fake{}.Start(t.Context(), runtime.Spec{})
	m.sandboxes[id] = &sandbox{inst: inst, info: workerapi.Sandbox{SandboxID: id, State: workerapi.StateRunning, SandboxResources: res}}
}

func pressured(st workerapi.WorkerStatus) bool {
	return slices.Contains(st.UnschedulableReasons, workerapi.UnschedulableMemoryPressure)
}

func check(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.checkMemory(); err != nil {
		t.Fatal(err)
	}
}

func ids(m *Manager) string {
	var out []string
	for _, s := range m.List() {
		out = append(out, s.SandboxID)
	}
	return strings.Join(out, " ")
}

func TestMemoryEviction(t *testing.T) {
	m, set := evictionManager(t)
	addSandbox(t, m, "a", 100) // 200 above its request
	addSandbox(t, m, "b", 100) // 250 above
	addSandbox(t, m, "g", 400) // the largest, within its request
	set("sbx-a", 300, 0)
	set("sbx-b", 350, 0)
	set("sbx-g", 390, 0)

	// Page cache does not count: 900 held, 90 of files, 100 available.
	set("", 900, 90)
	check(t, m)
	if ids(m) != "a b g" || pressured(m.Status()) {
		t.Fatalf("no pressure: %s, pressure %v", ids(m), pressured(m.Status()))
	}

	// 40 available: only the one furthest above its request goes.
	before := m.Status()
	set("", 960, 0)
	check(t, m)
	st := m.Status()
	if ids(m) != "a g" || !pressured(st) || !st.Newer(before) || st.Allocated.Sandboxes != 2 {
		t.Fatalf("pressure: %s, status %+v", ids(m), st)
	}
	var werr *workerapi.Error
	if _, err := m.Get("b"); !errors.As(err, &werr) || werr.Exit != workerapi.ExitEvicted ||
		!strings.Contains(werr.Message, "memory used 350 MiB, request 100 MiB") {
		t.Fatalf("evicted sandbox: %v", err)
	}
	if an := m.anomalies.Since(0); len(an) != 1 || an[0].Kind != workerapi.AnomalySandboxEvicted || an[0].SandboxID != "b" {
		t.Fatalf("anomalies %+v", an)
	}

	// Between the threshold and twice it: still refusing, nothing evicted.
	small := workerapi.SandboxResources{CPURequestMilli: 100, CPULimitMilli: 100, MemoryRequestMiB: 10, MemoryLimitMiB: 10}
	set("", 930, 0)
	check(t, m)
	if err := m.ledger.Reserve("new", small); ids(m) != "a g" || !workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity) {
		t.Fatalf("below twice the threshold: %s, reserve %v", ids(m), err)
	}

	// Over.
	set("", 900, 0)
	check(t, m)
	if err := m.ledger.Reserve("new", small); err != nil || pressured(m.Status()) {
		t.Fatalf("pressure over: %v", err)
	}
}

// Sandboxes within their requests are never evicted.
func TestMemoryEvictionSparesRequests(t *testing.T) {
	m, set := evictionManager(t)
	addSandbox(t, m, "a", 500)
	addSandbox(t, m, "b", 500)
	set("sbx-a", 490, 0)
	set("sbx-b", 500, 0)
	set("", 990, 0)
	check(t, m)
	if ids(m) != "a b" || !pressured(m.Status()) {
		t.Fatalf("%s, pressure %v", ids(m), pressured(m.Status()))
	}
}
