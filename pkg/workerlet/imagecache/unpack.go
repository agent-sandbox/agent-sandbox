package imagecache

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
)

const (
	whiteoutPrefix = ".wh."
	opaqueMarker   = ".wh..wh..opq"
)

// applyLayer applies one uncompressed OCI layer tar on top of the tree in
// root (the image is flattened into a single directory, so it works on any
// kernel without overlayfs; see docs/03-workerlet.md §6). Rules:
//   - every path is confined to root by os.Root: "..", absolute paths and
//     symlinks pointing outside cannot write anywhere else;
//   - whiteouts delete the named lower-layer entry; an opaque marker hides
//     every lower-layer entry below its directory (recursively);
//   - numeric owner, mode (setuid/setgid/sticky included) and mtime are kept;
//     for a directory listed more than once the last header wins;
//   - device nodes and FIFOs are skipped (the runtime provides /dev);
//   - budget, if not negative, is the number of file bytes still allowed;
//     it is decreased and exceeding it fails the layer.
func applyLayer(root *os.Root, r io.Reader, budget *int64) error {
	tr := tar.NewReader(r)
	touched := map[string]bool{} // entries of this layer and their parents
	var opaque []string
	dirs := map[string]*tar.Header{} // modes applied at the end, so read-only dirs can still be filled
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := cleanRel(hdr.Name)
		if name == "" {
			continue // the layer's root directory itself
		}
		dir, base := path.Split(name)
		dir = strings.TrimSuffix(dir, "/")
		if base == opaqueMarker {
			opaque = append(opaque, dir)
			continue
		}
		if strings.HasPrefix(base, whiteoutPrefix) {
			victim := strings.TrimPrefix(base, whiteoutPrefix)
			// ".wh." alone, ".wh..", ".wh..." and other ".wh..wh.*" markers
			// (AUFS metadata) name nothing to delete.
			if victim == "" || victim == "." || victim == ".." || strings.HasPrefix(victim, whiteoutPrefix) {
				continue
			}
			if err := root.RemoveAll(path.Join(dir, victim)); err != nil {
				return fmt.Errorf("whiteout %s: %w", name, err)
			}
			continue
		}
		markTouched(touched, name)
		if dir != "" {
			// Layers may omit parents that exist only in lower layers.
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("parent of %s: %w", name, err)
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := root.Lstat(name); err == nil && !fi.IsDir() {
				if err := root.Remove(name); err != nil {
					return err
				}
			}
			if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("mkdir %s: %w", name, err)
			}
			dirs[name] = hdr
		case tar.TypeReg:
			if *budget >= 0 {
				if *budget -= hdr.Size; *budget < 0 {
					return fmt.Errorf("%s: image larger than the image cache cap", name)
				}
			}
			if err := replace(root, name); err != nil {
				return err
			}
			delete(dirs, name)
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("create %s: %w", name, err)
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("write %s: %w", name, err)
			}
			if err := setMeta(root, name, hdr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := replace(root, name); err != nil {
				return err
			}
			delete(dirs, name)
			// The target is stored as is; os.Root keeps later writes through
			// it inside root, and in the sandbox it resolves in gVisor's view.
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return fmt.Errorf("symlink %s: %w", name, err)
			}
			if err := chown(root.Lchown(name, hdr.Uid, hdr.Gid)); err != nil {
				return fmt.Errorf("lchown %s: %w", name, err)
			}
		case tar.TypeLink:
			target := cleanRel(hdr.Linkname)
			if target == "" {
				return fmt.Errorf("hardlink %s: bad target %q", name, hdr.Linkname)
			}
			if err := replace(root, name); err != nil {
				return err
			}
			delete(dirs, name)
			if err := root.Link(target, name); err != nil {
				return fmt.Errorf("hardlink %s -> %s: %w", name, target, err)
			}
		default:
			// TypeChar, TypeBlock, TypeFifo and unknown types: skipped.
		}
	}
	// Opaque directories: drop every lower-layer entry below them that this
	// layer did not provide.
	for _, d := range opaque {
		if err := pruneUntouched(root, d, touched); err != nil {
			return fmt.Errorf("opaque %s: %w", d, err)
		}
	}
	// Deepest first, so a read-only parent does not block its children.
	names := make([]string, 0, len(dirs))
	for n := range dirs {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, n := range names {
		// A later whiteout of this layer may have removed or replaced it.
		if fi, err := root.Lstat(n); err != nil || !fi.IsDir() {
			continue
		}
		if err := setMeta(root, n, dirs[n]); err != nil {
			return err
		}
	}
	return nil
}

// pruneUntouched removes everything below d that is not in touched,
// descending into the directories that are.
func pruneUntouched(root *os.Root, d string, touched map[string]bool) error {
	entries, err := fs.ReadDir(root.FS(), dirOrDot(d))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		child := path.Join(d, e.Name())
		switch {
		case !touched[child]:
			if err := root.RemoveAll(child); err != nil {
				return err
			}
		case e.IsDir():
			if err := pruneUntouched(root, child, touched); err != nil {
				return err
			}
		}
	}
	return nil
}

// cleanRel turns a tar path into a clean path relative to the root ("" for
// the root itself). Leading "/" and ".." components cannot climb above it.
func cleanRel(p string) string {
	c := path.Clean("/" + p)
	return strings.TrimPrefix(c, "/")
}

func dirOrDot(d string) string {
	if d == "" {
		return "."
	}
	return d
}

func markTouched(t map[string]bool, name string) {
	for p := name; p != "" && p != "."; p = path.Dir(p) {
		if t[p] {
			return
		}
		t[p] = true
	}
}

// replace removes whatever a non-directory entry is about to replace.
func replace(root *os.Root, name string) error {
	if _, err := root.Lstat(name); err == nil {
		if err := root.RemoveAll(name); err != nil {
			return fmt.Errorf("replace %s: %w", name, err)
		}
	}
	return nil
}

// setMeta applies owner, then mode (chown clears setuid/setgid), then mtime.
func setMeta(root *os.Root, name string, hdr *tar.Header) error {
	if err := chown(root.Chown(name, hdr.Uid, hdr.Gid)); err != nil {
		return fmt.Errorf("chown %s: %w", name, err)
	}
	if err := root.Chmod(name, hdr.FileInfo().Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return fmt.Errorf("chmod %s: %w", name, err)
	}
	if !hdr.ModTime.IsZero() {
		if err := root.Chtimes(name, hdr.ModTime, hdr.ModTime); err != nil {
			return fmt.Errorf("chtimes %s: %w", name, err)
		}
	}
	return nil
}

// chown errors are fatal for root (Workerlet runs as root with CAP_CHOWN),
// tolerated for an unprivileged process (unit tests on a workstation).
func chown(err error) error {
	if err != nil && os.Geteuid() != 0 && errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}
