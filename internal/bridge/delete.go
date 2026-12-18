package bridge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// session/delete removes a stored session from Crush for good (ADR 26). The
// request names no directory, so the bridge deletes only a session it has shown the
// editor, and asks Crush in every directory it has open whether that is the only
// one with the ID. It opens none. It stops what the session runs before it deletes, since
// Crush does not, and reports success only once Crush has said that the session is
// gone. Until then the session stays as it was.

var (
	errDeleting = internalError("the session is being deleted")
	errDeleted  = internalError("the session was deleted, so nothing more can run in it; start a new session")
)

// deletion is a session/delete call under way. A second call for the session waits
// for it and answers the same.
type deletion struct {
	done chan struct{} // closed when the call has its result
	err  error         // the result; set before done closes
}

// DeleteSession deletes a stored session and its subagents' sessions.
func (a *Agent) DeleteSession(ctx context.Context, req acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	id := string(req.SessionId)
	if parent, _ := a.tree.Parent(id); parent != "" || subagent.IsChild(id) {
		return acp.DeleteSessionResponse{}, errDeleteChild(id)
	}
	d, s, first := a.beginDelete(id)
	switch {
	case d == nil:
		return acp.DeleteSessionResponse{}, errClosing
	case first:
		// The person's decision stands when the editor goes away or gives up
		// waiting, and every step is bounded.
		d.err = a.deleteSession(context.WithoutCancel(ctx), id, s)
		a.endDelete(id, s, d)
	default:
		select {
		case <-d.done:
		case <-ctx.Done():
			return acp.DeleteSessionResponse{}, ctx.Err()
		}
	}
	if d.err != nil {
		a.log.WarnContext(ctx, "session not deleted", "error", d.err)
	}
	return acp.DeleteSessionResponse{}, d.err
}

// errDeleteChild refuses to delete a subagent's session, as ACP asks.
func errDeleteChild(id string) error {
	return notDeleted(fmt.Sprintf("session %q is a subagent's; delete the session that started it", id))
}

// notDeleted is the error for a session the bridge will not delete. It is never
// -32002, which an editor takes for a session that is gone. The reason is the
// message, as an editor may show nothing else.
func notDeleted(reason string) error {
	return acp.NewRequestError(-32602, reason, nil)
}

// beginDelete registers a deletion of the session, from which on no prompt begins
// in it and no session/load or session/resume attaches to it. It returns the
// session when the bridge tracks it, and first is false when a deletion is under
// way already. It returns nothing once the bridge is shutting down.
func (a *Agent) beginDelete(id string) (d *deletion, s *session, first bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reg.closing {
		return nil, nil, false
	}
	if d := a.reg.deleting[id]; d != nil {
		return d, nil, false
	}
	d, s = &deletion{done: make(chan struct{})}, a.reg.sessions[id]
	a.reg.deleting[id] = d
	if s != nil {
		s.setDeleting(true)
	}
	return d, s, true
}

func (a *Agent) endDelete(id string, s *session, d *deletion) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s != nil {
		s.setDeleting(false)
	}
	delete(a.reg.deleting, id)
	close(d.done)
}

func (s *session) setDeleting(deleting bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if deleting {
		s.machineLocked(turn.Config{}).Step(turn.EventSessionDeleting{})
	} else {
		s.machineLocked(turn.Config{}).Step(turn.EventSessionDeleteAborted{})
	}
}

func (s *session) isDeleting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil {
		return false
	}
	return s.turn.Snapshot().Deleting
}

// deleteSession finds the session, stops it and deletes it. s is the session when
// the bridge tracks it.
func (a *Agent) deleteSession(ctx context.Context, id string, s *session) error {
	w, gone, err := a.findSession(ctx, id, s)
	if err != nil {
		return err
	}
	if !gone {
		if gone, err = a.stopSession(ctx, w, id, s); err != nil {
			return err
		}
	}
	if !gone {
		if err := a.deleteStored(ctx, w, id); err != nil {
			return err
		}
	}
	if gone {
		a.sessionDeleted(w, id) // which stops what it still runs
	} else {
		a.dropDeleted(a.sharing(w), id)
	}
	a.flush(ctx, w.cwd) // the updates already queued reach the editor before the response
	a.log.InfoContext(ctx, "session deleted", "cwd", w.cwd, "already_gone", gone)
	return nil
}

