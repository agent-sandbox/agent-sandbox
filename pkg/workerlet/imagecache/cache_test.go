package imagecache

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

type entry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func tarOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body)), ModTime: time.Unix(1700000000, 0)}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
			if h.Typeflag == tar.TypeDir {
				h.Mode = 0o755
			}
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	return buf.Bytes()
}

func read(t *testing.T, root, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func TestApplyLayers(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { removeAll(dir) }) // the layer leaves a read-only dir
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	lower := tarOf(t,
		entry{name: "etc/", typ: tar.TypeDir},
		entry{name: "etc/keep", body: "keep"},
		entry{name: "etc/gone", body: "gone"},
		entry{name: "opt/app/", typ: tar.TypeDir},
		entry{name: "opt/app/old", body: "old"},
		entry{name: "bin/tool", body: "v1", mode: 0o4755},
		entry{name: "bin/tool-link", typ: tar.TypeLink, link: "bin/tool"},
	)
	upper := tarOf(t,
		entry{name: "etc/.wh.gone"},             // whiteout one file
		entry{name: "opt/app/new", body: "new"}, // written before the opaque marker
		entry{name: "opt/app/.wh..wh..opq"},     // hides lower children of opt/app
		entry{name: "bin/tool", body: "v2", mode: 0o755},
		entry{name: "usr/lib/deep/file", body: "x"}, // parents absent from the tar
		entry{name: "ro/", typ: tar.TypeDir, mode: 0o555},
		entry{name: "ro/inside", body: "in"}, // into a read-only dir
		entry{name: "link-out", typ: tar.TypeSymlink, link: "/etc/keep"},
	)
	for _, l := range [][]byte{lower, upper} {
		if err := applyLayer(root, bytes.NewReader(l), noBudget()); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[string]string{
		"etc/keep": "keep", "etc/gone": "<missing>", "opt/app/old": "<missing>", "opt/app/new": "new",
		"bin/tool": "v2", "bin/tool-link": "v1", "usr/lib/deep/file": "x", "ro/inside": "in",
	} {
		if got := read(t, dir, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if fi, _ := os.Stat(filepath.Join(dir, "ro")); fi.Mode().Perm() != 0o555 {
		t.Errorf("ro mode %v", fi.Mode())
	}
	if l, _ := os.Readlink(filepath.Join(dir, "link-out")); l != "/etc/keep" {
		t.Errorf("symlink target %q", l)
	}
}

func TestApplyLayerSetuidKept(t *testing.T) {
	dir := t.TempDir()
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	if err := applyLayer(root, bytes.NewReader(tarOf(t, entry{name: "su", body: "x", mode: 0o4755})), noBudget()); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "su"))
	if fi.Mode()&os.ModeSetuid == 0 || fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestApplyLayerCannotEscape(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "rootfs")
	os.Mkdir(dir, 0o755)
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	// "../" is clamped to the root; a symlink to the outside cannot be written through.
	l := tarOf(t,
		entry{name: "../../escaped", body: "x"},
		entry{name: "out", typ: tar.TypeSymlink, link: parent},
		entry{name: "out/through-symlink", body: "x"},
	)
	err := applyLayer(root, bytes.NewReader(l), noBudget())
	if _, serr := os.Stat(filepath.Join(parent, "escaped")); serr == nil {
		t.Fatal("wrote outside the root via ..")
	}
	if _, serr := os.Stat(filepath.Join(parent, "through-symlink")); serr == nil {
		t.Fatal("wrote outside the root through a symlink")
	}
	if err == nil {
		t.Fatal("writing through an escaping symlink should fail")
	}
	if read(t, dir, "escaped") != "x" {
		t.Fatal(`"../../escaped" should land at the root`)
	}
}

// testRegistry serves an image made of the given layers; returns its tag ref.
func testRegistry(t *testing.T, cfg v1.Config, layers ...[]byte) (string, *int) {
	t.Helper()
	var mu sync.Mutex
	blobGets := 0
	h := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(counting(h, &mu, &blobGets))
	t.Cleanup(srv.Close)
	img := empty.Image
	for _, l := range layers {
		b := l
		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil })
		if err != nil {
			t.Fatal(err)
		}
		img, _ = mutate.AppendLayers(img, layer)
	}
	cf, _ := img.ConfigFile()
	cf.Config = cfg
	cf.OS, cf.Architecture = "linux", "amd64"
	img, _ = mutate.ConfigFile(img, cf)
	ref := strings.TrimPrefix(srv.URL, "http://") + "/tpl/base:1"
	r, _ := name.ParseReference(ref, name.Insecure)
	if err := remote.Write(r, img); err != nil {
		t.Fatal(err)
	}
	return ref, &blobGets
}

