// Package logging sets up the process-wide slog logger (JSON to stdout).
package logging

import (
	"io"
	"log/slog"
	"os"
	"strings"

	"k8s.io/klog/v2"
)

// level is the default logger's level; SetLevel changes it at runtime.
var level slog.LevelVar

// klogLevel is the level of client-go's klog output: the logger's level, but
// at least info. klog.V(n>0) lines are client-go internals (reflectors, every
// failed leader-election attempt), hidden as with klog's default -v=0 even
// when logLevel is debug.
type klogLevel struct{}

func (klogLevel) Level() slog.Level { return max(level.Level(), slog.LevelInfo) }

// Setup installs a JSON slog logger as default. lvl: debug|info|warn|error.
// client-go's klog output is written the same way, so every line on stdout is
// JSON with "component".
func Setup(component, lvl string) *slog.Logger {
	return setup(os.Stdout, component, lvl)
}

func setup(w io.Writer, component, lvl string) *slog.Logger {
	SetLevel(lvl)
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: &level})).With("component", component)
	slog.SetDefault(logger)
	klog.SetSlogLogger(slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: klogLevel{}})).With("component", component))
	return logger
}

// SetLevel changes the level of the logger installed by Setup; unknown
// values mean info.
func SetLevel(lvl string) {
	l := slog.LevelInfo
	switch strings.ToLower(lvl) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	}
	if level.Level() != l {
		level.Set(l)
	}
}
