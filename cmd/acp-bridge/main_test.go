package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	"github.com/urfave/cli/v3"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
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
	return newFakeCrushAt(t, "")
}

// newFakeCrushAt is newFakeCrush reporting Crush version, or the fake's own
// when it is empty.
func newFakeCrushAt(t *testing.T, version string) *fakeCrush {
	t.Helper()
	f := &fakeCrush{}
	inner := fakecrush.Handler(fakecrush.Hooks{
		Version: version,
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
// editorCwd, waits for the session/new response on stdout, then disconnects
// the editor.
func runEditor(t *testing.T, srv *fakeCrush, editorCwd string, extraArgs ...string) (code int, stderr string) {
	t.Helper()
	code, _, stderr = runEditorOutput(t, srv, editorCwd, extraArgs...)
	return code, stderr
}

// runEditorOutput is runEditor that also returns the ACP messages the bridge
// wrote to stdout.
func runEditorOutput(t *testing.T, srv *fakeCrush, editorCwd string, extraArgs ...string) (code int, stdout, stderr string) {
	t.Helper()
	args := append([]string{"--crush-url", srv.URL}, extraArgs...)
	_, code, stdout, stderr = runSession(t, editorCwd, args...)
	return code, stdout, stderr
}

// runSession runs the bridge with args, sends an initialize and a session/new
// for editorCwd, waits for the session/new response on stdout (or for run to
// exit early, for example on a usage or start-up error), then disconnects the
// editor and waits for run to return.
func runSession(t *testing.T, editorCwd string, args ...string) (sessionID string, code int, stdout, stderr string) {
	t.Helper()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})
	// The bridge's goroutines may still log after run returns.
	var errBuf syncBuffer
	done := make(chan int, 1)
	go func() {
		exitCode := run(append([]string{"acp-bridge"}, args...), stdinR, stdoutW, &errBuf)
		_ = stdoutW.Close()
		done <- exitCode
	}()

	// run may exit without reading stdin (a usage error), so write from a
	// goroutine and let a closed reader release it.
	go func() {
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":`+strconv.Quote(editorCwd)+`,"mcpServers":[]}}`+"\n")
	}()

	var out strings.Builder
	outDone := make(chan struct{})
	sessionResp := make(chan string, 1)
	go func() {
		defer close(outDone)
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			line := sc.Text()
			out.WriteString(line)
			out.WriteByte('\n')
			if id, ok := newSessionReply(line); ok {
				select {
				case sessionResp <- id:
				default:
				}
			}
		}
	}()

	select {
	case sessionID = <-sessionResp:
	case code = <-done: // exited early, for example on a usage error
		_ = stdinR.Close()
		<-outDone
		return "", code, out.String(), errBuf.String()
	case <-time.After(10 * time.Second):
		_ = stdinR.Close()
		require.FailNow(t, "no session/new response from bridge", "stderr: %s", errBuf.String())
	}
	require.NoError(t, stdinW.Close())

	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "run did not return after the editor disconnected", "stderr: %s", errBuf.String())
	}
	<-outDone
	return sessionID, code, out.String(), errBuf.String()
}

// newSessionReply reports whether line is the response to the session/new
// request (id 2), and returns the session ID it carries, empty for an error.
// Session updates follow that response and name the session too.
func newSessionReply(line string) (sessionID string, ok bool) {
	var msg struct {
		ID     int `json:"id"`
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(line), &msg) != nil || msg.ID != 2 {
		return "", false
	}
	return msg.Result.SessionID, true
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

	code := run([]string{"acp-bridge", "--crush-url", "http://127.0.0.1:1", "--log-dir", dir, "--log-level", "info"},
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

	code := run([]string{"acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

	require.Equal(t, exitOK, code, "stderr: %s", stderr.String())
	assert.Contains(t, stdout.String(), "acp-bridge")
}

func TestRunRejectsPositionalArgumentsAsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"acp-bridge", "extra"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "takes no arguments")
}

func TestRunRejectsUnknownFlagAsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"acp-bridge", "--no-such-flag"}, strings.NewReader(""), &stdout, &stderr)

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

// unsetEnv removes key from the environment for the duration of t and
// restores its original state when t ends.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

