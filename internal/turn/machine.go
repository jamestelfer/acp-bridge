package turn

import "slices"

// Default policy thresholds applied when Config fields are <= 0.
const (
	defaultMaxUncheckedSteer  = 5
	defaultLostRunQuietChecks = 1
)

// Rejection and decision reason constants returned in Outcome.Reason and
// Effect.Reason for diagnostic logging.
const (
	reasonUnknownEvent           = "unknown_event"
	reasonNoPrompt               = "no_active_prompt"
	reasonSessionClosed          = "session_closed"
	reasonSessionDeleting        = "session_deleting"
	reasonStaleGen               = "stale_prompt_gen"
	reasonStaleFence             = "stale_fence"
	reasonRunAlreadyEnded        = "run_already_ended"
	reasonRunIDMismatch          = "run_id_mismatch"
	reasonUnknownFinish          = "unknown_finish_message"
	reasonNotActive              = "prompt_not_active"
	reasonNotIdle                = "not_idle"
	reasonNotExternal            = "not_external"
	reasonNotHeld                = "not_held"
	reasonNotRunning             = "not_running"
	reasonNotCancelling          = "not_cancelling"
	reasonAlreadyCancelling      = "already_cancelling"
	reasonLocalPrompt            = "local_prompt"
	reasonOwnRunEnded            = "own_run_ended"
	reasonSteersInFlight         = "steers_in_flight"
	reasonLookupsActive          = "active_lookups"
	reasonWorkChanged            = "work_changed"
	reasonBusyInCrush            = "busy_in_crush"
	reasonSteerRecheck           = "steer_recheck"
	reasonNotSteerable           = "not_steerable"
	reasonWrongTargetGen         = "wrong_target_gen"
	reasonIgnoredUserMessage     = "ignored_user_message"
	reasonDuplicateUserMessage   = "duplicate_user_message"
	reasonEmptyToolCallID        = "empty_tool_call_id"
	reasonHoldSettled            = "hold_settled"
	reasonHoldLimit              = "hold_limit"
	reasonHandOff                = "hand_off"
	reasonCancelConfirmed        = "cancel_confirmed"
	reasonCancelGrace            = "cancel_grace"
	reasonDisconnect             = "disconnect"
	reasonStreamEnded            = "stream_ended"
	reasonStreamEndedAwaitSteers = "stream_ended_await_steers"
	reasonOwnRunFailed           = "own_run_failed"
	reasonLostRunBusyOrFailed    = "lost_run_busy_or_failed"
	reasonLostRunSettled         = "lost_run_settled"
	reasonLostRunUnconfirmed     = "lost_run_unconfirmed"
	reasonLostRunConfirmed       = "lost_run_confirmed"
)

// Transition cause constants recorded in Transition.Cause.
const (
	causePromptBegan      = "a prompt started"
	causePromptFinished   = "prompt finished"
	causeOwnRunEnded      = "own run ended"
	causeExternalWork     = "another client's turn began"
	causeTurnEnded        = "turn ended"
	causeStreamEnded      = "stream ended"
	causeContextCancelled = "context cancelled"
	causeCancel           = "session cancelled"
	causeDisconnect       = "editor disconnected"
	causeAnswering        = "answering prompt"
	causeSessionClosed    = "session closed"
)

// Machine is the pure, single-threaded turn lifecycle state machine for one
// ACP session.
type Machine struct {
	cfg       Config
	phase     Phase
	gens      uint64
	stale     bool
	deleting  bool
	closedErr error
	lastUser  string
	rootEnded bool

	prompt    *promptState
	unread    []unreadSteer
	steered   map[string]bool
	childOpen map[string]uint64
}

type steerWaitPurpose uint8

const (
	steerWaitNone steerWaitPurpose = iota
	steerWaitAnswer
	steerWaitLostRun
	steerWaitCancel
	steerWaitContextCancel
	steerWaitDisconnect
)

type promptState struct {
	gen          uint64
	text         string
	sent         string
	echo         string
	before       string
	posted       bool
	local        bool
	queued       bool
	compacting   bool
	root         RootTurn
	userMessages map[string]bool

	run    runState
	steers steerState

	workRev       uint64
	attempt       uint64
	end           End
	ownEnded      bool
	ownLast       string
	holdIdle      bool
	waitingOn     string
	rootBusy      bool
	activeLookups int
	busyChildren  []string

	quietRunning         bool
	quietFence           Fence
	holdLimitRunning     bool
	holdLimitFence       Fence
	busyCheck            *Fence
	busyCheckSteersBegun uint64
	busyChecks           int

	handedOff             bool
	cancelling            bool
	cancelByEvent         bool
	disconnecting         bool
	steerWait             steerWaitPurpose
	steerWaitExpiredBegun uint64
	steerWaitFence        Fence
	pendingAnswer         *End
	cancelGrace           bool
	cancelFence           Fence
	rootCancelPending     bool
	rootCancelFence       Fence
	cancelledKids         []string

	failedOwnEnd *End

	lostRunActive     bool
	lostRunIdleStreak int
	lostRunFence      Fence
	lostRunConfirming bool
	lostRunCancelling bool
	lostRunStored     bool
}

func normalizeConfig(cfg Config) Config {
	if cfg.MaxUncheckedSteer <= 0 {
		cfg.MaxUncheckedSteer = defaultMaxUncheckedSteer
	}
	if cfg.LostRunQuietChecks <= 0 {
		cfg.LostRunQuietChecks = defaultLostRunQuietChecks
	}
	return cfg
}

