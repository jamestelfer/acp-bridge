// Package turn implements the pure, single-threaded turn lifecycle state machine.
//
// All I/O, timers, locking, and ACP/Crush protocol translation stay in
// internal/bridge. Callers feed typed Event values into Machine.Step and execute
// the returned Effect values outside locks.
package turn

import "errors"

// Sentinel errors returned by the turn state machine. internal/bridge maps
// these to ACP request errors at the boundary.
var (
	ErrClosed   = errors.New("session closed")
	ErrDeleting = errors.New("session is being deleted")
	ErrRunLost  = errors.New("prompt run was lost while the event stream was down")
)

// Phase is where a session's turn is.
type Phase uint8

const (
	PhaseIdle Phase = iota
	PhaseExternal
	PhaseRunning
	PhaseHeld
	PhaseCancelling
	PhaseAnswering
	PhaseClosed
)

// String returns the diagnostic name of p.
func (p Phase) String() string {
	//exhaustive:enforce
	switch p {
	case PhaseIdle:
		return "idle"
	case PhaseExternal:
		return "external"
	case PhaseRunning:
		return "running"
	case PhaseHeld:
		return "held"
	case PhaseCancelling:
		return "cancelling"
	case PhaseAnswering:
		return "answering"
	case PhaseClosed:
		return "closed"
	}
	return "unknown"
}

// PromptPhase reports whether p is a phase in which a prompt of this editor is
// active in the session and its end is not yet decided.
func (p Phase) PromptPhase() bool {
	return p == PhaseRunning || p == PhaseHeld || p == PhaseCancelling
}

// RootTurn is whose turn the session itself runs, as the stream shows it.
type RootTurn uint8

const (
	RootNone RootTurn = iota
	RootOwn
	RootReport
	RootSteered
	RootOther
)

// String returns the diagnostic name of r.
func (r RootTurn) String() string {
	//exhaustive:enforce
	switch r {
	case RootNone:
		return "none"
	case RootOwn:
		return "own"
	case RootReport:
		return "report"
	case RootSteered:
		return "steered"
	case RootOther:
		return "other"
	}
	return "unknown"
}

// TakesSteers reports whether a steer may join the turn.
func (r RootTurn) TakesSteers() bool {
	return r == RootOwn || r == RootReport || r == RootSteered
}

// Or returns the turn that runs once a message that would start started has
// joined r, or has started a turn because none ran.
func (r RootTurn) Or(started RootTurn) RootTurn {
	if r == RootNone {
		return started
	}
	return r
}

// StopReason is the ACP-agnostic reason a turn ended.
type StopReason string

const (
	StopEndTurn         StopReason = "end_turn"
	StopMaxTokens       StopReason = "max_tokens"
	StopMaxTurnRequests StopReason = "max_turn_requests"
	StopRefusal         StopReason = "refusal"
	StopCancelled       StopReason = "cancelled"
)

// End describes how a turn finished: a stop reason, or an error when the turn
// failed or the bridge lost track of it.
type End struct {
	Reason   StopReason
	Err      error
	RunError string
	Provider string
	Model    string
}

// Fence identifies the prompt generation, work revision, and attempt for an
// asynchronous effect so stale completions can be rejected deterministically.
type Fence struct {
	PromptGen uint64
	WorkRev   uint64
	Attempt   uint64
}

// TimerKind names each timer that internal/turn can ask drivePrompt to run.
type TimerKind uint8

const (
	TimerFinishGrace TimerKind = iota + 1
	TimerHoldQuiet
	TimerHoldLimit
	TimerCancelGrace
	TimerSteerWait
	TimerLostRunCheck
)

// String returns the diagnostic name of k.
func (k TimerKind) String() string {
	//exhaustive:enforce
	switch k {
	case TimerFinishGrace:
		return "finish_grace"
	case TimerHoldQuiet:
		return "hold_quiet"
	case TimerHoldLimit:
		return "hold_limit"
	case TimerCancelGrace:
		return "cancel_grace"
	case TimerSteerWait:
		return "steer_wait"
	case TimerLostRunCheck:
		return "lost_run_check"
	}
	return "unknown"
}

// Config configures pure policy thresholds for Machine.
type Config struct {
	// HoldLimitEnabled reports whether a hold limit timer should be scheduled
	// when a prompt enters PhaseHeld.
	HoldLimitEnabled bool
	// MaxUncheckedSteer is the number of consecutive failed busy checks at
	// which retries stop while an unread steer exists (defaults to 5 when <= 0).
	MaxUncheckedSteer int
	// LostRunQuietChecks is how many consecutive idle LostRunCheck results are
	// required before emitting EffectConfirmLostRun (defaults to 1 when <= 0).
	LostRunQuietChecks int
}

