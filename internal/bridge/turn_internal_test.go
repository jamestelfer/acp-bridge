package bridge

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

func turnAgent() *Agent {
	a := &Agent{
		work:   subagent.NewTracker(subagent.NewTree()),
		timing: defaultTiming(),
		log:    slog.New(slog.DiscardHandler),
		spans:  turnTrace{serve: context.Background()},
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	return a
}

// begin starts a prompt in s the way Prompt does, and returns it.
func begin(t *testing.T, a *Agent, s *session, text, runID string) *prompt {
	t.Helper()
	p, err := a.beginHold(s, "root", text, runID)
	require.NoError(t, err)
	return p
}

func finishOf(messageID string) *translate.Update {
	return &translate.Update{Kind: translate.TurnEnded, MessageID: messageID, StopReason: "end_turn"}
}

func completeOf(runID, messageID string) *translate.Update {
	return &translate.Update{Kind: translate.RunCompleted, RunID: runID, MessageID: messageID}
}

func closedSession(a *Agent) *session {
	s := &session{}
	a.reg.closeSessionState(s, "root", "test", nil)
	return s
}

func pendingFlush(p *prompt) (turnEnd, bool) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	for _, eff := range p.pending {
		if f, ok := eff.(turn.EffectFlushAndAnswer); ok {
			return fromTurnEnd(f.End), true
		}
	}
	return turnEnd{}, false
}

func snapEnd(s *session) turnEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fromTurnEnd(s.machineLocked(turn.Config{}).Snapshot().End)
}

func TestBeginningAPromptRunsTheSession(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}

	p := begin(t, a, s, "hello", "run-1")

	st := s.status()
	assert.Equal(t, phaseRunning, st.Phase)
	assert.Equal(t, "hello", st.Pending)
	assert.False(t, st.Posted)
	assert.True(t, st.active())
	assert.Equal(t, uint64(1), p.gen)
}

func TestBeginningAPromptInAClosedSessionIsRefused(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	s := closedSession(a)

	_, err := a.beginHold(s, "root", "hello", "run-1")

	require.ErrorIs(t, err, errClosing)
	assert.Nil(t, s.currentPrompt())
}

func TestPostedPromptIsMarkedPosted(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	s.promptPosted(p)

	assert.True(t, s.status().Posted)
}

func TestRunCompleteEndsTheOwnRunAndHoldsThePrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))

	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	assert.Equal(t, acp.StopReasonEndTurn, snapEnd(s).reason)
	assert.Equal(t, phaseHeld, s.status().Phase, "the own run ended; the prompt waits for what it started")
	assert.True(t, p.ownRunEnded())
}