// NewMachine constructs a new turn state machine with the given policy config.
func NewMachine(cfg Config) *Machine {
	return &Machine{
		cfg:       normalizeConfig(cfg),
		phase:     PhaseIdle,
		steered:   map[string]bool{},
		childOpen: map[string]uint64{},
	}
}

// SetConfig updates the machine's policy thresholds.
func (m *Machine) SetConfig(cfg Config) {
	m.cfg = normalizeConfig(cfg)
}

// Phase returns the machine's current turn phase.
func (m *Machine) Phase() Phase {
	return m.phase
}

// Snapshot returns a read-only view of the machine's current state.
func (m *Machine) Snapshot() Snapshot {
	snap := Snapshot{
		Phase:     m.phase,
		Gen:       m.gens,
		Stale:     m.stale,
		Deleting:  m.deleting,
		HasPrompt: m.prompt != nil,
		LastUser:  m.lastUser,
	}
	if p := m.prompt; p != nil {
		snap.WorkRev = p.workRev
		snap.Posted = p.posted
		snap.Local = p.local
		snap.OwnEnded = p.ownEnded
		snap.Echo = p.echo
		snap.Pending = p.text
		snap.Compacting = p.local || p.compacting
		snap.Root = p.root
		snap.SteersClosed = p.steers.closed || p.lostRunConfirming || p.lostRunCancelling
		snap.End = p.end
	}
	return snap
}

// HasOpenChildCall reports whether toolCallID is currently tracked as open.
func (m *Machine) HasOpenChildCall(toolCallID string) bool {
	_, ok := m.childOpen[toolCallID]
	return ok
}

// Step processes a single typed Event and returns the pure Outcome.
//
//nolint:gocyclo // exhaustive sum-type dispatch for turn.Event (enforced by gochecksumtype)
func (m *Machine) Step(ev Event) Outcome {
	switch e := ev.(type) {
	case EventPromptBegin:
		return m.stepPromptBegin(e)
	case EventPromptPosted:
		return m.stepPromptPosted(e)
	case EventPromptLocal:
		return m.stepPromptLocal(e)
	case EventPromptFinished:
		return m.stepPromptFinished(e)
	case EventFinishRecorded:
		return m.stepFinishRecorded(e)
	case EventRunCompleted:
		return m.stepRunCompleted(e)
	case EventStoredSettled:
		return m.stepStoredSettled(e)
	case EventLocalSettled:
		return m.stepLocalSettled(e)
	case EventRootTurnEnded:
		return m.stepRootTurnEnded(e)
	case EventWorkChanged:
		return m.stepWorkChanged(e)
	case EventBusyCheckResult:
		return m.stepBusyCheckResult(e)
	case EventSteerBegin:
		return m.stepSteerBegin(e)
	case EventSteerSent:
		return m.stepSteerSent(e)
	case EventSteerDropped:
		return m.stepSteerDropped(e)
	case EventUserMessage:
		return m.stepUserMessage(e)
	case EventCompactionChanged:
		return m.stepCompactionChanged(e)
	case EventMissedTurnEnd:
		return m.stepMissedTurnEnd(e)
	case EventChildCallOpened:
		return m.stepChildCallOpened(e)
	case EventChildCallClosed:
		return m.stepChildCallClosed(e)
	case EventTimerFired:
		return m.stepTimerFired(e)
	case EventHandOff:
		return m.stepHandOff(e)
	case EventCancel:
		return m.stepCancel(e)
	case EventRootCancelDone:
		return m.stepRootCancelDone(e)
	case EventContextCancelled:
		return m.stepContextCancelled(e)
	case EventDisconnect:
		return m.stepDisconnect(e)
	case EventStreamEnded:
		return m.stepStreamEnded(e)
	case EventStreamResumed:
		return m.stepStreamResumed()
	case EventCaughtUp:
		m.stale = false
		return Outcome{}
	case EventSessionDeleting:
		m.deleting = true
		return Outcome{}
	case EventSessionDeleteAborted:
		m.deleting = false
		return Outcome{}
	case EventSessionClosed:
		return m.stepSessionClosed(e)
	case EventExternalWork:
		return m.stepExternalWork()
	case EventExternalEnded:
		return m.stepExternalEnded()
	case EventLostRunCheckResult:
		return m.stepLostRunCheckResult(e)
	case EventLostRunConfirmResult:
		return m.stepLostRunConfirmResult(e)
	case EventLostRunCancelResult:
		return m.stepLostRunCancelResult(e)
	}
	return Outcome{Reason: reasonUnknownEvent}
}

func (m *Machine) stepPromptBegin(ev EventPromptBegin) Outcome {
	if m.phase == PhaseClosed {
		err := m.closedErr
		if err == nil {
			err = ErrClosed
		}
		return Outcome{
			Effects: []Effect{EffectBeginRejected{Err: err, Reason: reasonSessionClosed}},
			Reason:  reasonSessionClosed,
		}
	}
	if m.deleting {
		return Outcome{
			Effects: []Effect{EffectBeginRejected{Err: ErrDeleting, Reason: reasonSessionDeleting}},
			Reason:  reasonSessionDeleting,
		}
	}
	prev := m.phase
	m.gens++
	p := &promptState{
		gen:      m.gens,
		text:     ev.Text,
		sent:     ev.Text,
		before:   m.lastUser,
		local:    ev.Local,
		rootBusy: ev.RootBusy,
		run:      runState{id: ev.RunID, finishes: map[string]End{}},
		end:      End{Reason: StopEndTurn},
	}
	if ev.RootBusy || prev == PhaseExternal {
		p.queued = true
		if !m.rootEnded {
			p.root = RootOther
		}
	}
	m.prompt = p
	m.phase = PhaseRunning
	return Outcome{Transition: transitionIfChanged(prev, PhaseRunning, causePromptBegan)}
}

