package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// The --shared tests run on every platform: against Crush's default Unix
// socket in a fresh directory, or Crush's default named pipe on Windows. The
// helpers sharedEnv, defaultAddress and explicitAddress are per platform.

// stopShared stops a detached fake server at addr when the test ends, since
// it outlives the test otherwise.
func stopShared(t *testing.T, addr string) {
	t.Helper()
	t.Cleanup(func() { assert.NoError(t, fakecrush.Stop(addr)) })
}

// openSession runs the bridge with args, creates one session, disconnects,
// and returns the session ID and exit code.
func openSession(t *testing.T, args ...string) (string, int, string) {
	t.Helper()
	sid, code, _, stderr := runSession(t, "/editor/project", args...)
	return sid, code, stderr
}

func TestSharedModeStartsCrushsServerAndLeavesItForOtherClients(t *testing.T) {
	sharedEnv(t)
	addr := defaultAddress(t)
	stopShared(t, addr)

	sid, code, stderr := openSession(t, "--shared", "--crush-bin", os.Args[0])
	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	require.Equal(t, "sess-1", sid)

	pid, err := fakecrush.Call(t.Context(), addr, http.MethodGet, "/_fake/pid")
	require.NoError(t, err, "the server outlives the bridge that started it")

	sid, code, stderr = openSession(t, "--shared", "--crush-bin", filepath.Join(t.TempDir(), "no-crush"))
	require.Equal(t, exitOK, code, "a second bridge joins without starting anything; stderr: %s", stderr)
	require.Equal(t, "sess-1", sid)
	again, err := fakecrush.Call(t.Context(), addr, http.MethodGet, "/_fake/pid")
	require.NoError(t, err)
	require.Equal(t, pid, again, "both bridges used one server")
}

func TestSharedModeHonoursAnExplicitSocket(t *testing.T) {
	sharedEnv(t)
	addr := explicitAddress(t)
	stopShared(t, addr)

	_, code, stderr := openSession(t, "--shared", "--crush-bin", os.Args[0], "--crush-socket", addr)

	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	_, err := fakecrush.Call(t.Context(), addr, http.MethodGet, "/_fake/pid")
	require.NoError(t, err)
}

func TestSharedModeConflictsWithOtherServerChoices(t *testing.T) {
	sharedEnv(t)
	for _, args := range [][]string{
		{"--shared", "--managed"},
		{"--shared", "--crush-url", "http://127.0.0.1:1"},
	} {
		_, code, stderr := openSession(t, args...)
		require.Equal(t, exitUsage, code, "%v: stderr: %s", args, stderr)
	}
}

func TestSpawnDetachedIsHiddenFromHelp(t *testing.T) {
	for _, args := range [][]string{
		{"acp-bridge", "--help"},
		{"acp-bridge", "help"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(args, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, exitOK, code, "%v stderr: %s", args, stderr.String())
		assert.NotContains(t, stdout.String(), "spawn-detached")
	}
}

func TestSharedModeColdStartIgnoresOverriddenInvalidBridgeEnv(t *testing.T) {
	sharedEnv(t)
	addr := explicitAddress(t)
	stopShared(t, addr)
	// The bridge overrides the invalid env var via flag, while the re-exec'd
	// spawn-detached helper inherits the environment without the override.
	t.Setenv("CRUSH_ACP_SUBAGENT_HOLD_LIMIT", "not-a-duration")

	sid, code, stderr := openSession(t,
		"--shared",
		"--crush-bin", os.Args[0],
		"--crush-socket", addr,
		"--subagent-hold-limit", "5s",
	)
	require.Equal(t, exitOK, code, "stderr: %s", stderr)
	assert.Equal(t, "sess-1", sid)
}

func TestSpawnDetachedUsageErrorsExitWithUsageCode(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "srv.log")
	cases := []struct {
		name string
		args []string
	}{
		{name: "no flags or binary", args: []string{"acp-bridge", "spawn-detached"}},
		{name: "missing dir", args: []string{"acp-bridge", "spawn-detached", "--log-file", logFile, "--", os.Args[0]}},
		{name: "missing log-file", args: []string{"acp-bridge", "spawn-detached", "--dir", dir, "--", os.Args[0]}},
		{name: "empty dir", args: []string{"acp-bridge", "spawn-detached", "--log-file", logFile, "--dir", "", "--", os.Args[0]}},
		{name: "empty log-file", args: []string{"acp-bridge", "spawn-detached", "--log-file", "", "--dir", dir, "--", os.Args[0]}},
		{name: "missing binary", args: []string{"acp-bridge", "spawn-detached", "--log-file", logFile, "--dir", dir}},
		{name: "empty binary", args: []string{"acp-bridge", "spawn-detached", "--log-file", logFile, "--dir", dir, "--", ""}},
		{name: "unknown flag", args: []string{"acp-bridge", "spawn-detached", "--no-such-flag"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader(""), &stdout, &stderr)
			assert.Equal(t, exitUsage, code, "stderr: %s", stderr.String())
			assert.Empty(t, stdout.String())
			assert.NotEmpty(t, stderr.String())
		})
	}
}

func TestSpawnDetachedStartsProcessAndPrintsPID(t *testing.T) {
	sharedEnv(t)
	addr := explicitAddress(t)
	stopShared(t, addr)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "srv.log")

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		"spawn-detached",
		"--log-file", logFile,
		"--dir", dir,
		"--", os.Args[0], "server", "--host", crushserver.SharedURL(addr),
	)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())
	assert.Empty(t, stderr.String())
	printedPID, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
	require.NoError(t, err, "stdout: %q", stdout.String())
	require.Positive(t, printedPID)

	var reportedPID string
	require.Eventually(t, func() bool {
		body, callErr := fakecrush.Call(t.Context(), addr, http.MethodGet, "/_fake/pid")
		if callErr != nil {
			return false
		}
		reportedPID = strings.TrimSpace(body)
		return true
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, strconv.Itoa(printedPID), reportedPID)
}
func TestSpawnDetachedReportsStartFailureAsRuntimeError(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "srv.log")
	var stdout, stderr bytes.Buffer

	code := run([]string{
		"acp-bridge", "spawn-detached",
		"--log-file", logFile,
		"--dir", dir,
		"--", filepath.Join(dir, "no-such-binary"),
	}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, exitFailure, code)
	assert.Empty(t, stdout.String())
	assert.NotEmpty(t, stderr.String())
}
