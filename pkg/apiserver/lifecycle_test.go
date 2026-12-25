package apiserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

// Sandboxes whose Worker went away: dropped all at once when WorkerScaler
// says so (deleteByWorker), or one by one when found on access or by the
// timeout scan (kill: the Worker is not there).
func TestSandboxesOfAGoneWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.DefaultAPIServer()
	cfg.Namespace = "ns"
	pod, lease := workerObjects() // Worker w-abcdefghijkl
	s := New(cfg, fake.NewSimpleClientset(pod, lease), nil, "t", leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	if err := s.reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.records.Start(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec := func(id, worker string) *SandboxRecord {
		r := &SandboxRecord{SandboxID: id, Owner: "o", KeyName: "e2e", Template: "base", Worker: worker,
			State: workerapi.StateRunning, StartedAt: now, EndAt: now.Add(-time.Second), LastActiveAt: now}
		if err := s.records.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := rec("e2e-abcdefghijkl-aaaaaaaaaaaa", "w-abcdefghijkl")
	rec("e2e-abcdefghijkl-bbbbbbbbbbbb", "w-abcdefghijkl")
	other := rec("e2e-zzzzzzzzzzzz-cccccccccccc", "default-zzzzzzzzzzzz") // no such Worker
	gone := rec("e2e-zzzzzzzzzzzz-dddddddddddd", "default-zzzzzzzzzzzz")
	waitCached := func(n int) {
		for deadline := time.Now().Add(3 * time.Second); len(s.records.List(nil)) != n; {
			if time.Now().After(deadline) {
				t.Fatalf("cache has %d records, want %d", len(s.records.List(nil)), n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitCached(4)

	if n, err := s.DeleteSandboxesByWorker("w-abcdefghijkl", KillWorkerDeleted); err != nil || n != 2 {
		t.Fatalf("deleteByWorker: %d %v", n, err)
	}
	if r, _ := s.records.Get(ctx, a.SandboxID); r != nil {
		t.Fatal("record of the deleted Worker kept")
	}
	// Called again at once (Deleting, then Deleted): the cache may still
	// list them, but nothing is counted (or recorded) twice.
	if n, _ := s.DeleteSandboxesByWorker("w-abcdefghijkl", KillWorkerDeleted); n != 0 {
		t.Fatalf("second call dropped %d", n)
	}
	waitCached(2)
	// An ID without a record (data plane, any ID): nothing happens.
	s.life.lostOnAccess("e2e-zzzzzzzzzzzz-nosuchrecord", LostWorkerNotFound, "")

	// Timeout scan: the Worker is not there, so the sandbox is lost, not an error.
	if err := s.life.kill(ctx, other, KillTimeout, nil); err != nil {
		t.Fatal(err)
	}
	// Access: the Worker is not there.
	s.life.lostOnAccess(gone.SandboxID, LostWorkerNotFound, "")
	for _, id := range []string{other.SandboxID, gone.SandboxID} {
		if r, _ := s.records.Get(ctx, id); r != nil {
			t.Fatalf("%s kept", id)
		}
	}
}

// A sandbox found missing says how it ended when its Workerlet remembers.
func TestGoneMessage(t *testing.T) {
	for exit, want := range map[string]string{
		"":                      "sandbox s1 not found",
		workerapi.ExitOOMKilled: "sandbox s1 exited on its own (oom_killed)",
		workerapi.ExitExited:    "sandbox s1 exited on its own (exited)",
		workerapi.ExitEvicted:   "sandbox s1 was evicted: its Worker was short of memory and it used more than its memory request",
	} {
		if got := goneMessage("s1", exit); got != want {
			t.Errorf("exit %q: got %q, want %q", exit, got, want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A delete that takes longer than workerTimeout still succeeds, for a user's
// kill and for the cleanup after a failed create.
func TestSlowDelete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.DefaultAPIServer()
	cfg.Namespace = "ns"
	cfg.WorkerTimeout.Duration = 20 * time.Millisecond
	pod, lease := workerObjects()
	s := New(cfg, fake.NewSimpleClientset(pod, lease), nil, "t", leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	deleted := 0
	s.client = workerclient.NewWithTransport("t", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(10 * cfg.WorkerTimeout.Duration):
		}
		deleted++
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: r}, nil
	}))
	if err := s.reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.records.Start(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := &SandboxRecord{SandboxID: "e2e-abcdefghijkl-aaaaaaaaaaaa", Owner: "o", KeyName: "e2e", Template: "base", Worker: "w-abcdefghijkl",
		State: workerapi.StateRunning, StartedAt: now, EndAt: now.Add(time.Minute), LastActiveAt: now}
	if err := s.records.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.life.kill(ctx, r, KillRequest, nil); err != nil || deleted != 1 {
		t.Fatalf("kill: %v, %d deleted", err, deleted)
	}
	if got, _ := s.records.Get(ctx, r.SandboxID); got != nil {
		t.Fatal("record kept")
	}
	w, _ := s.reg.Get("w-abcdefghijkl")
	s.bestEffortDelete(w, "e2e-abcdefghijkl-bbbbbbbbbbbb")
	if deleted != 2 {
		t.Fatal("best-effort delete gave up early")
	}
}