func TestRunCompleteOfAnotherRunIsIgnored(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	a.runCompleted(t.Context(), s, "root", completeOf("run-2", "m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("", "m1"))

	assert.False(t, p.ownRunEnded())
	assert.Equal(t, phaseRunning, s.status().Phase)
}

func TestFailedOwnRunEndsThePromptWithAnErrorAndIsNotHeld(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	u := completeOf("run-1", "")
	u.RunError = "provider fell over"

	a.runCompleted(t.Context(), s, "root", u)

	end, ok := pendingFlush(p)
	require.True(t, ok)
	require.Error(t, end.err)
	assert.Equal(t, phaseAnswering, s.status().Phase, "the prompt commits its error answer immediately")
}

func TestStoredFinishEndsARunThatEndedWhileTheStreamWasDown(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	msgs := []msgRef{{"u1", "user"}, {"m1", "assistant"}}
	require.True(t, s.endsRun(msgs, 1))

	assert.True(t, a.settleStored(t.Context(), s, "root", "m1", false))

	assert.True(t, p.ownRunEnded())
	assert.Equal(t, phaseHeld, s.status().Phase)
	assert.False(t, a.settleStored(t.Context(), s, "root", "m1", false), "an ended run is not ended twice")
}

func TestLaterTurnsInTheRootChangeHowAHeldPromptEnds(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	a.noteRootTurnEnded(t.Context(), s, "root", "m2", turnEnd{reason: acp.StopReasonMaxTokens})

	assert.Equal(t, acp.StopReasonMaxTokens, snapEnd(s).reason, "the report turn's end is the prompt's")
	a.noteRootTurnEnded(t.Context(), s, "root", "m1", turnEnd{reason: acp.StopReasonRefusal})
	assert.Equal(t, acp.StopReasonMaxTokens, snapEnd(s).reason, "the own run's last message does not replace it")
}

func TestTurnThatEndedBeforeTheOwnRunEndedDoesNotChangeHowThePromptEnds(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")

	a.noteRootTurnEnded(t.Context(), s, "root", "m2", turnEnd{reason: acp.StopReasonMaxTokens})

	assert.Equal(t, acp.StopReasonEndTurn, snapEnd(s).reason)
}

func TestHeldWorkChangingWakesThePrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	select {
	case <-p.notify:
	default:
	}

	a.reg.sessions["root"] = s

	a.pokeHolds(t.Context(), []string{"root", "unknown"})

	select {
	case <-p.notify:
	default:
		assert.Fail(t, "the prompt was not woken")
	}
}

func TestEchoOfThePromptIsRecognisedOnce(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")

	assert.False(t, s.takeSent("someone else's", "u0"))
	assert.True(t, s.takeSent("hello", "u1"))
	assert.False(t, s.takeSent("hello", "u2"), "only the first echo is the prompt's own")
	st := s.status()
	assert.Equal(t, "u1", st.Own)
	assert.Empty(t, st.Pending)
}

func TestFinishingThePromptReturnsTheSessionToIdle(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	a.endHold(s, p)

	assert.Equal(t, phaseIdle, s.status().Phase)
	assert.Nil(t, s.currentPrompt())
	select {
	case <-p.done:
	default:
		assert.Fail(t, "done was not closed")
	}
	assert.NotPanics(t, func() { a.endHold(s, p) }, "finishing twice is harmless")
}

func TestFinishingAHeldPromptReturnsTheSessionToIdle(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	require.Equal(t, phaseHeld, s.status().Phase)

	s.finishPrompt(p)

	assert.Equal(t, phaseIdle, s.status().Phase)
	assert.Nil(t, s.currentPrompt())
}

func TestFinishingACancellingPromptReturnsTheSessionToIdle(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	a.stepTurn(t.Context(), s, "root", turn.EventCancel{RootBusy: true}, stepOpts{})
	require.Equal(t, phaseCancelling, s.status().Phase)

	s.finishPrompt(p)

	assert.Equal(t, phaseIdle, s.status().Phase)
	assert.Nil(t, s.currentPrompt())
}

func TestAnsweringAPromptEndsWhatItShows(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{}, stepOpts{})

	assert.Equal(t, phaseAnswering, s.status().Phase)
	assert.False(t, s.status().active())
	a.stepTurn(t.Context(), s, "root", turn.EventContextCancelled{}, stepOpts{})
	a.stepTurn(t.Context(), s, "root", turn.EventCancel{}, stepOpts{})
	assert.Equal(t, phaseAnswering, s.status().Phase, "a late cancel does not show the prompt's work again")
	_, external := s.externalWork()
	assert.False(t, external, "the prompt has not returned")
	assert.Same(t, p, s.currentPrompt())
	s.finishPrompt(p)
	assert.Equal(t, phaseIdle, s.status().Phase)
}

func TestAnsweringAPromptLeavesAClosedSessionClosed(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")
	a.reg.closeSessionState(s, "root", "test", nil)

	a.stepTurn(t.Context(), s, "root", turn.EventHandOff{}, stepOpts{})

	assert.Equal(t, phaseClosed, s.status().Phase)
}

func TestHandOffTellsTheHeldPromptAndWaitsForItToReturn(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	returned := make(chan struct{})
	go func() {
		<-p.notify
		a.endHold(s, p)
		close(returned)
	}()

	a.handOff(t.Context(), s)

	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the hand-off did not wait for the held prompt")
	}
}

func TestCancelledPromptIsNotHandedOff(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	a.timing.HandOffWait = 10 * time.Millisecond
	p := begin(t, a, s, "hello", "run-1")

	a.stepTurn(t.Context(), s, "root", turn.EventCancel{RootBusy: true}, stepOpts{})
	select {
	case <-p.notify:
	default:
	}
	a.handOff(t.Context(), s)

	assert.Equal(t, phaseCancelling, s.status().Phase)
}

func TestSDKCancellingThePromptContextMovesItToCancelling(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	require.Equal(t, phaseHeld, s.status().Phase)

	a.stepTurn(t.Context(), s, "root", turn.EventContextCancelled{}, stepOpts{})

	assert.Equal(t, phaseCancelling, s.status().Phase)
}