// findSession returns a directory the session is in, the one it was opened in when
// the bridge tracks it. gone is set when Crush no longer has the session there.
//
// It fails for a session the bridge has not shown the editor: one with the ID may
// be in a directory that is not open. It also fails when two stores have the
// session, as a copied project's do: ACP does not say which one the person chose.
func (a *Agent) findSession(ctx context.Context, id string, s *session) (w *workspace, gone bool, err error) {
	open := a.openWorkspaces(s)
	if !slices.ContainsFunc(open, func(w *workspace) bool { return a.knows(w, id) }) {
		return nil, false, notDeleted(fmt.Sprintf(
			"session %q was not deleted and may still exist: the agent has not listed or loaded it since it started; list the sessions of its directory, then delete it again", id))
	}
	var dirs []string
	stores := map[string]bool{} // directories can share one store
	openCwds := map[string]bool{}
	for _, at := range open {
		openCwds[at.cwd] = true
		if err := a.awaitConnected(ctx, at.cwd); err != nil {
			if len(open) == 1 || s != nil && at.cwd == s.cwd {
				return nil, false, internalError(fmt.Sprintf("the session was not deleted: crush did not open %s: %v", at.cwd, err))
			}
			return nil, false, internalError(fmt.Sprintf("the session was not deleted: it may also be in %s, which crush did not open: %v", at.cwd, err))
		}
		backend := a.backend(at.cwd)
		_, err := backend.Session(ctx, id)
		missing := errors.Is(err, crush.ErrNoSession)
		switch {
		case err != nil && !missing:
			return nil, false, internalError(fmt.Sprintf("the session was not deleted: crush did not say whether it is in %s: %v", at.cwd, err))
		case missing && !a.knows(at, id), stores[storeID(backend, at.cwd)]:
			continue
		}
		stores[storeID(backend, at.cwd)] = true
		w, gone, dirs = at, missing, append(dirs, at.cwd)
	}
	for _, cand := range a.serverCandidates(id) {
		key := cmp.Or(cand.store, cand.cwd)
		if openCwds[cand.cwd] || stores[key] {
			continue
		}
		stores[key] = true
		dirs = append(dirs, cand.cwd)
	}
	if len(dirs) > 1 {
		return nil, false, notDeleted(fmt.Sprintf("session %q was not deleted: more than one directory has, or had, a session with this ID (%s); delete it in Crush",
			id, strings.Join(dirs, ", ")))
	}
	return w, gone, nil
}

type serverCandidate struct {
	cwd   string
	store string
}

func (a *Agent) serverCandidates(id string) []serverCandidate {
	a.mu.Lock()
	defer a.mu.Unlock()
	byCwd := a.reg.serverListed[id]
	if len(byCwd) == 0 {
		return nil
	}
	out := make([]serverCandidate, 0, len(byCwd))
	for _, cwd := range slices.Sorted(maps.Keys(byCwd)) {
		out = append(out, serverCandidate{cwd: cwd, store: byCwd[cwd]})
	}
	return out
}

// storeID names the store that holds the sessions of a directory. Crush keeps them
// in the closest .crush above the directory, up to the root of its git repository,
// so two directories can share one store although each is a workspace of its own,
// with its own runs and events.
func storeID(b Backend, cwd string) string {
	if d, ok := b.(interface{ DataDir() string }); ok && d.DataDir() != "" {
		return d.DataDir()
	}
	return cmp.Or(workspaceID(b), cwd)
}

// openWorkspaces returns the directories the bridge has open, the one s is in
// first and the others in order.
func (a *Agent) openWorkspaces(s *session) []*workspace {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*workspace
	for _, cwd := range slices.Sorted(maps.Keys(a.streams.workspaces)) {
		switch w := a.streams.workspaces[cwd]; {
		case w.be == nil: // still opening, so the editor knows no session there
		case s != nil && s.cwd == cwd:
			out = slices.Insert(out, 0, w)
		default:
			out = append(out, w)
		}
	}
	return out
}

// sharing returns the open directories whose sessions are in the same store as
// w's, w first.
func (a *Agent) sharing(w *workspace) []*workspace {
	out := []*workspace{w}
	store := storeID(a.backend(w.cwd), w.cwd)
	for _, o := range a.openWorkspaces(nil) {
		if o != w && storeID(a.backend(o.cwd), o.cwd) == store {
			out = append(out, o)
		}
	}
	return out
}

