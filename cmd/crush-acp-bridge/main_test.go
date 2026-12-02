package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/fakecrush"
)

// fakeCrush answers health checks and records the directories opened and
// the sessions deleted. Its one session, sess-1, never holds messages.
type fakeCrush struct {
	*httptest.Server

	mu      sync.Mutex
	opened  []string
	deleted []string
	paths   []string // every request path, in order
}

func newFakeCrush(t *testing.T) *fakeCrush {
	t.Helper()
	f := &fakeCrush{}
	inner := fakecrush.Handler(fakecrush.Hooks{
		OnOpen: func(path string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.opened = append(f.opened, path)
		},
		OnDelete: func(sid string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.deleted = append(f.deleted, sid)
		},
	})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCrush) requestPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func (f *fakeCrush) openedDirs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opened...)
}

func (f *fakeCrush) deletedSessions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// runEditor runs the bridge, sends an initialize and a session/new for
// editorCwd, waits for Crush to be asked to open a directory, then
// disconnects the editor.
func runEditor(t *testing.T, srv *fakeCrush, editorCwd string, extraArgs ...string) (code int, stderr string) {
	t.Helper()
	code, _, stderr = runEditorOutput(t, srv, editorCwd, extraArgs...)
	return code, stderr
}

// runEditorOutput is runEditor that also returns the ACP messages the bridge
// wrote to stdout.
func runEditorOutput(t *testing.T, srv *fakeCrush, editorCwd string, extraArgs ...string) (code int, stdout, stderr string) {
	t.Helper()

	stdinR, stdinW := io.Pipe()
	// The bridge's goroutines may still log after run returns.
	var out, errBuf syncBuffer
	done := make(chan int, 1)
	go func() {
		args := append([]string{"crush-acp-bridge", "--crush-url", srv.URL}, extraArgs...)
		done <- run(args, stdinR, &out, &errBuf)
	}()

	// run may exit without reading stdin (a usage error), so write from a
	// goroutine and let a closed reader release it.
	go func() {
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":`+strconv.Quote(editorCwd)+`,"mcpServers":[]}}`+"\n")
	}()

	deadline := time.After(3 * time.Second)
	for len(srv.openedDirs()) == 0 {
		select {
		case code = <-done: // exited early, for example on a usage error
			_ = stdinR.Close()
			return code, out.String(), errBuf.String()
		case <-deadline:
			require.FailNow(t, "Crush was never asked to open a directory")
		case <-time.After(10 * time.Millisecond):
		}
	}
	require.NoError(t, stdinW.Close())

	select {
	case code = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "run did not return after the editor disconnected")
	}
	return code, out.String(), errBuf.String()
}

// The editor sees the injected build version in the initialize response.
func TestRunAdvertisesTheBuildVersionToTheEditor(t *testing.T) {
	for name, injected := range map[string]string{"injected": "0.1.0+dev.abc1234", "fallback": ""} {
		t.Run(name, func(t *testing.T) {
			setBuildVars(t, injected, "", "", "")
			srv := newFakeCrush(t)

			code, stdout, stderr := runEditorOutput(t, srv, "/editor/project")

			require.Equal(t, exitOK, code, "stderr: %s", stderr)
			assert.Equal(t, build().Version, initializeAgentVersion(t, stdout))
			assert.NotEmpty(t, build().Version)
		})
	}
}

