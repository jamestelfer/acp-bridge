package bridge

import (
	"slices"
	"strings"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// phase is where a session's turn is. session.mu guards it.
type phase uint8

const (
	phaseIdle phase = iota // no turn this bridge knows of
	// phaseExternal is another Crush client's turn. The session is in it from
	// the first update that shows the turn until the turn ends, a prompt of this
	// editor starts, or the event stream ends. turnTrace records the turn as a
	// crush.turn span when the phase changes.
	phaseExternal
	phaseRunning    // this editor's prompt waits for its own run
	phaseHeld       // its own run ended; the prompt waits for the work it started (ADR 15)
	phaseCancelling // session/cancel, or the SDK cancelled the prompt; waiting for Crush to confirm
	// phaseAnswering is a prompt whose end is decided, until it returns. What it
	// showed is on its way to the editor and its response follows, so nothing
	// more is shown as its work.
	phaseAnswering
	phaseClosed // dropSession closed the session; no prompt begins and no transition leaves it
)

func (p phase) String() string {
	switch p {
	case phaseIdle:
		return "idle"
	case phaseExternal:
		return "external"
	case phaseRunning:
		return "running"
	case phaseHeld:
		return "held"
	case phaseCancelling:
		return "cancelling"
	case phaseAnswering:
		return "answering"
	case phaseClosed:
		return "closed"
	}
	return "unknown"
}

// promptPhase reports whether p is a phase in which a prompt of this editor is
// in the session and its end is not decided.
func (p phase) promptPhase() bool {
	return p == phaseRunning || p == phaseHeld || p == phaseCancelling
}

// prompt is one session/prompt call, and everything the call owns: a later
// prompt in the same session can never clear or complete it, and its own end
// can never be taken by an earlier prompt. The session guards the fields with
// session.mu; the channels are made once and are safe to use without it.
type prompt struct {
	s   *session
	gen uint64 // the prompt's number among the session's prompts

	text   string // the prompt as Crush stores it, until Crush echoes it back; then ""
	echo   string // the ID of that echo, the prompt's own user message
	posted bool   // Crush accepted the prompt: its run is in flight
	// before is the ID of the last user message read before the prompt began, which
	// is not the prompt's own, whatever its text.
	before string

	// run is the Crush run the prompt started (see run.go).
	run promptRun
	// local: the bridge runs the turn with a call of its own, whose return ends
	// it, rather than a Crush run. Set before the prompt waits, by its goroutine,
	// which reads it without the lock.
	local bool

	// root is whose turn the session runs, and userMessages the user messages
	// that were read for it, by ID.
	root         rootTurn
	queued       bool   // p began while another turn ran, so its own run waits behind that
	compacting   bool   // Crush compacts the session on its own
	sent         string // the prompt as Crush stores it; unlike text, kept
	userMessages map[string]bool
	steers       promptSteers

	// work is what the prompt holds for (hold.go).
	work      *subagent.Hold
	end       turnEnd  // how the prompt ends if it ends now
	ownEnded  bool     // the prompt's own run has ended
	ownLast   string   // the last message of the prompt's own run
	cancelled []string // held children that session/cancel stopped

	ended   chan turnEnd  // receives the own run's end, or a lost stream; capacity 1
	changed chan struct{} // receives when the held work may have changed; capacity 1
	resumed chan struct{} // receives when the event stream is back after a drop; capacity 1
	handOff chan struct{} // closed when a later prompt in the session takes over
	cancel  chan struct{} // closed on session/cancel
	done    chan struct{} // closed when the Prompt call has returned
	// Each channel is closed once, by whoever sets its flag under session.mu.
	handing, stopping, closing bool
}

func (a *Agent) newPrompt(s *session, text string, work *subagent.Hold, runID string) *prompt {
	return &prompt{
		s:       s,
		text:    text,
		sent:    text,
		run:     promptRun{id: runID, grace: a.timing.FinishGrace, finishes: map[string]turnEnd{}},
		work:    work,
		end:     turnEnd{reason: acp.StopReasonEndTurn},
		ended:   make(chan turnEnd, 1),
		changed: make(chan struct{}, 1),
		resumed: make(chan struct{}, 1),
		handOff: make(chan struct{}),
		cancel:  make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// poke wakes the prompt to look at its work again.
func (p *prompt) poke() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// streamResumed tells the prompt that the event stream dropped and is back, so
// its run may have ended unseen.
func (p *prompt) streamResumed() {
	select {
	case p.resumed <- struct{}{}:
	default:
	}
}

// soFar returns how the prompt ends if it ends now.
func (p *prompt) soFar() turnEnd {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.end
}

func (p *prompt) ownRunEnded() bool {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.ownEnded
}

// beginPrompt makes p the session's prompt: the session is running it from here
// until finishPrompt. A prompt that replaces another before that one returned
// is the session's prompt from now on; the earlier one can no longer change it.
// rootBusy is whether the stream shows a run in the session already: p's own
// run then waits behind it.
func (s *session) beginPrompt(p *prompt, rootBusy bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.phase == phaseClosed:
		return cmpOrErr(s.closed, errClosing)
	case s.deleting:
		return errDeleting
	}
	s.gens++
	p.gen, p.before = s.gens, s.lastUser
	if rootBusy || s.phase == phaseExternal {
		p.queued = true
		if !s.ended {
			p.root = rootOther
		}
	}
	s.prompt, s.phase = p, phaseRunning
	return nil
}

// promptPosted records that Crush accepted p.
func (s *session) promptPosted(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.posted = true
}

// runsLocally records that the bridge runs p's turn with a call of its own.
func (s *session) runsLocally(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.local = true
}

// finishPrompt ends p's hold on the session, once its Prompt call is about to
// return. It does nothing to the session when a later prompt has replaced p.
func (s *session) finishPrompt(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.run.timer != nil {
		p.run.timer.Stop()
	}
	p.run.ended = true
	if s.steersOverLocked(p) {
		s.forgetSteersLocked(p.gen)
	}
	if s.prompt == p {
		s.prompt = nil
		if s.phase != phaseClosed {
			s.phase = phaseIdle
		}
	}
}

// answering records that p's end is decided, and reports whether Crush accepted
// p. It leaves the session alone when a later prompt has replaced p, or the
// session is closed.
func (s *session) answering(p *prompt) (posted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt == p && s.phase.promptPhase() {
		s.phase = phaseAnswering
	}
	return p.posted
}

// closeDone tells a prompt that waits for p to return that it has.
func (s *session) closeDone(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !p.closing {
		p.closing = true
		close(p.done)
	}
}

// currentPrompt returns the prompt in the session, or nil.
func (s *session) currentPrompt() *prompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prompt
}

// end completes the session's waiting prompt. It does nothing when no prompt
// waits, or when an end is already pending.
func (s *session) end(e turnEnd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt != nil {
		sendEnd(s.prompt, e)
	}
}

func sendEnd(p *prompt, e turnEnd) {
	select {
	case p.ended <- e:
	default:
	}
}

// holdLocked records that p's own run ended and the prompt is held for its
// work, unless it failed or was replaced. The caller holds s.mu.
func (s *session) holdLocked(p *prompt, end turnEnd) {
	if s.prompt == p && s.phase == phaseRunning && end.err == nil {
		s.phase = phaseHeld
	}
}

// interrupt records that the SDK cancelled p's context.
func (s *session) interrupt(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt == p && s.phase.promptPhase() {
		s.phase = phaseCancelling
	}
}

// handOffPrompt tells the prompt in the session, if there is one, that a later
// prompt takes over, and returns it. A prompt that a cancel stopped is not
// handed off.
func (s *session) handOffPrompt() *prompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p != nil && !p.handing {
		p.handing = true
		close(p.handOff)
	}
	return p
}

