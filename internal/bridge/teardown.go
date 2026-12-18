package bridge

import (
	"context"
	"maps"
	"slices"

	"github.com/jamestelfer/acp-bridge/internal/turn"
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
	if !a.forget(s, id, reason, failed) {
		return nil
	}
	return s
}

// forget is closeSession's work under the directory's trMu. It reports whether
// the bridge still tracked s as id: another drop may have had the lock first,
// and the session may have been loaded again since.
func (a *Agent) forget(s *session, id, reason string, failed error) bool {
	w := a.dir(s.cwd)
	if w != nil {
		w.trMu.Lock()
		defer w.trMu.Unlock()
	}
	if a.session(id) != s {
		return false
	}
	ids := a.tree.Subtree(id, a.owned)
	a.closeSessionState(s, id, reason, failed)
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
	return true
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

// closeSessionState ends the session for good: no prompt can begin, every ask
// is withdrawn and its handler's context ended, and any active prompt is
// committed and woken via EventSessionClosed. The caller holds w.trMu.
func (a *Agent) closeSessionState(s *session, id, cause string, failed error) {
	s.mu.Lock()
	s.closed = failed
	var cancels []context.CancelFunc
	for run, k := range s.asks {
		delete(s.asks, run)
		k.withdrawn, k.cause = true, cause
		if k.cancel != nil {
			cancels = append(cancels, k.cancel)
		}
	}
	clear(s.failedGrants)
	s.mu.Unlock()

	a.stepTurn(a.serveCtx, s, id, turn.EventSessionClosed{Err: failed}, stepOpts{holdingTrMu: true})

	for _, cancel := range cancels {
		cancel()
	}
}