// initializeAgentVersion finds the response to the initialize request (id 1)
// in the bridge's stdout and returns its agentInfo.version.
func initializeAgentVersion(t *testing.T, stdout string) string {
	t.Helper()
	for line := range strings.Lines(stdout) {
		var msg struct {
			ID     int `json:"id"`
			Result struct {
				AgentInfo struct {
					Version string `json:"version"`
				} `json:"agentInfo"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &msg) == nil && msg.ID == 1 {
			return msg.Result.AgentInfo.Version
		}
	}
	require.FailNow(t, "no initialize response on stdout", stdout)
	return ""
}

func TestRunOpensCrushInTheDirectoryTheEditorSends(t *testing.T) {
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, []string{"/editor/project"}, srv.openedDirs())
}

// An editor probe opens a session and disconnects without prompting it, as
// `paseo provider diagnostic` does.
func TestEditorProbeLeavesNoEmptySessionInCrush(t *testing.T) {
	srv := newFakeCrush(t)

	sid, code, stderr := openSession(t, "--crush-url", srv.URL)

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, []string{sid}, srv.deletedSessions())
}

func TestRunCwdFlagOverridesTheEditorsDirectory(t *testing.T) {
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project", "--cwd", "/forced/project")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, []string{"/forced/project"}, srv.openedDirs())
}

func TestRunReportsUnreachableCrushServer(t *testing.T) {
	var stdout, stderr bytes.Buffer
	dir := t.TempDir()

	code := run([]string{"crush-acp-bridge", "--crush-url", "http://127.0.0.1:1", "--log-dir", dir, "--log-level", "info"},
		strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitFailure, code)
	assert.Contains(t, stderr.String(), "is `crush server` running")
	assert.Equal(t, 1, strings.Count(stderr.String(), "\n"), "one fatal line: %q", stderr.String())
	assert.Empty(t, stdout.String())
	recs := diagRecords(t, dir)
	failed := findRecord(recs, "command failed")
	require.NotNil(t, failed)
	assert.Equal(t, "ERROR", failed["level"])
	assert.Contains(t, failed["error"], "is `crush server` running", "the detail is in the file too")
	end := findSpanRecord(recs, "span.end", "bridge.start")
	require.NotNil(t, end)
	assert.Equal(t, "error", end["status"], "the start-up trace ends as a failure")
	assert.Equal(t, end["trace_id"], failed["trace_id"], "the fatal error is part of the start-up trace")
}

func TestRunHelpFlagPrintsUsageAndSucceeds(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

	require.Equal(t, exitOK, code, "stderr: %s", stderr.String())
	assert.Contains(t, stdout.String(), "crush-acp-bridge")
}

func TestRunRejectsPositionalArgumentsAsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "extra"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "takes no arguments")
}

func TestRunRejectsUnknownFlagAsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--no-such-flag"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
}

// diagFiles lists the diagnostic files in dir.
func diagFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var files []string
	for _, e := range entries {
		files = append(files, filepath.Join(dir, e.Name()))
	}
	return files
}

// diagRecords reads the records of the one diagnostic file in dir.
func diagRecords(t *testing.T, dir string) []map[string]any {
	t.Helper()
	files := diagFiles(t, dir)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	var recs []map[string]any
	for line := range strings.Lines(string(data)) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "every line is a JSON record: %q", line)
		recs = append(recs, rec)
	}
	return recs
}

// findSpanRecord returns the span.start or span.end record of the span with op.
func findSpanRecord(recs []map[string]any, msg, op string) map[string]any {
	for _, r := range recs {
		if r["msg"] == msg && r["op"] == op {
			return r
		}
	}
	return nil
}

func findRecord(recs []map[string]any, msg string) map[string]any {
	for _, r := range recs {
		if r["msg"] == msg {
			return r
		}
	}
	return nil
}

// isolateCacheDir points os.UserCacheDir at a temporary directory on every
// platform and turns diagnostics on, as a user's defaults would.
func isolateCacheDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("LocalAppData", filepath.Join(home, "local"))
	t.Setenv("CRUSH_ACP_LOG_LEVEL", "info")
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	return filepath.Join(cache, "crush-acp-bridge", "diagnostics")
}

func TestRunWritesDiagnosticsToTheFileAndNothingToStderr(t *testing.T) {
	srv := newFakeCrush(t)
	dir := t.TempDir()

	code, stdout, stderr := runEditorOutput(t, srv, "/editor/project", "--log-dir", dir, "--log-level", "debug")

	require.Equal(t, exitOK, code)
	assert.Empty(t, stderr, "diagnostics never reach stderr")
	for line := range strings.Lines(stdout) {
		var msg struct {
			JSONRPC string `json:"jsonrpc"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &msg), "stdout carries only ACP: %q", line)
		assert.Equal(t, "2.0", msg.JSONRPC)
	}
	recs := diagRecords(t, dir)
	opened := findRecord(recs, "workspace opened")
	require.NotNil(t, opened)
	assert.Equal(t, "/editor/project", opened["cwd"])
	assert.Equal(t, "INFO", opened["level"])
	assert.Equal(t, "v9.9.9-fake", opened["crush.version"], "the version Crush reports when a workspace opens")
	for _, r := range recs {
		assert.NotEmpty(t, r["trace_id"])
		assert.NotEmpty(t, r["span_id"])
	}
}

