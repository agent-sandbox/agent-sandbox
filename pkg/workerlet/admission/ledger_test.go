package admission

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func size(cpuReq, cpuLim, memReq, memLim int64) workerapi.SandboxResources {
	return workerapi.SandboxResources{CPURequestMilli: cpuReq, CPULimitMilli: cpuLim, MemoryRequestMiB: memReq, MemoryLimitMiB: memLim}
}

// Worker Pod 3c/6c, 12Gi/24Gi, nothing reserved.
func worker() config.Capacity {
	return config.Capacity{CPURequestMilli: 3000, CPULimitMilli: 6000, MemoryRequestMiB: 12288, MemoryLimitMiB: 24576, MaxSandboxes: 1000}
}

func fill(t *testing.T, l *Ledger, r workerapi.SandboxResources) int {
	t.Helper()
	n := 0
	for ; n < 10000; n++ {
		err := l.Reserve(fmt.Sprint(n), r)
		if workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity) {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("never full")
	return 0
}

func TestRequestsSummedLimitsOvercommit(t *testing.T) {
	// 0.2c/1c: 3c / 0.2c = 15 sandboxes; their limits sum to 15c, far above 6c.
	if n := fill(t, New(worker()), size(200, 1000, 256, 1024)); n != 15 {
		t.Fatalf("admitted %d, want 15", n)
	}
	// Memory is counted the same way: 12Gi / 2Gi = 6.
	if n := fill(t, New(worker()), size(100, 1000, 2048, 4096)); n != 6 {
		t.Fatalf("admitted %d, want 6", n)
	}
}

func TestRequestOrLimitTooLarge(t *testing.T) {
	for name, r := range map[string]workerapi.SandboxResources{
		"cpu request 4c > 3c": size(4000, 6000, 256, 1024),
		"cpu limit 8c > 6c":   size(200, 8000, 256, 1024),
		"mem limit > 24Gi":    size(200, 1000, 256, 32768),
	} {
		if err := New(worker()).Reserve("x", r); !workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity) {
			t.Errorf("%s: got %v, want InsufficientCapacity", name, err)
		}
	}
	if err := New(worker()).Reserve("x", size(3000, 6000, 12288, 24576)); err != nil {
		t.Errorf("exactly the Pod's size should fit: %v", err)
	}
}

func TestReservedAndOverhead(t *testing.T) {
	c := worker()
	c.ReservedCPUMilli, c.SandboxOverheadMiB = 600, 32
	l := New(c)
	if n := fill(t, l, size(200, 1000, 256, 1024)); n != 12 { // (3000-600)/200
		t.Fatalf("admitted %d, want 12", n)
	}
	if st := l.Status(); st.Allocated.MemoryMiB != 12*(256+32) || st.MaxLimit.CPUMilli != 5400 { // 6000 − 600 reserved
		t.Fatalf("status %+v", st)
	}
}

func TestReserveRelease(t *testing.T) {
	l := New(worker())
	r := size(1000, 2000, 1024, 2048)
	if err := l.Reserve("a", r); err != nil {
		t.Fatal(err)
	}
	if err := l.Reserve("a", r); !workerapi.IsReason(err, workerapi.ReasonAlreadyExists) {
		t.Fatalf("duplicate reserve: got %v", err)
	}
	st := l.Status()
	if st.Allocated != (workerapi.Resources{CPUMilli: 1000, MemoryMiB: 1024, Sandboxes: 1}) || st.ObservedAt != 1 {
		t.Fatalf("unexpected status %+v", st)
	}
	l.Release("a")
	l.Release("a") // idempotent
	if st := l.Status(); st.Allocated != (workerapi.Resources{}) || st.ObservedAt != 2 {
		t.Fatalf("after release %+v", st)
	}
}

func TestMaxSandboxes(t *testing.T) {
	c := worker()
	c.MaxSandboxes = 3
	if n := fill(t, New(c), size(10, 100, 10, 100)); n != 3 {
		t.Fatalf("admitted %d, want 3", n)
	}
}

// New sandboxes are refused while any reason is set; each is reported.
func TestUnschedulable(t *testing.T) {
	l := New(worker())
	small := size(10, 100, 10, 100)
	at := l.Status().ObservedAt
	if !l.SetUnschedulable("A", true) || l.SetUnschedulable("A", true) || !l.SetUnschedulable("B", true) {
		t.Fatal("SetUnschedulable must report changes only")
	}
	st := l.Status()
	if !slices.Equal(st.UnschedulableReasons, []string{"A", "B"}) || st.ObservedAt != at+2 {
		t.Fatalf("status %+v", st)
	}
	l.SetUnschedulable("A", false)
	if err := l.Reserve("x", small); !workerapi.IsReason(err, workerapi.ReasonInsufficientCapacity) || !strings.Contains(err.Error(), "B") {
		t.Fatalf("one reason left: %v", err)
	}
	if !slices.Equal(st.UnschedulableReasons, []string{"A", "B"}) {
		t.Fatalf("an earlier status changed: %v", st.UnschedulableReasons)
	}
	if !l.SetUnschedulable("B", false) || l.SetUnschedulable("B", false) || len(l.Status().UnschedulableReasons) != 0 {
		t.Fatal("not cleared")
	}
	if err := l.Reserve("x", small); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentReserveNeverOvercommits(t *testing.T) {
	l := New(config.Capacity{CPURequestMilli: 100000, CPULimitMilli: 100000, MemoryRequestMiB: 10 * 1024, MemoryLimitMiB: 20 * 1024, MaxSandboxes: 1000})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Reserve(fmt.Sprint(i), size(100, 1000, 1024, 2048)) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 10 {
		t.Fatalf("admitted %d, want 10", ok)
	}
}