func (m *Machine) stepPromptPosted(ev EventPromptPosted) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	m.prompt.posted = true
	return Outcome{}
}

func (m *Machine) stepPromptLocal(ev EventPromptLocal) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	m.prompt.local = true
	return Outcome{}
}

func (m *Machine) stepPromptFinished(ev EventPromptFinished) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	p := m.prompt
	effects := m.cancelAllTimers(p)
	p.run.ended = true
	if m.steersOver(p) {
		if ids := m.forgetSteers(p.gen); len(ids) > 0 {
			effects = append(effects, EffectForgetSteers{SteerIDs: ids})
		}
	}
	for id, ownerGen := range m.childOpen {
		if ownerGen == p.gen {
			m.childOpen[id] = 0
		}
	}
	m.prompt = nil
	prev := m.phase
	if m.phase != PhaseClosed {
		m.phase = PhaseIdle
	}
	return Outcome{
		Effects:    effects,
		Transition: transitionIfChanged(prev, m.phase, causePromptFinished),
	}
}

func (m *Machine) stepChildCallOpened(ev EventChildCallOpened) Outcome {
	if ev.ToolCallID == "" {
		return Outcome{Reason: reasonEmptyToolCallID}
	}
	gen := ev.Gen
	if gen == 0 && m.prompt != nil && m.phase.PromptPhase() {
		gen = m.prompt.gen
	}
	m.childOpen[ev.ToolCallID] = gen
	return Outcome{}
}

func (m *Machine) stepChildCallClosed(ev EventChildCallClosed) Outcome {
	if ev.ToolCallID == "" {
		return Outcome{Reason: reasonEmptyToolCallID}
	}
	delete(m.childOpen, ev.ToolCallID)
	return Outcome{}
}

func (m *Machine) stepWorkChanged(ev EventWorkChanged) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if !m.phase.PromptPhase() {
		return Outcome{Reason: reasonNotActive}
	}
	p := m.prompt
	p.holdIdle = ev.Idle
	p.waitingOn = ev.WaitingOn
	p.rootBusy = ev.RootBusy
	p.activeLookups = ev.ActiveLookups
	p.busyChildren = slices.Clone(ev.BusyChildren)

	var preEffects []Effect
	if ev.Relevant {
		p.workRev++
		p.busyCheck = nil
		if p.lostRunActive {
			p.lostRunIdleStreak = 0
			if p.steerWait == steerWaitLostRun {
				preEffects = append(preEffects, m.abortLostRunSteerWait(p)...)
			}
		}
	}

	if m.phase == PhaseCancelling {
		return m.stepWorkChangedCancelling(p, preEffects)
	}
	if m.phase != PhaseHeld {
		return Outcome{Effects: preEffects}
	}

	return m.stepWorkChangedHeld(p, ev.Relevant, preEffects)
}

func (m *Machine) stepWorkChangedCancelling(p *promptState, preEffects []Effect) Outcome {
	if p.cancelByEvent && !p.disconnecting && p.steerWait == steerWaitNone {
		if added := p.addCancelChildren(p.busyChildren); len(added) > 0 {
			preEffects = append(preEffects, EffectCancelChildren{ChildTargets: added})
		}
	}
	out := m.checkCancelComplete(p, p.busyChildren)
	out.Effects = append(preEffects, out.Effects...)
	return out
}

func (m *Machine) stepWorkChangedHeld(p *promptState, relevant bool, effects []Effect) Outcome {
	effectivelyIdle := p.holdIdle && p.activeLookups == 0
	if !effectivelyIdle {
		if p.quietRunning {
			p.quietRunning = false
			effects = append(effects, EffectCancelTimer{Kind: TimerHoldQuiet, Fence: p.quietFence})
		}
		return Outcome{Effects: effects}
	}
	if !p.quietRunning {
		if p.busyCheck == nil && p.steers.posting == 0 {
			effects = append(effects, m.scheduleQuiet(p))
		}
		return Outcome{Effects: effects}
	}
	if relevant {
		effects = append(effects, m.scheduleQuiet(p))
	}
	return Outcome{Effects: effects}
}

func (m *Machine) stepBusyCheckResult(ev EventBusyCheckResult) Outcome {
	if out, rejected := m.validateBusyCheckFence(ev.Fence); rejected {
		return out
	}
	p := m.prompt
	p.busyCheck = nil

	p.holdIdle = ev.Idle
	p.waitingOn = ev.WaitingOn
	p.rootBusy = ev.RootBusy
	p.activeLookups = ev.ActiveLookups

	if ev.BusyID != "" {
		p.busyChecks++
		p.steers.unchecked = 0
		return Outcome{Effects: m.rescheduleQuietIfIdle(p), Reason: reasonBusyInCrush}
	}
	if m.shouldRecheckSteer(p, ev.Failed) {
		return Outcome{Effects: m.rescheduleQuietIfIdle(p), Reason: reasonSteerRecheck}
	}
	if out, blocked := m.checkBusyCheckCommitGuards(p, ev); blocked {
		return out
	}

	p.steers.closed = true
	p.steers.settled = !ev.Failed
	return m.commitAnswer(p, p.commitEnd(), reasonHoldSettled)
}

