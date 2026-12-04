//go:build !windows

package crushserver_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
)

// sharedTarget points Crush's default socket at a fresh, short directory and
// returns options for it, so the default address, started without --host,
// is what the shared tests exercise.
func sharedTarget(t *testing.T) (crushserver.SharedOptions, string) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", shortDir(t))
	return sharedOptions(t), crushserver.DefaultSocket()
}

func listenAt(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("unix", addr) //nolint:noctx // test listener
	require.NoError(t, err)
	return ln
}

func TestDefaultSocketFollowsCrushsRule(t *testing.T) {
	uid := strconv.Itoa(os.Getuid())

	t.Setenv("XDG_RUNTIME_DIR", "/run/user/test")
	require.Equal(t, "/run/user/test/crush-"+uid+".sock", crushserver.DefaultSocket())

	t.Setenv("XDG_RUNTIME_DIR", "")
	require.Equal(t, filepath.Join(os.TempDir(), "crush-"+uid+".sock"), crushserver.DefaultSocket())

	long := "/" + strings.Repeat("d", 100)
	t.Setenv("XDG_RUNTIME_DIR", long)
	require.Equal(t, "/tmp/crush-"+uid+".sock", crushserver.DefaultSocket(),
		"past 104 bytes the socket moves to /tmp so it stays bindable")
}

func TestEnsureSharedHonoursAnExplicitSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", shortDir(t))
	sock := filepath.Join(shortDir(t), "other.sock")
	stopShared(t, sock)
	opts := sharedOptions(t)
	opts.Socket = sock

	require.NoError(t, crushserver.EnsureShared(t.Context(), opts))

	require.NotEmpty(t, fakeCall(t, sock, http.MethodGet, "/_fake/pid"))
	_, err := os.Stat(crushserver.DefaultSocket())
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestEnsureSharedServerSurvivesTreeKill verifies that walking and SIGTERMing
// every descendant of the calling process (as Paseo's tree-kill does on Unix)
// does not reach the shared server started by EnsureShared.
func TestEnsureSharedServerSurvivesTreeKill(t *testing.T) {
	opts, addr := sharedTarget(t)
	stopShared(t, addr)

	require.NoError(t, crushserver.EnsureShared(t.Context(), opts))

	pidText := fakeCall(t, addr, http.MethodGet, "/_fake/pid")
	serverPID, err := strconv.Atoi(strings.TrimSpace(pidText))
	require.NoError(t, err)
	require.Positive(t, serverPID)

	descendants := descendantPIDs(t, os.Getpid())
	assert.NotContains(t, descendants, serverPID, "shared server must not be a descendant of the bridge")

	// Exercise the actual tree-kill action against any descendants we have,
	// then verify the server still answers /v1/health.
	for _, pid := range descendants {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, pidText, fakeCall(t, addr, http.MethodGet, "/_fake/pid"))
	fakeCall(t, addr, http.MethodGet, "/v1/health")
}

// descendantPIDs walks the process table by parent pid (as npm tree-kill does
// on Unix) and returns every descendant of rootPID.
func descendantPIDs(t *testing.T, rootPID int) []int {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "ps", "-eo", "pid=,ppid=").Output()
	require.NoError(t, err)

	children := make(map[int][]int)
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}

	var result []int
	queue := append([]int(nil), children[rootPID]...)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		result = append(result, pid)
		queue = append(queue, children[pid]...)
	}
	return result
}

// shortDir returns a fresh directory whose paths fit in a Unix socket address.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cab")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