// isolateCacheDir points os.UserCacheDir at a temporary directory on every
// platform and turns diagnostics on, as a user's defaults would.
func isolateCacheDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("LocalAppData", filepath.Join(home, "local"))
	unsetEnv(t, "CRUSH_ACP_LOG_DIR")
	t.Setenv("CRUSH_ACP_LOG_LEVEL", "info")
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	return filepath.Join(cache, "acp-bridge", "diagnostics")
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
	assert.Regexp(t, `acp-bridge-\d{8}T\d{6}Z-\d+\.jsonl$`, files[0])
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
	unsetEnv(t, "CRUSH_ACP_LOG_DIR")
	t.Setenv("CRUSH_ACP_LOG_LEVEL", "info")
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project")

	require.Equal(t, exitOK, code)
	assert.Equal(t, "acp-bridge: diagnostics disabled: no user cache directory; set --log-dir\n", stderr)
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

	code := run([]string{"acp-bridge", "--log-level", "loud"}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--log-level")
}

func TestRunNoLongerKnowsLogFormat(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"acp-bridge", "--log-format", "json"}, strings.NewReader(""), &stdout, &stderr)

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

	code := run([]string{"acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

	require.Equal(t, exitOK, code)
	assert.Contains(t, stdout.String(), "(default: "+dir+")", "the path as the user would type it, not quoted")
	assert.NotContains(t, stdout.String(), "log-format")
}

func TestTestMainDirectsDiagnosticsToATemporaryDirectory(t *testing.T) {
	dir := os.Getenv("CRUSH_ACP_LOG_DIR")
	require.NotEmpty(t, dir, "tests must default CRUSH_ACP_LOG_DIR to a temporary directory")
	assert.DirExists(t, dir)
	assert.NotEqual(t, defaultLogDir(), dir, "tests must not default to the user's real diagnostics directory")
}

// envRunBridgeSubprocess makes TestMain invoke the bridge entrypoint instead
// of running the Go test suite, so subprocess tests can exercise real process
// signal and stdio behaviour.
const envRunBridgeSubprocess = "ACP_BRIDGE_TEST_BRIDGE"

// TestMain lets the test binary stand in for `acp-bridge`,
// `acp-bridge spawn-detached`, and the `crush` executable in managed and
// shared modes.
func TestMain(m *testing.M) {
	if os.Getenv(envRunBridgeSubprocess) == "1" {
		_ = os.Unsetenv(envRunBridgeSubprocess)
		os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "spawn-detached" {
		os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
	}
	fakecrush.MaybeRunAsServer()
	// Tests that want a diagnostic file set their own level and directory;
	// keep both the default log dir and fake Crush cache out of the
	// developer's real cache directories.
	diagDir, err := os.MkdirTemp("", "acp-bridge-test-diag-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create temp diagnostics dir:", err)
		os.Exit(1)
	}
	_ = os.Setenv("CRUSH_ACP_LOG_DIR", diagDir)
	_ = os.Setenv("CRUSH_ACP_LOG_LEVEL", "off")
	_ = os.Unsetenv("CRUSH_CACHE_DIR")
	code := m.Run()
	_ = os.RemoveAll(diagDir)
	os.Exit(code)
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
			"acp-bridge", "--managed", "--crush-bin", os.Args[0], "--log-dir", diagDir, "--log-level", "debug",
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

	code := run([]string{"acp-bridge", "--managed", "--crush-url", "http://127.0.0.1:1"},
		strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--managed")
}

func TestManagedModeReportsAMissingCrushBinary(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"acp-bridge", "--managed", "--crush-bin", "/no/such/crush"},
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

		code := run([]string{"acp-bridge", "--crush-socket", "/tmp/crush.sock"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitUsage, code)
		assert.Contains(t, stderr.String(), "--shared")
	})
	t.Run("environment", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_CRUSH_SOCKET", "/tmp/crush.sock")
		var stdout, stderr bytes.Buffer

		code := run([]string{"acp-bridge", "--managed", "--crush-bin", "/no/such/crush"}, strings.NewReader(""), &stdout, &stderr)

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
	created := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() { // to the end, so the bridge never blocks on a write
			if id, ok := newSessionReply(sc.Text()); ok {
				created <- id
			}
		}
	}()
	go func() {
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
		_, _ = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/project","mcpServers":[]}}`+"\n")
	}()
	select {
	case id := <-created:
		require.Equal(t, "sess-1", id, "stderr: %s", stderr.String())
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

func TestEveryFlagHasAUniqueEnvVarSourceAndValidHelpFormatting(t *testing.T) {
	cmd := newCommand(build(), strings.NewReader(""), io.Discard, io.Discard, nil)
	seen := map[string]string{}
	for _, f := range cmd.Flags {
		name := f.Names()[0]
		df, ok := f.(cli.DocGenerationFlag)
		require.True(t, ok, "flag %q must implement DocGenerationFlag", name)

		envs := df.GetEnvVars()
		require.NotEmpty(t, envs, "flag --%s must have an environment variable override", name)
		for _, env := range envs {
			assert.True(t, strings.HasPrefix(env, envPrefix), "flag --%s env %q must start with %s", name, env, envPrefix)
			prev, dup := seen[env]
			assert.False(t, dup, "env %q is shared by --%s and --%s", env, prev, name)
			seen[env] = name
		}

		// Boolean flags must not extract a placeholder from accidental backticks in Usage.
		if !df.TakesValue() {
			prefix, _, found := strings.Cut(f.String(), "\t")
			require.True(t, found, "flag --%s help line should have a tab separator: %q", name, f.String())
			assert.Equal(t, "--"+name, prefix, "bool flag --%s must not render a value placeholder", name)
		}
	}
}

func TestRunHelpIncludesAgentConfigurationInfo(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"acp-bridge", "--help"}, strings.NewReader(""), &stdout, &stderr)

	require.Equal(t, exitOK, code, "stderr: %s", stderr.String())
	out := stdout.String()

	cmd := newCommand(build(), strings.NewReader(""), io.Discard, io.Discard, nil)
	for _, f := range cmd.Flags {
		df, ok := f.(cli.DocGenerationFlag)
		require.True(t, ok)
		for _, env := range df.GetEnvVars() {
			assert.Contains(t, out, env, "help must list env var for --%s", f.Names()[0])
		}
	}
	assert.Contains(t, out, "USAGE:\n   acp-bridge [options]\n")
	assert.Contains(t, out, "SERVER MODES:")
	assert.Contains(t, out, "ENVIRONMENT AND CREDENTIALS:")
	assert.Contains(t, out, "EXAMPLES:")
	assert.Contains(t, out, "EXIT CODES:")
	assert.Contains(t, out, "DIAGNOSTICS:")
	assert.Contains(t, out, "stdin/stdout")
	assert.NotContains(t, out, "--managed crush server")
	assert.NotContains(t, out, "--shared CRUSH_CLIENT_SERVER")
}

