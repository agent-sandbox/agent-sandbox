// Package imagecache pulls sandbox template images and keeps them unpacked
// on the Worker, so many sandboxes share one read-only rootfs per image.
// Modelled on agent-substrate's internal/imagecache, but every image is
// flattened into one directory instead of composing cached layers with
// overlayfs, which needs Linux 6.6+ and a mount per sandbox: this works on any
// kernel the Worker supports, at the cost of not sharing layers between
// images. See docs/03-workerlet.md §6.1.
//
// Layout under the cache dir:
//
//	<digest-hex>/rootfs/        the flattened image (read-only base of every sandbox)
//	<digest-hex>/image.json     refs, config (Entrypoint, Cmd, Env, WorkingDir), size;
//	                            its mtime is the last use
//	.tmp-*/                     pulls in progress (removed at startup)
package imagecache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Options configures a Store.
type Options struct {
	// MaxBytes caps the summed size of cached images; least recently used
	// images that no sandbox uses are removed above it. 0: no cap.
	MaxBytes int64
	// PullTimeout bounds one pull, whoever waits for it.
	PullTimeout time.Duration
	// MinAge protects freshly pulled images from eviction.
	MinAge time.Duration
	// Keychain for registry credentials (default: docker config.json from
	// $DOCKER_CONFIG, i.e. a mounted image pull Secret).
	Keychain authn.Keychain
	// Insecure registries are reached over plain HTTP (e.g. a test registry).
	Insecure bool
}

// Image is one cached image, ready to start sandboxes from.
type Image struct {
	Digest string    `json:"digest"` // manifest digest the cache entry is keyed by
	Refs   []string  `json:"refs"`   // references it was requested by
	Config v1.Config `json:"config"` // Entrypoint, Cmd, Env, WorkingDir, User
	Size   int64     `json:"size"`   // bytes on disk
	RootFS string    `json:"-"`
	// Pulled is set by Acquire when this call waited for a pull (cache miss).
	Pulled bool `json:"-"`
}

type Store struct {
	dir string
	opt Options

	recMu sync.Mutex // serializes image.json rewrites

	keep *keepSet // images the template list wants (SetKeep); nil until a list arrives

	mu      sync.Mutex
	tags    map[string]string  // tag ref -> its digest, kept for good: a tag is one image
	pins    map[string]int     // digest -> sandboxes using it
	flights map[string]*flight // digest -> pull in progress

	// index is List's in-memory copy of the records on disk, so that status
	// and metrics calls read no file. A use (load) updates its entry; a pull,
	// an eviction or a corrupt record drops it all, and the next List reads
	// the disk again.
	indexMu sync.Mutex
	index   map[string]indexEntry // digest -> record; nil: read the disk
}

type indexEntry struct {
	img Image
	at  time.Time // last use (the record's mtime)
}

type flight struct {
	done chan struct{}
	img  *Image
	err  error
}

const (
	recordFile = "image.json"
	tmpPrefix  = ".tmp-"
)

// New opens the cache in dir, removing pulls a previous process left unfinished.
func New(dir string, opt Options) (*Store, error) {
	if opt.PullTimeout <= 0 {
		opt.PullTimeout = 10 * time.Minute
	}
	if opt.MinAge <= 0 {
		opt.MinAge = 2 * time.Minute
	}
	if opt.Keychain == nil {
		opt.Keychain = authn.DefaultKeychain
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			_ = removeAll(filepath.Join(dir, e.Name()))
		}
	}
	return &Store{dir: dir, opt: opt, tags: map[string]string{}, pins: map[string]int{}, flights: map[string]*flight{}}, nil
}

// Acquire returns the image for ref, pulling and unpacking it if needed, and
// pins it (Unpin releases it). Pinning happens under the lock GC evicts
// under, so an image cannot be evicted between being found and pinned.
func (s *Store) Acquire(ctx context.Context, ref string) (*Image, error) {
	for attempt := 0; ; attempt++ {
		img, err := s.Ensure(ctx, ref)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		_, statErr := os.Stat(filepath.Join(s.dir, hexOf(img.Digest), recordFile))
		if statErr == nil {
			s.pins[img.Digest]++
		}
		s.mu.Unlock()
		if statErr == nil {
			return img, nil
		}
		if attempt > 0 {
			return nil, fmt.Errorf("image %s: evicted while acquiring: %w", ref, statErr)
		}
		slog.Warn("image evicted while acquiring, pulling again", "ref", ref, "digest", img.Digest)
	}
}

