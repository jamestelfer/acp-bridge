package bridge

import (
	"context"
	"slices"
	"time"

	"github.com/coder/acp-go-sdk"
)

// A prompt is held until the work it started has finished (ADR 15). Crush's
// agent_dispatch starts a subagent and returns at once, and the subagent's
// report later starts a parent turn that no client prompted. An editor that
// stops listening at the prompt response (acpx) would lose that turn, and a
// subagent's permission request sent after the response is not sanctioned for
// a client that does not advertise clientCapabilities.subagents. So the
// prompt's response waits:
//
//  1. for the prompt's own run to end (its run_complete, matched by run ID);
//  2. while the root session has a run in flight;
//  3. while a held child has a run in flight;
//  4. while a report is owed;
//  5. for 400 ms with all of the above true and no change to the held work,
//     after which Crush's REST is_busy must be false for the root and every
//     held child, or the quiet period starts again.
//
// subagent.Tracker reads 2–4 from the stream. The bridge does not yet emit
// subagent_update, so every client gets the hold, whatever it advertises.

// beginHold starts holding the prompt about to be sent in s, before Crush
// sees it, so the work its run starts is counted.
func (a *Agent) beginHold(s *session, root, text, runID string) (*prompt, error) {
	p := a.newPrompt(s, text, a.work.Begin(root), runID)
	if err := s.beginPrompt(p, a.work.Busy(root)); err != nil {
		a.work.End(p.work)
		return nil, err
	}
	return p, nil
}

// finishShowing ends what p shows, once its end is decided, and waits for the
// editor to have it, so the response that follows comes after every update sent
// as the prompt's.
func (a *Agent) finishShowing(ctx context.Context, s *session, sid acp.SessionId, p *prompt) {
	a.closeSteers(ctx, s, p)
	// The calls are failed outside the lock: in a session already dropped, send
	// writes to the editor rather than queueing.
	a.failChildCalls(s, sid, a.stopShowing(s, p))
	a.flush(ctx, s.cwd)
}

// stopShowing marks p as answering and returns the subagent tool calls it
// leaves unfinished. It holds the directory's trMu, as everything that shows an
// update as a prompt's does: an update the bridge handles first is queued ahead
// of finishShowing's wait, and one it handles later finds the prompt answering
// and is not shown.
func (a *Agent) stopShowing(s *session, p *prompt) []acp.ToolCallId {
	if w := a.dir(s.cwd); w != nil {
		w.trMu.Lock()
		defer w.trMu.Unlock()
	}
	if posted := s.answering(p); !posted {
		return nil // not known to have reached Crush, so the open calls are taken for other work's
	}
	return s.takeOpenChildCalls()
}

// endHold stops holding p once its Prompt call has returned. The work it
// started carries on; what it does from here reaches the editor out of turn.
// It does nothing to the session if a later prompt has taken it over.
func (a *Agent) endHold(s *session, p *prompt) {
	a.work.End(p.work)
	s.finishPrompt(p)
	s.closeDone(p)
}

// pokeHolds wakes the held prompts of the roots whose work an event changed.
func (a *Agent) pokeHolds(roots []string) {
	for _, root := range roots {
		if s := a.rootSession(root); s != nil {
			if p := s.currentPrompt(); p != nil {
				p.poke()
			}
		}
	}
}

// handOff answers the prompt held in s, if there is one, so that a new prompt
// can run: the held prompt answers with its stop reason so far, and the work
// it started carries on without it (claude-agent-acp's hand-off). It waits,
// boundedly, for that prompt to return.
func (a *Agent) handOff(ctx context.Context, s *session) {
	p := s.handOffPrompt()
	if p == nil {
		return
	}
	a.log.InfoContext(ctx, "held prompt handed off to a new prompt")
	select {
	case <-p.done:
	case <-time.After(a.timing.HandOffWait):
		a.log.WarnContext(ctx, "held prompt did not answer before the new prompt")
	}
}

// cancelHeld stops, on session/cancel, the held children of the prompt held in
// s that have a run in flight. Crush leaves them running when the parent alone
// is cancelled (coordinator.go L1670–1681 at v0.103.0).
func (a *Agent) cancelHeld(ctx context.Context, s *session, backend Backend) {
	p := s.cancelPrompt()
	if p == nil {
		return
	}
	// The prompt waits for these children's runs to end, so they are
	// recorded before it is told of the cancel.
	children := a.work.BusyChildren(p.work)
	s.stopPrompt(p, children)
	for _, child := range children {
		a.log.InfoContext(ctx, "cancelling held subagent", "child_session_id", child)
		if err := backend.Cancel(ctx, child); err != nil {
			// The prompt answers at the cancel grace instead.
			a.log.WarnContext(ctx, "held subagent not cancelled", "child_session_id", child, "error", err)
		}
	}
	p.poke()
}