func (m *Machine) validateBusyCheckFence(fence Fence) (Outcome, bool) {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}, true
	}
	if m.phase != PhaseHeld {
		return Outcome{Reason: reasonNotHeld}, true
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}, true
	}
	if fence.WorkRev != p.workRev {
		var effects []Effect
		if !p.quietRunning && p.busyCheck == nil {
			effects = m.rescheduleQuietIfIdle(p)
		}
		return Outcome{Effects: effects, Reason: reasonWorkChanged}, true
	}
	if p.busyCheck == nil || fence.Attempt != p.busyCheck.Attempt {
		return Outcome{Reason: reasonStaleFence}, true
	}
	return Outcome{}, false
}

func (m *Machine) checkBusyCheckCommitGuards(p *promptState, ev EventBusyCheckResult) (Outcome, bool) {
	if !ev.Idle {
		return Outcome{Reason: reasonNotIdle}, true
	}
	if ev.ActiveLookups > 0 {
		return Outcome{Reason: reasonLookupsActive}, true
	}
	if p.steers.posting > 0 {
		return Outcome{Reason: reasonSteersInFlight}, true
	}
	if p.steers.begun != p.busyCheckSteersBegun {
		return Outcome{Effects: []Effect{m.scheduleQuiet(p)}, Reason: reasonWorkChanged}, true
	}
	return Outcome{}, false
}

func (m *Machine) rescheduleQuietIfIdle(p *promptState) []Effect {
	if p.holdIdle && p.activeLookups == 0 && p.steers.posting == 0 {
		return []Effect{m.scheduleQuiet(p)}
	}
	return nil
}

func (m *Machine) stepTimerFired(ev EventTimerFired) Outcome {
	//exhaustive:enforce
	switch ev.Kind {
	case TimerFinishGrace:
		return m.stepFinishGraceFired(ev.Fence)
	case TimerHoldQuiet:
		return m.stepHoldQuietFired(ev.Fence)
	case TimerHoldLimit:
		return m.stepHoldLimitFired(ev.Fence)
	case TimerCancelGrace:
		return m.stepCancelGraceFired(ev.Fence)
	case TimerSteerWait:
		return m.stepSteerWaitFired(ev.Fence)
	case TimerLostRunCheck:
		return m.stepLostRunTimerFired(ev.Fence)
	}
	return Outcome{Reason: reasonUnknownEvent}
}

func (m *Machine) stepHoldQuietFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseHeld {
		return Outcome{Reason: reasonNotHeld}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.quietRunning || fence != p.quietFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.quietRunning = false
	if !p.holdIdle {
		return Outcome{Reason: reasonNotIdle}
	}
	if p.activeLookups > 0 {
		return Outcome{Reason: reasonLookupsActive}
	}
	if p.steers.posting > 0 {
		return Outcome{Reason: reasonSteersInFlight}
	}
	checkFence := p.nextFence()
	p.busyCheck = &checkFence
	p.busyCheckSteersBegun = p.steers.begun
	return Outcome{Effects: []Effect{EffectRunBusyCheck{Fence: checkFence}}}
}

func (m *Machine) stepHoldLimitFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseHeld {
		return Outcome{Reason: reasonNotHeld}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.holdLimitRunning || fence != p.holdLimitFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.holdLimitRunning = false
	return m.commitAnswer(p, p.commitEnd(), reasonHoldLimit)
}

func (m *Machine) stepHandOff(ev EventHandOff) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !m.phase.PromptPhase() {
		return Outcome{Reason: reasonNotActive}
	}
	p := m.prompt
	if p.cancelByEvent || p.disconnecting {
		return Outcome{Reason: reasonAlreadyCancelling}
	}
	p.handedOff = true
	return m.commitAnswer(p, p.commitEnd(), reasonHandOff)
}

func (m *Machine) stepContextCancelled(ev EventContextCancelled) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !m.phase.PromptPhase() {
		return Outcome{Reason: reasonNotActive}
	}
	p := m.prompt
	if p.cancelling {
		return Outcome{Reason: reasonAlreadyCancelling}
	}
	prev := m.phase
	p.cancelling = true
	p.steers.closed = true
	effects := m.cancelHoldAndLostTimers(p)
	m.phase = PhaseCancelling

	if p.steers.posting > 0 && !p.steerWaitDone() {
		effects = append(effects, m.ensureSteerWait(p, steerWaitContextCancel)...)
	} else {
		effects = append(effects, m.scheduleCancelGrace(p))
	}
	return Outcome{
		Effects:    effects,
		Transition: transitionIfChanged(prev, PhaseCancelling, causeContextCancelled),
	}
}

