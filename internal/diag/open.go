package diag

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LevelOff disables diagnostics.
const LevelOff = "off"

// ParseLevel reads a diagnostic level: debug, info, warn, error or off. It
// reports off as ok == false with no error.
func ParseLevel(s string) (level slog.Level, on bool, err error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, true, nil
	case "info":
		return slog.LevelInfo, true, nil
	case "warn", "warning":
		return slog.LevelWarn, true, nil
	case "error":
		return slog.LevelError, true, nil
	case LevelOff:
		return 0, false, nil
	default:
		return 0, false, fmt.Errorf("unknown diagnostic level %q: use debug, info, warn, error or off", s)
	}
}

// Open creates this process's diagnostic file in dir and returns a logger for
// it. Level off opens no file. When it fails, the returned logger discards
// everything, so the caller may report the error and carry on. The closer
// closes the file.
func Open(dir, level string) (*slog.Logger, io.Closer, error) {
	return open(dir, level, time.Now)
}

func open(dir, level string, now func() time.Time) (*slog.Logger, io.Closer, error) {
	lvl, on, err := ParseLevel(level)
	if err != nil {
		return discard, nopCloser{}, err
	}
	if !on {
		return discard, nopCloser{}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return discard, nopCloser{}, fmt.Errorf("create diagnostics directory: %w", err)
	}
	path := filepath.Join(dir, fileName(now().UTC(), os.Getpid()))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the path is the diagnostics directory plus a generated name
	if err != nil {
		return discard, nopCloser{}, fmt.Errorf("create diagnostics file: %w", err)
	}
	return NewLogger(f, lvl), f, nil
}

// fileName has no colons, so it is legal on Windows.
func fileName(t time.Time, pid int) string {
	return fmt.Sprintf("crush-acp-bridge-%s-%d.jsonl", t.UTC().Format("20060102T150405Z"), pid)
}

// NewLogger returns a logger that writes diagnostic records to w.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	inner := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				a.Value = slog.TimeValue(a.Value.Time().UTC())
			}
			return a
		},
	})
	return slog.New(handler{inner: inner})
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }
