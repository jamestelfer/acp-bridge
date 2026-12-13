package bridge

import (
	"bytes"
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
)

func turnAgent() *Agent {
	return &Agent{
		work:   subagent.NewTracker(subagent.NewTree()),
		timing: defaultTiming(),
		log:    slog.New(slog.DiscardHandler),
	}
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

func received(p *prompt) (turnEnd, bool) {
	select {
	case e := <-p.ended:
		return e, true
	default:
		return turnEnd{}, false
	}
}

// Every row of #179's transition table that the live paths now use has a test
// here: the phase it leaves the session in, and what it tells the prompt.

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
	a, s := turnAgent(), &session{phase: phaseClosed}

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
	s.recordFinish(finishOf("m1"))

	s.runCompleted(completeOf("run-1", "m1"))

	end, ok := received(p)
	require.True(t, ok)
	assert.Equal(t, acp.StopReasonEndTurn, end.reason)
	assert.Equal(t, phaseHeld, s.status().Phase, "the own run ended; the prompt waits for what it started")
	assert.True(t, p.ownRunEnded())
}

func TestRunCompleteOfAnotherRunIsIgnored(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	s.runCompleted(completeOf("run-2", "m1"))
	s.runCompleted(completeOf("", "m1"))

	_, ok := received(p)
	assert.False(t, ok)
	assert.Equal(t, phaseRunning, s.status().Phase)
}

func TestFinishGraceEndsARunWhoseFinishNeverComes(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	a.timing.FinishGrace = 20 * time.Millisecond
	p := begin(t, a, s, "hello", "run-1")

	s.runCompleted(completeOf("run-1", "m1"))
	assert.Equal(t, phaseRunning, s.status().Phase, "waiting for the finish of m1")

	select {
	case end := <-p.ended:
		assert.Equal(t, acp.StopReasonEndTurn, end.reason)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the run was not ended at the grace")
	}
	assert.Equal(t, phaseHeld, s.status().Phase)
}

func TestFailedOwnRunEndsThePromptWithAnErrorAndIsNotHeld(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	u := completeOf("run-1", "")
	u.RunError = "provider fell over"

	s.runCompleted(u)

	end, ok := received(p)
	require.True(t, ok)
	require.Error(t, end.err)
	assert.Equal(t, phaseRunning, s.status().Phase, "the prompt answers and finishes; it holds for nothing")
}

func TestStoredFinishEndsARunThatEndedWhileTheStreamWasDown(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	s.recordFinish(finishOf("m1"))
	turn := []msgRef{{"u1", "user"}, {"m1", "assistant"}}
	require.True(t, s.endsRun(turn, 1))

	assert.True(t, s.settleStored("m1"))

	_, ok := received(p)
	assert.True(t, ok)
	assert.Equal(t, phaseHeld, s.status().Phase)
	assert.False(t, s.settleStored("m1"), "an ended run is not ended twice")
}

func TestLaterTurnsInTheRootChangeHowAHeldPromptEnds(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	s.recordFinish(finishOf("m1"))
	s.runCompleted(completeOf("run-1", "m1"))

	s.noteRootTurn(turnEnd{reason: acp.StopReasonMaxTokens}, "m2")

	assert.Equal(t, acp.StopReasonMaxTokens, p.soFar().reason, "the report turn's end is the prompt's")
	s.noteRootTurn(turnEnd{reason: acp.StopReasonRefusal}, "m1")
	assert.Equal(t, acp.StopReasonMaxTokens, p.soFar().reason, "the own run's last message does not replace it")
}

func TestTurnThatEndedBeforeTheOwnRunEndedDoesNotChangeHowThePromptEnds(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	s.noteRootTurn(turnEnd{reason: acp.StopReasonMaxTokens}, "m2")

	assert.Equal(t, acp.StopReasonEndTurn, p.soFar().reason)
}

func TestEarlierPromptsGraceTimerSettlesItsOwnPromptOnly(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	a.timing.FinishGrace = 30 * time.Millisecond
	first := begin(t, a, s, "one", "run-1")
	s.runCompleted(completeOf("run-1", "m1"))
	second := begin(t, a, s, "two", "run-2")

	select {
	case <-first.ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the first prompt was not settled by its own timer")
	}

	_, ok := received(second)
	assert.False(t, ok, "the first prompt's timer must not end the second")
	assert.False(t, second.ownRunEnded())
	assert.Equal(t, phaseRunning, s.status().Phase)
	assert.Same(t, second, s.currentPrompt())
}

func TestHeldWorkChangingWakesThePrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	a.sessions = map[string]*session{"root": s}

	a.pokeHolds([]string{"root", "unknown"})

	select {
	case <-p.changed:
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
	s.recordFinish(finishOf("m1"))
	s.runCompleted(completeOf("run-1", "m1"))
	require.Equal(t, phaseHeld, s.status().Phase)

	s.finishPrompt(p)

	assert.Equal(t, phaseIdle, s.status().Phase)
	assert.Nil(t, s.currentPrompt())
}

func TestFinishingACancellingPromptReturnsTheSessionToIdle(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	require.Same(t, p, s.cancelPrompt())
	require.Equal(t, phaseCancelling, s.status().Phase)

	s.finishPrompt(p)

	assert.Equal(t, phaseIdle, s.status().Phase)
	assert.Nil(t, s.currentPrompt())
}