// awaitWork holds the prompt until the work it started has finished, then
// returns how the prompt ends: the stop reason of the root's last turn. A
// later prompt, session/cancel, the limit or a lost stream ends it sooner.
func (a *Agent) awaitWork(ctx context.Context, s *session, p *prompt, sid string) turnEnd {
	var bound <-chan time.Time
	if a.timing.HoldLimit > 0 {
		t := time.NewTimer(a.timing.HoldLimit)
		defer t.Stop()
		bound = t.C
	}
	quiet := newQuietPeriod(a.timing.HoldQuiet)
	defer quiet.stop()
	checks := 0
	for {
		idle, why := a.work.Idle(p.work)
		if idle && a.hasParked(s.cwd) {
			idle, why = false, "events of a session whose parents are being read"
		}
		quiet.follow(idle)
		select {
		case <-p.changed:
			quiet.restart() // a change to the work restarts the quiet period
		case <-quiet.C():
			quiet.fired()
			if end, ok := a.confirmIdle(ctx, s, p, idle, &checks); ok {
				return end
			}
		case end := <-p.ended:
			if end.err != nil {
				return end // the stream was lost
			}
		case <-p.handOff:
			return p.soFar()
		case <-bound:
			a.log.WarnContext(ctx, "held prompt reached its limit; later work reaches the editor out of turn",
				"limit", a.timing.HoldLimit, "waiting_on", why)
			return p.soFar()
		case <-ctx.Done():
			return a.interrupted(ctx, s, p, sid)
		}
	}
}

// confirmIdle checks with Crush, once the held work has looked finished for
// the quiet period, that none of its sessions is busy. It reports the end of
// the prompt when none is.
func (a *Agent) confirmIdle(ctx context.Context, s *session, p *prompt, idle bool, checks *int) (turnEnd, bool) {
	if !idle {
		return turnEnd{}, false
	}
	steers, answered := s.steersSent(p)
	if !answered {
		return turnEnd{}, false // steerSent wakes the prompt
	}
	busy, failed := a.restBusy(ctx, s, p)
	if busy != "" {
		*checks++
		s.steerChecked(p)
		a.log.DebugContext(ctx, "held work still busy in crush", "busy_session_id", busy)
		return turnEnd{}, false
	}
	if s.recheckSteer(p, failed) {
		return turnEnd{}, false
	}
	if !s.closeSteersAt(p, steers, !failed) {
		return turnEnd{}, false // a steer sent since may have started a run
	}
	a.log.InfoContext(ctx, "held prompt settled", "rest_checks_busy", *checks, "held_children", len(a.work.Held(p.work)))
	return p.soFar(), true
}

// quietPeriod times how long held work has looked finished.
type quietPeriod struct {
	t       *time.Timer
	d       time.Duration
	running bool
}

func newQuietPeriod(d time.Duration) *quietPeriod {
	t := time.NewTimer(d)
	t.Stop()
	return &quietPeriod{t: t, d: d}
}

// C fires when the period has run.
func (q *quietPeriod) C() <-chan time.Time { return q.t.C }

// follow starts the period when the work looks finished and stops it when it
// does not.
func (q *quietPeriod) follow(idle bool) {
	switch {
	case idle && !q.running:
		q.t.Reset(q.d)
		q.running = true
	case !idle && q.running:
		q.t.Stop()
		q.running = false
	}
}

// restart starts a running period again.
func (q *quietPeriod) restart() {
	if q.running {
		q.t.Reset(q.d)
	}
}

// fired records that the period has run.
func (q *quietPeriod) fired() { q.running = false }

func (q *quietPeriod) stop() { q.t.Stop() }

// restBusy returns the first of the held prompt's sessions that Crush reports
// busy, or "". A failed check is logged and counts as idle: it backs up the
// stream's account, which already shows the work finished. failed says that one
// did, for a steer, which the stream may not show yet.
func (a *Agent) restBusy(ctx context.Context, s *session, p *prompt) (busyID string, failed bool) {
	backend := a.backend(s.cwd)
	if backend == nil {
		return "", true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.RestCheckWait)
	defer cancel()
	for _, id := range a.work.Sessions(p.work) {
		busy, err := backend.SessionBusy(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "held session's state not read from crush", "busy_session_id", id, "error", err)
			failed = true
			continue
		}
		if busy {
			return id, false
		}
	}
	return "", failed
}