func (m *Machine) stepCancel(ev EventCancel) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !m.phase.PromptPhase() {
		return Outcome{Reason: reasonNotActive}
	}
	p := m.prompt
	if p.cancelByEvent {
		return Outcome{Reason: reasonAlreadyCancelling}
	}
	prev := m.phase
	hadLostRunCancel := p.lostRunCancelling
	p.cancelling = true
	p.steers.closed = true
	p.rootBusy = ev.RootBusy
	p.busyChildren = slices.Clone(ev.BusyChildren)
	p.cancelledKids = slices.Clone(ev.BusyChildren)
	effects := m.cancelHoldAndLostTimers(p)
	m.phase = PhaseCancelling
	if hadLostRunCancel && p.run.complete != nil && !p.run.ended {
		out := m.resumeRetainedCompletion(p)
		effects = append(effects, out.Effects...)
	}
	p.cancelByEvent = true

	if p.steers.posting > 0 && !p.steerWaitDone() {
		effects = append(effects, m.ensureSteerWait(p, steerWaitCancel)...)
		return Outcome{
			Effects:    effects,
			Transition: transitionIfChanged(prev, PhaseCancelling, causeCancel),
		}
	}
	return m.issueCancel(p, prev, effects, causeCancel)
}

func (m *Machine) stepDisconnect(ev EventDisconnect) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if ev.Gen != 0 && ev.Gen != m.prompt.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !m.phase.PromptPhase() {
		return Outcome{Reason: reasonNotActive}
	}
	p := m.prompt
	prev := m.phase
	p.cancelling = true
	p.disconnecting = true
	p.steers.closed = true
	p.rootBusy = ev.RootBusy
	p.busyChildren = slices.Clone(ev.BusyChildren)
	p.cancelledKids = slices.Clone(ev.BusyChildren)
	effects := m.cancelHoldAndLostTimers(p)
	if p.cancelGrace {
		p.cancelGrace = false
		effects = append(effects, EffectCancelTimer{Kind: TimerCancelGrace, Fence: p.cancelFence})
	}
	m.phase = PhaseCancelling

	if p.steers.posting > 0 && !p.steerWaitDone() {
		effects = append(effects, m.ensureSteerWait(p, steerWaitDisconnect)...)
		return Outcome{
			Effects:    effects,
			Transition: transitionIfChanged(prev, PhaseCancelling, causeDisconnect),
		}
	}
	return m.finishDisconnect(p, prev, effects)
}

func (m *Machine) stepCancelGraceFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseCancelling {
		return Outcome{Reason: reasonNotCancelling}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.cancelGrace || fence != p.cancelFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.cancelGrace = false
	return m.commitAnswer(p, End{Reason: StopCancelled}, reasonCancelGrace)
}

func (m *Machine) stepSteerWaitFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseCancelling && m.phase != PhaseAnswering && m.phase != PhaseRunning {
		return Outcome{Reason: reasonNotCancelling}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if p.steerWait == steerWaitNone || fence != p.steerWaitFence {
		return Outcome{Reason: reasonStaleFence}
	}
	purpose := p.steerWait
	p.steerWait = steerWaitNone
	p.steerWaitExpiredBegun = p.steers.begun
	return m.proceedAfterSteerWait(p, purpose, nil)
}

func (m *Machine) proceedAfterSteerWait(p *promptState, purpose steerWaitPurpose, effects []Effect) Outcome {
	//exhaustive:enforce
	switch purpose {
	case steerWaitAnswer:
		if p.pendingAnswer != nil {
			end := *p.pendingAnswer
			p.pendingAnswer = nil
			effects = append(effects, EffectFlushAndAnswer{Gen: p.gen, End: end})
		}
		return Outcome{Effects: effects}
	case steerWaitLostRun:
		return m.authorizeLostRunCancel(p, effects)
	case steerWaitDisconnect:
		return m.finishDisconnect(p, m.phase, effects)
	case steerWaitCancel:
		return m.issueCancel(p, m.phase, effects, causeCancel)
	case steerWaitContextCancel:
		effects = append(effects, m.scheduleCancelGrace(p))
		return Outcome{Effects: effects}
	case steerWaitNone:
		return Outcome{Effects: effects}
	}
	return Outcome{Effects: effects}
}

func (m *Machine) issueCancel(p *promptState, prev Phase, effects []Effect, cause string) Outcome {
	cancelFence := p.nextFence()
	p.rootCancelPending = true
	p.rootCancelFence = cancelFence
	effects = append(effects, EffectCancelCrush{
		Fence:        cancelFence,
		CancelRoot:   true,
		ChildTargets: slices.Clone(p.cancelledKids),
	})
	if !p.cancelGrace {
		effects = append(effects, m.scheduleCancelGrace(p))
	}
	return Outcome{
		Effects:    effects,
		Transition: transitionIfChanged(prev, PhaseCancelling, cause),
	}
}

func (m *Machine) stepRootCancelDone(ev EventRootCancelDone) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseCancelling {
		return Outcome{Reason: reasonNotCancelling}
	}
	p := m.prompt
	if ev.Fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.rootCancelPending || ev.Fence != p.rootCancelFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.rootCancelPending = false
	p.rootBusy = ev.RootBusy
	p.busyChildren = slices.Clone(ev.BusyChildren)
	added := p.addCancelChildren(ev.BusyChildren)
	out := m.checkCancelComplete(p, p.busyChildren)
	if len(added) > 0 {
		out.Effects = append([]Effect{EffectCancelChildren{ChildTargets: added}}, out.Effects...)
	}
	return out
}

func (p *promptState) addCancelChildren(busyChildren []string) []string {
	var added []string
	for _, kid := range busyChildren {
		if !slices.Contains(p.cancelledKids, kid) {
			p.cancelledKids = append(p.cancelledKids, kid)
			added = append(added, kid)
		}
	}
	return added
}