// stopSession cancels what the session and its subagents run, another client's
// turn included, and waits until Crush reports them idle and the prompt in the
// session has been answered, as after session/cancel. Crush knows only the runs of
// the workspace it is asked in, so it is asked in each one open on the store. gone
// is set when Crush lost the session meanwhile.
func (a *Agent) stopSession(ctx context.Context, w *workspace, id string, s *session) (gone bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, a.timing.DeleteWait)
	defer cancel()
	if s != nil {
		a.promptCancels.cancel("", id) // the ones still being prepared too, such as one that shows a form
		err = a.cancelSession(ctx, s, id)
	}
	for _, at := range a.sharing(w) {
		if err == nil && (s == nil || at.cwd != s.cwd) {
			err = a.backend(at.cwd).Cancel(ctx, id)
		}
	}
	if err != nil {
		return false, internalError("the session was not deleted: crush did not stop it: " + err.Error())
	}
	return a.awaitStopped(ctx, w, id, s)
}

// awaitStopped waits until nothing runs in the session, or until ctx ends.
func (a *Agent) awaitStopped(ctx context.Context, w *workspace, id string, s *session) (gone bool, err error) {
	// A subagent that finishes is idle for a moment before its report starts a turn
	// in the session, so the session has to stay idle when it has any.
	var idleSince time.Time
	for {
		ids := a.tree.Subtree(id, nil)
		running, err := a.stillRuns(ctx, w, id, ids)
		switch {
		case errors.Is(err, crush.ErrNoSession):
			return true, nil
		case err != nil:
			a.log.WarnContext(ctx, "session's state not read before its deletion", "error", err)
			idleSince = time.Time{}
		case running || s != nil && s.currentPrompt() != nil:
			idleSince = time.Time{}
		case len(ids) == 1:
			return false, nil
		case idleSince.IsZero():
			idleSince = time.Now()
		case time.Since(idleSince) >= a.timing.HoldQuiet:
			return false, nil
		}
		select {
		case <-time.After(a.timing.DeletePoll):
		case <-ctx.Done():
			return false, internalError(fmt.Sprintf("the session was not deleted: crush did not report it stopped within %s of the cancel; try again", a.timing.DeleteWait))
		}
	}
}

// stillRuns reports whether Crush says that any of ids, the session id and its
// subagents', is busy, and cancels each one that is: a prompt on its way to Crush
// can have arrived after the cancel before. err is about the session itself.
func (a *Agent) stillRuns(ctx context.Context, w *workspace, id string, ids []string) (running bool, err error) {
	for _, at := range a.sharing(w) {
		backend := a.backend(at.cwd)
		for _, i := range ids {
			busy, err := backend.SessionBusy(ctx, i)
			switch {
			case err != nil && i == id:
				return false, err
			case errors.Is(err, crush.ErrNoSession):
				continue
			case err != nil:
				a.log.WarnContext(ctx, "subagent's state not read before its deletion", "child_session_id", i, "error", err)
				running = true // not known to have stopped
			case busy:
				running = true
				if err := backend.Cancel(ctx, i); err != nil {
					a.log.WarnContext(ctx, "session not cancelled before its deletion", "busy_session_id", i, "error", err)
				}
			}
		}
	}
	return running, nil
}

// deleteStored deletes the session from Crush. When the call fails, Crush is asked
// whether the session is still there, as the call may have landed.
func (a *Agent) deleteStored(ctx context.Context, w *workspace, id string) error {
	backend := a.backend(w.cwd)
	err := backend.DeleteSession(ctx, id)
	if err == nil || errors.Is(err, crush.ErrNoSession) {
		return nil
	}
	_, readErr := backend.Session(ctx, id)
	switch {
	case errors.Is(readErr, crush.ErrNoSession):
		return nil
	case readErr != nil:
		return internalError("crush did not confirm the deletion, so the session may still exist: " + err.Error())
	}
	return internalError("crush did not delete the session: " + err.Error())
}

// deletesSession reports whether ev says that Crush deleted a session.
func deletesSession(ev *crushevent.Event, keys crushevent.Keys) bool {
	return keys.Type == "session" && ev.Change == "deleted"
}