// interrupted settles a prompt whose context the ACP SDK cancelled. The SDK
// does that on session/cancel, when a newer prompt for the session registers,
// and when the editor disconnects; it does so before the bridge's handler for
// the cancel or the newer prompt runs, so the prompt waits briefly to learn
// which. A handed-off prompt answers with its stop reason so far, not
// cancelled (acp-go-sdk v0.20.0 agent.go L101–104; 08 Q11).
func (a *Agent) interrupted(ctx context.Context, s *session, p *prompt, sid string) turnEnd {
	// Cancel tells Crush only once it has answered the steers on their way, so the
	// time Crush gets to confirm starts then.
	a.closeSteers(ctx, s, p)
	grace := time.NewTimer(a.timing.CancelGrace)
	defer grace.Stop()
	select {
	case <-p.handOff:
		return p.soFar()
	case <-p.cancel:
	case <-a.editor.conn.Done():
		a.cancelAfterDisconnect(ctx, s, p, sid)
		return turnEnd{reason: acp.StopReasonCancelled}
	case <-grace.C:
		a.log.WarnContext(ctx, "crush did not confirm the cancelled turn")
		return turnEnd{reason: acp.StopReasonCancelled}
	}
	return a.awaitCancelled(ctx, s, p, sid, grace.C)
}

// cancelAfterDisconnect tells Crush to stop the work the prompt started when the
// editor goes away mid-turn: the root's run, if the prompt's own run has started
// (Crush echoed the prompt) and is still in flight, the root is busy or a steer
// may have started a run, and each held child with a run in flight. A prompt
// queued behind another client's turn has no run yet, and cancelling the session
// would stop that client's turn. Nobody is left to see their output, and a run
// that kept going would spend tokens (and, in --shared or --crush-url mode, would
// go on in a Crush another client uses).
// It does not wait for Crush to confirm, and is bounded by CleanupWait. The
// caller has closed p's steers, so none starts a run afterwards.
func (a *Agent) cancelAfterDisconnect(ctx context.Context, s *session, p *prompt, sid string) {
	backend := a.backend(s.cwd)
	if backend == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.CleanupWait)
	defer cancel()
	var targets []string
	st := s.status()
	steered := s.maySteerRun(p) && st.Root != rootOther
	// A run that ended was the prompt's even when its message had no text to know
	// it by, and so is what it left running.
	owns := st.Own != "" || p.ownRunEnded() && st.Root.takesSteers()
	if owns && (!p.ownRunEnded() || a.work.Busy(sid) || steered) {
		targets = append(targets, sid)
	}
	targets = append(targets, a.work.BusyChildren(p.work)...)
	for _, id := range targets {
		a.log.InfoContext(ctx, "cancelling a run after the editor disconnected", "session_id", id)
		if err := backend.Cancel(cctx, id); err != nil {
			a.log.WarnContext(ctx, "run not cancelled after the editor disconnected", "session_id", id, "error", err)
		}
	}
}

// awaitCancelled waits, after session/cancel, until the root has no run in
// flight, the prompt's own run has ended, and each held child the cancel
// stopped has ended its run, or until grace fires. It does not wait for the
// children's reports: a cancelled child reports without starting a turn
// (08 Q3, Q4). ACP wants the updates Crush still has in flight before the
// cancelled response.
func (a *Agent) awaitCancelled(ctx context.Context, s *session, p *prompt, sid string, grace <-chan time.Time) turnEnd {
	cancelled := turnEnd{reason: acp.StopReasonCancelled}
	for {
		if p.ownRunEnded() && !a.work.Busy(sid) && !a.anyBusy(p) {
			end := p.soFar()
			cancelled.provider, cancelled.model = end.provider, end.model
			return cancelled
		}
		select {
		case <-p.changed:
		case <-p.ended:
		case <-a.editor.conn.Done():
			return cancelled
		case <-grace:
			a.log.WarnContext(ctx, "crush did not confirm the cancelled turn")
			return cancelled
		}
	}
}

// anyBusy reports whether a held child that session/cancel stopped still has a
// run in flight.
func (a *Agent) anyBusy(p *prompt) bool {
	return slices.ContainsFunc(p.cancelledChildren(), a.work.Busy)
}