// A tag names one image: its digest is asked from the registry once (first
// use), never again, however many creates follow.
func TestStoreTagResolvedOnce(t *testing.T) {
	ref, _ := testRegistry(t, v1.Config{Cmd: []string{"/entry.sh"}}, tarOf(t, entry{name: "entry.sh", body: "x", mode: 0o755}))
	s, err := New(t.TempDir(), Options{Insecure: true, Keychain: anonymous})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	h0 := manifestHeads.Load()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = s.Ensure(ctx, ref) }()
	}
	wg.Wait()
	first := manifestHeads.Load() - h0
	if first < 1 {
		t.Fatalf("first use asked the registry %d times", first)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.Ensure(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Acquire(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	if got := manifestHeads.Load() - h0; got != first {
		t.Fatalf("known tag asked the registry again: %d HEADs after %d", got, first)
	}
}

func TestStoreEnsureCachesAndShares(t *testing.T) {
	ref, blobs := testRegistry(t, v1.Config{Entrypoint: []string{"/usr/bin/tini", "--"}, Cmd: []string{"/entry.sh"}, Env: []string{"TZ=Asia/Shanghai"}, WorkingDir: "/home/user"},
		tarOf(t, entry{name: "etc/os-release", body: "debian"}),
		tarOf(t, entry{name: "entry.sh", body: "#!/bin/sh", mode: 0o755}))
	s, err := New(t.TempDir(), Options{Insecure: true, Keychain: anonymous})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	imgs := make([]*Image, 5)
	for i := range imgs { // concurrent first use: one pull
		wg.Add(1)
		go func() {
			defer wg.Done()
			img, err := s.Ensure(context.Background(), ref)
			if err != nil {
				t.Error(err)
			}
			imgs[i] = img
		}()
	}
	wg.Wait()
	img := imgs[0]
	if img == nil {
		t.FailNow()
	}
	if read(t, img.RootFS, "entry.sh") != "#!/bin/sh" || read(t, img.RootFS, "etc/os-release") != "debian" {
		t.Fatal("rootfs not unpacked")
	}
	if img.Config.Env[0] != "TZ=Asia/Shanghai" || img.Config.WorkingDir != "/home/user" || img.Config.Cmd[0] != "/entry.sh" {
		t.Fatalf("config %+v", img.Config)
	}
	pulled := *blobs
	if _, err := s.Ensure(context.Background(), ref); err != nil { // cached: no blob download
		t.Fatal(err)
	}
	if *blobs != pulled {
		t.Fatalf("cached image downloaded again (%d -> %d blob GETs)", pulled, *blobs)
	}
	if got := s.List(); len(got) != 1 || got[0].Refs[0] != ref {
		t.Fatalf("list %+v", got)
	}
}

func TestGCKeepsPinnedAndRecent(t *testing.T) {
	ref, _ := testRegistry(t, v1.Config{}, tarOf(t, entry{name: "f", body: strings.Repeat("x", 1000)}))
	s, _ := New(t.TempDir(), Options{Insecure: true, Keychain: anonymous, MinAge: time.Nanosecond})
	img, err := s.Acquire(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	s.opt.MaxBytes = 1 // below the image: only the pin keeps it
	s.GC()
	if len(s.List()) != 1 {
		t.Fatal("pinned image evicted")
	}
	s.Unpin(img.Digest)
	time.Sleep(time.Millisecond)
	s.GC()
	if len(s.List()) != 0 {
		t.Fatal("unpinned image over the cap not evicted")
	}
}

// counting counts blob downloads, to tell a cache hit from a pull.
// manifestHeads counts the HEAD requests for manifests (tag resolution).
var manifestHeads atomic.Int64

func counting(h http.Handler, mu *sync.Mutex, n *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
			manifestHeads.Add(1)
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			mu.Lock()
			*n++
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	})
}

// anonymous: no credentials (the test registry is open), whatever ~/.docker says.
var anonymous = authn.NewMultiKeychain()

func noBudget() *int64 { b := int64(-1); return &b }

func TestApplyLayerOpaqueIsRecursive(t *testing.T) {
	dir := t.TempDir()
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	lower := tarOf(t, entry{name: "d/", typ: tar.TypeDir}, entry{name: "d/sub/", typ: tar.TypeDir}, entry{name: "d/sub/old", body: "o"}, entry{name: "d/gone", body: "g"})
	upper := tarOf(t, entry{name: "d/", typ: tar.TypeDir}, entry{name: "d/.wh..wh..opq", body: ""}, entry{name: "d/sub/", typ: tar.TypeDir}, entry{name: "d/sub/new", body: "n"})
	for _, l := range [][]byte{lower, upper} {
		if err := applyLayer(root, bytes.NewReader(l), noBudget()); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[string]bool{"d/sub/new": true, "d/sub/old": false, "d/gone": false} {
		if _, err := os.Stat(filepath.Join(dir, p)); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", p, err == nil, want)
		}
	}
}

func TestApplyLayerBudgetAndOddWhiteouts(t *testing.T) {
	dir := t.TempDir()
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	if err := applyLayer(root, bytes.NewReader(tarOf(t, entry{name: "a/b", body: "x"}, entry{name: "a/.wh..", body: ""}, entry{name: "a/.wh..wh.plnk", body: ""})), noBudget()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a/b")); err != nil {
		t.Fatal("odd whiteout removed a sibling:", err)
	}
	b := int64(3)
	if err := applyLayer(root, bytes.NewReader(tarOf(t, entry{name: "big", body: "toolong"})), &b); err == nil {
		t.Fatal("budget not enforced")
	}
}

func TestRemoveUnwanted(t *testing.T) {
	refA, _ := testRegistry(t, v1.Config{}, tarOf(t, entry{name: "a", body: "a"}))
	refB, _ := testRegistry(t, v1.Config{}, tarOf(t, entry{name: "b", body: "b"}))
	s, _ := New(t.TempDir(), Options{Insecure: true, Keychain: anonymous, MinAge: time.Nanosecond})
	a, err := s.Ensure(context.Background(), refA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ensure(context.Background(), refB); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	s.RemoveUnwanted()
	if len(s.List()) != 2 {
		t.Fatal("removed images before any list arrived")
	}
	// The list wants A only (by digest); B is used by a sandbox.
	b, _ := s.Acquire(context.Background(), refB)
	s.SetKeep([]string{a.Digest}, nil)
	time.Sleep(time.Millisecond)
	s.RemoveUnwanted()
	if len(s.List()) != 2 {
		t.Fatal("removed an image in use")
	}
	s.Unpin(b.Digest)
	time.Sleep(time.Millisecond)
	s.RemoveUnwanted()
	if got := s.List(); len(got) != 1 || got[0].Digest != a.Digest {
		t.Fatalf("after unpin: %+v", got)
	}
	// Not resolved yet: kept by name.
	s.SetKeep(nil, []string{refA})
	s.RemoveUnwanted()
	if len(s.List()) != 1 {
		t.Fatal("removed an image kept by name")
	}
	s.SetKeep(nil, nil)
	s.RemoveUnwanted()
	if len(s.List()) != 0 {
		t.Fatal("unwanted image kept")
	}
}

// List reads the disk once; a use reorders it in memory, a pull or an
// eviction makes it read the disk again.
func TestListFromMemory(t *testing.T) {
	refA, _ := testRegistry(t, v1.Config{}, tarOf(t, entry{name: "a", body: "a"}))
	refB, _ := testRegistry(t, v1.Config{}, tarOf(t, entry{name: "b", body: "b"}))
	s, _ := New(t.TempDir(), Options{Insecure: true, Keychain: anonymous, MinAge: time.Nanosecond})
	a, err := s.Ensure(context.Background(), refA)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.List(); len(got) != 1 || got[0].Digest != a.Digest {
		t.Fatalf("after pull A: %+v", got)
	}
	b, err := s.Ensure(context.Background(), refB) // a pull: read again
	if err != nil {
		t.Fatal(err)
	}
	if got := s.List(); len(got) != 2 || got[0].Digest != b.Digest {
		t.Fatalf("after pull B: %+v", got)
	}

	// A use moves A to the front, in memory.
	time.Sleep(time.Millisecond)
	if _, err := s.Ensure(context.Background(), refA); err != nil {
		t.Fatal(err)
	}
	got := s.List()
	if len(got) != 2 || got[0].Digest != a.Digest || got[0].Refs[0] != refA {
		t.Fatalf("after use of A: %+v", got)
	}
	// A use keeps the index: the next List reads no file.
	s.indexMu.Lock()
	kept := s.index != nil
	s.indexMu.Unlock()
	if !kept {
		t.Fatal("index dropped by a use")
	}
	got[0].Refs[0] = "changed by a caller"
	if s.List()[0].Refs[0] == "changed by a caller" {
		t.Fatal("List shares its slices with callers")
	}

	// An eviction: read again.
	s.SetKeep([]string{a.Digest}, nil)
	time.Sleep(time.Millisecond)
	s.RemoveUnwanted()
	if got := s.List(); len(got) != 1 || got[0].Digest != a.Digest {
		t.Fatalf("after evicting B: %+v", got)
	}
}