// sessionDeleted drops a session that Crush no longer has in w's directory,
// whoever deleted it. A prompt in it fails with errDeleted. Crush does not stop a
// run whose session is deleted, so the bridge stops the ones it knows of: nothing
// they do can be stored or shown any more. The caller does not hold a trMu.
func (a *Agent) sessionDeleted(w *workspace, id string) {
	stores := a.sharing(w)
	s := a.session(id)
	if s != nil && !slices.ContainsFunc(stores, func(at *workspace) bool { return at.cwd == s.cwd }) {
		a.dropDeleted(stores, id) // the bridge tracks a copy in another store, whose runs go on
		return
	}
	ctx, inTurn := a.spans.streamCtx(w), false
	var running []string
	if s != nil {
		if turn, ok := a.spans.ctxFor(s, "", ""); ok {
			ctx, inTurn = turn, true
		}
		if s.currentPrompt() != nil {
			running = append(running, id)
		}
	}
	for _, i := range a.tree.Subtree(id, a.owned) {
		if a.work.Busy(i) && !slices.Contains(running, i) {
			running = append(running, i)
		}
	}
	a.dropDeleted(stores, id)
	if s != nil || len(running) > 0 {
		if inTurn {
			a.log.InfoContext(ctx, "session dropped: crush no longer has it", "cwd", w.cwd, "cancelled", running)
		} else {
			a.log.InfoContext(ctx, "session dropped: crush no longer has it", "session_id", id, "cwd", w.cwd, "cancelled", running)
		}
	}
	if len(running) > 0 {
		go a.cancelDeleted(ctx, stores, id, inTurn, running) // the event stream does not wait for it
	}
}

// cancelDeleted stops the runs of sessions that were deleted from the store of the
// directories in stores: Crush cancels only the runs of the workspace it is asked in.
func (a *Agent) cancelDeleted(ctx context.Context, stores []*workspace, root string, inTurn bool, ids []string) {
	ctx, cancel := context.WithTimeout(ctx, a.timing.CleanupWait)
	defer cancel()
	for _, w := range stores {
		backend := a.backend(w.cwd)
		for _, id := range ids {
			if err := backend.Cancel(ctx, id); err != nil {
				switch {
				case id != root:
					a.log.WarnContext(ctx, "run of a deleted session not cancelled", "child_session_id", id, "cwd", w.cwd, "error", err)
				case !inTurn:
					a.log.WarnContext(ctx, "run of a deleted session not cancelled", "session_id", id, "cwd", w.cwd, "error", err)
				default:
					a.log.WarnContext(ctx, "run of a deleted session not cancelled", "cwd", w.cwd, "error", err)
				}
			}
		}
	}
}

// dropDeleted forgets a session that Crush has deleted from the store of the
// directories in stores, with its descendants, and has the bridge ignore their
// events from now on. The record comes first, so an event handled after the state
// is cleared cannot bring it back.
func (a *Agent) dropDeleted(stores []*workspace, id string) {
	ids := a.tree.Subtree(id, a.owned)
	a.mu.Lock()
	for _, w := range stores {
		w.deleted.add(id, ids...)
	}
	s := a.reg.sessions[id]
	a.mu.Unlock()
	if s != nil && slices.ContainsFunc(stores, func(w *workspace) bool { return w.cwd == s.cwd }) {
		a.closeSession(id, causeDeleted, errDeleted)
		s = nil
	}
	for _, w := range stores {
		w.trMu.Lock()
		w.tr.Forget(ids...)
		if s == nil { // else the same ID is in use in another store
			a.work.Forget(ids...)
			a.tree.Forget(ids...)
		}
		w.trMu.Unlock()
	}
}

// dropMissing drops the sessions of viewed that Crush no longer has, which another
// client deleted while the event stream was down. listed are the sessions Crush
// listed after viewed was read.
func (a *Agent) dropMissing(ctx context.Context, b Backend, w *workspace, viewed map[string]*session, listed []crush.Session) {
	for _, id := range slices.Sorted(maps.Keys(viewed)) {
		if slices.ContainsFunc(listed, func(s crush.Session) bool { return s.ID == id }) {
			continue
		}
		_, err := b.Session(ctx, id)
		switch {
		case errors.Is(err, crush.ErrNoSession):
			a.sessionDeleted(w, id)
		case err != nil:
			a.log.WarnContext(ctx, "session missing from crush's list not checked", "session_id", id, "error", err)
		}
	}
}

