//go:build linux

package crushserver

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A process that has exited but has no parent waiting for it stays in /proc
// with files nobody can list. It listens nowhere, so it must not make the
// system's answer unclear.
func TestParentPIDsLeavesOutExitedProcesses(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Wait() })
	stat := "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/stat"
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(stat)
		return err == nil && strings.Contains(string(b), ") Z ")
	}, 10*time.Second, 5*time.Millisecond, "the process has exited")

	parents, err := parentPIDs()

	require.NoError(t, err)
	assert.Contains(t, parents, os.Getpid())
	assert.NotContains(t, parents, cmd.Process.Pid)
}