func TestRunCwdComesFromEnvironmentAndFlagOverridesIt(t *testing.T) {
	t.Run("environment", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_CWD", "/env/project")
		srv := newFakeCrush(t)

		code, stderr := runEditor(t, srv, "/editor/project")

		require.Equal(t, exitOK, code, "stderr: %s", stderr)
		assert.Equal(t, []string{"/env/project"}, srv.openedDirs())
	})
	t.Run("flag overrides environment", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_CWD", "/env/project")
		srv := newFakeCrush(t)

		code, stderr := runEditor(t, srv, "/editor/project", "--cwd", "/flag/project")

		require.Equal(t, exitOK, code, "stderr: %s", stderr)
		assert.Equal(t, []string{"/flag/project"}, srv.openedDirs())
	})
}

func TestRunManagedAndListenFromEnvironment(t *testing.T) {
	t.Setenv(fakecrush.EnvMode, "serve")
	t.Setenv("CRUSH_CACHE_DIR", t.TempDir())
	t.Setenv("CRUSH_ACP_MANAGED", "true")
	t.Setenv("CRUSH_ACP_CRUSH_BIN", os.Args[0])
	// CRUSH_ACP_URL in the environment is ignored when managed mode is active.
	t.Setenv("CRUSH_ACP_URL", "http://127.0.0.1:1")

	var addr, diagDir, sid, stderr string
	var code int
	for range 3 { // another process can take the address before the server binds it
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr = ln.Addr().String()
		require.NoError(t, ln.Close())
		t.Setenv("CRUSH_ACP_LISTEN", addr)

		diagDir = t.TempDir()
		sid, code, stderr = openSession(t, "--log-dir", diagDir, "--log-level", "info")
		if !strings.Contains(stderr, "in use by another process") {
			break
		}
	}

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, "sess-1", sid)
	start := findSpanRecord(diagRecords(t, diagDir), "span.start", "bridge.start")
	require.NotNil(t, start)
	assert.Equal(t, "managed", start["crush.mode"])
	assert.Equal(t, addr, start["flags.listen"])
}

