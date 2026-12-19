package bridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// phase is where a session's turn is. session.mu guards it via session.turn.
type phase = turn.Phase

const (
	phaseIdle       = turn.PhaseIdle
	phaseExternal   = turn.PhaseExternal
	phaseRunning    = turn.PhaseRunning
	phaseHeld       = turn.PhaseHeld
	phaseCancelling = turn.PhaseCancelling
	phaseAnswering  = turn.PhaseAnswering
	phaseClosed     = turn.PhaseClosed
)

// prompt is one session/prompt call, and everything the call owns: a later
// prompt in the same session can never clear or complete it, and its own end
// can never be taken by an earlier prompt. The session guards the mutable
// fields with session.mu; the channels are made once and are safe to use
// without it.
type prompt struct {
	s      *session
	sid    string
	gen    uint64 // the prompt's number among the session's prompts
	reqKey string // ACP tap span ID for this prompt request, when seen by the tap
	before string // ID of the last user message read before the prompt began
	runID  string
	text   string

	// work is what the prompt holds for (hold.go).
	work *subagent.Hold

	// pending holds runner effects queued by external goroutines for
	// drivePrompt to drain. Guarded by s.mu.
	pending []turn.Effect

	// lost holds diagnostic state for lost-run logging and span attributes.
	// Guarded by s.mu.
	lost lostRunDiag

	notify         chan struct{} // wakes drivePrompt when pending has effects; capacity 1
	done           chan struct{} // closed when the Prompt call has returned
	closing        bool          // guards close(done) under s.mu
	cancelDone     chan struct{} // closed once drivePrompt finishes EffectCancelCrush
	cancelOnce     sync.Once
	cancelErr      error
	cancelDeadline time.Time // latest caller deadline for EffectCancelCrush; guarded by s.mu
}

func (a *Agent) newPrompt(s *session, sid, text string, work *subagent.Hold, runID string) *prompt {
	return &prompt{
		s:          s,
		sid:        sid,
		runID:      runID,
		text:       text,
		work:       work,
		notify:     make(chan struct{}, 1),
		done:       make(chan struct{}),
		cancelDone: make(chan struct{}),
	}
}

func (p *prompt) finishCancel(err error) {
	p.cancelOnce.Do(func() {
		p.cancelErr = err
		close(p.cancelDone)
	})
}

func (p *prompt) extendCancelDeadline(ctx context.Context) {
	dl, ok := ctx.Deadline()
	if !ok {
		return
	}
	p.s.mu.Lock()
	if dl.After(p.cancelDeadline) {
		p.cancelDeadline = dl
	}
	p.s.mu.Unlock()
}

func (p *prompt) cancelTimeout(fallback time.Duration) time.Duration {
	p.s.mu.Lock()
	dl := p.cancelDeadline
	p.s.mu.Unlock()
	if !dl.IsZero() {
		if rem := time.Until(dl); rem > fallback {
			return rem
		}
	}
	return fallback
}

func (p *prompt) enqueueLocked(effects ...turn.Effect) {
	if len(effects) == 0 {
		return
	}
	p.pending = append(p.pending, effects...)
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *prompt) ownRunState() (current bool, ended bool) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	if p.s.turn == nil || p.s.prompt != p {
		return false, false
	}
	return true, p.s.turn.Snapshot().OwnEnded
}

func (p *prompt) ownRunEnded() bool {
	current, ended := p.ownRunState()
	return !current || ended
}

func (p *prompt) stopped() bool {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	if p.s.turn == nil || p.s.prompt != p {
		return false
	}
	snap := p.s.turn.Snapshot()
	return snap.Phase == phaseCancelling || (snap.Phase == phaseAnswering && snap.End.Reason == turn.StopCancelled)
}

// beginPrompt makes p the session's prompt through turn.Machine.
func (s *session) beginPrompt(p *prompt, cfg turn.Config, rootBusy bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machineLocked(cfg)
	m.SetConfig(cfg)
	before := m.Snapshot().LastUser
	out := s.stepLocked(cfg, turn.EventPromptBegin{
		RunID:    p.runID,
		Text:     p.text,
		RootBusy: rootBusy,
	})
	for _, eff := range out.Effects {
		if rej, ok := eff.(turn.EffectBeginRejected); ok {
			switch {
			case errors.Is(rej.Err, turn.ErrClosed):
				return cmpOrErr(s.closed, errClosing)
			case errors.Is(rej.Err, turn.ErrDeleting):
				return errDeleting
			default:
				return rej.Err
			}
		}
	}
	snap := m.Snapshot()
	p.gen, p.before = snap.Gen, before
	s.prompt = p
	return nil
}

