package bridge

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/crush-acp-bridge/internal/subagent"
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

const (
	// holdQuiet is how long the held work must look finished before the REST
	// check. A child's report follows its run_complete within 8–27 ms when it
	// starts a turn at once (08 Q1).
	holdQuiet = 400 * time.Millisecond
	// restCheckWait bounds the REST check of a held prompt's sessions.
	restCheckWait = 5 * time.Second
	// handOffWait bounds how long a prompt waits for the held prompt it
	// replaces to answer.
	handOffWait = 5 * time.Second
)

// heldPrompt is a prompt that waits for the work it started.
type heldPrompt struct {
	work    *subagent.Hold
	changed chan struct{} // receives when the held work may have changed
	handOff chan struct{} // closed when a later prompt in the session takes over
	cancel  chan struct{} // closed on session/cancel
	done    chan struct{} // closed when the Prompt call has returned

	mu        sync.Mutex
	end       turnEnd  // how the prompt ends if it ends now
	ownEnded  bool     // the prompt's own run has ended
	ownLast   string   // the last message of the prompt's own run
	cancelled []string // held children that session/cancel stopped
	closing   sync.Once
	handing   sync.Once
	stopping  sync.Once
}

// poke wakes the prompt to look at its work again.
func (h *heldPrompt) poke() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// soFar returns how the prompt ends if it ends now.
func (h *heldPrompt) soFar() turnEnd {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.end
}

func (h *heldPrompt) ownRunEnded() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ownEnded
}

// currentHold returns the prompt held in s, or nil.
func (s *session) currentHold() *heldPrompt {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	return s.hold
}

// noteOwnEnd records how the prompt's own run ended, in its last message
// messageID: the stop reason so far.
func (s *session) noteOwnEnd(end turnEnd, messageID string) {
	s.holdMu.Lock()
	h := s.hold
	s.holdMu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	h.ownEnded, h.end, h.ownLast = true, end, messageID
	h.mu.Unlock()
	h.poke()
}

// noteRootTurn records how a later turn in the root ended, in its message
// messageID, such as the turn a subagent's report started. The held prompt
// answers with the last one.
func (s *session) noteRootTurn(end turnEnd, messageID string) {
	s.holdMu.Lock()
	h := s.hold
	s.holdMu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownEnded && messageID != h.ownLast {
		h.end = end
	}
}

// beginHold starts holding the prompt about to be sent in s, before Crush
// sees it, so the work its run starts is counted.
func (a *Agent) beginHold(s *session, root string) *heldPrompt {
	h := &heldPrompt{
		work:    a.work.Begin(root),
		changed: make(chan struct{}, 1),
		handOff: make(chan struct{}),
		cancel:  make(chan struct{}),
		done:    make(chan struct{}),
		end:     turnEnd{reason: acp.StopReasonEndTurn},
	}
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	s.hold = h
	return h
}

// endHold stops holding h once its Prompt call has returned. The work it
// started carries on; what it does from here reaches the editor out of turn.
func (a *Agent) endHold(s *session, h *heldPrompt) {
	a.work.End(h.work)
	s.holdMu.Lock()
	if s.hold == h {
		s.hold = nil
	}
	s.holdMu.Unlock()
	h.closing.Do(func() { close(h.done) })
}

// pokeHolds wakes the held prompts of the roots whose work an event changed.
func (a *Agent) pokeHolds(roots []string) {
	for _, root := range roots {
		if s := a.session(root); s != nil {
			if h := s.currentHold(); h != nil {
				h.poke()
			}
		}
	}
}

// handOff answers the prompt held in s, if there is one, so that a new prompt
// can run: the held prompt answers with its stop reason so far, and the work
// it started carries on without it (claude-agent-acp's hand-off). It waits,
// boundedly, for that prompt to return.
func (a *Agent) handOff(ctx context.Context, s *session) {
	h := s.currentHold()
	if h == nil {
		return
	}
	a.log.InfoContext(ctx, "held prompt handed off to a new prompt")
	h.handing.Do(func() { close(h.handOff) })
	select {
	case <-h.done:
	case <-time.After(handOffWait):
		a.log.WarnContext(ctx, "held prompt did not answer before the new prompt")
	}
}

// cancelHeld stops, on session/cancel, the held children of the prompt held in
// s that have a run in flight. Crush leaves them running when the parent alone
// is cancelled (coordinator.go L1670–1681 at v0.103.0).
func (a *Agent) cancelHeld(ctx context.Context, s *session, backend Backend) {
	h := s.currentHold()
	if h == nil {
		return
	}
	h.handing.Do(func() {}) // a cancelled prompt is not handed off
	// The prompt waits for these children's runs to end, so they are
	// recorded before it is told of the cancel.
	children := a.work.BusyChildren(h.work)
	h.mu.Lock()
	h.cancelled = append(h.cancelled, children...)
	h.mu.Unlock()
	h.stopping.Do(func() { close(h.cancel) })
	for _, child := range children {
		a.log.InfoContext(ctx, "cancelling held subagent", "child_session_id", child)
		if err := backend.Cancel(ctx, child); err != nil {
			// The prompt answers at the cancel grace instead.
			a.log.WarnContext(ctx, "held subagent not cancelled", "child_session_id", child, "error", err)
		}
	}
	h.poke()
}

