package diag

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fixedNow = func() time.Time { return time.Date(2026, 12, 1, 2, 55, 52, 0, time.UTC) }

func TestFileNameHoldsUTCStartAndPIDAndIsLegalOnWindows(t *testing.T) {
	name := fileName(time.Date(2026, 12, 1, 12, 55, 52, 0, time.FixedZone("AEDT", 11*3600)), 4242)

	assert.Equal(t, "crush-acp-bridge-20261201T015552Z-4242.jsonl", name)
	assert.NotContains(t, name, ":")
	assert.NotRegexp(t, `[<>"/\\|?*]`, name)
}

func TestOpenWritesOneFilePerProcessWithOwnerOnlyAccess(t *testing.T) {
	dir := t.TempDir()

	logger, closer, err := open(dir, "info", fixedNow)
	require.NoError(t, err)
	ctx := WithLogger(t.Context(), logger)
	_, span := Start(ctx, OpACPIn)
	span.End()
	require.NoError(t, closer.Close())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, fileName(fixedNow(), os.Getpid()), entries[0].Name())
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(data), "\n"), "a span start and a span end")
	if runtime.GOOS != "windows" {
		info, err := entries[0].Info()
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the file may hold the environment")
	}
}

func TestOpenNeverReusesAFile(t *testing.T) {
	dir := t.TempDir()
	_, first, err := open(dir, "info", fixedNow)
	require.NoError(t, err)
	defer func() { _ = first.Close() }()

	logger, _, err := open(dir, "info", fixedNow)

	require.Error(t, err)
	assert.False(t, logger.Enabled(t.Context(), slog.LevelError), "a failed open discards everything")
}

func TestOpenCreatesAMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")

	_, closer, err := open(dir, "info", fixedNow)
	require.NoError(t, err)
	require.NoError(t, closer.Close())

	assert.DirExists(t, dir)
}

func TestLevelOffOpensNoFile(t *testing.T) {
	dir := t.TempDir()

	logger, closer, err := open(dir, "off", fixedNow)

	require.NoError(t, err)
	assert.NoError(t, closer.Close())
	assert.False(t, logger.Enabled(t.Context(), slog.LevelError))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestUnopenableDirectoryReturnsAnErrorAndADiscardingLogger(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	logger, closer, err := open(filepath.Join(blocker, "diag"), "debug", fixedNow)

	require.Error(t, err)
	require.NoError(t, closer.Close())
	assert.False(t, logger.Enabled(t.Context(), slog.LevelError))
	assert.NotPanics(t, func() {
		ctx := WithLogger(context.Background(), logger)
		_, span := Start(ctx, OpACPIn)
		Wire(ctx, WireRecord{Payload: []byte(`{}`)})
		span.End()
	})
}

func TestUnknownLevelIsAnError(t *testing.T) {
	logger, _, err := open(t.TempDir(), "loud", fixedNow)

	require.ErrorContains(t, err, `unknown diagnostic level "loud"`)
	assert.False(t, logger.Enabled(t.Context(), slog.LevelError))
}

func TestParseLevel(t *testing.T) {
	tests := map[string]struct {
		level slog.Level
		on    bool
	}{
		"debug": {slog.LevelDebug, true}, "INFO": {slog.LevelInfo, true}, " warn ": {slog.LevelWarn, true},
		"warning": {slog.LevelWarn, true}, "error": {slog.LevelError, true}, "off": {0, false},
	}
	for in, want := range tests {
		t.Run(in, func(t *testing.T) {
			level, on, err := ParseLevel(in)
			require.NoError(t, err)
			assert.Equal(t, want.level, level)
			assert.Equal(t, want.on, on)
		})
	}
}

func TestLevelFiltersWhatTheFileHolds(t *testing.T) {
	dir := t.TempDir()
	logger, closer, err := open(dir, "warn", fixedNow)
	require.NoError(t, err)

	logger.InfoContext(t.Context(), "dropped")
	logger.WarnContext(t.Context(), "kept")
	require.NoError(t, closer.Close())

	data, err := os.ReadFile(filepath.Join(dir, fileName(fixedNow(), os.Getpid())))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "dropped")
	assert.Contains(t, string(data), "kept")
}
