//go:build windows

package crushserver_test

import (
	"crypto/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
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
// server's recorded parent pid is not this process (the intermediate exited),
// breaking the parent-pid chain that `taskkill /T` walks.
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
	assert.False(t, processAliveWindows(ppid), "intermediate launcher pid %d must have exited", ppid)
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

func processAliveWindows(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const stillActive = 259
	return code == stillActive
}
