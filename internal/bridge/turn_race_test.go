package bridge

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// busyGateBackend stubs Backend.SessionBusy with explicit gates so tests can
// pause a REST busy check and inject competing events before it returns.
type busyGateBackend struct {
	Backend
	entered   chan struct{}
	release   chan struct{}
	gateCall  int32 // 1-based SessionBusy call to pause (defaults to 1 when <= 0)
	calls     atomic.Int32
	cancelCnt atomic.Int32
	msgsErr   error
	onMsgs    func()
	cancelFn  func(context.Context, string) error
}

func (b *busyGateBackend) SessionBusy(context.Context, string) (bool, error) {
	n := b.calls.Add(1)
	gate := b.gateCall
	if gate <= 0 {
		gate = 1
	}
	if n == gate {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		if b.release != nil {
			<-b.release
		}
	}
	return false, nil
}

func (b *busyGateBackend) Messages(context.Context, string) ([]jsontext.Value, error) {
	if b.onMsgs != nil {
		b.onMsgs()
	}
	if b.msgsErr != nil {
		return nil, b.msgsErr
	}
	return nil, nil
}

func (b *busyGateBackend) Cancel(ctx context.Context, id string) error {
	b.cancelCnt.Add(1)
	if b.cancelFn != nil {
		return b.cancelFn(ctx, id)
	}
	return nil
}

// TestTurnRaceLateChildCleanup pauses a posted prompt (gen=1) after hand-off,
// starts gen=2 which opens a child tool call, releases gen=1 to finish, and
// asserts gen=2's child call is not claimed or closed by gen=1.
func TestTurnRaceLateChildCleanup(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{})}
	s := &session{cwd: "/w"}

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	p1Call := acp.ToolCallId("child-1:tc-1")
	s.openChildCall(p1Call)

	// Hand off p1: EffectCommitAnswer claims p1's open child calls atomically.
	out := a.stepTurn(t.Context(), s, "root", turn.EventHandOff{}, stepOpts{})
	require.Equal(t, "hand_off", out.Reason)
	assert.False(t, s.childCallOpen(p1Call), "gen=1's own open child call was claimed on commit")

	// Pause p1's teardown before endHold.
	beforeFinish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		<-beforeFinish
		a.endHold(s, p1)
		close(done)
	}()

	// gen=2 starts and opens a child tool call while p1 is still returning.
	p2 := begin(t, a, s, "second", "run-2")
	s.promptPosted(p2)
	childCall := acp.ToolCallId("child-2:tc-1")
	s.openChildCall(childCall)

	// Release p1 and verify it does not claim or close gen=2's child call.
	close(beforeFinish)
	<-done
	assert.True(t, s.childCallOpen(childCall), "gen=2's child tool call must remain open")
	assert.Same(t, p2, s.currentPrompt())
}

// TestTurnRaceWorkDuringBusyCheck pauses SessionBusy for gen=1, delivers a
// subagent event that creates a new report obligation, returns the earlier idle
// reply, and asserts gen=1 does not commit an early answer.
func TestTurnRaceWorkDuringBusyCheck(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	be := &busyGateBackend{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	busyResultProcessed := make(chan struct{}, 1)
	a := &Agent{
		log: slog.New(&stepNotifyHandler{
			event:  "busy_check_result",
			notify: busyResultProcessed,
		}),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	a.timing.HoldQuiet = 5 * time.Millisecond
	a.timing.RestCheckWait = 2 * time.Second

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	// Start drivePrompt in the background; it will enter SessionBusy after HoldQuiet.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "busy check did not enter SessionBusy")
	}

	// While SessionBusy is paused, deliver subagent events creating a new report obligation.
	var parser crushevent.Parser
	child := subagent.ChildID("msg-1", "call_1")
	for _, raw := range []string{
		messageEvent("root", "msg-1", "assistant", `{"type":"tool_call","data":{"id":"call_1","name":"agentic_fetch"}}`),
		sessionEvent("created", child, "root"),
		messageEvent("root", "msg-2", "tool", fmt.Sprintf(`{"type":"tool_result","data":{"tool_call_id":"call_1","name":"agentic_fetch","metadata":%q}}`, `{"label":"job","backgrounded":true}`)),
	} {
		ev, err := parser.Parse([]byte(raw))
		require.NoError(t, err)
		a.work.Observe(&ev)
	}
	idle, _ := a.work.Idle(p1.work)
	require.False(t, idle, "subagent event must create an outstanding report obligation")

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(be.release) }) }
	t.Cleanup(release)

	// Release the stale idle reply from SessionBusy.
	release()

	// Wait deterministically for the coordinator to process EventBusyCheckResult
	// and verify the prompt stayed held before handing it off.
	select {
	case <-busyResultProcessed:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "coordinator did not process EventBusyCheckResult")
	}
	s.mu.Lock()
	phase := s.turn.Phase()
	s.mu.Unlock()
	assert.Equal(t, turn.PhaseHeld, phase, "gen=1 must remain held while report obligation is owed")
	select {
	case end := <-answered:
		assert.Fail(t, "gen=1 answered early despite new work arriving during SessionBusy", "end=%+v", end)
	default:
		a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
		<-answered
	}
}

// TestTurnRaceWorkRevInvalidationViaDispatch drives work starting and ending
// through production stream dispatch while SessionBusy is paused, proving the
// machine rejects the stale idle reply by WorkRev even when the tracker is idle
// again, and requires a fresh SessionBusy check before committing.
func TestTurnRaceWorkRevInvalidationViaDispatch(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	be := &busyGateBackend{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(be.release) }) }
	t.Cleanup(release)

	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.spans = turnTrace{serve: t.Context(), lookup: func(id string) (*session, string) {
		if s := a.session(id); s != nil {
			return s, ""
		}
		if _, s := a.rootOf(id); s != nil {
			return s, id
		}
		return nil, ""
	}}
	w := &workspace{cwd: "/w", ready: make(chan struct{}), be: be, tr: translate.New()}
	a.streams.workspaces["/w"] = w
	a.timing.HoldQuiet = 5 * time.Millisecond
	a.timing.RestCheckWait = 2 * time.Second

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "first busy check did not enter SessionBusy")
	}

	// Drive real Crush SSE frames through production streamRunner.dispatch so
	// a.work.Observe -> pokeHolds -> stepTurn(EventWorkChanged) advances WorkRev
	// while leaving the tracker idle again before the stale SessionBusy returns.
	var parser crushevent.Parser
	child := subagent.ChildID("msg-dispatch", "call_dispatch")
	for _, raw := range []string{
		sessionEvent("created", child, "root"),
		messageEvent(child, "cm-1", "user", `{"type":"text","data":{"text":"child work"}}`),
		fmt.Sprintf(`{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":%q,"run_id":"child-run-1","message_id":"cm-2"}}}`, child),
	} {
		ev, err := parser.Parse([]byte(raw))
		require.NoError(t, err)
		a.streams.dispatch(w, &ev, ev.Keys(), nil)
	}

	idle, _ := a.work.Idle(p1.work)
	require.True(t, idle, "tracker is idle again before stale reply returns")

	// Release the first (stale) SessionBusy reply; the machine must reject it
	// by WorkRev and issue a second SessionBusy check before answering.
	release()

	select {
	case end := <-answered:
		assert.Equal(t, turn.StopEndTurn, end.Reason)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "prompt did not settle after fresh busy check")
	}
	assert.GreaterOrEqual(t, be.calls.Load(), int32(2), "stale WorkRev must force a fresh SessionBusy check")
}

// TestTurnRaceChildFailureReservedBeforeFlushAndAnswer reproduces the
// finalisation-ordering probe: blocking failChildCalls on s.trace.mu must
// prevent EffectFlushAndAnswer from becoming visible in p.pending until
// failChildCalls finishes reserving the terminal child updates.
func TestTurnRaceChildFailureReservedBeforeFlushAndAnswer(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{})}
	s := &session{cwd: "/w"}

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	s.openChildCall(acp.ToolCallId("child-1:tc-1"))

	// Hold s.trace.mu so failChildCalls blocks before enqueueing its updates.
	s.trace.mu.Lock()
	stepDone := make(chan turn.Outcome, 1)
	go func() {
		stepDone <- a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
	}()

	// Wait until the machine has committed (PhaseAnswering) while failChildCalls
	// is still blocked on s.trace.mu.
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.turn.Phase() == turn.PhaseAnswering
	}, 2*time.Second, time.Millisecond)

	// EffectFlushAndAnswer must NOT be published to p1.pending yet!
	coord := &promptCoord{a: a, ctx: t.Context(), s: s, p: p1, sid: "root"}
	assert.Empty(t, coord.DrainEffects(), "runner effects must not be published before failChildCalls reserves updates")

	// Release s.trace.mu so failChildCalls finishes and stepTurn publishes effects.
	s.trace.mu.Unlock()
	out := <-stepDone
	require.Equal(t, "hand_off", out.Reason)

	drained := coord.DrainEffects()
	hasFlush := false
	for _, eff := range drained {
		if _, ok := eff.(turn.EffectFlushAndAnswer); ok {
			hasFlush = true
		}
	}
	assert.True(t, hasFlush, "EffectFlushAndAnswer must be published once failChildCalls completes")
}

// TestTurnRaceLostRunConfirmWorkInvalidatesBeforeCancel proves that relevant
// work arriving while ConfirmLost is actually in flight invalidates the
// confirmation fence inside internal/turn so backend.Cancel is never called.
func TestTurnRaceLostRunConfirmWorkInvalidatesBeforeCancel(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	// Call #1 is the periodic EffectCheckLostRun (returns idle immediately);
	// Call #2 is EffectConfirmLostRun's confirmLostStillIdle SessionBusy check.
	be := &busyGateBackend{
		entered:  make(chan struct{}, 4),
		release:  make(chan struct{}),
		gateCall: 2,
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(be.release) }) }
	t.Cleanup(release)

	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	a.timing.LostRunCheck = 5 * time.Millisecond
	a.timing.LostRunQuiet = 5 * time.Millisecond
	a.timing.RestCheckWait = 2 * time.Second

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	a.stepTurn(t.Context(), s, "root", turn.EventStreamResumed{}, stepOpts{})
	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "ConfirmLost did not enter its SessionBusy check (call #2)")
	}

	// Prove ConfirmLost is genuinely in flight (call #2 reached, steers inhibited).
	require.Equal(t, int32(2), be.calls.Load())
	s.mu.Lock()
	require.True(t, s.turn.Snapshot().SteersClosed, "ConfirmLost must be active before injecting work")
	s.mu.Unlock()

	// Inject relevant work while ConfirmLost is paused, advancing WorkRev.
	a.stepTurn(t.Context(), s, "root", turn.EventWorkChanged{Relevant: true, RootBusy: true}, stepOpts{})

	// Release ConfirmLost's SessionBusy reply so EventLostRunConfirmResult{Confirmed:true}
	// reaches internal/turn and is rejected by WorkRev.
	release()

	// Wait deterministically for internal/turn to process and reject the stale
	// confirmation (SteersClosed returns to false when lost-run checks restart).
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.turn.Snapshot().SteersClosed
	}, 2*time.Second, time.Millisecond, "stale ConfirmLost result was not processed and rejected")

	assert.Zero(t, be.cancelCnt.Load(), "backend.Cancel must not be called when work invalidates ConfirmLost")

	// Hand off cleanly to exit drivePrompt.
	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
	<-answered
	assert.Zero(t, be.cancelCnt.Load())
}

// TestTurnRaceLostRunReplacedPromptDoesNotClearNewBusyFlag proves that a stale
// confirmLost worker for P1 cannot treat P1's replacement by P2 as a recovered
// run or clear P2's live busy flag.
func TestTurnRaceLostRunReplacedPromptDoesNotClearNewBusyFlag(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	be := &busyGateBackend{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(be.release) }) }
	t.Cleanup(release)

	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	a.timing.RestCheckWait = 2 * time.Second

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	done := make(chan lostConfirmOutcome, 1)
	go func() {
		done <- a.confirmLost(t.Context(), s, p1, "root")
	}()

	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "confirmLost did not enter SessionBusy")
	}

	// Replace P1 with P2 and mark root busy for P2.
	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
	a.endHold(s, p1)
	p2 := begin(t, a, s, "second", "run-2")
	s.promptPosted(p2)
	a.work.SetBusy("root", true)

	release()
	res := <-done
	assert.False(t, res.settled, "replaced prompt must not report settled")
	assert.False(t, res.confirmed, "replaced prompt must not report confirmed")
	assert.True(t, a.work.Busy("root"), "P1's stale worker must not clear P2's busy flag")
}

// TestTurnRaceSupersededRunnerCannotCancelReplacement proves that a superseded
// promptCoord for P1 cannot cancel or close steers on replacement prompt P2.
func TestTurnRaceSupersededRunnerCannotCancelReplacement(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{})}
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	staleCoord := &promptCoord{a: a, ctx: t.Context(), s: s, p: p1, sid: "root"}

	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
	a.endHold(s, p1)

	p2 := begin(t, a, s, "second", "run-2")
	s.promptPosted(p2)

	out := staleCoord.Step(turn.EventContextCancelled{Gen: p1.gen})
	assert.Equal(t, "stale_prompt_gen", out.Reason)
	assert.Empty(t, out.Effects)

	out = staleCoord.Step(turn.EventDisconnect{Gen: p1.gen, RootBusy: true})
	assert.Equal(t, "stale_prompt_gen", out.Reason)
	assert.Empty(t, out.Effects)

	s.mu.Lock()
	snap := s.turn.Snapshot()
	s.mu.Unlock()
	assert.Equal(t, turn.PhaseRunning, snap.Phase)
	assert.Equal(t, p2.gen, snap.Gen)
	assert.False(t, snap.SteersClosed)
}

// TestTurnRaceHandOffWaitsForAnsweringPrompt proves handOff still waits
// boundedly on p.done even when P1 is already in PhaseAnswering.
func TestTurnRaceHandOffWaitsForAnsweringPrompt(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{})}
	a.timing.HandOffWait = 2 * time.Second
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	// Move P1 into PhaseAnswering without closing p1.done yet.
	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p1.gen}, stepOpts{expectedPrompt: p1})
	require.Equal(t, turn.PhaseAnswering, s.turn.Phase())

	handOffDone := make(chan struct{})
	go func() {
		a.handOff(t.Context(), s)
		close(handOffDone)
	}()

	select {
	case <-handOffDone:
		require.FailNow(t, "handOff returned before answering prompt closed p.done")
	case <-time.After(30 * time.Millisecond):
	}

	a.endHold(s, p1)
	select {
	case <-handOffDone:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "handOff did not unblock after p.done closed")
	}
}

// TestTurnRaceResubscribeFailedCatchUpRearmsHeldPrompt proves that a failed
// Messages call during resubscribe catch-up still rearms TimerHoldQuiet on an
// idle held prompt instead of stranding it.
func TestTurnRaceResubscribeFailedCatchUpRearmsHeldPrompt(t *testing.T) {
	t.Parallel()
	be := &busyGateBackend{msgsErr: errors.New("temporary 503")}
	a := turnAgent()
	w := &workspace{ready: make(chan struct{}), be: be}
	a.streams.workspaces["/w"] = w
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	// Drop the stream (cancels TimerHoldQuiet) and drain pending effects.
	a.stepTurn(t.Context(), s, "root", turn.EventStreamEnded{}, stepOpts{})
	coord := &promptCoord{a: a, ctx: t.Context(), s: s, p: p1, sid: "root"}
	_ = coord.DrainEffects()
	// Drain any effects from EventStreamResumed right before Messages fails so
	// the assertion only inspects effects produced after the failed read.
	be.onMsgs = func() { _ = coord.DrainEffects() }

	// Catch-up fails because Messages returns an error.
	behind := a.streams.catchUp(t.Context(), be, "/w", w)
	assert.True(t, behind["root"])

	// TimerHoldQuiet must have been rearmed so the held prompt can settle.
	drained := coord.DrainEffects()
	hasQuiet := false
	for _, eff := range drained {
		if st, ok := eff.(turn.EffectScheduleTimer); ok && st.Kind == turn.TimerHoldQuiet {
			hasQuiet = true
		}
	}
	assert.True(t, hasQuiet, "failed resubscribe catch-up must not strand an idle held prompt")
}