func TestRunStartUpTraceCarriesConfigurationAndVersions(t *testing.T) {
	srv := newFakeCrush(t)
	dir := t.TempDir()

	code, stderr := runEditor(t, srv, "/editor/project", "--log-dir", dir, "--log-level", "info", "--cwd", "/forced")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	recs := diagRecords(t, dir)
	start := findSpanRecord(recs, "span.start", "bridge.start")
	end := findSpanRecord(recs, "span.end", "bridge.start")
	require.NotNil(t, start)
	require.NotNil(t, end)
	assert.Equal(t, "bridge.start", start["op"])
	assert.Equal(t, start["trace_id"], end["trace_id"])
	assert.Equal(t, start["span_id"], end["span_id"])
	assert.Equal(t, "external", start["crush.mode"])
	assert.NotEmpty(t, start["version"])
	assert.NotNil(t, start["release"])
	assert.Equal(t, srv.URL, start["flags.crush_url"])
	assert.Equal(t, "/forced", start["flags.cwd"])
	assert.Equal(t, "info", start["flags.log_level"])
	assert.NotContains(t, start, "flags.help")
	assert.NotContains(t, start, "flags.version")
	assert.NotContains(t, start, "flags")
	assert.Equal(t, dir, start["flags.log_dir"])
	assert.Equal(t, "ok", end["status"])
	assert.Equal(t, srv.URL, end["crush.url"])
	assert.Equal(t, "unknown", end["crush.version"], "the health check carries no version")
}

func TestRunAddsNoCallToFindCrushsVersion(t *testing.T) {
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project", "--log-dir", t.TempDir(), "--log-level", "debug")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	for _, p := range srv.requestPaths() {
		assert.NotContains(t, strings.ToLower(p), "version", p)
	}
}

func TestRunWithDefaultFlagsCreatesOneFileInTheDefaultDirectory(t *testing.T) {
	dir := isolateCacheDir(t)
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Empty(t, stderr)
	files := diagFiles(t, dir)
	require.Len(t, files, 1)
	assert.Regexp(t, `crush-acp-bridge-\d{8}T\d{6}Z-\d+\.jsonl$`, files[0])
	assert.NotNil(t, findRecord(diagRecords(t, dir), "span.start"))
}

func TestRunLogLevelOffCreatesNoFile(t *testing.T) {
	srv := newFakeCrush(t)
	dir := filepath.Join(t.TempDir(), "diag")

	code, stderr := runEditor(t, srv, "/editor/project", "--log-dir", dir, "--log-level", "off")

	require.Equal(t, exitOK, code)
	assert.Empty(t, stderr)
	assert.Empty(t, diagFiles(t, dir))
}

func TestRunWithAnUnwritableDirectoryWarnsOnceAndKeepsRunning(t *testing.T) {
	srv := newFakeCrush(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	code, stderr := runEditor(t, srv, "/editor/project", "--log-dir", filepath.Join(blocker, "diag"), "--log-level", "info")

	require.Equal(t, exitOK, code)
	assert.Equal(t, []string{"/editor/project"}, srv.openedDirs(), "the bridge served the editor")
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "one warning: %q", stderr)
	assert.Contains(t, stderr, "diagnostics disabled")
}

func TestRunWithNoUserCacheDirectoryTellsTheUserToSetLogDir(t *testing.T) {
	for _, env := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(env, "")
	}
	t.Setenv("CRUSH_ACP_LOG_LEVEL", "info")
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project")

	require.Equal(t, exitOK, code)
	assert.Equal(t, "crush-acp-bridge: diagnostics disabled: no user cache directory; set --log-dir\n", stderr)
	assert.Equal(t, []string{"/editor/project"}, srv.openedDirs(), "the bridge still ran")
}