// Once a prompt's end is decided nothing more is shown as its work, whatever
// asks it to end again, and it stays the session's prompt until it returns, so
// a later prompt waits for it.
func TestAnsweringAPromptEndsWhatItShows(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	s.answering(p)

	assert.Equal(t, phaseAnswering, s.status().Phase)
	assert.False(t, s.status().active())
	s.interrupt(p)
	s.cancelPrompt()
	assert.Equal(t, phaseAnswering, s.status().Phase, "a late cancel does not show the prompt's work again")
	_, external := s.externalWork()
	assert.False(t, external, "the prompt has not returned")
	assert.Same(t, p, s.currentPrompt())
	s.finishPrompt(p)
	assert.Equal(t, phaseIdle, s.status().Phase)
}

func TestAnsweringAReplacedPromptLeavesTheNextOneRunning(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	first := begin(t, a, s, "hello", "run-1")
	begin(t, a, s, "again", "run-2")

	s.answering(first)

	assert.Equal(t, phaseRunning, s.status().Phase)
}

func TestAnsweringAPromptLeavesAClosedSessionClosed(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	s.close("test", nil)

	s.answering(p)

	assert.Equal(t, phaseClosed, s.status().Phase)
}

func TestHandOffTellsTheHeldPromptAndWaitsForItToReturn(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	returned := make(chan struct{})
	go func() {
		<-p.handOff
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

	cancelled := s.cancelPrompt()
	require.Same(t, p, cancelled)
	a.handOff(t.Context(), s)

	select {
	case <-p.handOff:
		assert.Fail(t, "a cancelled prompt must not be told to hand off")
	default:
	}
	assert.Equal(t, phaseCancelling, s.status().Phase)
}

func TestCancelRecordsTheHeldChildrenItStoppedAndWakesThePrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	s.cancelPrompt()

	s.stopPrompt(p, []string{"child-1"})
	s.stopPrompt(p, []string{"child-2"})

	select {
	case <-p.cancel:
	default:
		require.FailNow(t, "the prompt was not told of the cancel")
	}
	assert.Equal(t, []string{"child-1", "child-2"}, p.cancelledChildren())
}

func TestSDKCancellingThePromptContextMovesItToCancelling(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")
	s.recordFinish(finishOf("m1"))
	s.runCompleted(completeOf("run-1", "m1"))
	require.Equal(t, phaseHeld, s.status().Phase)

	s.interrupt(p)

	assert.Equal(t, phaseCancelling, s.status().Phase)
}

func TestLostStreamEndsTheWaitingPromptWithAnError(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := begin(t, a, s, "hello", "run-1")

	s.end(turnEnd{err: errStreamLost})
	s.end(turnEnd{err: errStreamLost}) // an end already pending is not queued again

	end, ok := received(p)
	require.True(t, ok)
	require.ErrorIs(t, end.err, errStreamLost)
	_, more := received(p)
	assert.False(t, more)
}

func TestEndWithNoPromptWaitingIsDropped(t *testing.T) {
	t.Parallel()
	s := &session{}

	assert.NotPanics(t, func() { s.end(turnEnd{err: errStreamLost}) })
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
	p := begin(t, a, s, "hello", "run-1")
	s.promptPosted(p)
	s.noteUserMessage(userMessageOf("u1", "hello", false))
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

// The hand-off races (#179): a prompt that does not return before the next one
// begins must not be able to clear or complete it.

// The old prompt's late return clears the new prompt's flag and echo record, so
// its end is dropped and its echo shown twice.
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
		s.recordFinish(finishOf("m2"))
		s.runCompleted(completeOf("run-2", "m2"))
	})
	wg.Wait()

	assert.Same(t, next, s.currentPrompt(), "the old prompt's return did not clear the new one")
	end, ok := received(next)
	require.True(t, ok, "the new prompt's end was not dropped")
	assert.Equal(t, acp.StopReasonEndTurn, end.reason)
	assert.True(t, s.takeSent("second", "u2"), "the new prompt's echo record is intact")
	_, stolen := received(old)
	assert.False(t, stolen, "the old prompt did not get the new prompt's end")
}

// Both prompts wait on the session's one end channel, so the old one can
// consume the new prompt's end.
func TestEachPromptWaitsOnItsOwnEnd(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	old := begin(t, a, s, "first", "run-1")
	next := begin(t, a, s, "second", "run-2")

	s.end(turnEnd{reason: acp.StopReasonEndTurn})

	_, forOld := received(old)
	_, forNext := received(next)
	assert.False(t, forOld)
	assert.True(t, forNext)
}

func TestFinishingAnEarlierPromptDoesNotMoveTheSessionOutOfTheNewOnesPhase(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	old := begin(t, a, s, "first", "run-1")
	begin(t, a, s, "second", "run-2")

	s.interrupt(old)
	s.finishPrompt(old)

	assert.Equal(t, phaseRunning, s.status().Phase)
}

// The rows #179 PR 5 adds: another client's turn, the stream ending, and the
// catch-up after it.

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

	closed := &session{phase: phaseClosed}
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

// The callback starts the crush.turn span when another client's turn begins and
// abandons it when the stream ends.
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
