package bridge

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// sessionRegistry owns the tracked sessions map, in-flight session deletions,
// server-only listed sessions, shutdown/creation gating, and session/list
// pagination state. Its maps and closing flag are guarded by Agent.mu so they
// stay atomic with workspace.deleted and workspace.listed.
type sessionRegistry struct {
	a            *Agent
	lister       WorkspaceLister
	listPageSize int

	sessions     map[string]*session
	deleting     map[string]*deletion         // the session/delete calls under way, by session
	serverListed map[string]map[string]string // session ID -> cwd -> store key, for server-only listed sessions
	// closing is set when Serve begins to shut down. From then on
	// no prompt starts and no session is created, so none is deleted after
	// the editor used it or escapes clean-up. creating counts the NewSession
	// calls already past that check.
	closing  bool
	creating sync.WaitGroup
}

func (r *sessionRegistry) init(a *Agent) {
	r.a = a
	r.listPageSize = defaultListPageSize
	r.sessions = map[string]*session{}
	r.deleting = map[string]*deletion{}
	r.serverListed = map[string]map[string]string{}
}

func (r *sessionRegistry) markClosing() {
	r.a.mu.Lock()
	r.closing = true
	r.a.mu.Unlock()
}

func (r *sessionRegistry) isClosing() bool {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	return r.closing
}

func (r *sessionRegistry) beginCreate() bool {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if r.closing {
		return false
	}
	r.creating.Add(1)
	return true
}

func (r *sessionRegistry) endCreate() {
	r.creating.Done()
}

// attach reports the session to Crush as the one this client views, and
// starts tracking it. It returns the directory's mode, read from Crush,
// for the response. created says that this bridge made the session; it is recorded
// before the read, because a shutdown may drop the session meanwhile. history is
// how many messages Crush has stored in it.
func (r *sessionRegistry) attach(ctx context.Context, backend Backend, id, cwd string, created bool, history int) (modeRecord, error) {
	if err := backend.SetCurrentSession(ctx, id); err != nil {
		return modeRecord{}, err
	}
	if err := r.track(id, cwd, created, history); err != nil {
		return modeRecord{}, err
	}
	return r.a.config.syncMode(ctx, backend, cwd, id), nil
}

// track starts tracking the session, unless it has been deleted since the caller
// read it from Crush, or is being deleted.
func (r *sessionRegistry) track(id, cwd string, created bool, history int) error {
	a := r.a
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.streams.workspaces[cwd]
	switch {
	case r.deleting[id] != nil:
		return errDeleting
	case w.deleted.has(id):
		return errDeleted
	}
	if _, ok := r.sessions[id]; !ok {
		r.sessions[id] = &session{
			cwd:     cwd,
			created: created,
			history: history,
			turn:    turn.NewMachine(a.turnConfig()),
		}
	}
	w.noteListedLocked(id)
	return nil
}

func (r *sessionRegistry) session(id string) *session {
	if r.a == nil {
		return nil
	}
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	return r.sessions[id]
}

func (r *sessionRegistry) sessionsIn(cwd string) map[string]*session {
	if r.a == nil {
		return map[string]*session{}
	}
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	out := map[string]*session{}
	for id, s := range r.sessions {
		if s.cwd == cwd {
			out[id] = s
		}
	}
	return out
}

// startPrompt marks the session prompted, unless clean-up has begun. Both
// happen under Agent.mu, so clean-up never deletes a session a prompt reached.
func (r *sessionRegistry) startPrompt(id acp.SessionId) (*session, error) {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if r.closing {
		return nil, errClosing
	}
	s := r.sessions[string(id)]
	if s == nil {
		return nil, r.untrackedLocked(string(id))
	}
	s.prompted.Store(true) // before anything can fail: Crush may have the prompt
	return s, nil
}

