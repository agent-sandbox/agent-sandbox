package apiserver

import (
	"context"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func TestRecordStore(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := fake.NewSimpleClientset()
	s := NewRecordStore(kube, "ns")
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	r := &SandboxRecord{SandboxID: "e2e-abcdefghijkl-0123456789ab", Owner: "o1", KeyName: "e2e", Template: "base",
		Worker: "default-abcdefghijkl", Metadata: map[string]string{"idleTimeout": "600"}, IdleTimeoutSeconds: 600,
		State: workerapi.StateRunning, StartedAt: now, EndAt: now.Add(time.Minute), LastActiveAt: now}
	if err := s.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, r.SandboxID)
	if err != nil || got == nil || got.Owner != "o1" || !got.EndAt.Equal(r.EndAt) || got.IdleTimeoutSeconds != 600 {
		t.Fatalf("get %+v %v", got, err)
	}
	// A permanent sandbox (zero EndAt) stays permanent.
	perm := *r
	perm.SandboxID, perm.EndAt = "e2e-abcdefghijkl-permanent000", time.Time{}
	if err := s.Create(ctx, &perm); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, perm.SandboxID); err != nil || !got.EndAt.IsZero() {
		t.Fatalf("permanent %+v %v", got, err)
	}
	if err := s.Delete(ctx, perm.SandboxID); err != nil {
		t.Fatal(err)
	}
	// The two mutable fields are patched independently.
	later := now.Add(time.Hour)
	if err := s.SetEndAt(ctx, r.SandboxID, later); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLastActive(ctx, r.SandboxID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(ctx, r.SandboxID)
	if !got.EndAt.Equal(later) || !got.LastActiveAt.Equal(now.Add(time.Second)) {
		t.Fatalf("patched %+v", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(s.List(func(x *SandboxRecord) bool { return x.Owner == "o1" })) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("record not in the cache")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if c, ok := s.Cached(r.SandboxID); !ok || c.Worker != r.Worker {
		t.Fatalf("cached %+v %v", c, ok)
	}
	if err := s.Delete(ctx, r.SandboxID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, r.SandboxID); err != nil {
		t.Fatal("deleting a missing record must not fail:", err)
	}
	if got, err := s.Get(ctx, r.SandboxID); got != nil || err != nil {
		t.Fatalf("after delete %+v %v", got, err)
	}
	big := *r
	big.SandboxID = "e2e-abcdefghijkl-zzzzzzzzzzzz"
	big.Metadata = map[string]string{"x": string(make([]byte, maxMetadataBytes))}
	if err := s.Create(ctx, &big); err == nil {
		t.Fatal("oversized metadata accepted")
	}
}

func TestIdleTimeoutOf(t *testing.T) {
	for v, want := range map[string]int64{"": 0, "0": 0, "600": 600, " 60 ": 60} {
		if got, err := idleTimeoutOf(map[string]string{"idleTimeout": v}); err != nil || got != want {
			t.Errorf("%q: %d %v", v, got, err)
		}
	}
	for _, v := range []string{"-1", "1.5", "10m"} {
		if _, err := idleTimeoutOf(map[string]string{"idleTimeout": v}); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestCheckMax(t *testing.T) {
	if checkMax("timeout", 3600, 3600) != nil || checkMax("timeout", 0, 3600) != nil {
		t.Fatal("within the maximum rejected")
	}
	if checkMax("timeout", 3601, 3600) == nil {
		t.Fatal("above the maximum accepted")
	}
}

func TestTimeoutOf(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	if v, err := timeoutOf("timeout", nil, 300, 3600); err != nil || v != 300 {
		t.Fatalf("not given: %d %v", v, err)
	}
	if _, err := timeoutOf("timeout", nil, 0, 3600); err == nil {
		t.Fatal("required but not given: accepted")
	}
	if v, err := timeoutOf("timeout", n(3600), 300, 3600); err != nil || v != 3600 {
		t.Fatalf("max: %d %v", v, err)
	}
	for _, bad := range []int64{0, -1, 3601} {
		if _, err := timeoutOf("timeout", n(bad), 300, 3600); err == nil {
			t.Fatalf("%d accepted", bad)
		}
	}
}

func TestCreateTimeoutOf(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	if v, err := createTimeoutOf(n(-1), 600, 300, 3600); err != nil || v != 0 {
		t.Fatalf("permanent with idle: %d %v", v, err)
	}
	if _, err := createTimeoutOf(n(-1), 0, 300, 3600); err == nil {
		t.Fatal("permanent without idle accepted")
	}
	if v, err := createTimeoutOf(nil, 0, 300, 3600); err != nil || v != 300 {
		t.Fatalf("default: %d %v", v, err)
	}
	if _, err := createTimeoutOf(n(0), 600, 300, 3600); err == nil {
		t.Fatal("0 accepted")
	}
}
