package bridge

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// turnLines has the requests of a line handled one at a time, in the order the
// editor sent them. The bridge keeps two sets of lines:
//
//   - Agent.modeTurns, a line for each directory. Crush keeps one main agent per
//     directory and does not say which of two overlapping mode changes it applied
//     last, so a change holds its turn from before it is sent until its result is
//     recorded: the mode recorded last is then the mode applied last. A read of
//     the mode, and the restore after a reconnect, take a turn as well, so neither
//     records an answer older than a change.
//   - Agent.steerTurns, a line for each session. A steer holds its turn until
//     Crush has answered it, so a session's steers reach Crush in order. Crush
//     answers before it queues one, so it can still queue two out of order.
//
// The library runs each request on a goroutine of its own, so the handlers'
// order says nothing. The ACP tap reads every line in the order it arrives, so
// it gives a request its turn then (arrived), under the span ID the handler
// reads back (messageKey), as promptCancels does for prompts. A request whose
// turn is never used, because it is invalid or is cancelled before its handler
// runs, is retired. A handler that does not take its turn within wait of its
// coming up loses it, so a message the library drops without an answer cannot
// hold the line up for ever; such a handler, if it runs after all, joins the end
// of the line, or is refused when refuseLate is set.
//
// Nothing that holds a turn waits for another turn, and a turn is never waited
// for under a lock. mu is a leaf.
type turnLines struct {
	wait time.Duration // timing.ModeTurnWait; set before the first turn
	// refuseLate has take fail with errTurnLapsed for a request that lost its turn.
	refuseLate bool
	// lapsed, when set, is told the line of each turn that nobody took.
	lapsed func(line string)

	mu     sync.Mutex
	byLine map[string][]*lineTurn // unfinished turns in order; the first is under way
	unused map[string]*lineTurn   // turns given on arrival whose handler has not taken them, by key
}

// errTurnLapsed: the request lost the turn it was given on arrival.
var errTurnLapsed = errors.New("the request was not started in time")

// lineTurn is one request's place in its line.
type lineTurn struct {
	line string
	key  string        // empty when the turn was not given on arrival
	up   chan struct{} // closed once every turn ahead of it has finished
}

// arrived gives the request known by key the next turn in line.
func (m *turnLines) arrived(key, line string) {
	if key == "" {
		return // its handler cannot find the turn, so it joins the line itself
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unused == nil {
		m.unused = map[string]*lineTurn{}
	}
	m.unused[key] = m.joinLocked(key, line)
}

// take waits for the turn of the request known by key, or for the next turn in
// line when none was given on arrival. The caller calls finish once the request
// is done. When ctx ends first, take gives the turn up.
func (m *turnLines) take(ctx context.Context, key, line string) (finish func(), err error) {
	m.mu.Lock()
	t := m.unused[key]
	if t == nil {
		if key != "" && m.refuseLate {
			m.mu.Unlock()
			return nil, errTurnLapsed
		}
		t = m.joinLocked("", line)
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

// retire gives up the turn of the request known by key when its handler has not
// taken it, and reports whether it did.
func (m *turnLines) retire(key string) bool {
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

func (m *turnLines) joinLocked(key, line string) *lineTurn {
	if m.byLine == nil {
		m.byLine = map[string][]*lineTurn{}
	}
	t := &lineTurn{line: line, key: key, up: make(chan struct{})}
	if len(m.byLine[line]) == 0 {
		m.start(t)
	}
	m.byLine[line] = append(m.byLine[line], t)
	return t
}

// start lets t go ahead. One given on arrival is retired if its handler has not
// taken it within wait.
func (m *turnLines) start(t *lineTurn) {
	close(t.up)
	if t.key != "" {
		time.AfterFunc(m.wait, func() {
			if m.retire(t.key) && m.lapsed != nil {
				m.lapsed(t.line)
			}
		})
	}
}

// finish takes t out of its line and starts the next turn when t was under way.
func (m *turnLines) finish(t *lineTurn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	turns := m.byLine[t.line]
	i := slices.Index(turns, t)
	if i < 0 {
		return
	}
	turns = slices.Delete(turns, i, i+1)
	if len(turns) == 0 {
		delete(m.byLine, t.line)
		return
	}
	m.byLine[t.line] = turns
	if i == 0 {
		m.start(turns[0])
	}
}