// Ensure returns the image for ref, pulling and unpacking it if needed.
// Concurrent calls for one image share a single pull, which keeps running
// (up to PullTimeout) even if the caller that started it goes away.
// The image is not pinned: use Acquire to start a sandbox from it. A tag
// names one image: its digest is looked up in the registry once and then
// kept, so a create never waits for the registry again (a changed image
// needs a new tag).
func (s *Store) Ensure(ctx context.Context, ref string) (*Image, error) {
	r, err := s.parse(ref)
	if err != nil {
		return nil, err
	}
	digest, err := s.resolve(ctx, r)
	if err != nil {
		return nil, err
	}
	img, err := s.load(digest, ref)
	if err == nil {
		slog.Debug("image cache hit", "ref", ref, "digest", digest)
		return img, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	s.mu.Lock()
	f, ok := s.flights[digest]
	if !ok {
		f = &flight{done: make(chan struct{})}
		s.flights[digest] = f
		go func() {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.opt.PullTimeout)
			defer cancel()
			// Another pull of this digest may have finished between the
			// miss above and this flight's start.
			// A panic must still end the flight (else its waiters hang).
			f.err = safe.Call("pull "+ref, func() error {
				if img, err := s.load(digest, ref); err == nil {
					f.img = img
					return nil
				}
				var err error
				f.img, err = s.pull(pctx, r, digest, ref)
				return err
			})
			s.mu.Lock()
			delete(s.flights, digest)
			s.mu.Unlock()
			close(f.done)
		}()
	} else {
		slog.Info("image pull in progress, waiting", "ref", ref, "digest", digest)
	}
	s.mu.Unlock()
	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		img, err := s.load(digest, ref) // records ref, refreshes last use
		if err != nil {
			return nil, err
		}
		img.Pulled = true
		return img, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for image %s: %w", ref, ctx.Err())
	}
}

func (s *Store) parse(ref string) (name.Reference, error) {
	var opts []name.Option
	if s.opt.Insecure {
		opts = append(opts, name.Insecure)
	}
	r, err := name.ParseReference(ref, opts...)
	if err != nil {
		return nil, fmt.Errorf("image reference %q: %w", ref, err)
	}
	return r, nil
}

func (s *Store) remoteOpts(ctx context.Context) []remote.Option {
	return []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(s.opt.Keychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: runtime.GOARCH}),
	}
}

// resolve maps a reference to its manifest digest: a digest reference as is;
// a tag by one HEAD request the first time, then from memory for good.
func (s *Store) resolve(ctx context.Context, r name.Reference) (string, error) {
	if d, ok := r.(name.Digest); ok {
		return d.DigestStr(), nil
	}
	key := r.Name()
	s.mu.Lock()
	digest, ok := s.tags[key]
	s.mu.Unlock()
	if ok {
		return digest, nil
	}
	desc, err := remote.Head(r, s.remoteOpts(ctx)...)
	if err != nil {
		return "", fmt.Errorf("resolve image %s: %w", key, err)
	}
	digest = desc.Digest.String()
	s.mu.Lock()
	s.tags[key] = digest
	s.mu.Unlock()
	return digest, nil
}

func hexOf(digest string) string {
	_, hex, _ := strings.Cut(digest, ":")
	return hex
}

// load returns a cached image, adding ref to its record and marking it used.
// fs.ErrNotExist means not cached. A corrupt entry is moved aside and also
// reported as not cached, so it is pulled again instead of failing forever.
func (s *Store) load(digest, ref string) (*Image, error) {
	dir := filepath.Join(s.dir, hexOf(digest))
	s.recMu.Lock()
	defer s.recMu.Unlock()
	b, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return nil, err
	}
	var img Image
	if err := json.Unmarshal(b, &img); err != nil || img.Digest != digest {
		slog.Warn("corrupt image cache entry, removing it", "digest", digest, "err", err)
		s.mu.Lock()
		aside := filepath.Join(s.dir, tmpPrefix+"bad-"+filepath.Base(dir))
		rerr := os.Rename(dir, aside)
		s.mu.Unlock()
		s.invalidate()
		if rerr == nil {
			safe.Go("remove "+aside, func() { _ = removeAll(aside) })
		}
		return nil, fmt.Errorf("image %s: corrupt record: %w", digest, fs.ErrNotExist)
	}
	img.RootFS = filepath.Join(dir, "rootfs")
	if !slices.Contains(img.Refs, ref) {
		img.Refs = append(img.Refs, ref)
		if err := writeRecord(dir, &img); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	_ = os.Chtimes(filepath.Join(dir, recordFile), now, now)
	s.touched(img, now)
	return &img, nil
}