// TestTurnRaceStaleTimerCancelDoesNotStopReplacementTimer proves that an older
// EffectCancelTimer carrying an earlier fence cannot stop a replacement timer
// armed with a newer fence.
func TestTurnRaceStaleTimerCancelDoesNotStopReplacementTimer(t *testing.T) {
	t.Parallel()
	var tm turnTimer
	oldFence := turn.Fence{PromptGen: 1, WorkRev: 1, Attempt: 1}
	newFence := turn.Fence{PromptGen: 1, WorkRev: 2, Attempt: 2}

	tm.start(time.Hour, newFence)
	require.NotNil(t, tm.ch())

	tm.stopFence(oldFence)
	assert.NotNil(t, tm.ch(), "stale fence must not cancel replacement timer")

	tm.stopFence(newFence)
	assert.Nil(t, tm.ch(), "matching fence must cancel active timer")
}

// TestTurnRaceLostRunCancelRevalidatesFenceBeforeDispatch proves that
// cancelConfirmedLostRun rechecks AllowLostRunCancel before calling
// backend.Cancel so fresh work arriving after authorization suppresses the
// session-wide Crush cancel.
func TestTurnRaceLostRunCancelRevalidatesFenceBeforeDispatch(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	be := &busyGateBackend{}
	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	a.timing.LostRunCheck = 5 * time.Millisecond
	a.timing.LostRunQuiet = 5 * time.Millisecond

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	out := a.stepTurn(t.Context(), s, "root", turn.EventStreamResumed{}, stepOpts{})
	var lostFence turn.Fence
	for _, eff := range out.Effects {
		if st, ok := eff.(turn.EffectScheduleTimer); ok && st.Kind == turn.TimerLostRunCheck {
			lostFence = st.Fence
		}
	}
	out = a.stepTurn(t.Context(), s, "root", turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: lostFence}, stepOpts{})
	var chkFence turn.Fence
	for _, eff := range out.Effects {
		if chk, ok := eff.(turn.EffectCheckLostRun); ok {
			chkFence = chk.Fence
		}
	}
	out = a.stepTurn(t.Context(), s, "root", turn.EventLostRunCheckResult{Fence: chkFence, Busy: false}, stepOpts{})
	var confirmFence turn.Fence
	for _, eff := range out.Effects {
		if conf, ok := eff.(turn.EffectConfirmLostRun); ok {
			confirmFence = conf.Fence
		}
	}
	out = a.stepTurn(t.Context(), s, "root", turn.EventLostRunConfirmResult{Fence: confirmFence, Confirmed: true}, stepOpts{})
	var cancelFence turn.Fence
	for _, eff := range out.Effects {
		if c, ok := eff.(turn.EffectCancelLostRun); ok {
			cancelFence = c.Fence
		}
	}
	require.NotZero(t, cancelFence.Attempt)

	// New relevant work arrives BEFORE the worker dispatches backend.Cancel.
	a.stepTurn(t.Context(), s, "root", turn.EventWorkChanged{Relevant: true, RootBusy: true}, stepOpts{})

	cancelled := a.cancelConfirmedLostRun(t.Context(), s, p1, "root", cancelFence, false)
	assert.False(t, cancelled)
	assert.Zero(t, be.cancelCnt.Load(), "stale fence must suppress backend.Cancel dispatch")
}

// TestTurnRaceReplacedPromptRunnerExitsLocally proves that if a successor
// prompt replaces p1 before p1 receives EffectFlushAndAnswer, p1's drivePrompt
// exits cleanly on its next event instead of hanging indefinitely.
func TestTurnRaceReplacedPromptRunnerExitsLocally(t *testing.T) {
	t.Parallel()
	tree := subagent.NewTree()
	be := &busyGateBackend{}
	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}

	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx1, s, p1, "root")
	}()

	// Replace p1 with p2 before p1 settles.
	_ = begin(t, a, s, "second", "run-2")

	// Cancelling p1's context steps EventContextCancelled -> stale_prompt_gen -> local exit.
	cancel1()
	select {
	case end := <-answered:
		assert.Equal(t, turn.StopCancelled, end.Reason)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "replaced prompt runner hung instead of exiting locally")
	}
}