func TestRunManagedFromEnvironmentCanBeDisabledByFlag(t *testing.T) {
	t.Setenv("CRUSH_ACP_MANAGED", "true")
	srv := newFakeCrush(t)

	code, stderr := runEditor(t, srv, "/editor/project", "--managed=false")

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, []string{"/editor/project"}, srv.openedDirs())
}

func TestRunSharedFromEnvironmentAndDisabledByFlag(t *testing.T) {
	t.Run("environment enables shared mode", func(t *testing.T) {
		sharedEnv(t)
		addr := defaultAddress(t)
		stopShared(t, addr)
		t.Setenv("CRUSH_ACP_SHARED", "1")
		t.Setenv("CRUSH_ACP_CRUSH_BIN", os.Args[0])
		t.Setenv("CRUSH_ACP_URL", "http://127.0.0.1:1")

		sid, code, stderr := openSession(t)

		require.Equal(t, exitOK, code, "stderr: %s", stderr)
		assert.Equal(t, "sess-1", sid)
	})
	t.Run("flag disables environment shared mode", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_SHARED", "true")
		srv := newFakeCrush(t)

		code, stderr := runEditor(t, srv, "/editor/project", "--shared=false")

		require.Equal(t, exitOK, code, "stderr: %s", stderr)
		assert.Equal(t, []string{"/editor/project"}, srv.openedDirs())
	})
}

func TestRunEnvAndFlagValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		args    []string
		wantErr string
	}{
		{
			name:    "shared and managed via env",
			env:     map[string]string{"CRUSH_ACP_SHARED": "true", "CRUSH_ACP_MANAGED": "true"},
			wantErr: "CRUSH_ACP_SHARED",
		},
		{
			name:    "shared via env conflicts with managed flag",
			env:     map[string]string{"CRUSH_ACP_SHARED": "1"},
			args:    []string{"--managed"},
			wantErr: "--managed",
		},
		{
			name:    "shared via env conflicts with explicit crush-url",
			env:     map[string]string{"CRUSH_ACP_SHARED": "true"},
			args:    []string{"--crush-url", "http://127.0.0.1:1"},
			wantErr: "--crush-url",
		},
		{
			name:    "managed via env conflicts with single-dash crush-url",
			env:     map[string]string{"CRUSH_ACP_MANAGED": "true"},
			args:    []string{"-crush-url", "http://127.0.0.1:1"},
			wantErr: "--crush-url",
		},
		{
			name:    "listen flag without managed",
			args:    []string{"--listen", "127.0.0.1:9999"},
			wantErr: "--managed",
		},
		{
			name:    "listen env without managed",
			env:     map[string]string{"CRUSH_ACP_LISTEN": "127.0.0.1:9999"},
			args:    []string{"--shared"},
			wantErr: "CRUSH_ACP_LISTEN",
		},
		{
			name:    "empty crush-socket flag without shared",
			args:    []string{"--crush-socket", ""},
			wantErr: "--shared",
		},
		{
			name:    "empty listen flag without managed",
			args:    []string{"--listen", ""},
			wantErr: "--managed",
		},
		{
			name:    "negative subagent hold limit",
			args:    []string{"--subagent-hold-limit", "-1s"},
			wantErr: "--subagent-hold-limit",
		},
		{
			name:    "invalid bool env var",
			env:     map[string]string{"CRUSH_ACP_MANAGED": "notabool"},
			wantErr: "CRUSH_ACP_MANAGED",
		},
		{
			name:    "invalid duration env var",
			env:     map[string]string{"CRUSH_ACP_SUBAGENT_HOLD_LIMIT": "notaduration"},
			wantErr: "CRUSH_ACP_SUBAGENT_HOLD_LIMIT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var stdout, stderr bytes.Buffer

			code := run(append([]string{"acp-bridge"}, tc.args...), strings.NewReader(""), &stdout, &stderr)

			assert.Equal(t, exitUsage, code, "stderr: %s", stderr.String())
			assert.Contains(t, stderr.String(), tc.wantErr)
		})
	}
}

