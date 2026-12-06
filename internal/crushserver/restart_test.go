package crushserver_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// fakeGet reads a fake endpoint of the server at url.
func fakeGet(t *testing.T, url, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+path, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// killChild makes the fake child exit by itself, as a crash would, and waits
// for the server to notice.
func killChild(t *testing.T, srv *crushserver.Server) {
	t.Helper()
	url, exited := srv.URL(), srv.Exited()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/_fake/exit", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the child did not exit")
	}
}

func startLogged(t *testing.T) (*crushserver.Server, string, *syncBuffer) {
	t.Helper()
	opts, cache := cacheOptions(t)
	logs := &syncBuffer{}
	opts.Logger = diag.NewLogger(logs, slog.LevelDebug)
	srv, err := crushserver.Start(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })
	return srv, cache, logs
}

// A child that exits by itself is a WARN with the tail of its output, and
// Ensure then starts another at the same URL.
func TestEnsureReplacesAChildThatDiedAtTheSameURL(t *testing.T) {
	srv, _, logs := startLogged(t)
	url := srv.URL()
	first := fakeGet(t, url, "/_fake/pid")
	killChild(t, srv)

	require.NoError(t, srv.Ensure(t.Context()))

	assert.Equal(t, url, srv.URL())
	assert.True(t, healthy(url))
	assert.NotEqual(t, first, fakeGet(t, url, "/_fake/pid"), "a new process")
	out := logs.String()
	assert.Contains(t, out, "crush server exited unexpectedly")
	assert.Contains(t, out, "fake crush: listening", "the output tail is in the WARN")
	assert.Contains(t, out, "fake crush: exiting", "the tail has the child's last line")
	assert.Equal(t, 2, strings.Count(out, "crush server started"))
}

// While the child runs Ensure leaves it alone.
func TestEnsureLeavesARunningChildAlone(t *testing.T) {
	srv, _, _ := startLogged(t)
	pid := fakeGet(t, srv.URL(), "/_fake/pid")

	require.NoError(t, srv.Ensure(t.Context()))

	assert.Equal(t, pid, fakeGet(t, srv.URL(), "/_fake/pid"))
}

// Callers that find the child gone start one replacement between them.
func TestConcurrentEnsureStartsOneReplacement(t *testing.T) {
	srv, _, logs := startLogged(t)
	killChild(t, srv)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- srv.Ensure(t.Context()) })
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, 2, strings.Count(logs.String(), "crush server started"), "the first child and one replacement")
	assert.True(t, healthy(srv.URL()))
}

// After a restart, Stop stops the child that is running now, and the cache
// directory of the picked port goes with it.
func TestStopAfterARestartStopsTheNewChildAndTidiesTheCache(t *testing.T) {
	srv, cache, _ := startLogged(t)
	killChild(t, srv)
	require.NoError(t, srv.Ensure(t.Context()))
	dir := serverDir(t, cache)

	require.NoError(t, srv.Stop())

	assert.False(t, healthy(srv.URL()), "the replacement is stopped")
	assert.NoDirExists(t, dir)
	require.Error(t, srv.Ensure(t.Context()), "a stopped server starts no more children")
}

// A stop is not a death: no WARN.
func TestStopIsNotLoggedAsAnUnexpectedExit(t *testing.T) {
	srv, _, logs := startLogged(t)

	require.NoError(t, srv.Stop())

	assert.NotContains(t, logs.String(), "exited unexpectedly")
}

// Stop does not wait for a replacement that is still starting: it ends it, and
// the Ensure that was waiting on it returns.
func TestStopDoesNotWaitForAReplacementThatIsStarting(t *testing.T) {
	slow := filepath.Join(t.TempDir(), "slow")
	opts, _ := cacheOptions(t)
	opts.Env = append(opts.Env, fakecrush.EnvSlowStartIfExists+"="+slow)
	opts.StartTimeout = 20 * time.Second
	logs := &syncBuffer{}
	opts.Logger = diag.NewLogger(logs, slog.LevelDebug)
	srv, err := crushserver.Start(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })
	require.NoError(t, os.WriteFile(slow, nil, 0o600))
	killChild(t, srv)
	ensured := make(chan error, 1)
	go func() { ensured <- srv.Ensure(t.Context()) }()
	require.Eventually(t, func() bool { return strings.Count(logs.String(), "crush server started") == 2 }, 5*time.Second, 5*time.Millisecond,
		"the replacement is starting")

	began := time.Now()
	require.NoError(t, srv.Stop())

	assert.Less(t, time.Since(began), 5*time.Second, "Stop waited for the replacement's start timeout")
	select {
	case err := <-ensured:
		require.Error(t, err, "the replacement never became ready")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Ensure is still waiting for the replacement")
	}
}

// A child whose process has exited is dead, though its cleanup is still
// running: Ensure waits for the cleanup, which would delete the replacement's
// files, and then replaces the child.
func TestEnsureWaitsForTheDeadChildsCleanupBeforeReplacingIt(t *testing.T) {
	opts, _ := cacheOptions(t)
	logs := &syncBuffer{}
	opts.Logger = diag.NewLogger(logs, slog.LevelDebug)
	release := make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	tidy := func(ctx context.Context, log *slog.Logger, _ string) {
		<-release
		log.InfoContext(ctx, "cleanup finished")
	}
	srv, err := crushserver.StartWithTidy(t.Context(), opts, tidy)
	require.NoError(t, err)
	t.Cleanup(func() { finish(); _ = srv.Stop() })
	exited := srv.ProcessExited()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/_fake/exit", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the child did not exit")
	}
	require.False(t, healthy(srv.URL()), "the URL refuses connections while the cleanup runs")

	ensured := make(chan error, 1)
	go func() { ensured <- srv.Ensure(t.Context()) }()
	select {
	case err := <-ensured:
		require.FailNow(t, "Ensure returned before the cleanup finished", "err: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "crush server started"), "no replacement while the cleanup runs")
	finish()

	select {
	case err := <-ensured:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Ensure did not return after the cleanup")
	}
	out := logs.String()
	assert.Less(t, strings.Index(out, "cleanup finished"), strings.Index(out, "crush server restarting"))
	assert.Equal(t, 2, strings.Count(out, "crush server started"))
	assert.True(t, healthy(srv.URL()))
}

// The wait for the cleanup is bounded by the caller's context.
func TestEnsureGivesUpWaitingForTheCleanupWhenItsContextEnds(t *testing.T) {
	opts, _ := cacheOptions(t)
	release := make(chan struct{})
	tidy := func(context.Context, *slog.Logger, string) { <-release }
	srv, err := crushserver.StartWithTidy(t.Context(), opts, tidy)
	require.NoError(t, err)
	t.Cleanup(func() { close(release); _ = srv.Stop() })
	exited := srv.ProcessExited()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL()+"/_fake/exit", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	<-exited

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, srv.Ensure(ctx), context.DeadlineExceeded)
}