// TestTurnRaceLateCancelDoesNotCancelSuccessorPrompt proves that a
// session/cancel whose reader target set excludes the currently active prompt
// does not cancel that successor prompt or send a session-wide Cancel to Crush.
func TestTurnRaceLateCancelDoesNotCancelSuccessorPrompt(t *testing.T) {
	t.Parallel()
	be := &busyGateBackend{}
	a := turnAgent()
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	// Reader saw P1, then C1, then P2.
	a.promptCancels.arrived(acp.AgentMethodSessionPrompt, "root", "p1-key")
	a.promptCancels.arrived(acp.AgentMethodSessionCancel, "root", "c1-key")
	a.promptCancels.arrived(acp.AgentMethodSessionPrompt, "root", "p2-key")

	// P2 is now the active posted prompt when C1's handler runs.
	p2 := begin(t, a, s, "second", "run-2")
	p2.reqKey = "p2-key"
	s.promptPosted(p2)

	target := a.promptCancels.cancel("c1-key", "root")
	err := a.cancelSession(t.Context(), s, "root", target)
	require.NoError(t, err)
	assert.Equal(t, turn.PhaseRunning, s.turn.Phase(), "late cancel for P1 must not cancel P2")
	assert.Zero(t, be.cancelCnt.Load(), "late cancel for P1 must not send backend.Cancel for P2")
}

// TestTurnRaceCancelPreservesLongerCallerDeadline proves that cancelSession
// preserves a caller's longer deadline (such as DeleteSession's DeleteWait)
// instead of truncating the root Cancel request to RestCheckWait.
func TestTurnRaceCancelPreservesLongerCallerDeadline(t *testing.T) {
	t.Parallel()
	be := &busyGateBackend{
		cancelFn: func(ctx context.Context, _ string) error {
			select {
			case <-time.After(60 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	a := turnAgent()
	a.timing.RestCheckWait = 15 * time.Millisecond
	a.timing.CancelGrace = 2 * time.Second
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	delCtx, delCancel := context.WithTimeout(t.Context(), time.Second)
	defer delCancel()
	err := a.cancelSession(delCtx, s, "root", cancelTarget{})
	require.NoError(t, err, "root cancel should inherit caller deadline longer than RestCheckWait")

	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	<-answered
}

// TestTurnRaceSecondCancelRetriesAfterFailedFirstCancel proves that a second
// cancelSession (such as a retry or DeleteSession) joins an in-flight cancel
// and issues a fresh backend.Cancel if the first attempt failed while the
// prompt is still in PhaseCancelling.
func TestTurnRaceSecondCancelRetriesAfterFailedFirstCancel(t *testing.T) {
	t.Parallel()
	transient := errors.New("temporary 503")
	var calls atomic.Int32
	be := &busyGateBackend{
		cancelFn: func(context.Context, string) error {
			if calls.Add(1) == 1 {
				return transient
			}
			return nil
		},
	}
	a := turnAgent()
	a.timing.CancelGrace = 2 * time.Second
	a.streams.workspaces["/w"] = &workspace{ready: make(chan struct{}), be: be}
	s := &session{cwd: "/w"}
	a.reg.sessions["root"] = s

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	err1 := a.cancelSession(t.Context(), s, "root", cancelTarget{})
	require.ErrorIs(t, err1, transient)
	assert.Equal(t, turn.PhaseCancelling, s.turn.Phase())

	err2 := a.cancelSession(t.Context(), s, "root", cancelTarget{})
	require.NoError(t, err2)
	assert.Equal(t, int32(2), be.cancelCnt.Load(), "second cancel must retry after failed first cancel")

	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	<-answered
}

type stepNotifyHandler struct {
	event  string
	notify chan struct{}
}

func (h *stepNotifyHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *stepNotifyHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *stepNotifyHandler) WithGroup(string) slog.Handler            { return h }
func (h *stepNotifyHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "turn step" {
		return nil
	}
	r.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "event" && attr.Value.String() == h.event {
			select {
			case h.notify <- struct{}{}:
			default:
			}
			return false
		}
		return true
	})
	return nil
}
