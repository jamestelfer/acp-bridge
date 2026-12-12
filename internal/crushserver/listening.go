package crushserver

import (
	"context"
	"fmt"
	"net"
	"slices"
)

// listening reports whether the process pid, or one it started, is listening
// on the TCP port of addr. A wrapper script runs the server as a child of its
// own. It fails when the system does not say.
func listening(ctx context.Context, pid int, addr string) (bool, error) {
	_, service, err := net.SplitHostPort(addr)
	if err != nil {
		return false, err
	}
	port, err := net.DefaultResolver.LookupPort(ctx, "tcp", service)
	if err != nil {
		return false, err
	}
	parents, err := parentPIDs()
	if err != nil {
		return false, fmt.Errorf("list processes: %w", err)
	}
	return anyListening(ctx, family(pid, parents), port)
}

// family returns pid and its descendants, given each process's parent.
func family(pid int, parents map[int]int) []int {
	children := make(map[int][]int, len(parents))
	for p, parent := range parents {
		children[parent] = append(children[parent], p)
	}
	pids := []int{pid}
	for i := 0; i < len(pids); i++ { // pids grows as the walk finds more
		for _, p := range children[pids[i]] {
			if !slices.Contains(pids, p) { // a reused parent ID can make a loop
				pids = append(pids, p)
			}
		}
	}
	return pids
}
