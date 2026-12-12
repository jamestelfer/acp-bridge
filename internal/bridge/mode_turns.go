package bridge

import (
	"context"
	"slices"
	"sync"
	"time"
)

// modeTurns has one mode change at a time per directory at Crush, in the order
// the editor sent them. Crush keeps one main agent per directory and does not
// say which of two overlapping changes it applied last, so a change holds its
// turn from before it is sent until its result is recorded: the mode recorded
// last is then the mode applied last. A read of the mode, and the restore after
// a reconnect, take a turn as well, so neither records an answer older than a
// change.
//
// The library runs each request on a goroutine of its own, so the handlers'
// order says nothing. The ACP tap reads every line in the order it arrives, so
// it gives a change its turn then (arrived), under the span ID the handler
// reads back (messageKey), as promptCancels does for prompts. A change whose
// turn is never used, because its request is invalid or is cancelled before its
// handler runs, is retired. A handler that does not take its turn within wait
// of its coming up loses it, so a line the library drops without an answer
// cannot hold the directory up for ever; such a handler, if it runs after all,
// joins the end of the line.
//
// Nothing that holds a turn takes a lock other than Agent.mu, and a turn is
// never waited for under a lock. mu is a leaf.
type modeTurns struct {
	wait time.Duration // timing.ModeTurnWait; set before the first turn
	// lapsed, when set, is told the directory of each turn that nobody took.
	lapsed func(cwd string)

	mu     sync.Mutex
	byDir  map[string][]*modeTurn // unfinished turns in order; the first is under way
	unused map[string]*modeTurn   // turns given on arrival whose handler has not taken them, by key
}

// modeTurn is one change's place in its directory's line.
type modeTurn struct {
	cwd string
	key string        // empty when the turn was not given on arrival
	up  chan struct{} // closed once every turn ahead of it has finished
}

// arrived gives the change known by key the next turn in cwd.
func (m *modeTurns) arrived(key, cwd string) {
	if key == "" {
		return // its handler cannot find the turn, so it joins the line itself
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unused == nil {
		m.unused = map[string]*modeTurn{}
	}
	m.unused[key] = m.joinLocked(key, cwd)
}

// take waits for the turn of the change known by key, or for the next turn in
// cwd when none was given on arrival. The caller calls finish once the change
// is recorded or has failed. When ctx ends first, take gives the turn up.
func (m *modeTurns) take(ctx context.Context, key, cwd string) (finish func(), err error) {
	m.mu.Lock()
	t := m.unused[key]
	if t == nil {
		t = m.joinLocked("", cwd)
	}
	delete(m.unused, key)
	m.mu.Unlock()

	select {
	case <-t.up:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		m.finish(t)
		return nil, err
	}
	return func() { m.finish(t) }, nil
}

// retire gives up the turn of the change known by key when its handler has not
// taken it, and reports whether it did.
func (m *modeTurns) retire(key string) bool {
	m.mu.Lock()
	t := m.unused[key]
	delete(m.unused, key)
	m.mu.Unlock()
	if t == nil {
		return false
	}
	m.finish(t)
	return true
}

func (m *modeTurns) joinLocked(key, cwd string) *modeTurn {
	if m.byDir == nil {
		m.byDir = map[string][]*modeTurn{}
	}
	t := &modeTurn{cwd: cwd, key: key, up: make(chan struct{})}
	if len(m.byDir[cwd]) == 0 {
		m.start(t)
	}
	m.byDir[cwd] = append(m.byDir[cwd], t)
	return t
}

// start lets t go ahead. One given on arrival is retired if its handler has not
// taken it within wait.
func (m *modeTurns) start(t *modeTurn) {
	close(t.up)
	if t.key != "" {
		time.AfterFunc(m.wait, func() {
			if m.retire(t.key) && m.lapsed != nil {
				m.lapsed(t.cwd)
			}
		})
	}
}

// finish takes t out of its line and starts the next turn when t was under way.
func (m *modeTurns) finish(t *modeTurn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := m.byDir[t.cwd]
	i := slices.Index(line, t)
	if i < 0 {
		return
	}
	line = slices.Delete(line, i, i+1)
	if len(line) == 0 {
		delete(m.byDir, t.cwd)
		return
	}
	m.byDir[t.cwd] = line
	if i == 0 {
		m.start(line[0])
	}
}