func (m *Machine) finishDisconnect(p *promptState, prev Phase, effects []Effect) Outcome {
	cancelFence := p.nextFence()
	effects = append(effects, EffectCancelCrush{
		Fence:        cancelFence,
		CancelRoot:   m.shouldCancelRootOnDisconnect(p, p.rootBusy),
		ChildTargets: slices.Clone(p.cancelledKids),
		Disconnect:   true,
	})
	out := m.commitAnswer(p, End{Reason: StopCancelled}, reasonDisconnect)
	out.Effects = append(effects, out.Effects...)
	out.Transition = transitionIfChanged(prev, PhaseAnswering, causeAnswering)
	return out
}

func (m *Machine) checkCancelComplete(p *promptState, busyChildren []string) Outcome {
	if !p.cancelByEvent || p.steerWait != steerWaitNone || p.rootCancelPending || !p.ownEnded || p.rootBusy {
		return Outcome{}
	}
	for _, kid := range p.cancelledKids {
		if slices.Contains(busyChildren, kid) {
			return Outcome{}
		}
	}
	return m.commitAnswer(p, End{
		Reason:   StopCancelled,
		Provider: p.end.Provider,
		Model:    p.end.Model,
	}, reasonCancelConfirmed)
}

func (m *Machine) stepStreamEnded(ev EventStreamEnded) Outcome {
	m.stale = true
	m.rootEnded = false
	if m.phase == PhaseExternal {
		m.phase = PhaseIdle
		return Outcome{Transition: &Transition{From: PhaseExternal, To: PhaseIdle, Cause: causeStreamEnded}}
	}
	if m.prompt == nil || !m.phase.PromptPhase() {
		return Outcome{}
	}
	p := m.prompt
	p.workRev++
	p.busyCheck = nil

	if ev.Err == nil {
		var effects []Effect
		if p.quietRunning {
			p.quietRunning = false
			effects = append(effects, EffectCancelTimer{Kind: TimerHoldQuiet, Fence: p.quietFence})
		}
		if p.steerWait == steerWaitLostRun {
			effects = append(effects, m.abortLostRunSteerWait(p)...)
		}
		return Outcome{Effects: effects}
	}

	if m.phase == PhaseCancelling {
		return Outcome{Reason: reasonAlreadyCancelling}
	}
	end := End{Err: ev.Err}
	if p.steers.begun > 0 && p.ownEnded {
		p.failedOwnEnd = &end
		return m.enterOrContinueHold(p, reasonStreamEndedAwaitSteers, false)
	}
	return m.commitAnswer(p, end, reasonStreamEnded)
}

func (m *Machine) stepSessionClosed(ev EventSessionClosed) Outcome {
	if m.phase == PhaseClosed {
		return Outcome{Reason: reasonSessionClosed}
	}
	prev := m.phase
	m.phase = PhaseClosed
	m.closedErr = ev.Err
	tr := &Transition{From: prev, To: PhaseClosed, Cause: causeSessionClosed}

	if m.prompt != nil && prev.PromptPhase() {
		p := m.prompt
		end := p.commitEnd()
		if ev.Err != nil {
			end = End{Err: ev.Err}
		}
		effects := m.cancelAllTimers(p)
		p.steers.closed = true
		claimed := m.claimChildCalls(p)
		effects = append(effects,
			EffectCommitAnswer{
				Gen:               p.gen,
				End:               end,
				ClaimedChildCalls: claimed,
				Reason:            reasonSessionClosed,
			},
			EffectFlushAndAnswer{Gen: p.gen, End: end},
		)
		return Outcome{Effects: effects, Reason: reasonSessionClosed, Transition: tr}
	}
	return Outcome{Reason: reasonSessionClosed, Transition: tr}
}

func (m *Machine) stepExternalWork() Outcome {
	if m.phase != PhaseIdle {
		return Outcome{Reason: reasonNotIdle}
	}
	m.phase = PhaseExternal
	return Outcome{Transition: &Transition{From: PhaseIdle, To: PhaseExternal, Cause: causeExternalWork}}
}

func (m *Machine) stepExternalEnded() Outcome {
	if m.phase != PhaseExternal {
		return Outcome{Reason: reasonNotExternal}
	}
	m.phase = PhaseIdle
	return Outcome{Transition: &Transition{From: PhaseExternal, To: PhaseIdle, Cause: causeTurnEnded}}
}

func (m *Machine) stepStreamResumed() Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if m.phase == PhaseHeld {
		p.workRev++
		p.busyCheck = nil
		var effects []Effect
		if p.quietRunning {
			p.quietRunning = false
			effects = append(effects, EffectCancelTimer{Kind: TimerHoldQuiet, Fence: p.quietFence})
		}
		return Outcome{Effects: effects}
	}
	if m.phase != PhaseRunning {
		return Outcome{Reason: reasonNotRunning}
	}
	if p.local {
		return Outcome{Reason: reasonLocalPrompt}
	}
	if p.ownEnded {
		return Outcome{Reason: reasonOwnRunEnded}
	}
	p.lostRunActive = true
	p.lostRunIdleStreak = 0
	p.lostRunConfirming = false
	p.lostRunCancelling = false
	p.lostRunFence = p.nextFence()
	return Outcome{Effects: []Effect{EffectScheduleTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence}}}
}

func (m *Machine) stepLostRunTimerFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseRunning {
		return Outcome{Reason: reasonNotRunning}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.lostRunActive || p.lostRunConfirming || fence != p.lostRunFence {
		return Outcome{Reason: reasonStaleFence}
	}
	if p.local {
		return Outcome{Reason: reasonLocalPrompt}
	}
	if p.ownEnded {
		return Outcome{Reason: reasonOwnRunEnded}
	}
	p.lostRunFence = p.nextFence()
	return Outcome{Effects: []Effect{EffectCheckLostRun{Fence: p.lostRunFence}}}
}