func TestRunEmptySocketOrListenEnvDoesNotConflictWithOtherModes(t *testing.T) {
	t.Run("empty crush-socket env allowed with managed", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_CRUSH_SOCKET", "")
		var stdout, stderr bytes.Buffer

		code := run([]string{"acp-bridge", "--managed", "--crush-bin", "/no/such/crush"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitFailure, code, "should fail starting binary, not with a usage error; stderr: %s", stderr.String())
	})
	t.Run("empty listen env allowed with external", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_LISTEN", "")
		srv := newFakeCrush(t)

		code, stderr := runEditor(t, srv, "/editor/project")

		require.Equal(t, exitOK, code, "stderr: %s", stderr)
	})
}

func TestRunFlagLikeOptionValuesDoNotTriggerFalseConflicts(t *testing.T) {
	sharedEnv(t)
	sock := explicitAddress(t)
	t.Setenv("CRUSH_ACP_URL", "http://127.0.0.1:1")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "cwd value looks like -crush-url with managed",
			args: []string{"--managed", "--crush-bin", "/no/such/crush", "--cwd", "-crush-url"},
		},
		{
			name: "cwd value looks like --crush-url with shared",
			args: []string{"--shared", "--crush-socket", sock, "--crush-bin", "/no/such/crush", "--cwd", "--crush-url"},
		},
		{
			name: "cwd value looks like --crush-socket with managed",
			args: []string{"--managed", "--crush-bin", "/no/such/crush", "--cwd", "--crush-socket"},
		},
		{
			name: "cwd value looks like --listen with shared",
			args: []string{"--shared", "--crush-socket", sock, "--crush-bin", "/no/such/crush", "--cwd", "--listen"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			code := run(append([]string{"acp-bridge"}, tc.args...), strings.NewReader(""), &stdout, &stderr)

			assert.Equal(t, exitFailure, code, "flag-like value for --cwd must not cause a usage conflict; stderr: %s", stderr.String())
		})
	}
}

func TestRunSwitchingModeFromEnvWithFalseBoolFlag(t *testing.T) {
	t.Run("shared env overridden to false allows managed", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_SHARED", "true")
		var stdout, stderr bytes.Buffer

		code := run([]string{"acp-bridge", "--shared=false", "--managed", "--crush-bin", "/no/such/crush"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitFailure, code, "should enter managed mode instead of failing validation; stderr: %s", stderr.String())
	})
	t.Run("shared env false allows managed", func(t *testing.T) {
		t.Setenv("CRUSH_ACP_SHARED", "false")
		var stdout, stderr bytes.Buffer

		code := run([]string{"acp-bridge", "--managed", "--crush-bin", "/no/such/crush"}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, exitFailure, code, "should enter managed mode instead of failing validation; stderr: %s", stderr.String())
	})
}

func TestSessionOnCrushOlderThanTheMinimumFailsClearly(t *testing.T) {
	srv := newFakeCrushAt(t, "v0.104.0")

	code, stdout, _ := runEditorOutput(t, srv, "/editor/project")

	require.Equal(t, exitOK, code, "the editor may still use another server")
	var resp struct {
		ID    int `json:"id"`
		Error struct {
			Message string `json:"message"`
			Data    any    `json:"data"`
		} `json:"error"`
	}
	for line := range strings.Lines(stdout) {
		require.NoError(t, json.Unmarshal([]byte(line), &resp))
		if resp.ID == 2 {
			break
		}
	}
	require.Equal(t, 2, resp.ID, "session/new was answered: %s", stdout)
	assert.Contains(t, fmt.Sprint(resp.Error), "v0.104.0")
	assert.Contains(t, fmt.Sprint(resp.Error), crush.MinVersion)
	assert.Contains(t, srv.requestPaths(), "DELETE /v1/workspaces/ws-1", "the bridge gives up its hold")
	assert.NotContains(t, srv.requestPaths(), "POST /v1/workspaces/ws-1/agent/init")
}

