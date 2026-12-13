package bridge

import (
	"context"
	"maps"
	"slices"
)

// A session plays three roles, and each is looked up by its own accessor so
// that #149 can tell them apart: the editor can address it (prompts, cancels,
// the directory's values), it roots a tree of subagent sessions and a hold,
// and it receives the reports and updates for work in it. All three are the
// sessions in Agent.sessions today.

// visibleSession returns the session the editor can address, or nil.
func (a *Agent) visibleSession(id string) *session { return a.session(id) }

// rootSession returns the session that can root a subagent tree, or nil.
func (a *Agent) rootSession(id string) *session { return a.session(id) }

// reportableSession returns the session a report or update for id belongs to,
// or nil.
func (a *Agent) reportableSession(id string) *session { return a.session(id) }

// dropSession is the one teardown for a session. It closes the session, ends
// its open spans, withdraws its asks, and forgets the session and its
// descendants in Agent.sessions, the subagent tracker and tree, and the
// directory's translator. A hold rooted at the session is settled, not left
// waiting for work that nothing will report. It returns the session, or nil
// when the bridge does not track id.
//
// It all happens under the directory's trMu, so an event or a replay under way
// finishes with its session still tracked and its updates queued in order, and
// one that comes later finds no session to send for.
func (a *Agent) dropSession(id, reason string) *session {
	return a.closeSession(id, reason, nil)
}

// closeSession is dropSession with the error that the prompt in the session, and
// one that comes later, fails with. Without one, the prompt settles as it stands.
func (a *Agent) closeSession(id, reason string, failed error) *session {
	s := a.session(id)
	if s == nil {
		return nil
	}
	p, ok := a.forget(s, id, reason, failed)
	if !ok {
		return nil
	}
	if p != nil {
		p.poke() // after Forget settled the hold, or a waiting prompt sees the report still owed
	}
	return s
}

// forget is closeSession's work under the directory's trMu. It returns the
// prompt in the session, for the caller to wake, and whether the bridge still
// tracked s as id: another drop may have had the lock first, and the session may
// have been loaded again since.
func (a *Agent) forget(s *session, id, reason string, failed error) (p *prompt, ok bool) {
	w := a.dir(s.cwd)
	if w != nil {
		w.trMu.Lock()
		defer w.trMu.Unlock()
	}
	if a.session(id) != s {
		return nil, false
	}
	ids := a.tree.Subtree(id, a.owned)
	p = s.close(reason, failed)
	a.spans.abandonSession(s, reason)
	a.mu.Lock()
	for _, i := range ids {
		delete(a.sessions, i)
	}
	a.mu.Unlock()
	a.work.Forget(ids...)
	a.tree.Forget(ids...)
	if w != nil {
		w.tr.Forget(ids...)
	}
	return p, true
}

// dropAll drops every session the bridge tracks, for a shutdown, and returns
// them by ID.
func (a *Agent) dropAll(reason string) map[string]*session {
	a.mu.Lock()
	ids := slices.Collect(maps.Keys(a.sessions))
	a.mu.Unlock()
	out := map[string]*session{}
	for _, id := range ids {
		if s := a.dropSession(id, reason); s != nil {
			out[id] = s
		}
	}
	return out
}

// close ends the session for good: no prompt can begin, every ask, settled or
// not, is withdrawn and its handler's context ended (which also ends a Grant
// that hangs). It returns the prompt in the session, for the caller to wake, which
// failed, when set, ends.
func (s *session) close(cause string, failed error) *prompt {
	s.mu.Lock()
	s.phase, s.closed = phaseClosed, failed
	var cancels []context.CancelFunc
	for run, k := range s.asks {
		delete(s.asks, run)
		k.withdrawn, k.cause = true, cause
		if k.cancel != nil {
			cancels = append(cancels, k.cancel)
		}
	}
	clear(s.failedGrants)
	p := s.prompt
	if p != nil && failed != nil {
		sendEnd(p, turnEnd{err: failed})
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return p
}
