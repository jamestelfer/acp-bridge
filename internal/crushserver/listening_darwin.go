//go:build darwin

package crushserver

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// parentPIDs returns the parent of every process.
func parentPIDs() (map[int]int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	parents := make(map[int]int, len(procs))
	for i := range procs {
		parents[int(procs[i].Proc.P_pid)] = int(procs[i].Eproc.Ppid)
	}
	return parents, nil
}

// anyListening reports whether one of pids is listening on port. It asks lsof,
// which macOS ships, because the system calls behind it need cgo.
func anyListening(ctx context.Context, pids []int, port int) (bool, error) {
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-t", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN").Output() //nolint:gosec // port is a number
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 || len(exit.Stderr) > 0 {
			return false, fmt.Errorf("lsof: %w", err)
		}
		// lsof exits with 1 when it finds nothing: the listener is another user's.
	}
	for line := range strings.FieldsSeq(string(out)) {
		pid, err := strconv.Atoi(line)
		if err != nil {
			return false, fmt.Errorf("lsof: %w", err)
		}
		if slices.Contains(pids, pid) {
			return true, nil
		}
	}
	return false, nil
}