// managedEditor is an editor connected to a bridge that runs its own Crush.
type managedEditor struct {
	t      *testing.T
	stderr *syncBuffer
	in     io.Writer
	lines  chan string
	stop   context.CancelFunc
	done   chan error
}

func startManagedEditor(t *testing.T) *managedEditor {
	t.Helper()
	t.Setenv(fakecrush.EnvMode, "serve") // inherited by the child
	t.Setenv("CRUSH_CACHE_DIR", t.TempDir())
	e := &managedEditor{t: t, stderr: &syncBuffer{}, lines: make(chan string, 64), done: make(chan error, 1)}
	log := diag.NewLogger(e.stderr, slog.LevelDebug)
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() { _ = stdinW.Close() }) // the editor stays connected until the test ends
	stdoutR, stdoutW := io.Pipe()
	var ctx context.Context
	ctx, e.stop = context.WithCancel(t.Context())
	go func() {
		e.done <- serve(ctx, log, serveOptions{managed: true, crushBin: os.Args[0]}, stdinR, stdoutW)
		_ = stdoutW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			e.lines <- sc.Text()
		}
	}()
	e.in = stdinW
	return e
}

func (e *managedEditor) send(line string) { _, _ = io.WriteString(e.in, line+"\n") }

// await returns the next line the bridge wrote that contains want. An error
// response to another request fails the test at once, with the response.
func (e *managedEditor) await(what, want string) string {
	e.t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case line := <-e.lines:
			if strings.Contains(line, want) {
				return line
			}
			var resp struct {
				ID    *int `json:"id"`
				Error any  `json:"error"`
			}
			if json.Unmarshal([]byte(line), &resp) == nil && resp.ID != nil && resp.Error != nil {
				require.FailNow(e.t, "error response while waiting for "+what, "%s\nstderr: %s", line, e.stderr.String())
			}
		case <-timeout:
			require.FailNow(e.t, "no "+what, "stderr: %s", e.stderr.String())
		}
	}
}

// killChild asks the managed child to exit, as a crash would, and waits for
// the bridge to notice.
func (e *managedEditor) killChild() {
	e.t.Helper()
	count := strings.Count(e.stderr.String(), "crush server exited unexpectedly")
	resp, err := http.Post(crushURLsFrom(e.t, e.stderr)[0]+"/_fake/exit", "", nil) //nolint:noctx,gosec // the fake child's test endpoint
	require.NoError(e.t, err)
	_ = resp.Body.Close()
	require.Eventually(e.t, func() bool {
		return strings.Count(e.stderr.String(), "crush server exited unexpectedly") > count
	}, 10*time.Second, 20*time.Millisecond, "stderr: %s", e.stderr.String())
}