func writeRecord(dir string, img *Image) error {
	b, err := json.MarshalIndent(img, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, recordFile+".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, recordFile))
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// pull downloads the image and flattens its layers into <hex>/rootfs.
func (s *Store) pull(ctx context.Context, r name.Reference, digest, ref string) (*Image, error) {
	start := time.Now()
	src := r.Context().Digest(digest)
	img, err := remote.Image(src, s.remoteOpts(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("pull %s: config: %w", ref, err)
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("pull %s: layers: %w", ref, err)
	}
	var compressed int64
	for _, l := range layers {
		if n, err := l.Size(); err == nil {
			compressed += n
		}
	}
	slog.Info("image pull started", "ref", ref, "digest", digest, "layers", len(layers), "compressedMiB", compressed>>20)
	tmp, err := os.MkdirTemp(s.dir, tmpPrefix+hexOf(digest)[:12]+"-")
	if err != nil {
		return nil, err
	}
	defer removeAll(tmp) // no-op after the rename below
	rootfs := filepath.Join(tmp, "rootfs")
	if err := os.Mkdir(rootfs, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// An image larger unpacked than the whole cache could never be kept.
	budget := int64(-1)
	if s.opt.MaxBytes > 0 {
		budget = s.opt.MaxBytes
	}
	for i, l := range layers {
		if err := applyRemoteLayer(root, l, &budget); err != nil {
			return nil, fmt.Errorf("pull %s: layer %d: %w", ref, i, err)
		}
	}
	size, err := dirSize(rootfs)
	if err != nil {
		return nil, err
	}
	rec := &Image{Digest: digest, Refs: []string{ref}, Config: cfg.Config, Size: size}
	if err := writeRecord(tmp, rec); err != nil {
		return nil, err
	}
	final := filepath.Join(s.dir, hexOf(digest))
	if err := os.Rename(tmp, final); err != nil {
		// Already there (e.g. pulled again after a GC race): keep that copy.
		if _, serr := os.Stat(filepath.Join(final, recordFile)); serr == nil {
			slog.Info("image already cached, discarding duplicate pull", "ref", ref, "digest", digest)
			return s.load(digest, ref)
		}
		return nil, err
	}
	rec.RootFS = filepath.Join(final, "rootfs")
	s.invalidate()
	slog.Info("image pulled", "ref", ref, "digest", digest, "layers", len(layers),
		"sizeMiB", size>>20, "took", time.Since(start).Round(time.Millisecond).String())
	s.GC()
	return rec, nil
}

// applyRemoteLayer unpacks one layer. The stream is read to EOF: the
// registry client verifies a blob against its digest only there.
func applyRemoteLayer(root *os.Root, l v1.Layer, budget *int64) error {
	rc, err := l.Uncompressed()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := applyLayer(root, rc, budget); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, rc)
	return err
}

// Unpin releases an Acquire.
func (s *Store) Unpin(digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins[digest]--; s.pins[digest] <= 0 {
		delete(s.pins, digest)
	}
}

// List returns the cached images, most recently used first.
func (s *Store) List() []Image {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.index == nil {
		s.index = s.readIndex()
	}
	all := make([]indexEntry, 0, len(s.index))
	for _, e := range s.index {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].at.Equal(all[j].at) {
			return all[i].at.After(all[j].at)
		}
		return all[i].img.Digest < all[j].img.Digest
	})
	out := make([]Image, len(all))
	for i, e := range all {
		out[i] = e.img
		out[i].Refs = slices.Clone(e.img.Refs) // callers may append
	}
	return out
}

// readIndex reads every record on disk.
func (s *Store) readIndex() map[string]indexEntry {
	idx := map[string]indexEntry{}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(s.dir, e.Name(), recordFile)
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var img Image
		if json.Unmarshal(b, &img) != nil {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		img.RootFS = filepath.Join(s.dir, e.Name(), "rootfs")
		idx[img.Digest] = indexEntry{img: img, at: fi.ModTime()}
	}
	return idx
}

// touched records a use of img in the index (nothing to do while it is to
// be read from disk anyway).
func (s *Store) touched(img Image, at time.Time) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.index != nil {
		img.Pulled = false
		img.Refs = slices.Clone(img.Refs)
		s.index[img.Digest] = indexEntry{img: img, at: at}
	}
}