func (m *Machine) stepLostRunCheckResult(ev EventLostRunCheckResult) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	if m.phase != PhaseRunning {
		return Outcome{Reason: reasonNotRunning}
	}
	p := m.prompt
	if ev.Fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.lostRunActive || p.lostRunConfirming || ev.Fence != p.lostRunFence {
		return Outcome{Reason: reasonStaleFence}
	}
	if ev.Deleted {
		p.lostRunActive = false
		p.lostRunIdleStreak = 0
		m.deleting = true
		return Outcome{Reason: reasonSessionDeleting}
	}
	if ev.Fence.WorkRev != p.workRev || ev.Busy || ev.Failed {
		p.lostRunIdleStreak = 0
		p.lostRunFence = p.nextFence()
		return Outcome{
			Effects: []Effect{EffectScheduleTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence}},
			Reason:  reasonLostRunBusyOrFailed,
		}
	}
	p.lostRunIdleStreak++
	if p.lostRunIdleStreak < m.cfg.LostRunQuietChecks {
		p.lostRunFence = p.nextFence()
		return Outcome{Effects: []Effect{EffectScheduleTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence}}}
	}
	p.lostRunConfirming = true
	p.lostRunFence = p.nextFence()
	return Outcome{Effects: []Effect{EffectConfirmLostRun{Fence: p.lostRunFence}}}
}

func (m *Machine) stepLostRunConfirmResult(ev EventLostRunConfirmResult) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if ev.Fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.lostRunConfirming || ev.Fence != p.lostRunFence {
		return Outcome{Reason: reasonStaleFence}
	}
	if ev.Deleted {
		p.lostRunConfirming = false
		p.lostRunActive = false
		p.lostRunIdleStreak = 0
		m.deleting = true
		return Outcome{Reason: reasonSessionDeleting}
	}
	if ev.Settled {
		p.lostRunConfirming = false
		p.lostRunActive = false
		p.lostRunIdleStreak = 0
		return Outcome{Reason: reasonLostRunSettled}
	}
	if m.phase != PhaseRunning {
		p.lostRunConfirming = false
		return Outcome{Reason: reasonNotRunning}
	}
	if ev.Fence.WorkRev != p.workRev {
		return m.restartLostRunChecks(p, reasonWorkChanged)
	}
	if !ev.Confirmed {
		return m.restartLostRunChecks(p, reasonLostRunUnconfirmed)
	}
	p.lostRunStored = ev.Stored
	if p.steers.posting > 0 && !p.steerWaitDone() {
		return Outcome{Effects: m.beginSteerWait(p, steerWaitLostRun)}
	}
	return m.authorizeLostRunCancel(p, nil)
}

// AllowLostRunCancel reports whether fence is still authorized to dispatch a
// session-wide Crush cancel for a confirmed lost run.
func (m *Machine) AllowLostRunCancel(fence Fence) bool {
	if m.phase != PhaseRunning || m.prompt == nil {
		return false
	}
	p := m.prompt
	return p.gen == fence.PromptGen &&
		p.lostRunCancelling &&
		p.lostRunFence == fence &&
		p.workRev == fence.WorkRev
}

func (m *Machine) restartLostRunChecks(p *promptState, reason string) Outcome {
	p.lostRunConfirming = false
	p.lostRunCancelling = false
	p.lostRunIdleStreak = 0
	p.lostRunFence = p.nextFence()
	return Outcome{
		Effects: []Effect{EffectScheduleTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence}},
		Reason:  reason,
	}
}

func (m *Machine) abortLostRunSteerWait(p *promptState) []Effect {
	p.lostRunConfirming = false
	var effects []Effect
	if p.steerWait == steerWaitLostRun {
		p.steerWait = steerWaitNone
		effects = append(effects, EffectCancelTimer{Kind: TimerSteerWait, Fence: p.steerWaitFence})
	}
	p.lostRunFence = p.nextFence()
	effects = append(effects, EffectScheduleTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence})
	return effects
}

func (m *Machine) authorizeLostRunCancel(p *promptState, effects []Effect) Outcome {
	p.lostRunConfirming = false
	p.lostRunCancelling = true
	p.lostRunFence = p.nextFence()
	effects = append(effects, EffectCancelLostRun{Fence: p.lostRunFence, Stored: p.lostRunStored})
	return Outcome{Effects: effects}
}

func (m *Machine) stepLostRunCancelResult(ev EventLostRunCancelResult) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if ev.Fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if !p.lostRunCancelling || ev.Fence != p.lostRunFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.lostRunCancelling = false
	if m.phase != PhaseRunning {
		return Outcome{Reason: reasonNotRunning}
	}
	if !ev.Cancelled {
		if p.run.complete != nil && !p.run.ended {
			return m.resumeRetainedCompletion(p)
		}
		return m.restartLostRunChecks(p, reasonLostRunUnconfirmed)
	}
	p.lostRunActive = false
	p.steers.dropped = true
	return m.commitAnswer(p, End{Err: ErrRunLost}, reasonLostRunConfirmed)
}