// recordOnly records an event on the span it belongs to, and does nothing else with
// it. The caller holds w.trMu.
func (a *Agent) recordOnly(w *workspace, ev *crushevent.Event, keys crushevent.Keys) {
	if s, _ := a.spans.lookup(keys.SessionID); s != nil && !a.sameStore(w, s) {
		diag.Wire(a.spans.streamCtx(w), diag.WireRecord{
			Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: ev.Data, Valid: true,
			Unattributed: "event for an untracked session",
		})
		return
	}
	ctx, unattributed, attrs := a.spans.routeEvent(w, keys, nil, nil)
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: ev.Data, Valid: true,
		Unattributed: unattributed, Attrs: attrs,
	})
}

func (a *Agent) sameStore(w *workspace, s *session) bool {
	if w.cwd == s.cwd {
		return true
	}
	other := a.dir(s.cwd)
	return other != nil && storeID(a.backend(w.cwd), w.cwd) == storeID(a.backend(other.cwd), other.cwd)
}

// ignores reports whether an event is of a session Crush has deleted from w's
// directory, or of a subagent's that it names as the parent.
func (a *Agent) ignores(w *workspace, keys crushevent.Keys) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return w.deleted.has(keys.SessionID) || w.deleted.adopt(keys.SessionID, keys.ParentSessionID)
}

// isDeleted reports whether Crush has deleted the session from w's directory.
func (a *Agent) isDeleted(w *workspace, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return w.deleted.has(id)
}

// knows reports whether the editor was told that the session is in w's directory,
// or Crush that it was deleted from there.
func (a *Agent) knows(w *workspace, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return w.listed[id] || w.deleted.has(id)
}

// noteListedLocked records that the editor was told the session is in w's
// directory. The caller holds Agent.mu.
func (w *workspace) noteListedLocked(id string) {
	if w.listed == nil {
		w.listed = map[string]bool{}
	}
	w.listed[id] = true
}

// listStored returns the sessions Crush stores in w's directory, without those
// deleted while it answered. One it lists that was deleted before the call is there
// again, so its events count again.
func (a *Agent) listStored(ctx context.Context, w *workspace, b Backend) ([]crush.Session, error) {
	return a.reconcileList(ctx, w, b.Sessions)
}

func (a *Agent) reconcileList(ctx context.Context, w *workspace, fetch func(context.Context) ([]crush.Session, error)) ([]crush.Session, error) {
	var asOf uint64
	if w != nil {
		a.mu.Lock()
		asOf = w.deleted.seq
		a.mu.Unlock()
	}
	sessions, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return sessions, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.DeleteFunc(sessions, func(s crush.Session) bool {
		return w.deleted.has(s.ID) && !w.deleted.restore(s.ID, asOf)
	}), nil
}

// maxDeletedSessions is how many deleted sessions, subagents' included, a directory
// remembers. Crush sends the last events of a session within moments of its
// deletion, or of the end of a run that went on without it.
const maxDeletedSessions = 4096

// deletedSessions remembers the sessions Crush deleted from a directory, the most
// recent maxDeletedSessions of them. Agent.mu guards it.
type deletedSessions struct {
	seq   uint64 // deletions recorded so far
	ids   map[string]deletedSession
	order []string // ids, oldest first
}

type deletedSession struct {
	seq  uint64
	root string // the session that was deleted, which this one descends from or is
}

// add records that root was deleted, and ids, its subtree, with it.
func (d *deletedSessions) add(root string, ids ...string) {
	d.seq++
	if d.ids == nil {
		d.ids = map[string]deletedSession{}
	}
	for _, id := range ids {
		if !d.has(id) {
			d.order = append(d.order, id)
		}
		d.ids[id] = deletedSession{seq: d.seq, root: root}
	}
	for len(d.order) > maxDeletedSessions {
		delete(d.ids, d.order[0])
		d.order = d.order[1:]
	}
}

func (d *deletedSessions) has(id string) bool {
	_, ok := d.ids[id]
	return ok
}

// adopt records id as deleted when parent, which an event names as its parent, is.
func (d *deletedSessions) adopt(id, parent string) bool {
	p, ok := d.ids[parent]
	if ok && parent != "" {
		d.add(p.root, id)
		return true
	}
	return false
}

// restore forgets that root was deleted, and its descendants, unless that was
// recorded after asOf. It reports whether it did.
func (d *deletedSessions) restore(root string, asOf uint64) bool {
	if d.ids[root].seq > asOf {
		return false
	}
	d.order = slices.DeleteFunc(d.order, func(id string) bool {
		if d.ids[id].root != root {
			return false
		}
		delete(d.ids, id)
		return true
	})
	return true
}