// awaitWork holds the prompt until the work it started has finished, then
// returns how the prompt ends: the stop reason of the root's last turn. A
// later prompt, session/cancel, the limit or a lost stream ends it sooner.
func (a *Agent) awaitWork(ctx context.Context, s *session, h *heldPrompt, sid string) turnEnd {
	var bound <-chan time.Time
	if a.holdLimit > 0 {
		t := time.NewTimer(a.holdLimit)
		defer t.Stop()
		bound = t.C
	}
	quiet := newQuietPeriod(a.holdQuiet)
	defer quiet.stop()
	checks := 0
	for {
		idle, why := a.work.Idle(h.work)
		quiet.follow(idle)
		select {
		case <-h.changed:
			quiet.restart() // a change to the work restarts the quiet period
		case <-quiet.C():
			quiet.fired()
			if end, ok := a.confirmIdle(ctx, s, h, idle, &checks); ok {
				return end
			}
		case end := <-s.turn:
			if end.err != nil {
				return end // the stream was lost
			}
		case <-h.handOff:
			return h.soFar()
		case <-bound:
			a.log.WarnContext(ctx, "held prompt reached its limit; later work reaches the editor out of turn",
				"limit", a.holdLimit, "waiting_on", why)
			return h.soFar()
		case <-ctx.Done():
			return a.interrupted(ctx, s, h, sid)
		}
	}
}

// confirmIdle checks with Crush, once the held work has looked finished for
// the quiet period, that none of its sessions is busy. It reports the end of
// the prompt when none is.
func (a *Agent) confirmIdle(ctx context.Context, s *session, h *heldPrompt, idle bool, checks *int) (turnEnd, bool) {
	if !idle {
		return turnEnd{}, false
	}
	if busy := a.restBusy(ctx, s, h); busy != "" {
		*checks++
		a.log.DebugContext(ctx, "held work still busy in crush", "busy_session_id", busy)
		return turnEnd{}, false
	}
	a.log.InfoContext(ctx, "held prompt settled", "rest_checks_busy", *checks, "held_children", len(a.work.Held(h.work)))
	return h.soFar(), true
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
// stream's account, which already shows the work finished.
func (a *Agent) restBusy(ctx context.Context, s *session, h *heldPrompt) string {
	backend := a.backend(s.cwd)
	if backend == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restCheckWait)
	defer cancel()
	for _, id := range a.work.Sessions(h.work) {
		busy, err := backend.SessionBusy(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "held session's state not read from crush", "busy_session_id", id, "error", err)
			continue
		}
		if busy {
			return id
		}
	}
	return ""
}

// interrupted settles a prompt whose context the ACP SDK cancelled. The SDK
// does that on session/cancel, when a newer prompt for the session registers,
// and when the editor disconnects; it does so before the bridge's handler for
// the cancel or the newer prompt runs, so the prompt waits briefly to learn
// which. A handed-off prompt answers with its stop reason so far, not
// cancelled (acp-go-sdk v0.20.0 agent.go L101–104; 08 Q11).
func (a *Agent) interrupted(ctx context.Context, s *session, h *heldPrompt, sid string) turnEnd {
	grace := time.NewTimer(cancelGrace)
	defer grace.Stop()
	select {
	case <-h.handOff:
		return h.soFar()
	case <-h.cancel:
	case <-a.editor.conn.Done():
		return turnEnd{reason: acp.StopReasonCancelled}
	case <-grace.C:
		a.log.WarnContext(ctx, "crush did not confirm the cancelled turn")
		return turnEnd{reason: acp.StopReasonCancelled}
	}
	return a.awaitCancelled(ctx, s, h, sid, grace.C)
}

// awaitCancelled waits, after session/cancel, until the root has no run in
// flight, the prompt's own run has ended, and each held child the cancel
// stopped has ended its run, or until grace fires. It does not wait for the
// children's reports: a cancelled child reports without starting a turn
// (08 Q3, Q4). ACP wants the updates Crush still has in flight before the
// cancelled response.
func (a *Agent) awaitCancelled(ctx context.Context, s *session, h *heldPrompt, sid string, grace <-chan time.Time) turnEnd {
	cancelled := turnEnd{reason: acp.StopReasonCancelled}
	for {
		if h.ownRunEnded() && !a.work.Busy(sid) && !a.anyBusy(h) {
			end := h.soFar()
			cancelled.provider, cancelled.model = end.provider, end.model
			return cancelled
		}
		select {
		case <-h.changed:
		case <-s.turn:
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
func (a *Agent) anyBusy(h *heldPrompt) bool {
	h.mu.Lock()
	children := append([]string(nil), h.cancelled...)
	h.mu.Unlock()
	return slices.ContainsFunc(children, a.work.Busy)
}