func TestLostStreamEndsTheWaitingPromptWithAnError(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	a.stepTurn(t.Context(), s, "root", turn.EventStreamEnded{Err: errStreamLost}, stepOpts{})

	end, ok := pendingFlush(p)
	require.True(t, ok)
	require.ErrorIs(t, end.err, errStreamLost)
}

func TestStatusIsSteerableOnlyWhileARunIsInFlightAndNothingAsksTheEditor(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		st   turnStatus
		want bool
	}{
		"idle":                             {turnStatus{Phase: phaseIdle}, false},
		"running before Crush has it":      {turnStatus{Phase: phaseRunning, Root: rootOwn}, false},
		"running with its run in flight":   {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn}, true},
		"running, queued behind another":   {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOther}, false},
		"running, between two turns":       {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootNone}, false},
		"running a compaction":             {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn, Compacting: true}, false},
		"running, and takes no more":       {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn, SteersClosed: true}, false},
		"running, waiting on a question":   {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn, Asks: []askRef{{askQuestions, "b", "s"}}}, false},
		"running, waiting on permission":   {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn, Asks: []askRef{{askPermission, "p", "s"}}}, false},
		"running on a stale stream":        {turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Root: rootOwn, Stale: true}, false},
		"held, a report turn runs":         {turnStatus{Phase: phaseHeld, RootBusy: true, Root: rootReport}, true},
		"held, a steer's turn runs":        {turnStatus{Phase: phaseHeld, RootBusy: true, Root: rootSteered}, true},
		"held, another client's turn runs": {turnStatus{Phase: phaseHeld, RootBusy: true, Root: rootOther}, false},
		"held, the root is idle":           {turnStatus{Phase: phaseHeld, Root: rootReport}, false},
		"cancelling":                       {turnStatus{Phase: phaseCancelling, Posted: true, RootBusy: true, Root: rootOwn}, false},
		"answering":                        {turnStatus{Phase: phaseAnswering, Posted: true, RootBusy: true, Root: rootOwn}, false},
		"another client's turn":            {turnStatus{Phase: phaseExternal, RootBusy: true}, false},
		"closed":                           {turnStatus{Phase: phaseClosed}, false},
		"running, but Crush runs nothing":  {turnStatus{Phase: phaseRunning, Posted: true, Root: rootOwn}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.st.steerable())
		})
	}
}

func TestStatusSnapshotsThePromptAndItsAsksTogether(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	a.reg.sessions["root"] = s
	p := begin(t, a, s, "hello", "run-1")
	s.promptPosted(p)
	a.noteUserMessage(t.Context(), userMessageOf("u1", "hello", false))
	a.work.SetBusy("root", true)
	require.True(t, a.status("root", s).steerable())
	s.addAsk(&ask{kind: askPermission, id: "p1", origin: "sess"})
	s.addAsk(&ask{kind: askQuestions, id: "b1", origin: "sess"})

	st := a.status("root", s)

	assert.Equal(t, phaseRunning, st.Phase)
	assert.True(t, st.Posted)
	assert.Equal(t, []askRef{{askQuestions, "b1", "sess"}, {askPermission, "p1", "sess"}}, st.Asks)
	assert.False(t, st.steerable(), "an ask is pending")
}

func TestEarlierPromptReturningLateLeavesTheNewPromptAlone(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	a.timing.HandOffWait = 20 * time.Millisecond
	var logs bytes.Buffer
	a.log = diag.NewLogger(&logs, slog.LevelDebug)
	old := begin(t, a, s, "first", "run-1")
	a.handOff(t.Context(), s) // the held prompt does not answer: the hand-off gives up
	assert.Contains(t, logs.String(), "held prompt did not answer before the new prompt")
	next := begin(t, a, s, "second", "run-2")

	var wg sync.WaitGroup
	wg.Go(func() { a.endHold(s, old) }) // the old Prompt call returns late, as its defers run
	wg.Go(func() {
		a.recordFinish(t.Context(), s, "root", finishOf("m2"))
		a.runCompleted(t.Context(), s, "root", completeOf("run-2", "m2"))
	})
	wg.Wait()

	assert.Same(t, next, s.currentPrompt(), "the old prompt's return did not clear the new one")
	assert.True(t, next.ownRunEnded(), "the new prompt's end was not dropped")
	assert.Equal(t, acp.StopReasonEndTurn, snapEnd(s).reason)
	assert.True(t, s.takeSent("second", "u2"), "the new prompt's echo record is intact")
}

