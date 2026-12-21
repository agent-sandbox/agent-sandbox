package workerlet

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/admission"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/imagecache"
)

func TestProcessFromImage(t *testing.T) {
	cfg := config.DefaultWorkerlet()
	img := &imagecache.Image{RootFS: "/cache/x/rootfs", Config: v1.Config{
		Entrypoint: []string{"/usr/bin/tini", "--"}, Cmd: []string{"/usr/local/bin/entrypoint.sh"},
		Env: []string{"PATH=/opt/bin:/usr/bin", "TZ=Asia/Shanghai"}, WorkingDir: "/home/user",
	}}
	p := processFromImage(img, cfg)
	if fmt.Sprint(p.Args) != "[/usr/bin/tini -- /usr/local/bin/entrypoint.sh]" || p.Cwd != "/home/user" || p.RootFS != img.RootFS {
		t.Fatalf("%+v", p)
	}
	env := fmt.Sprint(p.Env)
	for _, want := range []string{"PATH=/opt/bin:/usr/bin", "TZ=Asia/Shanghai", "ENVD_EXTRA_ARGS=-isnotfc"} {
		if !contains(p.Env, want) {
			t.Errorf("env %s lacks %s", env, want)
		}
	}
	// No Entrypoint/Cmd: Workerlet's sandboxArgs.
	if p := processFromImage(&imagecache.Image{}, cfg); fmt.Sprint(p.Args) != fmt.Sprint(cfg.SandboxArgs) {
		t.Fatalf("fallback args %v", p.Args)
	}
	vars := withImageEnv(img.Config.Env, map[string]string{"TZ": "UTC", "FOO": "bar"})
	if vars["TZ"] != "UTC" || vars["FOO"] != "bar" || vars["PATH"] != "/opt/bin:/usr/bin" {
		t.Fatalf("envVars %v", vars)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// fakeImages is an image cache whose content the test sets.
type fakeImages struct {
	list []imagecache.Image
	used int64
}

func (f *fakeImages) Acquire(context.Context, string) (*imagecache.Image, error) { return nil, nil }
func (f *fakeImages) Unpin(string)                                               {}
func (f *fakeImages) List() []imagecache.Image                                   { return f.list }
func (f *fakeImages) Usage() (int64, int64)                                      { return f.used, 100 }

// A change of the image part (prefetch, eviction) makes the status newer, so
// it reaches the Worker Lease; an unchanged status keeps its ObservedAt.
func TestStatusNewerAfterImageChange(t *testing.T) {
	imgs := &fakeImages{}
	m := NewManager(config.DefaultWorkerlet(), admission.New(config.Capacity{MaxSandboxes: 1}), nil, nil, imgs)
	first := m.Status()
	if again := m.Status(); again.Newer(first) || first.Newer(again) {
		t.Fatalf("unchanged status moved: %d -> %d", first.ObservedAt, again.ObservedAt)
	}
	imgs.list, imgs.used = []imagecache.Image{{Digest: "sha256:a", Refs: []string{"img:1"}}}, 10
	pulled := m.Status()
	if !pulled.Newer(first) || len(pulled.Images) != 1 {
		t.Fatalf("image pulled: %+v not newer than %+v", pulled, first)
	}
	if err := m.ledger.Reserve("s", workerapi.SandboxResources{}); err != nil {
		t.Fatal(err)
	}
	if created := m.Status(); !created.Newer(pulled) {
		t.Fatalf("sandbox admitted: %d not newer than %d", created.ObservedAt, pulled.ObservedAt)
	}
}

// blockingInstance has exited; its Destroy waits until released, so a test
// can look at the sandbox in the middle of teardown.
type blockingInstance struct {
	done, destroying, release chan struct{}
}

func (b *blockingInstance) Done() <-chan struct{} { return b.done }
func (b *blockingInstance) Destroy(context.Context) error {
	close(b.destroying)
	<-b.release
	return nil
}

// A request that arrives while a sandbox that exited on its own is being torn
// down gets NotFound with how it ended, not a bare NotFound.
func TestExitRememberedDuringTeardown(t *testing.T) {
	cfg := config.DefaultWorkerlet()
	cfg.StateDir = t.TempDir()
	m := NewManager(cfg, admission.New(config.Capacity{MaxSandboxes: 1}), nil, nil, nil)
	inst := &blockingInstance{done: make(chan struct{}), destroying: make(chan struct{}), release: make(chan struct{})}
	close(inst.done)
	sb := &sandbox{info: workerapi.Sandbox{SandboxID: "s1", State: workerapi.StateRunning}, inst: inst}
	m.sandboxes["s1"] = sb
	finished := make(chan struct{})
	go func() { m.watchExit(sb, inst); close(finished) }()

	select {
	case <-inst.destroying:
	case <-time.After(5 * time.Second):
		t.Fatal("teardown did not start")
	}
	_, _, err := m.Logs("s1", 1024)
	var werr *workerapi.Error
	if !errors.As(err, &werr) || werr.Reason != workerapi.ReasonNotFound || werr.Exit != workerapi.ExitExited {
		t.Fatalf("during teardown: got %v, want NotFound with exit %q", err, workerapi.ExitExited)
	}
	close(inst.release)
	<-finished
	if _, _, err := m.Logs("s1", 1024); !errors.As(err, &werr) || werr.Exit != workerapi.ExitExited {
		t.Fatalf("after teardown: got %v, want NotFound with exit %q", err, workerapi.ExitExited)
	}
}