func TestRunLogLevelFiltersRecords(t *testing.T) {
	srv := newFakeCrush(t)
	dir := t.TempDir()

	code, stderr := runEditor(t, srv, "/editor/project", "--log-dir", dir, "--log-level", "error")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	files := diagFiles(t, dir)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.NotContains(t, string(data), "workspace opened")
}

func TestRunRejectsUnknownLogLevelAsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--log-level", "loud"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--log-level")
}

func TestRunNoLongerKnowsLogFormat(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--log-format", "json"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
}

func TestLogFlagsReadTheEnvironment(t *testing.T) {
	srv := newFakeCrush(t)
	dir := t.TempDir()
	t.Setenv("CRUSH_ACP_LOG_DIR", dir)
	t.Setenv("CRUSH_ACP_LOG_LEVEL", "debug")

	code, stderr := runEditor(t, srv, "/editor/project")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Len(t, diagFiles(t, dir), 1)
}

func TestRunHelpShowsTheResolvedDefaultLogDirectory(t *testing.T) {
	dir := isolateCacheDir(t)
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

	require.Equal(t, exitOK, code)
	assert.Contains(t, stdout.String(), "(default: "+dir+")", "the path as the user would type it, not quoted")
	assert.NotContains(t, stdout.String(), "log-format")
}

// TestMain lets the test binary stand in for the crush executable in managed mode.
func TestMain(m *testing.M) {
	fakecrush.MaybeRunAsServer()
	// Tests that want a diagnostic file set their own level and directory;
	// the rest must not write into the developer's cache directory.
	_ = os.Setenv("CRUSH_ACP_LOG_LEVEL", "off")
	os.Exit(m.Run())
}