// promptPosted records that Crush accepted p.
func (s *session) promptPosted(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stepLocked(turn.Config{}, turn.EventPromptPosted{Gen: p.gen})
}

// runsLocally records that the bridge runs p's turn with a call of its own.
func (s *session) runsLocally(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stepLocked(turn.Config{}, turn.EventPromptLocal{Gen: p.gen})
}

// finishPrompt ends p's hold on the session, once its Prompt call is about to
// return. It does nothing to the session when a later prompt has replaced p.
func (s *session) finishPrompt(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt == p {
		s.stepLocked(turn.Config{}, turn.EventPromptFinished{Gen: p.gen})
		s.prompt = nil
	}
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

// takeSent reports whether user message messageID, with text text, is the echo
// of a steer, or of the editor's own prompt.
func (s *session) takeSent(text, messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machineLocked(turn.Config{})
	snap := m.Snapshot()
	if s.steeredIDs[messageID] {
		return true
	}
	if !snap.HasPrompt || snap.Local {
		return false
	}
	if snap.Echo != "" {
		return snap.Echo == messageID
	}
	out := s.stepLocked(turn.Config{}, turn.EventUserMessage{
		MessageID: messageID,
		Text:      text,
		Prompted:  true,
	})
	for _, eff := range out.Effects {
		if matched, ok := eff.(turn.EffectUserMessageMatched); ok {
			if matched.MatchedSteerID != 0 {
				if s.steeredIDs == nil {
					s.steeredIDs = map[string]bool{}
				}
				s.steeredIDs[messageID] = true
				return true
			}
			return matched.IsEcho
		}
	}
	return false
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
	out := s.stepLocked(turn.Config{}, turn.EventExternalWork{})
	if out.Transition == nil {
		return transition{}, false
	}
	return transition{from: out.Transition.From, to: out.Transition.To, cause: out.Transition.Cause}, true
}

// externalEnded records that the other client's turn ended. It reports whether
// the session was in one.
func (s *session) externalEnded(u *translate.Update) (transition, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.stepLocked(turn.Config{}, turn.EventExternalEnded{})
	if out.Transition == nil {
		return transition{}, false
	}
	return transition{from: out.Transition.From, to: out.Transition.To, cause: out.Transition.Cause, update: u}, true
}

// streamEnded records that the directory's event stream ended: another client's
// turn is over for good, since its remaining events were lost, and what the
// session knows may be out of date until it has caught up.
func (s *session) streamEnded() (transition, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.stepLocked(turn.Config{}, turn.EventStreamEnded{})
	if out.Transition == nil {
		return transition{}, false
	}
	return transition{from: out.Transition.From, to: out.Transition.To, cause: out.Transition.Cause}, true
}

// caughtUp records that the session's state was read again from Crush after the
// stream dropped.
func (s *session) caughtUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stepLocked(turn.Config{}, turn.EventCaughtUp{})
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
	snap := s.machineLocked(turn.Config{}).Snapshot()
	st := turnStatus{
		Phase:        snap.Phase,
		Posted:       snap.Posted,
		Stale:        snap.Stale,
		Own:          snap.Echo,
		Pending:      snap.Pending,
		Compacting:   snap.Compacting,
		Local:        snap.Local,
		History:      s.history,
		Root:         snap.Root,
		SteersClosed: snap.SteersClosed,
		prompt:       s.prompt,
		gen:          snap.Gen,
	}
	for _, k := range s.asks {
		st.Asks = append(st.Asks, askRef{k.kind, k.id, k.origin})
	}
	slices.SortFunc(st.Asks, func(a, b askRef) int {
		return strings.Compare(a.ID+"\x00"+a.Origin, b.ID+"\x00"+b.Origin)
	})
	return st
}

// status is session.status with RootBusy read from the subagent tracker.
func (a *Agent) status(id string, s *session) turnStatus {
	st := s.status()
	if a.work != nil {
		st.RootBusy = a.work.Busy(id)
	}
	return st
}

// steerable reports whether a steer can join the turn the session runs (ADR 24).
func (st turnStatus) steerable() bool {
	if len(st.Asks) > 0 || st.Stale || st.Compacting || st.SteersClosed || !st.RootBusy || !st.Root.TakesSteers() {
		return false
	}
	//exhaustive:enforce
	switch st.Phase {
	case phaseRunning:
		return st.Posted
	case phaseHeld:
		return true
	case phaseIdle, phaseExternal, phaseCancelling, phaseAnswering, phaseClosed:
	}
	return false
}

// active reports whether a prompt of this editor is in the session and its end
// is not decided: an update shown now reaches the editor before its response.
func (st turnStatus) active() bool { return st.Phase.PromptPhase() }