// lookup returns the session the editor names, or an error when the bridge
// does not track it.
func (r *sessionRegistry) lookup(id acp.SessionId) (*session, error) {
	if s := r.a.visibleSession(string(id)); s != nil {
		return s, nil
	}
	return nil, r.untracked(string(id))
}

// untracked is the error for a session the bridge does not track.
func (r *sessionRegistry) untracked(id string) error {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	return r.untrackedLocked(id)
}

func (r *sessionRegistry) untrackedLocked(id string) error {
	if r.closing {
		return errClosing // the shutdown dropped it
	}
	for _, w := range r.a.streams.workspaces {
		if w.deleted.has(id) {
			return errDeleted
		}
	}
	return fmt.Errorf("unknown session %q", id)
}

// A session plays three roles, and each is looked up by its own accessor so
// that #149 can tell them apart: the editor can address it (prompts, cancels,
// the directory's values), it roots a tree of subagent sessions and a hold,
// and it receives the reports and updates for work in it. All three are the
// sessions in sessionRegistry.sessions today.

// visibleSession returns the session the editor can address, or nil.
func (a *Agent) visibleSession(id string) *session { return a.reg.session(id) }

// rootSession returns the session that can root a subagent tree, or nil.
func (a *Agent) rootSession(id string) *session { return a.reg.session(id) }

// reportableSession returns the session a report or update for id belongs to,
// or nil.
func (a *Agent) reportableSession(id string) *session { return a.reg.session(id) }

// dropSession is the one teardown for a session. It closes the session, ends
// its open spans, withdraws its asks, and forgets the session and its
// descendants in sessionRegistry.sessions, the subagent tracker and tree, and
// the directory's translator. A hold rooted at the session is settled, not left
// waiting for work that nothing will report. It returns the session, or nil
// when the bridge does not track id.
//
// It all happens under the directory's trMu, so an event or a replay under way
// finishes with its session still tracked and its updates queued in order, and
// one that comes later finds no session to send for.
func (r *sessionRegistry) dropSession(id, reason string) *session {
	return r.closeSession(id, reason, nil)
}

// closeSession is dropSession with the error that the prompt in the session, and
// one that comes later, fails with. Without one, the prompt settles as it stands.
func (r *sessionRegistry) closeSession(id, reason string, failed error) *session {
	s := r.session(id)
	if s == nil {
		return nil
	}
	if !r.forget(s, id, reason, failed) {
		return nil
	}
	return s
}

// forget is closeSession's work under the directory's trMu. It reports whether
// the bridge still tracked s as id: another drop may have had the lock first,
// and the session may have been loaded again since.
func (r *sessionRegistry) forget(s *session, id, reason string, failed error) bool {
	a := r.a
	w := a.dir(s.cwd)
	if w != nil {
		w.trMu.Lock()
		defer w.trMu.Unlock()
	}
	if r.session(id) != s {
		return false
	}
	ids := a.tree.Subtree(id, a.owned)
	r.closeSessionState(s, id, reason, failed)
	a.spans.abandonSession(s, reason)
	a.mu.Lock()
	for _, i := range ids {
		delete(r.sessions, i)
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
func (r *sessionRegistry) dropAll(reason string) map[string]*session {
	r.a.mu.Lock()
	ids := slices.Collect(maps.Keys(r.sessions))
	r.a.mu.Unlock()
	out := map[string]*session{}
	for _, id := range ids {
		if s := r.dropSession(id, reason); s != nil {
			out[id] = s
		}
	}
	return out
}

// closeSessionState ends the session for good: no prompt can begin, every ask
// is withdrawn and its handler's context ended, and any active prompt is
// committed and woken via EventSessionClosed. The caller holds w.trMu.
func (r *sessionRegistry) closeSessionState(s *session, id, cause string, failed error) {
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

	r.a.stepTurn(r.a.serveCtx, s, id, turn.EventSessionClosed{Err: failed}, stepOpts{holdingTrMu: true})

	for _, cancel := range cancels {
		cancel()
	}
}