func healthyAt(url string) bool {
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

func TestManagedModeRunsAChildServerThatLivesAndDiesWithTheBridge(t *testing.T) {
	t.Setenv(fakecrush.EnvMode, "serve") // inherited by the child
	cache := t.TempDir()
	t.Setenv("CRUSH_CACHE_DIR", cache) // where the child keeps its log
	diagDir := t.TempDir()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	var stderr syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run([]string{
			"crush-acp-bridge", "--managed", "--crush-bin", os.Args[0], "--log-dir", diagDir, "--log-level", "debug",
		}, stdinR, stdoutW, &stderr)
		_ = stdoutW.Close()
	}()
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()

	go func() {
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/project","mcpServers":[]}}`+"\n")
	}()

	// Both responses arrive on stdout, and nothing else does.
	var sessionID string
	for range 2 {
		select {
		case line := <-lines:
			var msg struct {
				JSONRPC string `json:"jsonrpc"`
				ID      int    `json:"id"`
				Result  struct {
					SessionID string `json:"sessionId"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &msg), "stdout must carry only JSON-RPC: %q", line)
			require.Equal(t, "2.0", msg.JSONRPC)
			if msg.ID == 2 {
				sessionID = msg.Result.SessionID
			}
		case <-time.After(10 * time.Second):
			require.FailNow(t, "no ACP response", "stderr: %s", stderr.String())
		}
	}
	assert.Equal(t, "sess-1", sessionID, "the session came from the child server")

	serverURL := loggedServerURL(t, diagDir)
	require.True(t, healthyAt(serverURL), "the child server is up while the bridge runs")
	running, err := os.ReadDir(cache)
	require.NoError(t, err)
	require.Len(t, running, 1, "the child server keeps a cache directory while it runs")

	require.NoError(t, stdinW.Close())
	select {
	case code := <-done:
		require.Equal(t, exitOK, code, "stderr: %s", stderr.String())
	case <-time.After(10 * time.Second):
		require.FailNow(t, "run did not return after the editor disconnected")
	}
	assert.Eventually(t, func() bool { return !healthyAt(serverURL) }, 5*time.Second, 50*time.Millisecond,
		"the child server must stop with the bridge")
	left, err := os.ReadDir(cache)
	require.NoError(t, err)
	assert.Empty(t, left, "the child server's cache directory goes with it")
}

// loggedServerURL returns the url attribute of the "crush server started"
// record, which is a trace of its own because the child's output is not part of
// any bridge operation.
func loggedServerURL(t *testing.T, dir string) string {
	t.Helper()
	rec := findRecord(diagRecords(t, dir), "crush server started")
	require.NotNil(t, rec, "no \"crush server started\" record")
	url, ok := rec["url"].(string)
	require.True(t, ok)
	return url
}

func TestManagedModeRejectsAnExplicitCrushURL(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--managed", "--crush-url", "http://127.0.0.1:1"},
		strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--managed")
}

func TestManagedModeReportsAMissingCrushBinary(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"crush-acp-bridge", "--managed", "--crush-bin", "/no/such/crush"},
		strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitFailure, code)
	assert.Contains(t, stderr.String(), "/no/such/crush")
}

// syncBuffer is a goroutine-safe sink for stderr.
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

func TestCrushSocketWithoutSharedIsAUsageError(t *testing.T) {
	t.Run("flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer

		code := run([]string{"crush-acp-bridge", "--crush-socket", "/tmp/crush.sock"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitUsage, code)
		assert.Contains(t, stderr.String(), "--shared")
	})
	t.Run("environment", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_CRUSH_SOCKET", "/tmp/crush.sock")
		var stdout, stderr bytes.Buffer

		code := run([]string{"crush-acp-bridge", "--managed", "--crush-bin", "/no/such/crush"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitUsage, code)
		assert.Contains(t, stderr.String(), "CRUSH_ACP_CRUSH_SOCKET")
	})
}

// A signal ends serve's context while the managed child must stay up long
// enough for the bridge to delete the editor's empty sessions through it.
func TestManagedServerOutlivesASignalUntilEmptySessionsAreDeleted(t *testing.T) {
	t.Setenv(fakecrush.EnvMode, "serve") // inherited by the child
	t.Setenv("CRUSH_CACHE_DIR", t.TempDir())
	var stderr syncBuffer
	log := diag.NewLogger(&stderr, slog.LevelDebug)
	ctx, signal := context.WithCancel(t.Context())
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() { _ = stdinW.Close() }) // the editor stays connected until the test ends
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, log, serveOptions{managed: true, crushBin: os.Args[0]}, stdinR, stdoutW)
		_ = stdoutW.Close()
	}()
	created := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"sessionId"`) {
				close(created)
			}
		}
	}()
	go func() {
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/project","mcpServers":[]}}`+"\n")
	}()
	select {
	case <-created:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no session created", "stderr: %s", stderr.String())
	}

	signal()
	select {
	case err := <-done:
		require.NoError(t, err, "a signal is a normal exit")
	case <-time.After(10 * time.Second):
		require.FailNow(t, "serve did not return after the signal")
	}

	assert.Contains(t, stderr.String(), "empty session deleted")
	// The child's output reaches the log through a pipe, so it may lag.
	assert.Eventually(t, func() bool {
		return strings.Contains(stderr.String(), "fake crush: deleted session sess-1")
	}, 5*time.Second, 10*time.Millisecond, "stderr: %s", stderr.String())
}

// The limit on a prompt held for its subagents (ADR 15) is off by default and
// set by flag or environment, the flag taking precedence.
func TestRunSubagentHoldLimitComesFromFlagOrEnvironment(t *testing.T) {
	for _, c := range []struct {
		name string
		env  string
		args []string
		want time.Duration
	}{
		{"default", "", nil, 0},
		{"environment", "2m", nil, 2 * time.Minute},
		{"flag", "2m", []string{"--subagent-hold-limit", "90s"}, 90 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CRUSH_ACP_SUBAGENT_HOLD_LIMIT", c.env)
			srv := newFakeCrush(t)
			dir := t.TempDir()

			code, stderr := runEditor(t, srv, "/editor/project", append([]string{"--log-dir", dir, "--log-level", "info"}, c.args...)...)

			require.Equal(t, exitOK, code, "stderr: %s", stderr)
			start := findSpanRecord(diagRecords(t, dir), "span.start", "bridge.start")
			require.NotNil(t, start)
			assert.EqualValues(t, c.want.Nanoseconds(), start["flags.subagent_hold_limit"])
		})
	}
}