// cancelPrompt records session/cancel for the session's prompt, if it has one,
// and returns it. The prompt is not handed off afterwards.
func (s *session) cancelPrompt() *prompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p == nil {
		return nil
	}
	p.handing = true // a cancelled prompt is not handed off
	if s.phase.promptPhase() {
		s.phase = phaseCancelling
	}
	return p
}

// stopPrompt records the held children session/cancel stopped, then tells p it
// was cancelled: the prompt waits for those children's runs to end, so they
// are recorded before it is told.
func (s *session) stopPrompt(p *prompt, children []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.cancelled = append(p.cancelled, children...)
	if !p.stopping {
		p.stopping = true
		close(p.cancel)
	}
}

// stopped reports whether session/cancel stopped p.
func (p *prompt) stopped() bool {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.stopping
}

// cancelledChildren returns the held children session/cancel stopped.
func (p *prompt) cancelledChildren() []string {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return slices.Clone(p.cancelled)
}

// takeSent reports whether user message messageID, with text text, is the echo
// of a steer, or of the editor's own prompt. The first message that matches the
// prompt is its echo.
func (s *session) takeSent(text, messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steered[messageID] || s.takeSentLocked(text, messageID)
}

func (s *session) takeSentLocked(text, messageID string) bool {
	p := s.prompt
	if p == nil || p.local {
		return false // a compaction is not echoed
	}
	if p.echo != "" {
		return p.echo == messageID
	}
	if p.text != text || text == "" && p.queued {
		return false // any client's skill without arguments has no text
	}
	p.text, p.echo = "", messageID
	return true
}

// noteRootTurn records how a later turn in the root ended, in its message
// messageID, such as the turn a subagent's report started. The held prompt
// answers with the last one.
func (s *session) noteRootTurn(end turnEnd, messageID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.prompt; p != nil && p.ownEnded && messageID != p.ownLast {
		p.end = end
	}
}

// transition is a change of a session's phase, passed to turnTrace once the
// session's lock is released. The state machine decides nothing from the spans
// the observer keeps.
type transition struct {
	from, to phase
	cause    string
	update   *translate.Update // the update that caused it, when one did
}

