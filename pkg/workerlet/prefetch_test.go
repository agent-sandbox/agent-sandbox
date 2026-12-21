package workerlet

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/agent-sandbox/agent-sandbox/pkg/workerlet/imagecache"
)

// A failed prefetch is retried with a back-off until it works; once every
// image is cached nothing runs any more (no periodic recheck).
func TestPrefetchRetriesFailedThenStops(t *testing.T) {
	var down atomic.Bool
	var requests atomic.Int64
	h := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if down.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ref := strings.TrimPrefix(srv.URL, "http://") + "/tpl/base:1"
	r, _ := name.ParseReference(ref, name.Insecure)
	cf, _ := empty.Image.ConfigFile()
	cf.OS, cf.Architecture = "linux", "amd64"
	img, _ := mutate.ConfigFile(empty.Image, cf)
	if err := remote.Write(r, img); err != nil {
		t.Fatal(err)
	}

	store, err := imagecache.New(t.TempDir(), imagecache.Options{PullTimeout: 5 * time.Second, Insecure: true, Keychain: authn.NewMultiKeychain()})
	if err != nil {
		t.Fatal(err)
	}
	p := NewPrefetcher(store, NewAnomalies())
	p.retry = [2]time.Duration{20 * time.Millisecond, 80 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	down.Store(true)
	p.Set([]string{ref})
	waitFor(t, "failed", func() bool { return p.is(ref, "failed") })
	n := requests.Load()
	waitFor(t, "retried while down", func() bool { return requests.Load() > n })

	down.Store(false)
	waitFor(t, "cached after the registry is back", func() bool { return p.is(ref, "cached") })

	time.Sleep(300 * time.Millisecond) // far beyond the back-off: no more rounds
	n = requests.Load()
	time.Sleep(300 * time.Millisecond)
	if got := requests.Load(); got != n {
		t.Fatalf("%d registry requests after everything was cached", got-n)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timeout waiting for: %s", what)
}