func TestFinishingAnEarlierPromptDoesNotMoveTheSessionOutOfTheNewOnesPhase(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	old := begin(t, a, s, "first", "run-1")
	begin(t, a, s, "second", "run-2")

	s.finishPrompt(old)

	assert.Equal(t, phaseRunning, s.status().Phase)
}

func TestFirstSignOfAnotherClientsTurnMovesAnIdleSessionToExternal(t *testing.T) {
	t.Parallel()
	s := &session{}

	tr, ok := s.externalWork()

	require.True(t, ok)
	assert.Equal(t, transition{from: phaseIdle, to: phaseExternal, cause: causeExternalWork}, tr)
	assert.Equal(t, phaseExternal, s.status().Phase)
	_, again := s.externalWork()
	assert.False(t, again, "the turn is already under way")
}

func TestAnotherClientsWorkDoesNotDisturbAPromptOrAClosedSession(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	begin(t, a, s, "hello", "run-1")
	_, ok := s.externalWork()
	assert.False(t, ok, "the editor's own prompt is under way")
	assert.Equal(t, phaseRunning, s.status().Phase)

	closed := closedSession(a)
	_, ok = closed.externalWork()
	assert.False(t, ok)
	assert.Equal(t, phaseClosed, closed.status().Phase)
}

func TestAnotherClientsTurnEndingReturnsTheSessionToIdle(t *testing.T) {
	t.Parallel()
	s := &session{}
	_, _ = s.externalWork()

	tr, ok := s.externalEnded(&translate.Update{Kind: translate.TurnEnded})

	require.True(t, ok)
	assert.Equal(t, causeTurnEnded, tr.cause)
	assert.Equal(t, phaseIdle, s.status().Phase)
	_, again := (&session{}).externalEnded(nil)
	assert.False(t, again, "an idle session has no external turn to end")
}

func TestAPromptBeginningEndsAnExternalTurn(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	_, _ = s.externalWork()

	begin(t, a, s, "hello", "run-1")

	assert.Equal(t, phaseRunning, s.status().Phase)
}

func TestStreamEndingEndsTheExternalTurnAndMakesAnySessionStale(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*session){
		"idle":     func(*session) {},
		"external": func(s *session) { _, _ = s.externalWork() },
		"running":  func(s *session) { begin(t, turnAgent(), s, "hello", "run-1") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &session{}
			set(s)
			was := s.status().Phase

			tr, ended := s.streamEnded()

			assert.Equal(t, was == phaseExternal, ended)
			if ended {
				assert.Equal(t, causeStreamEnded, tr.cause)
				assert.Equal(t, phaseIdle, s.status().Phase)
			} else {
				assert.Equal(t, was, s.status().Phase, "a prompt's turn is for the stream-loss path to end")
			}
			assert.True(t, s.status().Stale)
		})
	}
}

func TestCatchingUpClearsStale(t *testing.T) {
	t.Parallel()
	s := &session{}
	_, _ = s.streamEnded()

	s.caughtUp()

	assert.False(t, s.status().Stale)
}

func TestExternalAndStaleSessionsAreNeverSteerable(t *testing.T) {
	t.Parallel()
	assert.False(t, turnStatus{Phase: phaseExternal, Posted: true, RootBusy: true, Root: rootOwn}.steerable(), "another client's turn is never steered")
	assert.False(t, turnStatus{Phase: phaseRunning, Posted: true, RootBusy: true, Stale: true, Root: rootOwn}.steerable(), "a session that missed events is not known to be running")
}

func TestPhaseChangesStartAndEndTheCrushTurnSpan(t *testing.T) {
	t.Parallel()
	ctx, rec := diagtest.New(t)
	tt := &turnTrace{serve: ctx}
	s := &session{}
	w := &workspace{}

	begun, _ := s.externalWork()
	tt.transitioned(s, w, "sess", begun)
	_, open := s.trace.turnContext()
	require.True(t, open)

	ended, _ := s.streamEnded()
	tt.transitioned(s, w, "", ended)

	_, open = s.trace.turnContext()
	assert.False(t, open)
	ends := endsOf(rec, "crush.turn")
	require.Len(t, ends, 1)
	assert.Equal(t, "abandoned", ends[0].String("status"))
	assert.Equal(t, "stream ended", ends[0].String("reason"))
}