func (e *managedEditor) finish() {
	e.t.Helper()
	e.stop()
	select {
	case err := <-e.done:
		require.NoError(e.t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(e.t, "serve did not return")
	}
}

// A --managed child that dies is replaced at the same URL: the next directory
// the editor opens gets a working server, with no restart of the bridge.
func TestManagedChildThatDiesIsReplacedAtTheSameURL(t *testing.T) {
	e := startManagedEditor(t)
	go e.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	go e.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/one","mcpServers":[]}}`)
	e.await("the first directory's session", `"id":2`)
	e.killChild()

	go e.send(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/editor/two","mcpServers":[]}}`)
	e.await("a session for a directory opened after the child died", `"id":3`)

	urls := crushURLsFrom(t, e.stderr)
	assert.Len(t, urls, 2, "one replacement, though two directories needed it")
	assert.Equal(t, urls[0], urls[1], "the replacement is at the same URL")
	e.finish()
}

// A child that dies mid-turn ends the turn as lost, not as hung, and the next
// prompt runs on the replacement.
func TestTurnInFlightWhenTheManagedChildDiesFailsAsLostAndTheNextPromptWorks(t *testing.T) {
	e := startManagedEditor(t)
	go e.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	go e.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/one","mcpServers":[]}}`)
	var created struct {
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.await("a session", `"id":2`)), &created))
	sid := created.Result.SessionID
	prompt := func(id int, text string) {
		go e.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}]}}`, id, sid, text))
	}
	prompt(3, fakecrush.HoldPrompt)
	require.Eventually(t, func() bool { return strings.Contains(e.stderr.String(), "fake crush: prompt in session") },
		10*time.Second, 10*time.Millisecond, "the prompt reaches the child; stderr: %s", e.stderr.String())

	e.killChild()

	assert.Contains(t, e.await("the lost turn's answer", `"id":3`), "lost the connection to crush")
	prompt(4, "say hi")

	assert.Contains(t, e.await("the next prompt's answer", `"id":4`), "end_turn", "the first prompt after the loss runs on the replacement")
	e.finish()
}

func TestRunListWithoutCwdUsesServerWorkspacesAndRespectsForceCwd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	var opened []string
	var openMu sync.Mutex
	srv := httptest.NewServer(fakecrush.Handler(fakecrush.Hooks{
		OnOpen: func(path string) {
			openMu.Lock()
			defer openMu.Unlock()
			opened = append(opened, path)
		},
		Workspaces: []fakecrush.Workspace{
			{
				ID:   "ws-a",
				Path: dirA,
				Sessions: []fakecrush.Session{
					{ID: "sess-a", Title: "Alpha", MessageCount: 2, UpdatedAt: 1795400200},
				},
			},
			{
				ID:   "ws-b",
				Path: dirB,
				Sessions: []fakecrush.Session{
					{ID: "sess-b", Title: "Beta", MessageCount: 3, UpdatedAt: 1795400300},
				},
			},
		},
	}))
	t.Cleanup(srv.Close)

	listOnce := func(extraArgs ...string) []string {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		var stderr bytes.Buffer
		done := make(chan int, 1)
		args := append([]string{"acp-bridge", "--crush-url", srv.URL}, extraArgs...)
		go func() {
			done <- run(args, stdinR, stdoutW, &stderr)
			_ = stdoutW.Close()
		}()
		_, err := fmt.Fprintln(stdinW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		require.NoError(t, err)
		_, err = fmt.Fprintln(stdinW, `{"jsonrpc":"2.0","id":2,"method":"session/list","params":{}}`)
		require.NoError(t, err)

		var line string
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"id":2`) {
				line = sc.Text()
				break
			}
		}
		require.NoError(t, stdinW.Close())
		for sc.Scan() {
		}
		require.Equal(t, exitOK, <-done, "stderr: %s", stderr.String())

		var resp struct {
			Result struct {
				Sessions []struct {
					SessionID string `json:"sessionId"`
					Cwd       string `json:"cwd"`
				} `json:"sessions"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &resp))
		out := make([]string, len(resp.Result.Sessions))
		for i, s := range resp.Result.Sessions {
			out[i] = s.SessionID + "@" + s.Cwd
		}
		return out
	}

	assert.Equal(t, []string{"sess-b@" + dirB, "sess-a@" + dirA}, listOnce())
	assert.Equal(t, []string{"sess-a@" + dirA}, listOnce("--cwd", dirA))
	assert.Equal(t, []string{"sess-a@" + dirA}, listOnce("--cwd", filepath.Join(root, "b", "..", "a")))

	require.NoError(t, os.MkdirAll(dirA, 0o755))
	aliasA := filepath.Join(root, "alias-a")
	if err := os.Symlink(dirA, aliasA); err == nil {
		assert.Equal(t, []string{"sess-a@" + dirA}, listOnce("--cwd", aliasA))
	}

	openMu.Lock()
	defer openMu.Unlock()
	assert.Empty(t, opened, "session/list without cwd opens no workspace")
}

// crushURLsFrom returns the URL of each server the bridge started, from the
// log records that say so.
func crushURLsFrom(t *testing.T, logs *syncBuffer) []string {
	t.Helper()
	var urls []string
	for line := range strings.Lines(logs.String()) {
		if !strings.Contains(line, `"msg":"crush server started"`) {
			continue
		}
		var rec struct {
			URL string `json:"url"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		urls = append(urls, rec.URL)
	}
	require.NotEmpty(t, urls, "no crush server started record; stderr: %s", logs.String())
	return urls
}
