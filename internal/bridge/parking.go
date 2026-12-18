package bridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// parkedEvent is an event held back while the bridge reads where its session
// belongs.
type parkedEvent struct {
	ev   crushevent.Event
	keys crushevent.Keys
}

// parking holds the events of the Crush sessions whose parents a lookup is
// reading. An event of such a session waits behind the ones before it, so each
// session's events keep their order; other sessions' events carry on without
// them, so a slow lookup does not hold up the directory.
type parking struct {
	mu sync.Mutex
	// queues has an entry for each session with a lookup or a drain in flight.
	queues map[string][]parkedEvent
	// failed is when a lookup for the session last failed in a way that may
	// pass, so the session is not asked about again at once.
	failed map[string]time.Time
	// active counts sessions with a parent lookup or parked-event drain in
	// flight. It is atomic so callers holding trMu can read it without
	// acquiring park.mu.
	active atomic.Int64
}

// park reports whether ev waits for a parent lookup rather than being handled
// now. The first event of a child session the tree does not know starts the
// lookup; later events of the session queue behind it. Starting a new lookup
// serialises through w.trMu so it cannot slip past an idle-answer commit.
func (a *Agent) park(cwd string, w *workspace, ev *crushevent.Event, keys crushevent.Keys) bool {
	id := keys.SessionID
	if id == "" {
		return false
	}
	pe := parkedEvent{ev: *ev, keys: keys}
	w.park.mu.Lock()
	if q, ok := w.park.queues[id]; ok {
		w.park.queues[id] = append(q, pe)
		w.park.mu.Unlock()
		return true
	}
	if !a.needsParents(keys) {
		w.park.mu.Unlock()
		return false
	}
	if at, ok := w.park.failed[id]; ok && time.Since(at) < a.timing.LearnTreeWait {
		w.park.mu.Unlock()
		return false
	}
	w.park.mu.Unlock()

	// Slow path: admit a new lookup under w.trMu -> w.park.mu so activeLookups
	// and WorkRev advance atomically with respect to idle-answer commits.
	w.trMu.Lock()
	w.park.mu.Lock()
	if q, ok := w.park.queues[id]; ok {
		w.park.queues[id] = append(q, pe)
		w.park.mu.Unlock()
		w.trMu.Unlock()
		return true
	}
	if !a.needsParents(keys) {
		w.park.mu.Unlock()
		w.trMu.Unlock()
		return false
	}
	if at, ok := w.park.failed[id]; ok && time.Since(at) < a.timing.LearnTreeWait {
		w.park.mu.Unlock()
		w.trMu.Unlock()
		return false
	}
	if w.park.queues == nil {
		w.park.queues = map[string][]parkedEvent{}
	}
	w.park.queues[id] = []parkedEvent{pe}
	w.park.active.Add(1)
	w.park.mu.Unlock()
	a.pokeParkedHoldsLocked(cwd)
	w.trMu.Unlock()
	go a.lookupThenDrain(cwd, w, id)
	return true
}

// needsParents reports whether the event is from a child session whose place
// in the tree the bridge has to read from Crush: a session event names its
// parent itself, and the events of a session already known need nothing.
func (a *Agent) needsParents(k crushevent.Keys) bool {
	return k.Type != "session" && subagent.IsChild(k.SessionID) && !a.tree.Known(k.SessionID) && !a.owned(k.SessionID)
}

// lookupThenDrain reads the parents of session id, then handles its parked
// events in order, until none is left. Events that arrive during the drain
// join the queue, so the drain is the only one handling the session's events.
func (a *Agent) lookupThenDrain(cwd string, w *workspace, id string) {
	retired := false
	defer func() {
		if !retired {
			w.park.mu.Lock()
			delete(w.park.queues, id)
			w.park.active.Add(-1)
			w.park.mu.Unlock()
			a.pokeParkedHolds(cwd)
		}
	}()
	ctx, cancel := context.WithTimeout(a.spans.streamCtx(w), a.timing.LearnTreeWait)
	failed := !a.learnParents(ctx, a.backend(cwd), id)
	cancel()
	w.park.mu.Lock()
	if failed {
		if w.park.failed == nil {
			w.park.failed = map[string]time.Time{}
		}
		w.park.failed[id] = time.Now()
	} else {
		delete(w.park.failed, id)
	}
	w.park.mu.Unlock()
	for {
		w.park.mu.Lock()
		q := w.park.queues[id]
		if len(q) == 0 {
			delete(w.park.queues, id)
			w.park.active.Add(-1)
			retired = true
			w.park.mu.Unlock()
			a.pokeParkedHolds(cwd) // held prompts waited for these events
			return
		}
		w.park.queues[id] = nil
		w.park.mu.Unlock()
		for i := range q {
			a.dispatch(w, &q[i].ev, q[i].keys, nil)
		}
	}
}

// notFound reports whether Crush says the session does not exist, which
// retrying will not change.
func notFound(err error) bool { return errors.Is(err, crush.ErrNotFound) }

// activeLookups reports how many sessions in the directory have a parent lookup
// or parked-event drain in flight. It is lock-free so callers holding trMu can
// read it without acquiring park.mu.
func (p *parking) activeLookups() int {
	return int(p.active.Load())
}

// activeLookups reports how many sessions in cwd have a parent lookup or
// parked-event drain in flight.
func (a *Agent) activeLookups(cwd string) int {
	w := a.dir(cwd)
	if w == nil {
		return 0
	}
	return w.park.activeLookups()
}

// hasParked reports whether any session of the directory has events waiting
// for a parent lookup. A held prompt is not finished while it does: the events
// may belong to its work, and a lookup ends within LearnTreeWait. It is
// directory-wide, so a lookup for any session extends every held prompt in the
// directory: wider than needed, but safe and bounded.
func (a *Agent) hasParked(cwd string) bool {
	return a.activeLookups(cwd) > 0
}

// pokeParkedHolds wakes the prompts held in the directory to look at their
// work again, once a queue of parked events is empty. The work snapshot is
// refreshed inside stepTurn under w.trMu so concurrent drains cannot apply an
// older snapshot after a newer one.
func (a *Agent) pokeParkedHolds(cwd string) {
	a.pokeParkedHoldsWithOpts(cwd, false)
}

func (a *Agent) pokeParkedHoldsLocked(cwd string) {
	a.pokeParkedHoldsWithOpts(cwd, true)
}

func (a *Agent) pokeParkedHoldsWithOpts(cwd string, holdingTrMu bool) {
	for id, s := range a.sessionsIn(cwd) {
		if s.currentPrompt() == nil {
			continue
		}
		a.stepTurn(a.serveCtx, s, id, turn.EventWorkChanged{Relevant: true}, stepOpts{
			holdingTrMu: holdingTrMu,
			refreshWork: true,
		})
	}
}