func TestBeginPromptAppliesTurnConfigAfterExternalWork(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	// External work touches s.turn before any prompt begins.
	_, _ = s.externalWork()

	p := &prompt{s: s, sid: "sess", runID: "run-1", text: "hi", notify: make(chan struct{}, 1), done: make(chan struct{})}
	require.NoError(t, s.beginPrompt(p, turn.Config{LostRunQuietChecks: 4}, true))
	s.promptPosted(p)

	out := a.stepTurn(t.Context(), s, "sess", turn.EventStreamResumed{}, stepOpts{})
	var fence turn.Fence
	for _, eff := range out.Effects {
		if sched, ok := eff.(turn.EffectScheduleTimer); ok && sched.Kind == turn.TimerLostRunCheck {
			fence = sched.Fence
		}
	}
	require.NotZero(t, fence.PromptGen, "stream resume should arm the lost-run check timer")

	// The first 3 idle checks must reschedule instead of confirming lost.
	for i := range 3 {
		out = a.stepTurn(t.Context(), s, "sess", turn.EventLostRunCheckResult{Fence: fence, Busy: false}, stepOpts{})
		for _, eff := range out.Effects {
			_, confirmed := eff.(turn.EffectConfirmLostRun)
			assert.False(t, confirmed, "idle check %d should not confirm lost before LostRunQuietChecks", i+1)
			if sched, ok := eff.(turn.EffectScheduleTimer); ok && sched.Kind == turn.TimerLostRunCheck {
				fence = sched.Fence
			}
		}
	}

	// The 4th idle check confirms lost.
	out = a.stepTurn(t.Context(), s, "sess", turn.EventLostRunCheckResult{Fence: fence, Busy: false}, stepOpts{})
	confirmed := false
	for _, eff := range out.Effects {
		if _, ok := eff.(turn.EffectConfirmLostRun); ok {
			confirmed = true
		}
	}
	assert.True(t, confirmed, "4th idle check should emit EffectConfirmLostRun")
}

func TestTurnStepLoggingInfoDebugSplit(t *testing.T) {
	t.Parallel()

	t.Run("INFO logs transitions, rejections, and commits without message text", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		a, s := turnAgent(), &session{}
		a.log = diag.NewLogger(&buf, slog.LevelInfo)

		p := begin(t, a, s, "secret prompt text", "run-1")
		s.promptPosted(p)

		// Ordinary non-transitioning EventUserMessage and EventWorkChanged must stay silent at INFO.
		a.stepTurn(t.Context(), s, "root", turn.EventUserMessage{
			MessageID: "u1",
			Text:      "secret prompt text",
			Prompted:  true,
		}, stepOpts{})
		a.stepTurn(t.Context(), s, "root", turn.EventWorkChanged{Idle: false, RootBusy: true, Relevant: true}, stepOpts{})
		assert.Empty(t, buf.String(), "non-transition steps must not log at INFO")

		// Rejected event (stale gen) logs at INFO with reason.
		a.stepTurn(t.Context(), s, "root", turn.EventCancel{Gen: 999}, stepOpts{})
		assert.Contains(t, buf.String(), `"msg":"turn step"`)
		assert.Contains(t, buf.String(), `"reason":"stale_prompt_gen"`)

		// Transition + commit logs at INFO without leaking prompt text.
		a.stepTurn(t.Context(), s, "root", turn.EventHandOff{Gen: p.gen}, stepOpts{expectedPrompt: p})
		got := buf.String()
		assert.Contains(t, got, `"event":"hand_off"`)
		assert.Contains(t, got, `"from":"running"`)
		assert.Contains(t, got, `"to":"answering"`)
		assert.Contains(t, got, `"commit_answer"`)
		assert.NotContains(t, got, "secret prompt text")
	})

	t.Run("DEBUG logs every step including fence metadata", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		a, s := turnAgent(), &session{}
		a.log = diag.NewLogger(&buf, slog.LevelDebug)

		p := begin(t, a, s, "secret prompt text", "run-1")
		s.promptPosted(p)

		a.stepTurn(t.Context(), s, "root", turn.EventWorkChanged{Idle: false, RootBusy: true, Relevant: true}, stepOpts{})
		got := buf.String()
		assert.Contains(t, got, `"level":"DEBUG"`)
		assert.Contains(t, got, `"msg":"turn step"`)
		assert.Contains(t, got, `"event":"work_changed"`)
		assert.NotContains(t, got, "secret prompt text")
	})
}
