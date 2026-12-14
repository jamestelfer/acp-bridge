//go:build !windows

package main

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

func TestClosedStdoutTriggersCleanShutdownNotSIGPIPE(t *testing.T) {
	for _, key := range []string{"CRUSH_ACP_SHARED", "CRUSH_ACP_CRUSH_SOCKET", "CRUSH_ACP_LISTEN", "CRUSH_ACP_MANAGED", "CRUSH_ACP_URL"} {
		unsetEnv(t, key)
	}
	diagDir := t.TempDir()
	cacheDir := t.TempDir()

	stdinR, stdinW, err := os.Pipe()
	require.NoError(t, err)
	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})

	var stderr syncBuffer
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		"--managed", "--crush-bin", os.Args[0], "--log-dir", diagDir, "--log-level", "debug")
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = &stderr
	cmd.Env = append(os.Environ(),
		envRunBridgeSubprocess+"=1",
		fakecrush.EnvMode+"=serve",
		"CRUSH_CACHE_DIR="+cacheDir,
	)

	require.NoError(t, cmd.Start())
	_ = stdinR.Close()
	_ = stdoutW.Close()

	_, err = io.WriteString(stdinW,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`+"\n"+
			`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/editor/project","mcpServers":[]}}`+"\n")
	require.NoError(t, err)

	reply := make(chan string, 1)
	scanErr := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdoutR)
		for sc.Scan() {
			if id, ok := newSessionReply(sc.Text()); ok {
				reply <- id
				return
			}
		}
		scanErr <- sc.Err()
	}()

	var sid string
	select {
	case sid = <-reply:
	case err := <-scanErr:
		require.FailNow(t, "stdout closed before session/new reply", "err: %v\nstderr: %s", err, stderr.String())
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no session/new reply from bridge", "stderr: %s", stderr.String())
	}
	assert.Equal(t, "sess-1", sid)

	serverURL := loggedServerURL(t, diagDir)
	require.True(t, healthyAt(serverURL), "the managed server is running before stdout closes")
	running, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	require.Len(t, running, 1, "the managed server holds a cache directory while running")

	// Close the read end of stdout first, then send a request and close stdin.
	// Handling id 3 forces a write to fd 1 (os.Stdout) against the closed pipe
	// during shutdown, which would kill the bridge with SIGPIPE if not ignored.
	require.NoError(t, stdoutR.Close())
	_, err = io.WriteString(stdinW, `{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"protocolVersion":1}}`+"\n")
	require.NoError(t, err)
	require.NoError(t, stdinW.Close())

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	select {
	case err = <-waitErr:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		require.FailNow(t, "bridge did not exit after closed stdout and stdin", "stderr: %s", stderr.String())
	}
	require.NoError(t, err, "bridge must exit 0 instead of dying from SIGPIPE; stderr: %s", stderr.String())

	recs := diagRecords(t, diagDir)
	assert.NotNil(t, findRecord(recs, "empty session deleted"), "shutdown clean-up deleted the unprompted session")
	assert.True(t, slices.ContainsFunc(recs, func(r map[string]any) bool {
		return r["msg"] == "crush server output" && strings.Contains(asString(r["line"]), "fake crush: deleted session sess-1")
	}), "Crush received the delete before the managed server stopped")
	assert.True(t, slices.ContainsFunc(recs, func(r map[string]any) bool {
		if r["msg"] != "wire" || r["protocol"] != "acp" || r["direction"] != "out" {
			return false
		}
		payload, ok := r["payload"].(map[string]any)
		return ok && payload["id"] == float64(3)
	}), "the bridge attempted the outbound write that hits EPIPE on closed stdout")
	assert.False(t, healthyAt(serverURL), "the managed server stopped on exit")
	left, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	assert.Empty(t, left, "the managed server's cache directory was removed")
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
