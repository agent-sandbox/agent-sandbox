// Package sandboxlog keeps the output of a sandbox's main process (tini,
// entrypoint, envd and what the entrypoint starts) in a file in the
// sandbox's own state directory, and serves it on request.
//
// The output never passes through Workerlet: the file descriptor is handed
// to `runsc create` and the sandbox writes to it directly, so a chatty
// sandbox costs Workerlet nothing. Size is bounded by rotation
// (copytruncate, like logrotate): when the file exceeds MaxBytes it is
// copied to output.log.1 and truncated, so a sandbox keeps at most
// 2 × MaxBytes. Rotation is a stat per sandbox per check (cheap even with
// 1000 sandboxes). Lines written between the copy and the truncate are lost
// (a window of microseconds, only at rotation). See docs/03-workerlet.md §9.
package sandboxlog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	FileName = "output.log"
	OldName  = "output.log.1"
)

// Create opens the sandbox's log file for the sandbox to write to (append
// mode: writes always land at the end, also after a truncate).
func Create(dir string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, FileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// Rotate copies the log to output.log.1 and truncates it if it is larger
// than maxBytes. It reports whether it rotated.
func Rotate(dir string, maxBytes int64) (bool, error) {
	p := filepath.Join(dir, FileName)
	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if maxBytes <= 0 || fi.Size() <= maxBytes {
		return false, nil
	}
	src, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer src.Close()
	tmp := filepath.Join(dir, OldName+".tmp")
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, OldName))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, os.Truncate(p, 0)
}

// Tail returns up to the last maxBytes of the sandbox output (output.log.1
// followed by output.log), cut at a line start, and whether older output
// was left out (either not requested or already rotated away).
func Tail(dir string, maxBytes int64) ([]byte, bool, error) {
	var out []byte
	truncated := false
	for _, name := range []string{FileName, OldName} { // newest first
		if maxBytes <= int64(len(out)) {
			truncated = true
			break
		}
		b, cut, err := tailFile(filepath.Join(dir, name), maxBytes-int64(len(out)))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, false, err
		}
		if name == OldName {
			truncated = true // anything before output.log.1 was dropped
		}
		truncated = truncated || cut
		out = append(b, out...)
	}
	if truncated {
		if i := bytes.IndexByte(out, '\n'); i >= 0 && i+1 < len(out) {
			out = out[i+1:] // do not start in the middle of a line
		}
	}
	return out, truncated, nil
}

func tailFile(p string, n int64) ([]byte, bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	off := max(fi.Size()-n, 0)
	b := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("read %s: %w", p, err)
	}
	return b, off > 0, nil
}

// LastLines returns at most n trailing lines of b (for error messages).
func LastLines(b []byte, n int) string {
	b = bytes.TrimRight(b, "\n")
	for i, cnt := len(b)-1, 0; i >= 0; i-- {
		if b[i] == '\n' {
			if cnt++; cnt == n {
				return string(b[i+1:])
			}
		}
	}
	return string(b)
}