func (m *Machine) enterOrContinueHold(p *promptState, reason string, deferQuiet bool) Outcome {
	prev := m.phase
	var effects []Effect
	if m.phase == PhaseRunning {
		m.phase = PhaseHeld
		if m.cfg.HoldLimitEnabled {
			p.holdLimitRunning = true
			p.holdLimitFence = p.nextFence()
			effects = append(effects, EffectScheduleTimer{Kind: TimerHoldLimit, Fence: p.holdLimitFence})
		}
	}
	if !deferQuiet && p.holdIdle && p.activeLookups == 0 && p.steers.posting == 0 && !p.quietRunning && p.busyCheck == nil {
		effects = append(effects, m.scheduleQuiet(p))
	}
	return Outcome{
		Effects:    effects,
		Reason:     reason,
		Transition: transitionIfChanged(prev, m.phase, causeOwnRunEnded),
	}
}

func (m *Machine) commitAnswer(p *promptState, end End, reason string) Outcome {
	prev := m.phase
	effects := m.cancelAllTimers(p)
	p.steers.closed = true
	p.busyCheck = nil
	claimed := m.claimChildCalls(p)
	if m.phase != PhaseClosed {
		m.phase = PhaseAnswering
	}
	effects = append(effects, EffectCommitAnswer{
		Gen:               p.gen,
		End:               end,
		ClaimedChildCalls: claimed,
		Reason:            reason,
	})
	if p.steers.posting > 0 && !p.steerWaitDone() {
		endCopy := end
		p.pendingAnswer = &endCopy
		effects = append(effects, m.beginSteerWait(p, steerWaitAnswer)...)
	} else {
		effects = append(effects, EffectFlushAndAnswer{Gen: p.gen, End: end})
	}
	return Outcome{
		Effects:    effects,
		Reason:     reason,
		Transition: transitionIfChanged(prev, m.phase, causeAnswering),
	}
}

func (m *Machine) claimChildCalls(p *promptState) []string {
	if !p.posted && !p.local {
		return nil
	}
	var claimed []string
	for id, ownerGen := range m.childOpen {
		if ownerGen == p.gen || ownerGen == 0 {
			claimed = append(claimed, id)
			delete(m.childOpen, id)
		}
	}
	slices.Sort(claimed)
	return claimed
}

func (m *Machine) scheduleQuiet(p *promptState) Effect {
	p.quietRunning = true
	p.quietFence = p.nextFence()
	return EffectScheduleTimer{Kind: TimerHoldQuiet, Fence: p.quietFence}
}

func (m *Machine) scheduleCancelGrace(p *promptState) Effect {
	p.cancelGrace = true
	p.cancelFence = p.nextFence()
	return EffectScheduleTimer{Kind: TimerCancelGrace, Fence: p.cancelFence}
}

func (m *Machine) beginSteerWait(p *promptState, purpose steerWaitPurpose) []Effect {
	p.steerWait = purpose
	p.steerWaitFence = p.nextFence()
	return []Effect{
		EffectWaitSteersSent{Fence: p.steerWaitFence},
		EffectScheduleTimer{Kind: TimerSteerWait, Fence: p.steerWaitFence},
	}
}

func (m *Machine) ensureSteerWait(p *promptState, purpose steerWaitPurpose) []Effect {
	if p.steerWait == steerWaitNone {
		return m.beginSteerWait(p, purpose)
	}
	p.steerWait = purpose
	return nil
}

func (m *Machine) cancelHoldAndLostTimers(p *promptState) []Effect {
	var effects []Effect
	if p.quietRunning {
		p.quietRunning = false
		effects = append(effects, EffectCancelTimer{Kind: TimerHoldQuiet, Fence: p.quietFence})
	}
	if p.holdLimitRunning {
		p.holdLimitRunning = false
		effects = append(effects, EffectCancelTimer{Kind: TimerHoldLimit, Fence: p.holdLimitFence})
	}
	if p.lostRunActive {
		p.lostRunActive = false
		p.lostRunIdleStreak = 0
		p.lostRunConfirming = false
		p.lostRunCancelling = false
		effects = append(effects, EffectCancelTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence})
	}
	return effects
}

func (m *Machine) cancelAllTimers(p *promptState) []Effect {
	effects := m.cancelHoldAndLostTimers(p)
	if p.run.grace {
		p.run.grace = false
		effects = append(effects, EffectCancelTimer{Kind: TimerFinishGrace, Fence: p.run.graceFence})
	}
	if p.cancelGrace {
		p.cancelGrace = false
		effects = append(effects, EffectCancelTimer{Kind: TimerCancelGrace, Fence: p.cancelFence})
	}
	if p.steerWait != steerWaitNone {
		p.steerWait = steerWaitNone
		effects = append(effects, EffectCancelTimer{Kind: TimerSteerWait, Fence: p.steerWaitFence})
	}
	return effects
}

func (p *promptState) steerWaitDone() bool {
	return p.steerWaitExpiredBegun != 0 && p.steerWaitExpiredBegun == p.steers.begun
}

func (p *promptState) nextFence() Fence {
	p.attempt++
	return Fence{PromptGen: p.gen, WorkRev: p.workRev, Attempt: p.attempt}
}

func (p *promptState) commitEnd() End {
	if p.failedOwnEnd != nil {
		return *p.failedOwnEnd
	}
	return p.end
}

func hasEndError(e End) bool {
	return e.Err != nil || e.RunError != ""
}

func transitionIfChanged(from, to Phase, cause string) *Transition {
	if from == to {
		return nil
	}
	return &Transition{From: from, To: to, Cause: cause}
}
