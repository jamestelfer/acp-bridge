//go:build linux

package crushserver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// parentPIDs returns the parent of every process that has not exited.
func parentPIDs() (map[int]int, error) {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	parents := make(map[int]int, len(procs))
	for _, proc := range procs {
		pid, err := strconv.Atoi(proc.Name())
		if err != nil {
			continue // not a process
		}
		stat, err := os.ReadFile(filepath.Join("/proc", proc.Name(), "stat"))
		if err != nil {
			continue // it has exited
		}
		// "pid (name) state ppid …", where the name may hold anything.
		rest := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		if len(rest) < 2 || rest[0][0] == 'Z' || rest[0][0] == 'X' {
			continue // it has exited, though its parent has yet to wait for it
		}
		if parent, err := strconv.Atoi(string(rest[1])); err == nil {
			parents[pid] = parent
		}
	}
	return parents, nil
}

// anyListening reports whether one of pids is listening on port.
func anyListening(_ context.Context, pids []int, port int) (bool, error) {
	sockets := map[string]bool{}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		if err := addListeners(sockets, table, port); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	if len(sockets) == 0 {
		return false, fmt.Errorf("no listener on port %d in /proc/net", port) // it is in another network namespace
	}
	var unreadable error
	for _, pid := range pids {
		dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) { // a process that has exited listens nowhere
				unreadable = err
			}
			continue
		}
		for _, fd := range fds {
			if link, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && sockets[link] {
				return true, nil
			}
		}
	}
	return false, unreadable
}

// addListeners adds to sockets the sockets in table, a /proc/net/tcp file,
// that listen on port, each named as a link in /proc/<pid>/fd names it.
func addListeners(sockets map[string]bool, table string, port int) error {
	const stateListen = "0A"
	f, err := os.Open(table) //nolint:gosec // a constant path in /proc
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	suffix := fmt.Sprintf(":%04X", port)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// sl local_address rem_address st queues timer retrnsmt uid timeout inode …
		if row := strings.Fields(sc.Text()); len(row) > 9 && row[3] == stateListen && strings.HasSuffix(row[1], suffix) {
			sockets["socket:["+row[9]+"]"] = true
		}
	}
	return sc.Err()
}
