package crushserver

import (
	"context"
	"log/slog"
)

// DefaultPipe exposes defaultPipe to the external tests, so Crush's Windows
// rule is pinned on every platform.
var DefaultPipe = defaultPipe

// ProcessExited is closed once the current child's process has exited, before
// its cache directory is tidied up.
func (s *Server) ProcessExited() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.exited
}

// Exited is closed once the current child has exited and been tidied up.
func (s *Server) Exited() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.done
}

// StartWithTidy is Start with the removal of a dead child's cache directory
// replaced by tidy.
func StartWithTidy(ctx context.Context, opts Options, tidy func(context.Context, *slog.Logger, string)) (*Server, error) {
	return start(ctx, opts, hooks{pick: freeAddr, tidy: tidy, listening: listening})
}

// StartWithPick is Start with pick choosing the port when opts names none.
func StartWithPick(ctx context.Context, opts Options, pick func() (string, error)) (*Server, error) {
	return StartWithPickAndAsk(ctx, opts, pick, listening)
}

// StartWithPickAndAsk is StartWithPick with ask saying whether a process is
// listening on an address.
func StartWithPickAndAsk(
	ctx context.Context, opts Options,
	pick func() (string, error), ask func(ctx context.Context, pid int, addr string) (bool, error),
) (*Server, error) {
	return start(ctx, opts, hooks{pick: pick, tidy: removeServerCache, listening: ask})
}

// MaxUnsure exposes maxUnsure.
const MaxUnsure = maxUnsure

// FreeAddr exposes freeAddr.
var FreeAddr = freeAddr

// Listening exposes listening.
var Listening = listening

// PID is the current child's process ID.
func (s *Server) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.pid
}
