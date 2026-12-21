package workerscaler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerclient"
)

// fakeDrain answers the Workerlet drain API: drain(on) and drain(off) each
// either fail (500) or return sandboxes; every other call fails.
type fakeDrain struct {
	onFails, offFails bool
	sandboxes         int
	calls             []bool // drain values received
}

func (f *fakeDrain) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if r.URL.Path != workerapi.PathDrain {
		return reply(http.StatusInternalServerError, `{"reason":"Internal","message":"not faked"}`)
	}
	var req workerapi.DrainRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.calls = append(f.calls, req.Drain)
	if (req.Drain && f.onFails) || (!req.Drain && f.offFails) {
		return reply(http.StatusInternalServerError, `{"reason":"Internal","message":"busy"}`)
	}
	b, _ := json.Marshal(workerapi.DrainResponse{Draining: req.Drain, Sandboxes: f.sandboxes})
	return reply(http.StatusOK, string(b))
}

// drainFixture: a cordoned Worker Pod and a leader Scaler whose Workerlet
// calls go to fd.
func drainFixture(t *testing.T, fd *fakeDrain) (*Scaler, *registry.Worker, func() *corev1.Pod) {
	t.Helper()
	kube := fakeKube()
	src := &fakeSource{cfg: config.DefaultAPIServer()}
	ns := src.cfg.Namespace
	s := New(kube, ns, registry.New(kube, ns), workerclient.NewWithTransport("t", fd), src, fakeLeader(true))
	w := worker("w", 0)
	w.Cordoned = true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: w.Name, Namespace: ns, UID: types.UID(w.UID),
		Annotations: map[string]string{workerapi.AnnotationCordoned: "2026-12-14T00:00:00Z"}}}
	if _, err := kube.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	get := func() *corev1.Pod {
		p, err := kube.CoreV1().Pods(ns).Get(context.Background(), w.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	return s, w, get
}

func deleteFn(s *Scaler, ns string) func(*registry.Worker) error {
	return func(w *registry.Worker) error {
		return s.kube.CoreV1().Pods(ns).Delete(context.Background(), w.Name, metav1.DeleteOptions{})
	}
}

func cordoned(p *corev1.Pod) bool {
	_, ok := p.Annotations[workerapi.AnnotationCordoned]
	return ok
}

func TestDrainAndDelete(t *testing.T) {
	ctx := context.Background()
	pl := pool()

	// Empty under drain: deleted.
	fd := &fakeDrain{}
	s, w, get := drainFixture(t, fd)
	s.drainAndDelete(ctx, pl, w, false, deleteFn(s, s.src.Config().Namespace))
	if get() != nil {
		t.Fatal("empty drained Worker not deleted")
	}

	// Drain fails: never deleted on the last known capacity; stays cordoned.
	fd = &fakeDrain{onFails: true}
	s, w, get = drainFixture(t, fd)
	s.drainAndDelete(ctx, pl, w, false, deleteFn(s, s.src.Config().Namespace))
	if p := get(); p == nil || !cordoned(p) {
		t.Fatalf("drain error: pod %v", p)
	}

	// Sandboxes found: undrained, then uncordoned.
	fd = &fakeDrain{sandboxes: 2}
	s, w, get = drainFixture(t, fd)
	s.drainAndDelete(ctx, pl, w, false, deleteFn(s, s.src.Config().Namespace))
	if p := get(); p == nil || cordoned(p) || len(fd.calls) != 2 || fd.calls[1] {
		t.Fatalf("busy: pod %v calls %v", p, fd.calls)
	}

	// Sandboxes found but undrain fails: stays cordoned (uncordoned while
	// draining it would look schedulable and reject every create).
	fd = &fakeDrain{sandboxes: 2, offFails: true}
	s, w, get = drainFixture(t, fd)
	s.drainAndDelete(ctx, pl, w, false, deleteFn(s, s.src.Config().Namespace))
	if p := get(); p == nil || !cordoned(p) {
		t.Fatalf("undrain error: pod %v", p)
	}

	// Retired with sandboxes: kept, cordoned, drain left on.
	fd = &fakeDrain{sandboxes: 2}
	s, w, get = drainFixture(t, fd)
	s.drainAndDelete(ctx, pl, w, true, deleteFn(s, s.src.Config().Namespace))
	if p := get(); p == nil || !cordoned(p) || len(fd.calls) != 1 {
		t.Fatalf("retired: pod %v calls %v", p, fd.calls)
	}
}

// Uncordon (needed again) switches drain off first: a Worker left in drain
// mode (e.g. drain on, then its delete failed) must not be uncordoned while
// it still rejects creates.
func TestUncordonUndrainsFirst(t *testing.T) {
	ctx := context.Background()
	fd := &fakeDrain{offFails: true}
	s, w, get := drainFixture(t, fd)
	s.uncordon(ctx, pool(), w, "needed again")
	if p := get(); !cordoned(p) {
		t.Fatal("uncordoned although undrain failed")
	}
	fd.offFails = false
	s.uncordon(ctx, pool(), w, "needed again")
	if p := get(); cordoned(p) || len(fd.calls) != 2 || fd.calls[1] {
		t.Fatalf("pod %v calls %v", p, fd.calls)
	}
}