// Transition records a phase change for diagnostic spans.
type Transition struct {
	From  Phase
	To    Phase
	Cause string
}

// Outcome is the pure result of a single Machine.Step call.
type Outcome struct {
	Effects    []Effect
	Reason     string
	Transition *Transition
}

// Snapshot is a read-only view of Machine state for status queries and tests.
type Snapshot struct {
	Phase        Phase
	Gen          uint64
	WorkRev      uint64
	Posted       bool
	Local        bool
	OwnEnded     bool
	Echo         string
	Pending      string
	Compacting   bool
	Root         RootTurn
	SteersClosed bool
	Stale        bool
	Deleting     bool
	HasPrompt    bool
	LastUser     string
	End          End
}

// Event is a typed input to Machine.Step.
//
//sumtype:decl
type Event interface {
	turnEvent()
	Name() string
}

// Effect is a typed action requested by Machine.Step for the coordinator or
// runner to perform.
//
//sumtype:decl
type Effect interface {
	turnEffect()
	Name() string
}

// --- Prompt lifecycle events ---

// EventPromptBegin starts a new prompt in the session.
type EventPromptBegin struct {
	RunID    string
	Text     string
	RootBusy bool
	Local    bool
}

func (EventPromptBegin) turnEvent()   {}
func (EventPromptBegin) Name() string { return "prompt_begin" }

// EventPromptPosted records that Crush accepted the prompt's POST.
type EventPromptPosted struct {
	Gen uint64
}

func (EventPromptPosted) turnEvent()   {}
func (EventPromptPosted) Name() string { return "prompt_posted" }

// EventPromptLocal records that the bridge runs the prompt locally (e.g. /compact).
type EventPromptLocal struct {
	Gen uint64
}

func (EventPromptLocal) turnEvent()   {}
func (EventPromptLocal) Name() string { return "prompt_local" }

// EventPromptFinished records that the prompt handler is returning.
type EventPromptFinished struct {
	Gen uint64
}

func (EventPromptFinished) turnEvent()   {}
func (EventPromptFinished) Name() string { return "prompt_finished" }

// --- Run matching events ---

// EventFinishRecorded records an assistant message's turn-ending finish.
type EventFinishRecorded struct {
	MessageID string
	End       End
}

func (EventFinishRecorded) turnEvent()   {}
func (EventFinishRecorded) Name() string { return "finish_recorded" }

// EventRunCompleted records a run_complete SSE event.
type EventRunCompleted struct {
	RunID     string
	MessageID string
	Cancelled bool
	RunError  string
}

func (EventRunCompleted) turnEvent()   {}
func (EventRunCompleted) Name() string { return "run_completed" }

// EventStoredSettled settles the prompt's run from a stored message finish
// discovered during resubscribe catch-up.
type EventStoredSettled struct {
	MessageID string
}

func (EventStoredSettled) turnEvent()   {}
func (EventStoredSettled) Name() string { return "stored_settled" }

// EventLocalSettled ends a locally executed prompt (e.g. /compact).
type EventLocalSettled struct {
	Gen uint64
	End End
}

func (EventLocalSettled) turnEvent()   {}
func (EventLocalSettled) Name() string { return "local_settled" }

// EventRootTurnEnded records that the turn running in the root session ended.
type EventRootTurnEnded struct {
	MessageID string
	End       End
}

func (EventRootTurnEnded) turnEvent()   {}
func (EventRootTurnEnded) Name() string { return "root_turn_ended" }

// --- Work and quiescence events ---

// EventWorkChanged reports a change in subagent/root work or unresolved
// parent lookups, along with the current work snapshot.
type EventWorkChanged struct {
	Idle          bool
	WaitingOn     string
	RootBusy      bool
	ActiveLookups int
	BusyChildren  []string
	// Relevant indicates whether the change invalidates an in-flight quiet
	// period or busy check (and should therefore advance WorkRev).
	Relevant bool
}

func (EventWorkChanged) turnEvent()   {}
func (EventWorkChanged) Name() string { return "work_changed" }

