// Package safe keeps a panic in a background goroutine from taking the
// whole process down. A Workerlet crash loses every sandbox on its Worker
// (docs/03-workerlet.md §3), so its background work logs and survives instead.
package safe

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Go runs fn in a goroutine; a panic is logged with its stack and swallowed.
func Go(name string, fn func()) {
	go func() {
		defer Recover(name)
		fn()
	}()
}

// Recover is deferred at the top of a goroutine: it logs a panic and stops it.
func Recover(name string) {
	if r := recover(); r != nil {
		slog.Error("recovered from panic", "in", name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	}
}

// Call runs fn and turns a panic into an error (for work whose caller must
// learn that it failed, e.g. so that it cleans up).
func Call(name string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("recovered from panic", "in", name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("internal error in %s: %v", name, r)
		}
	}()
	return fn()
}
