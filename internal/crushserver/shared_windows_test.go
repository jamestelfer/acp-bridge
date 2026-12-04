//go:build windows

package crushserver_test

import (
	"crypto/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
)

// sharedTarget returns options for a shared server on a fresh named pipe.
// Crush's default pipe is per user, not per test, so the tests name their
// own.
func sharedTarget(t *testing.T) (crushserver.SharedOptions, string) {
	t.Helper()
	opts := sharedOptions(t)
	opts.Socket = `\\.\pipe\crush-acp-test-` + rand.Text()
	return opts, opts.Socket
}

func listenAt(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := winio.ListenPipe(addr, &winio.PipeConfig{MessageMode: true})
	require.NoError(t, err)
	return ln
}

func TestDefaultSocketIsCrushsPipeForTheCurrentUser(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)

	require.Equal(t, crushserver.DefaultPipe(user.User.Sid.String()), crushserver.DefaultSocket())
}

// TestEnsureSharedServerSurvivesTreeKill verifies that on Windows the shared
// server's recorded parent pid is not the bridge process (the intermediate
// exited) and that `taskkill /T /F` on a disposable parent does not kill the
// server.
func TestEnsureSharedServerSurvivesTreeKill(t *testing.T) {
	opts, addr := sharedTarget(t)
	stopShared(t, addr)

	require.NoError(t, crushserver.EnsureShared(t.Context(), opts))

	pidText := fakeCall(t, addr, http.MethodGet, "/_fake/pid")
	serverPID, err := strconv.Atoi(strings.TrimSpace(pidText))
	require.NoError(t, err)
	require.Positive(t, serverPID)

	ppid, ok := parentPIDWindows(t, uint32(serverPID))
	require.True(t, ok, "shared server pid %d must appear in process snapshot", serverPID)
	assert.NotEqual(t, uint32(os.Getpid()), ppid, "shared server must not have the bridge as its parent")

	// Verify taskkill /T /F against an unrelated disposable child does not
	// disturb the server, and the server still answers /v1/health.
	sleeper := exec.CommandContext(t.Context(), "cmd", "/c", "ping -n 30 127.0.0.1 >nul")
	require.NoError(t, sleeper.Start())
	t.Cleanup(func() {
		_ = sleeper.Process.Kill()
		_ = sleeper.Wait()
	})
	killOut, killErr := exec.CommandContext(t.Context(), "taskkill", "/PID", strconv.Itoa(sleeper.Process.Pid), "/T", "/F").CombinedOutput()
	require.NoError(t, killErr, "taskkill output: %s", string(killOut))
	_ = sleeper.Wait()

	time.Sleep(100 * time.Millisecond)
	require.Equal(t, pidText, fakeCall(t, addr, http.MethodGet, "/_fake/pid"))
	fakeCall(t, addr, http.MethodGet, "/v1/health")
}

func parentPIDWindows(t *testing.T, pid uint32) (uint32, bool) {
	t.Helper()
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	require.NoError(t, err)
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	require.NoError(t, windows.Process32First(snap, &entry))
	for {
		if entry.ProcessID == pid {
			return entry.ParentProcessID, true
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			return 0, false
		}
	}
}