// EventBusyCheckResult delivers the outcome of an EffectRunBusyCheck along
// with the current local work snapshot read at the coordinator boundary.
type EventBusyCheckResult struct {
	Fence         Fence
	BusyID        string
	Failed        bool
	Idle          bool
	WaitingOn     string
	RootBusy      bool
	ActiveLookups int
}

func (EventBusyCheckResult) turnEvent()   {}
func (EventBusyCheckResult) Name() string { return "busy_check_result" }

// --- Steering events ---

// EventSteerBegin requests admission of a new steered message into TargetGen.
type EventSteerBegin struct {
	TargetGen uint64
	SteerID   uint64
	Text      string
	RootBusy  bool
	HasAsks   bool
}

func (EventSteerBegin) turnEvent()   {}
func (EventSteerBegin) Name() string { return "steer_begin" }

// EventSteerSent reports that the steer POST to Crush returned.
type EventSteerSent struct {
	Gen     uint64
	SteerID uint64
	Taken   bool
}

func (EventSteerSent) turnEvent()   {}
func (EventSteerSent) Name() string { return "steer_sent" }

// EventSteerDropped records that Crush accepted a cancel and dropped queued steers.
type EventSteerDropped struct {
	Gen uint64
}

func (EventSteerDropped) turnEvent()   {}
func (EventSteerDropped) Name() string { return "steer_dropped" }

// EventUserMessage records a user message observed on the event stream.
type EventUserMessage struct {
	MessageID string
	Text      string
	Prompted  bool
	Hidden    bool
	Report    bool
}

func (EventUserMessage) turnEvent()   {}
func (EventUserMessage) Name() string { return "user_message" }

// EventCompactionChanged records that automatic compaction started or ended.
type EventCompactionChanged struct {
	Running bool
}

func (EventCompactionChanged) turnEvent()   {}
func (EventCompactionChanged) Name() string { return "compaction_changed" }

// EventMissedTurnEnd records that catch-up observed a newer turn whose first
// message differs from the last user message seen before the stream dropped.
type EventMissedTurnEnd struct {
	FirstMessageID string
}

func (EventMissedTurnEnd) turnEvent()   {}
func (EventMissedTurnEnd) Name() string { return "missed_turn_end" }

// --- Child call ownership events ---

// EventChildCallOpened records a subagent tool call shown under Gen (or the
// active prompt's Gen when Gen is 0).
type EventChildCallOpened struct {
	Gen        uint64
	ToolCallID string
}

func (EventChildCallOpened) turnEvent()   {}
func (EventChildCallOpened) Name() string { return "child_call_opened" }

// EventChildCallClosed records that a subagent tool call finished normally.
type EventChildCallClosed struct {
	ToolCallID string
}

func (EventChildCallClosed) turnEvent()   {}
func (EventChildCallClosed) Name() string { return "child_call_closed" }

// --- Timer events ---

// EventTimerFired reports that a timer scheduled by EffectScheduleTimer expired.
type EventTimerFired struct {
	Kind  TimerKind
	Fence Fence
}

func (EventTimerFired) turnEvent()     {}
func (e EventTimerFired) Name() string { return "timer_fired:" + e.Kind.String() }

// --- Competing ending and lifecycle events ---

// EventHandOff signals that a newer prompt is taking over the session.
type EventHandOff struct {
	Gen uint64
}

func (EventHandOff) turnEvent()   {}
func (EventHandOff) Name() string { return "hand_off" }

// EventCancel signals that session/cancel arrived for the session.
type EventCancel struct {
	Gen          uint64
	BusyChildren []string
	RootBusy     bool
}

func (EventCancel) turnEvent()   {}
func (EventCancel) Name() string { return "cancel" }

// EventRootCancelDone reports that the root Crush Cancel request issued for
// an explicit cancellation has returned, along with the current work snapshot
// read at the coordinator boundary so newly busy held children can be
// reconciled before confirming cancellation.
type EventRootCancelDone struct {
	Fence        Fence
	RootBusy     bool
	BusyChildren []string
}

func (EventRootCancelDone) turnEvent()   {}
func (EventRootCancelDone) Name() string { return "root_cancel_done" }

// EventContextCancelled signals that the ACP SDK cancelled the prompt's context.
type EventContextCancelled struct {
	Gen uint64
}

func (EventContextCancelled) turnEvent()   {}
func (EventContextCancelled) Name() string { return "context_cancelled" }

// EventDisconnect signals that the editor connection closed (conn.Done()).
type EventDisconnect struct {
	Gen          uint64
	RootBusy     bool
	BusyChildren []string
}

