package crushserver_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// TestMain lets the test binary stand in for `acp-bridge spawn-detached` and
// for the crush executable.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "spawn-detached" {
		runSpawnDetachedForTest()
	}
	fakecrush.MaybeRunAsServer()
	// Prevent fake servers from writing into a developer's CRUSH_CACHE_DIR;
	// tests that exercise Crush's cache set their own temporary directory.
	_ = os.Unsetenv("CRUSH_CACHE_DIR")
	os.Exit(m.Run())
}

// fakeOptions runs the test binary as `crush` in the given fake mode.
func fakeOptions(mode string, env ...string) crushserver.Options {
	return crushserver.Options{
		Binary:       os.Args[0],
		Env:          append([]string{fakecrush.EnvMode + "=" + mode}, env...),
		StartTimeout: 10 * time.Second,
	}
}

func healthy(url string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func TestStartReturnsAHealthyServerAndStopEndsIt(t *testing.T) {
	srv, err := crushserver.Start(t.Context(), fakeOptions("serve"))
	require.NoError(t, err)

	assert.True(t, healthy(srv.URL()), "server must be healthy when Start returns")

	require.NoError(t, srv.Stop())
	assert.Eventually(t, func() bool { return !healthy(srv.URL()) }, 3*time.Second, 20*time.Millisecond,
		"server must be gone after Stop")
}

func TestManagedServerRecordsAfterStartAreNotPartOfTheOperationThatStartedIt(t *testing.T) {
	ctx, rec := diagtest.NewUnchecked(t)
	sctx, span := diag.Start(ctx, diag.OpStartup)
	opts := fakeOptions("serve")
	opts.Logger = diag.LoggerFrom(ctx)

	srv, err := crushserver.Start(sctx, opts)
	require.NoError(t, err)
	span.End() // start-up is over; the server keeps running
	require.NoError(t, srv.Stop())

	var started, exited diagtest.Record
	require.Eventually(t, func() bool {
		started, exited = nil, nil
		for _, r := range rec.Records() {
			switch r.Msg() {
			case "crush server started":
				started = r
			case "crush server exited":
				exited = r
			}
		}
		return exited != nil
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, span.Context().SpanID, started.String("span_id"), "starting the server is part of start-up")
	assert.Equal(t, true, exited["one_record_trace"], "its exit is a trace of its own")
	assert.NotEqual(t, span.Context().TraceID, exited.String("trace_id"))
}

func TestStartMarksTheServerSpawnedAndLeavesIdleTimeoutUnset(t *testing.T) {
	t.Setenv("CRUSH_SERVER_IDLE_TIMEOUT", "")
	require.NoError(t, os.Unsetenv("CRUSH_SERVER_IDLE_TIMEOUT"))

	srv, err := crushserver.Start(t.Context(), fakeOptions("serve"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.Equal(t, "1", fetchEnv(t, srv.URL(), "CRUSH_SPAWNED_SERVER"),
		"Crush applies its detach grace and idle timeout only when marked as spawned for a client")
	assert.Empty(t, fetchEnv(t, srv.URL(), "CRUSH_SERVER_IDLE_TIMEOUT"),
		"the child keeps Crush's idle timeout so a crashed bridge does not strand it for a day")
}

func TestStartMarksTheServerSpawnedOverAnEmptyInheritedValue(t *testing.T) {
	t.Setenv("CRUSH_SPAWNED_SERVER", "")

	srv, err := crushserver.Start(t.Context(), fakeOptions("serve"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.Equal(t, "1", fetchEnv(t, srv.URL(), "CRUSH_SPAWNED_SERVER"),
		"Crush treats an empty value as unset, so the bridge's own value must win")
}

func TestExplicitIdleTimeoutIsRespected(t *testing.T) {
	srv, err := crushserver.Start(t.Context(), fakeOptions("serve", "CRUSH_SERVER_IDLE_TIMEOUT=90"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.Equal(t, "90", fetchEnv(t, srv.URL(), "CRUSH_SERVER_IDLE_TIMEOUT"))
}

func fetchEnv(t *testing.T, base, name string) string {
	t.Helper()
	resp, err := http.Get(base + "/_fake/env?name=" + name) //nolint:noctx // local fake
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

func TestStartFailsWithTheServersOutputWhenItExitsEarly(t *testing.T) {
	_, err := crushserver.Start(t.Context(), fakeOptions("exit"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exited before it was ready")
	assert.Contains(t, err.Error(), "refusing to start", "the child's own message explains why")
}

func TestStartFailsClearlyWhenTheBinaryIsMissing(t *testing.T) {
	opts := fakeOptions("serve")
	opts.Binary = "/no/such/crush"

	_, err := crushserver.Start(t.Context(), opts)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "/no/such/crush")
}

func TestStartGivesUpWhenTheServerNeverBecomesHealthy(t *testing.T) {
	opts := fakeOptions("silent")
	opts.StartTimeout = 300 * time.Millisecond
	began := time.Now()

	_, err := crushserver.Start(t.Context(), opts)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not ready")
	assert.Less(t, time.Since(began), 5*time.Second)
}

func TestCancellingTheContextStopsTheServer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := crushserver.Start(ctx, fakeOptions("serve"))
	require.NoError(t, err)
	require.True(t, healthy(srv.URL()))

	cancel()

	assert.Eventually(t, func() bool { return !healthy(srv.URL()) }, 3*time.Second, 20*time.Millisecond)
}

func TestListenAddressIsHonoured(t *testing.T) {
	srv, addr := startAtFreeAddr(t, fakeOptions("serve"))

	assert.Equal(t, "http://"+addr, srv.URL())
	assert.True(t, healthy("http://"+addr))
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestChildOutputIsLogged(t *testing.T) {
	logs := &syncBuffer{}
	opts := fakeOptions("serve")
	opts.Logger = diag.NewLogger(logs, slog.LevelDebug)

	srv, err := crushserver.Start(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, srv.Stop())

	assert.Eventually(t, func() bool {
		out := logs.String()
		return strings.Contains(out, "crush server output") && strings.Contains(out, "fake crush: listening")
	}, 2*time.Second, 10*time.Millisecond)
}