// invalidate makes the next List read the disk (after a pull or a removal).
func (s *Store) invalidate() {
	s.indexMu.Lock()
	s.index = nil
	s.indexMu.Unlock()
}

// GC removes least recently used, unpinned images older than MinAge until
// the cache is within MaxBytes.
func (s *Store) GC() {
	if s.opt.MaxBytes <= 0 {
		return
	}
	imgs := s.List()
	var total int64
	for _, img := range imgs {
		total += img.Size
	}
	for i := len(imgs) - 1; i >= 0 && total > s.opt.MaxBytes; i-- { // oldest use first
		if s.evict(imgs[i], false) {
			total -= imgs[i].Size
			slog.Info("image evicted (cache above its cap)", "refs", imgs[i].Refs, "digest", imgs[i].Digest,
				"sizeMiB", imgs[i].Size>>20, "cacheMiB", total>>20)
		}
	}
	if total > s.opt.MaxBytes {
		slog.Warn("image cache above its cap; remaining images are in use, recent or in the template list",
			"sizeMiB", total>>20, "maxMiB", s.opt.MaxBytes>>20)
	}
}

// RemoveUnwanted removes the cached images the template list does not want
// (SetKeep) and no sandbox uses: removed templates, and older versions of a
// tag that now points to a new digest. Images pulled in the last MinAge
// and pulls in progress are kept. Nothing happens before a list arrives
// (a restarted Workerlet must not empty its cache).
func (s *Store) RemoveUnwanted() {
	s.mu.Lock()
	listed := s.keep != nil
	s.mu.Unlock()
	if !listed {
		return
	}
	for _, img := range s.List() {
		if s.evict(img, true) {
			slog.Info("image removed: not in the template list and not in use", "refs", img.Refs,
				"digest", img.Digest, "sizeMiB", img.Size>>20)
		}
	}
}

// evict removes one image unless it is pinned (in use), being pulled,
// younger than MinAge or wanted by the template list. unwantedOnly: only
// when the list does not want it (RemoveUnwanted); otherwise wanted images
// are skipped as well (GC over the cap never evicts listed images).
func (s *Store) evict(img Image, unwantedOnly bool) bool {
	dir := filepath.Dir(img.RootFS)
	aside := filepath.Join(s.dir, tmpPrefix+"rm-"+filepath.Base(dir))
	// Checks and rename under one lock: Acquire pins under it too, so an
	// image is either pinned first (kept) or gone before (pulled again).
	s.mu.Lock()
	_, pulling := s.flights[img.Digest]
	fi, err := os.Stat(filepath.Join(dir, recordFile))
	ok := s.pins[img.Digest] == 0 && !pulling && err == nil && time.Since(fi.ModTime()) >= s.opt.MinAge &&
		!s.wanted(img) && (!unwantedOnly || s.keep != nil)
	if ok {
		ok = os.Rename(dir, aside) == nil
	}
	s.mu.Unlock()
	if ok {
		s.invalidate()
		_ = removeAll(aside)
	}
	return ok
}

func dirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n, err
}

// removeAll also removes trees containing read-only directories.
func removeAll(p string) error {
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}

type keepSet struct {
	digests map[string]bool // resolved versions of the listed refs
	refs    map[string]bool // listed refs not resolved yet: kept by name
}

// SetKeep sets what the template list wants: the digests its refs resolve
// to now, and by name the refs not resolved yet (still pulling, failed).
func (s *Store) SetKeep(digests, unresolvedRefs []string) {
	k := &keepSet{digests: map[string]bool{}, refs: map[string]bool{}}
	for _, d := range digests {
		k.digests[d] = true
	}
	for _, r := range unresolvedRefs {
		k.refs[r] = true
	}
	s.mu.Lock()
	s.keep = k
	s.mu.Unlock()
}

// wanted: called with s.mu held.
func (s *Store) wanted(img Image) bool {
	if s.keep == nil {
		return false
	}
	if s.keep.digests[img.Digest] {
		return true
	}
	for _, r := range img.Refs {
		if s.keep.refs[r] {
			return true
		}
	}
	return false
}

// Usage returns the cached images' total size and the cap (0: none).
func (s *Store) Usage() (int64, int64) {
	var n int64
	for _, img := range s.List() {
		n += img.Size
	}
	return n, s.opt.MaxBytes
}