// What ends or abandons an external turn, for the spans' ended_by or reason.
const (
	causeTurnEnded    = "turn ended"
	causeStreamEnded  = "stream ended"
	causePromptBegan  = "a prompt started"
	causeExternalWork = "another client's turn began"
)

// externalWork records that another client's turn is under way, when it is the
// first sign of one. It reports whether the session moved from idle to external.
func (s *session) externalWork() (transition, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != phaseIdle {
		return transition{}, false
	}
	s.phase = phaseExternal
	return transition{from: phaseIdle, to: phaseExternal, cause: causeExternalWork}, true
}

// externalEnded records that the other client's turn ended. It reports whether
// the session was in one.
func (s *session) externalEnded(u *translate.Update) (transition, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != phaseExternal {
		return transition{}, false
	}
	s.phase = phaseIdle
	return transition{from: phaseExternal, to: phaseIdle, cause: causeTurnEnded, update: u}, true
}

// streamEnded records that the directory's event stream ended: another client's
// turn is over for good, since its remaining events were lost, and what the
// session knows may be out of date until it has caught up.
func (s *session) streamEnded() (transition, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = true
	s.ended = false // another may have begun unseen
	if s.phase != phaseExternal {
		return transition{}, false
	}
	s.phase = phaseIdle
	return transition{from: phaseExternal, to: phaseIdle, cause: causeStreamEnded}, true
}

// caughtUp records that the session's state was read again from Crush after the
// stream dropped.
func (s *session) caughtUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = false
}

// turnStatus is a snapshot of where a session's turn is, read under one lock.
type turnStatus struct {
	Phase phase
	// Posted: the prompt reached Crush, so its run is in flight until its
	// run_complete.
	Posted bool
	// RootBusy: Crush has a run in flight in the session, from any client. The
	// session cannot know; the Agent fills it in from the subagent tracker.
	RootBusy bool
	// Asks are the permission requests and question batches pending in the
	// session, by registration.
	Asks []askRef
	// Stale: the event stream dropped and the session has not caught up since.
	Stale bool
	// Own is the ID of the prompt's own user message, once Crush echoed it, and
	// Pending its text while it has not.
	Own, Pending string
	// Compacting: Crush compacts the session, on its own or for /compact.
	Compacting bool
	// Local: the bridge runs the prompt's turn with a call of its own.
	Local bool
	// History is how many stored messages are from before the bridge attached.
	History int
	// Root is whose turn the session runs.
	Root rootTurn
	// SteersClosed: the prompt takes no more steers.
	SteersClosed bool

	prompt *prompt
	gen    uint64 // prompts begun in the session
}

// askRef names a pending ask.
type askRef struct {
	Kind   askKind
	ID     string
	Origin string
}

// status returns a snapshot of the session's turn.
func (s *session) status() turnStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *session) statusLocked() turnStatus {
	st := turnStatus{Phase: s.phase, Stale: s.stale, History: s.history, prompt: s.prompt, gen: s.gens}
	if p := s.prompt; p != nil {
		st.Posted, st.Own, st.Pending, st.Local = p.posted, p.echo, p.text, p.local
		st.Compacting, st.Root, st.SteersClosed = p.local || p.compacting, p.root, p.steers.closed
	}
	for _, k := range s.asks {
		st.Asks = append(st.Asks, askRef{k.kind, k.id, k.origin})
	}
	slices.SortFunc(st.Asks, func(a, b askRef) int {
		return strings.Compare(a.ID+"\x00"+a.Origin, b.ID+"\x00"+b.Origin)
	})
	return st
}

// status is session.status with RootBusy read from the subagent tracker. The
// two reads are not atomic with each other, as awaitCancelled's never were.
func (a *Agent) status(id string, s *session) turnStatus {
	st := s.status()
	st.RootBusy = a.work.Busy(id)
	return st
}

// steerable reports whether a steer can join the turn the session runs (ADR 24):
// the prompt, a subagent's report or an earlier steer started it, and no question
// or permission waits on the editor. The turn must show itself running: one that
// ended while the event stream was down does not. Another client's turn never
// takes one, nor does a run Crush has queued behind it.
func (st turnStatus) steerable() bool {
	if len(st.Asks) > 0 || st.Stale || st.Compacting || st.SteersClosed || !st.RootBusy || !st.Root.takesSteers() {
		return false
	}
	switch st.Phase {
	case phaseRunning:
		return st.Posted // the own run is in flight from POST to its run_complete
	case phaseHeld:
		return true // a report turn, or a steered one
	case phaseIdle, phaseExternal, phaseCancelling, phaseAnswering, phaseClosed:
	}
	return false
}

// active reports whether a prompt of this editor is in the session and its end
// is not decided: an update shown now reaches the editor before its response.
func (st turnStatus) active() bool { return st.Phase.promptPhase() }