func (EventDisconnect) turnEvent()   {}
func (EventDisconnect) Name() string { return "disconnect" }

// EventStreamEnded signals that the directory's event stream dropped.
type EventStreamEnded struct {
	Err error
}

func (EventStreamEnded) turnEvent()   {}
func (EventStreamEnded) Name() string { return "stream_ended" }

// EventStreamResumed signals that the directory's event stream reconnected.
type EventStreamResumed struct{}

func (EventStreamResumed) turnEvent()   {}
func (EventStreamResumed) Name() string { return "stream_resumed" }

// EventCaughtUp signals that session state was re-read from Crush after a drop.
type EventCaughtUp struct{}

func (EventCaughtUp) turnEvent()   {}
func (EventCaughtUp) Name() string { return "caught_up" }

// EventSessionDeleting marks the session as being deleted.
type EventSessionDeleting struct{}

func (EventSessionDeleting) turnEvent()   {}
func (EventSessionDeleting) Name() string { return "session_deleting" }

// EventSessionDeleteAborted clears the deleting flag when a deletion did not
// complete.
type EventSessionDeleteAborted struct{}

func (EventSessionDeleteAborted) turnEvent()   {}
func (EventSessionDeleteAborted) Name() string { return "session_delete_aborted" }

// EventSessionClosed permanently closes the session.
type EventSessionClosed struct {
	Err error
}

func (EventSessionClosed) turnEvent()   {}
func (EventSessionClosed) Name() string { return "session_closed" }

// --- External turn events ---

// EventExternalWork records that another client's turn started while idle.
type EventExternalWork struct{}

func (EventExternalWork) turnEvent()   {}
func (EventExternalWork) Name() string { return "external_work" }

// EventExternalEnded records that another client's turn ended.
type EventExternalEnded struct{}

func (EventExternalEnded) turnEvent()   {}
func (EventExternalEnded) Name() string { return "external_ended" }

// --- Lost run events ---

// EventLostRunCheckResult delivers the outcome of an EffectCheckLostRun poll.
type EventLostRunCheckResult struct {
	Fence   Fence
	Busy    bool
	Failed  bool
	Deleted bool
}

func (EventLostRunCheckResult) turnEvent()   {}
func (EventLostRunCheckResult) Name() string { return "lost_run_check_result" }

// EventLostRunConfirmResult delivers the read-only observation outcome of
// EffectConfirmLostRun.
type EventLostRunConfirmResult struct {
	Fence     Fence
	Confirmed bool
	Settled   bool
	Stored    bool
	Deleted   bool
}

func (EventLostRunConfirmResult) turnEvent()   {}
func (EventLostRunConfirmResult) Name() string { return "lost_run_confirm_result" }

// EventLostRunCancelResult delivers the outcome of a machine-authorised
// EffectCancelLostRun call to Crush.
type EventLostRunCancelResult struct {
	Fence     Fence
	Cancelled bool
}

func (EventLostRunCancelResult) turnEvent()   {}
func (EventLostRunCancelResult) Name() string { return "lost_run_cancel_result" }

// --- Effects ---

// EffectScheduleTimer asks drivePrompt to start or reset timer Kind with Fence.
type EffectScheduleTimer struct {
	Kind  TimerKind
	Fence Fence
}

func (EffectScheduleTimer) turnEffect()    {}
func (e EffectScheduleTimer) Name() string { return "schedule_timer:" + e.Kind.String() }

// EffectCancelTimer asks drivePrompt to stop timer Kind. When Fence is
// non-zero, only a timer armed with that exact Fence is stopped so an older
// cancellation cannot stop a replacement timer.
type EffectCancelTimer struct {
	Kind  TimerKind
	Fence Fence
}

func (EffectCancelTimer) turnEffect()    {}
func (e EffectCancelTimer) Name() string { return "cancel_timer:" + e.Kind.String() }

// EffectRunBusyCheck asks drivePrompt to query Crush's REST busy state for the
// prompt's sessions and feed EventBusyCheckResult back with Fence.
type EffectRunBusyCheck struct {
	Fence Fence
}

func (EffectRunBusyCheck) turnEffect()  {}
func (EffectRunBusyCheck) Name() string { return "run_busy_check" }

// EffectCheckLostRun asks drivePrompt to perform one REST busy check for the
// root session and feed EventLostRunCheckResult back with Fence.
type EffectCheckLostRun struct {
	Fence Fence
}

func (EffectCheckLostRun) turnEffect()  {}
func (EffectCheckLostRun) Name() string { return "check_lost_run" }

// EffectConfirmLostRun asks drivePrompt to run read-only stored catch-up and
// idle confirmation, feeding EventLostRunConfirmResult back without cancelling.
type EffectConfirmLostRun struct {
	Fence Fence
}

func (EffectConfirmLostRun) turnEffect()  {}
func (EffectConfirmLostRun) Name() string { return "confirm_lost_run" }

// EffectCancelLostRun asks drivePrompt to cancel the session in Crush after
// the machine validated the live WorkRev and generation, feeding
// EventLostRunCancelResult back.
type EffectCancelLostRun struct {
	Fence  Fence
	Stored bool
}

func (EffectCancelLostRun) turnEffect()  {}
func (EffectCancelLostRun) Name() string { return "cancel_lost_run" }

// EffectRebuildLostRunHold asks drivePrompt to clear the root busy flag and
// rebuild the hold after lost-run confirmation recovered a stored finish.
type EffectRebuildLostRunHold struct {
	Fence Fence
}

func (EffectRebuildLostRunHold) turnEffect()  {}
func (EffectRebuildLostRunHold) Name() string { return "rebuild_lost_run_hold" }

// EffectForgetSteers reports unread steer IDs forgotten by the machine so the
// coordinator can drop their timestamps.
type EffectForgetSteers struct {
	SteerIDs []uint64
}

func (EffectForgetSteers) turnEffect()  {}
func (EffectForgetSteers) Name() string { return "forget_steers" }

// EffectWaitSteersSent asks drivePrompt to wait for in-flight steer POSTs
// (bounded by SteerWait) before proceeding with cancellation or disconnect.
type EffectWaitSteersSent struct {
	Fence Fence
}

func (EffectWaitSteersSent) turnEffect()  {}
func (EffectWaitSteersSent) Name() string { return "wait_steers_sent" }

// EffectCancelCrush asks drivePrompt to cancel runs in Crush. When CancelRoot
// is true, the root session is included alongside ChildTargets. When Disconnect
// is true, the cancel is bounded by CleanupWait and does not wait for Crush
// confirmation.
type EffectCancelCrush struct {
	Fence        Fence
	CancelRoot   bool
	ChildTargets []string
	Disconnect   bool
}

func (EffectCancelCrush) turnEffect()  {}
func (EffectCancelCrush) Name() string { return "cancel_crush" }

// EffectCancelChildren asks drivePrompt to cancel held subagent sessions that
// became busy while the root Cancel request was in flight.
type EffectCancelChildren struct {
	ChildTargets []string
}

func (EffectCancelChildren) turnEffect()  {}
func (EffectCancelChildren) Name() string { return "cancel_children" }

// EffectCommitAnswer is handled synchronously by the coordinator under trMu:
// it enqueues fail updates for ClaimedChildCalls onto the ordered sender before
// releasing locks.
type EffectCommitAnswer struct {
	Gen               uint64
	End               End
	ClaimedChildCalls []string
	Reason            string
}

func (EffectCommitAnswer) turnEffect()  {}
func (EffectCommitAnswer) Name() string { return "commit_answer" }

// EffectFlushAndAnswer asks drivePrompt to wait for sender.flush outside locks
// and then return End as the prompt's answer.
type EffectFlushAndAnswer struct {
	Gen uint64
	End End
}

func (EffectFlushAndAnswer) turnEffect()  {}
func (EffectFlushAndAnswer) Name() string { return "flush_and_answer" }

// EffectSteerDecision reports whether EventSteerBegin was admitted.
type EffectSteerDecision struct {
	SteerID  uint64
	Admitted bool
	Reason   string
}

func (EffectSteerDecision) turnEffect()  {}
func (EffectSteerDecision) Name() string { return "steer_decision" }

// EffectUserMessageMatched reports how EventUserMessage was classified.
type EffectUserMessageMatched struct {
	MessageID      string
	MatchedSteerID uint64
	IsEcho         bool
}

func (EffectUserMessageMatched) turnEffect()  {}
func (EffectUserMessageMatched) Name() string { return "user_message_matched" }

// EffectBeginRejected reports that EventPromptBegin was rejected.
type EffectBeginRejected struct {
	Err    error
	Reason string
}

func (EffectBeginRejected) turnEffect()  {}
func (EffectBeginRejected) Name() string { return "begin_rejected" }
