package bridge_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// lostRunChecks is how many checks in a row must find the session idle before
// the bridge takes a run for ended, in these tests.
const lostRunChecks = 5

func lostRunTiming(tm *bridge.Timing) {
	tm.LostRunCheck = 5 * time.Millisecond
	tm.LostRunQuiet = lostRunChecks * tm.LostRunCheck
}

// gap is a prompt, "hi" in session sess-1, whose event stream dropped and came
// back while its run had not ended as far as the bridge knows.
type gap struct {
	*fakeCrush
	conn *acp.ClientSideConnection
	ed   *editor
	logs *logCapture
	sid  acp.SessionId
	done <-chan promptResult
}

const gapSession = "sess-1"

var (
	gapPrompt = storedMessage(gapSession, "u-1", "user", `{"type":"text","data":{"text":"hi"}}`)
	// earlierTurn is the turn a queued prompt waits behind.
	earlierTurn = trace{
		storedMessage(gapSession, "u-0", "user", `{"type":"text","data":{"text":"earlier"}}`),
		assistantText(gapSession, "a-0", "earlier answer", "end_turn"),
	}
)

func connectWithLogger(t *testing.T, backend *fakeCrush, ed *editor, logger *slog.Logger, opts ...bridge.Option) *acp.ClientSideConnection {
	t.Helper()
	base := diag.WithLogger(t.Context(), logger)
	opts = append([]bridge.Option{bridge.WithLogger(logger)}, opts...)
	return serveIn(t, base, func(context.Context, string) (bridge.Backend, error) {
		return backend.open(), nil
	}, ed, nil, opts...).conn
}

// promptThroughAGap sends the prompt, then drops the stream. sent is what Crush
// sends of the run before the drop, stored its messages afterwards, and before
// sets what Crush reports from then on.
func promptThroughAGap(t *testing.T, sent, stored trace, before func(*fakeCrush), opts ...bridge.Option) *gap {
	t.Helper()
	g := &gap{fakeCrush: newFakeCrush(gapSession, sent), ed: &editor{}, logs: &logCapture{}}
	g.history = stored
	opts = append([]bridge.Option{withTiming(lostRunTiming)}, opts...)
	g.conn = connectWithLogger(t, g.fakeCrush, g.ed, g.logs.logger(), opts...)
	g.sid = start(t, g.conn)
	if before != nil {
		before(g.fakeCrush)
	}
	g.done = promptAsync(t, g.conn, g.sid, "hi")
	require.Eventually(t, func() bool { return g.promptCount() == 1 }, 2*time.Second, time.Millisecond)
	g.drop()
	g.logs.await(t, "crush event stream resumed")
	return g
}

func (f *fakeCrush) promptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

func (f *fakeCrush) setBusy(id string, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy, f.onBusyRead = map[string]bool{id: busy}, nil
}

func (f *fakeCrush) answerBusy(read func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onBusyRead = read
}

func (f *fakeCrush) busyReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.busyReads)
}

// stillWaits checks that the prompt waits through more checks than would end a
// lost run.
func (g *gap) stillWaits(t *testing.T, why string) {
	t.Helper()
	reads := g.busyReadCount()
	require.Eventually(t, func() bool { return g.busyReadCount() > reads+3*lostRunChecks }, 5*time.Second, time.Millisecond,
		"the bridge keeps checking")
	assert.Empty(t, g.done, why)
	assert.Empty(t, g.cancelled(), "a run that may still go on is not cancelled")
}

// answers has Crush run the prompt to its end on the live stream.
func (g *gap) answers(t *testing.T) {
	t.Helper()
	g.push(trace{gapPrompt, assistantText(gapSession, "a-1", "answer", "end_turn"), runCompleteEvent(gapSession, "a-1", "")})
	require.Eventually(t, func() bool { return agentText(g.ed) == "answer" }, 5*time.Second, time.Millisecond)
	g.setBusy(gapSession, false) // the run has ended, or the bridge would hold the prompt
	r := awaitPrompt(t, g.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, "answer", agentText(g.ed))
	assert.Empty(t, g.cancelled())
}

func assertRunLost(t *testing.T, r promptResult) {
	t.Helper()
	reqErr, ok := errors.AsType[*acp.RequestError](r.err)
	require.True(t, ok, "the prompt fails with an ACP error, got %v", r.err)
	assert.Equal(t, -32603, reqErr.Code)
	assert.Contains(t, reqErr.Message, "crush is no longer running this prompt")
	assert.Contains(t, reqErr.Message, "hook may have run for more than 2 minutes")
	assert.Contains(t, reqErr.Message, "send the prompt again")
}

func promptSpanEnd(t *testing.T, logs *logCapture) map[string]any {
	t.Helper()
	for _, rec := range logs.records(t) {
		if rec["msg"] == "span.end" && rec["op"] == "acp.in" && rec["run_id"] != nil {
			return rec
		}
	}
	require.FailNow(t, "no session/prompt span.end record")
	return nil
}

// A run that ended while the stream was down and left no finish ends the
// prompt with an error (#127), and is cancelled first, so that a prompt Crush
// still holds in a queue cannot run after the editor was told it failed.
func TestRunThatEndsInAStreamGapWithoutAFinishFailsThePrompt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		sent, stored trace
		wantStored   bool
	}{
		{name: "dropped from the queue, or failed before its message was stored", stored: earlierTurn},
		{name: "first prompt failed before its message was stored", stored: trace{}},
		{name: "failed before it answered", stored: append(slices.Clone(earlierTurn), gapPrompt), wantStored: true},
		{
			name: "ended between steps", sent: trace{gapPrompt},
			stored: trace{gapPrompt, assistantText(gapSession, "a-1", "", "tool_use")}, wantStored: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := promptThroughAGap(t, tt.sent, tt.stored, nil)

			assertRunLost(t, awaitPrompt(t, g.done))
			assert.Equal(t, []string{gapSession}, g.cancelled())
			assert.NotContains(t, agentText(g.ed), "earlier answer")
			rec := g.logs.await(t, "lost run check gave up; session cancelled (run may be lost or a hook ran longer than the limit)")
			assert.Equal(t, "WARN", rec["level"])
			assert.NotContains(t, rec, "session_id")
			assert.NotContains(t, rec, "run_id")
			assert.Contains(t, rec, "idle_for")
			assert.Equal(t, tt.wantStored, rec["prompt_stored"])
			assert.Equal(t, "gave_up", promptSpanEnd(t, g.logs)["lost_run_outcome"])

			// The session carries on with the next prompt.
			g.mu.Lock()
			g.script = trace{gapPrompt, assistantText(gapSession, "a-2", "second", "end_turn"), runCompleteEvent(gapSession, "a-2", "")}
			g.mu.Unlock()
			assert.Equal(t, acp.StopReasonEndTurn, prompt(t, g.conn, g.sid, "hi").StopReason)
		})
	}
}

// Crush reports a session busy from when it accepts a prompt until the run
// ends, and while the turn a prompt is queued behind runs. However long that
// takes, the prompt waits.
func TestPromptCrushStillHoldsIsNotEndedAfterAStreamGap(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.setBusy(gapSession, true) })
	g.stillWaits(t, "the prompt is queued, or accepted and not yet stored")
	g.answers(t)
}

// Crush reports a session idle for a moment with a prompt queued, while the
// hooks of the turn before it run. One busy report starts the count again.
func TestSessionIdleBetweenTurnsDoesNotEndAQueuedPrompt(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) {
		var reads atomic.Int32
		f.answerBusy(func() bool {
			return reads.Add(1)%lostRunChecks == 0 // idle for one check fewer than it takes
		})
	})
	g.stillWaits(t, "the session was never idle for long enough")
	g.answers(t)
	reset := g.logs.await(t, "session active again; lost run check reset")
	assert.Equal(t, "crush busy", reset["reason"])
	assert.Contains(t, reset, "idle_for")
	assert.Equal(t, "ended", promptSpanEnd(t, g.logs)["lost_run_outcome"])
}

// An event of the session shows it at work, whatever the checks said before.
func TestSessionEventStartsTheLostRunCountAgain(t *testing.T) {
	t.Parallel()
	reads := make(chan struct{})
	var events eventCounter
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.setBusy(gapSession, true) }, events.option())
	g.stillWaits(t, "the prompt is queued")
	g.answerBusy(func() bool { <-reads; return false })
	read := func() {
		select {
		case reads <- struct{}{}:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the bridge stopped checking")
		}
	}
	for range lostRunChecks - 1 {
		read()
	}
	for range 3 { // each round is one check short of the count
		polled := g.busyReadCount()
		handled := events.next(1)
		g.push(trace{assistantText(gapSession, "a-0", "earlier answer", "end_turn")})
		handled(t)
		for range lostRunChecks - 1 {
			read()
		}
		require.Greater(t, g.busyReadCount(), polled)
	}
	assert.Empty(t, g.done)
	assert.Empty(t, g.cancelled())
	close(reads)
	assertRunLost(t, awaitPrompt(t, g.done))
	reset := g.logs.await(t, "session active again; lost run check reset")
	assert.Equal(t, "session event", reset["reason"])
}

// What Crush did not say is not taken for idle.
func TestUnreadableSessionStateDoesNotEndThePromptAfterAStreamGap(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.fail("busy", errors.New("timeout")) })
	g.logs.await(t, "lost run not checked: crush did not say whether the session is busy")
	assert.Never(t, func() bool { return len(g.done) > 0 }, 100*time.Millisecond, 5*time.Millisecond)
	g.heal("busy")
	assertRunLost(t, awaitPrompt(t, g.done))
	assert.Equal(t, 1, g.logs.count(t, "lost run not checked: crush did not say whether the session is busy"))
}

// The prompt is not failed until Crush has taken the cancel, or it could still
// run a prompt the editor was told had failed.
func TestPromptWaitsWhileTheLostRunCannotBeCancelled(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.fail("cancel", errors.New("timeout")) })
	g.logs.await(t, "lost run not cancelled; checking again")
	assert.Never(t, func() bool { return len(g.done) > 0 }, 100*time.Millisecond, 5*time.Millisecond)
	g.heal("cancel")
	assertRunLost(t, awaitPrompt(t, g.done))
	assert.Equal(t, 1, g.logs.count(t, "lost run not cancelled; checking again"))
	reset := g.logs.await(t, "session active again; lost run check reset")
	assert.Equal(t, "failed check", reset["reason"])
}

// A run that starts while the bridge reads the stored messages one last time
// is neither cancelled nor failed.
func TestRunThatStartsDuringTheLastCheckIsNotCancelled(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) {
		// The resubscribe reads the messages first, the last check second.
		f.answerBusy(func() bool { return f.messageReads.Load() > 1 })
	})
	g.stillWaits(t, "the run started")
	g.answers(t)
}

// A busy answer at the last check starts the count again like any other: the
// run that showed may have ended by the next check, with the prompt next in line.
func TestBusyLastCheckStartsTheLostRunCountAgain(t *testing.T) {
	t.Parallel()
	var after atomic.Int32
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) {
		f.answerBusy(func() bool {
			if f.messageReads.Load() != 2 { // the resubscribe's read, then the last check's
				return false
			}
			return after.Add(1) == 1 // busy once
		})
	})
	assertRunLost(t, awaitPrompt(t, g.done))
	assert.GreaterOrEqual(t, after.Load(), int32(1+lostRunChecks), "every check is made again")
}

// When the resubscribe could not read a run that had ended normally, the last
// check reads it, and the prompt ends as the run did.
func TestLastCheckEndsThePromptOnAFinishTheResubscribeCouldNotRead(t *testing.T) {
	t.Parallel()
	stored := trace{gapPrompt, assistantText(gapSession, "a-1", "answer", "end_turn")}
	// The answer had started, so the bridge knows of a run in flight.
	started := bytes.Replace(assistantText(gapSession, "a-1", "", ""), []byte(`"type":"updated"`), []byte(`"type":"created"`), 1)
	g := promptThroughAGap(t, trace{gapPrompt, started}, stored, func(f *fakeCrush) { f.fail("messages", errors.New("timeout")) })
	assert.Never(t, func() bool { return len(g.done) > 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"the prompt waits while the messages cannot be read")
	g.heal("messages")

	r := awaitPrompt(t, g.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, "answer", agentText(g.ed))
	assert.Empty(t, g.cancelled())
	rec := g.logs.await(t, "prompt ended from stored result")
	assert.NotContains(t, rec, "session_id")
	assert.Equal(t, 1, g.logs.count(t, "lost run not confirmed: its stored messages could not be read"))
	assert.Equal(t, "stored", promptSpanEnd(t, g.logs)["lost_run_outcome"])
}

// Crush failing to say whether the session is busy, just after the last check
// ended the run, does not leave the prompt waiting for a run in flight.
func TestUnreadableStateAfterTheLastCheckDoesNotHoldThePrompt(t *testing.T) {
	t.Parallel()
	stored := trace{gapPrompt, assistantText(gapSession, "a-1", "answer", "end_turn")}
	started := bytes.Replace(assistantText(gapSession, "a-1", "", ""), []byte(`"type":"updated"`), []byte(`"type":"created"`), 1)
	g := promptThroughAGap(t, trace{gapPrompt, started}, stored, func(f *fakeCrush) { f.fail("messages", errors.New("timeout")) })
	g.logs.await(t, "lost run not confirmed: its stored messages could not be read")
	g.mu.Lock()
	g.onMessagesRead = sync.OnceFunc(func() { g.fail("busy", errors.New("timeout")) })
	g.mu.Unlock()
	g.heal("messages")
	g.logs.await(t, "held session's state not read from crush")
	g.heal("busy")

	r := awaitPrompt(t, g.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

// A second gap starts the checks again, and they still end the prompt.
func TestSecondStreamGapStillEndsTheLostRun(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.setBusy(gapSession, true) },
		withTiming(func(tm *bridge.Timing) {
			tm.LostRunCheck = 20 * time.Millisecond
			tm.LostRunQuiet = lostRunChecks * tm.LostRunCheck
		}))
	g.stillWaits(t, "the prompt is queued")
	g.setBusy(gapSession, false)
	g.logs.await(t, "crush reports session idle; prompt will fail at limit")
	g.drop()
	require.Eventually(t, func() bool { return g.subscribes.Load() == 3 }, 5*time.Second, time.Millisecond)
	reset := g.logs.await(t, "session active again; lost run check reset")
	assert.Equal(t, "another gap", reset["reason"])
	assertRunLost(t, awaitPrompt(t, g.done))
}

func TestCancelWhileALostRunIsCheckedAnswersCancelled(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.setBusy(gapSession, true) })
	g.stillWaits(t, "the prompt is queued")
	require.NoError(t, g.conn.Cancel(t.Context(), acp.CancelNotification{SessionId: g.sid}))
	r := awaitPrompt(t, g.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
}

// A restart while the bridge checks fails the prompt as any lost stream does.
func TestCrushRestartWhileALostRunIsCheckedFailsThePrompt(t *testing.T) {
	t.Parallel()
	g := promptThroughAGap(t, nil, earlierTurn, func(f *fakeCrush) { f.setBusy(gapSession, true) })
	g.stillWaits(t, "the prompt is queued")
	g.restart()
	r := awaitPrompt(t, g.done)
	require.ErrorContains(t, r.err, "lost the connection to crush during the turn")
}

// Without a gap every end reaches the bridge, so it checks nothing.
func TestRunIsNotCheckedWithoutAStreamGap(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(gapSession, trace{gapPrompt})
	ed := &editor{}
	logs := &logCapture{}
	conn := connectWithLogger(t, backend, ed, logs.logger(), withTiming(lostRunTiming))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "hi")
	assert.Never(t, func() bool { return len(done) > 0 || backend.busyReadCount() > 0 }, 100*time.Millisecond, 5*time.Millisecond)
	backend.push(trace{assistantText(gapSession, "a-1", "answer", "end_turn"), runCompleteEvent(gapSession, "a-1", "")})
	require.NoError(t, awaitPrompt(t, done).err)
	assert.Zero(t, logs.count(t, "lost run check started"))
	assert.Nil(t, promptSpanEnd(t, logs)["lost_run_outcome"])
}

// A compaction is a call of the bridge's own, not a run: its answer ends the
// prompt, and a gap meanwhile does not.
func TestCompactionIsNotTakenForALostRunAfterAStreamGap(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(gapSession, nil)
	started, release := make(chan struct{}), make(chan struct{})
	backend.onSummarize = func(context.Context, string) error {
		close(started)
		<-release
		return nil
	}
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, withTiming(lostRunTiming), bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "/compact")
	receive(t, started, "compaction never started")
	backend.drop()
	logs.await(t, "crush event stream resumed")

	assert.Never(t, func() bool { return len(done) > 0 }, 100*time.Millisecond, 5*time.Millisecond)
	assert.Empty(t, backend.cancelled())
	close(release)
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

// Crush stores tool results and a compaction's summary after the message whose
// finish ended the run. The catch-up does not end the prompt on that finish,
// since Crush may still carry the run on. The last check does: the session has
// been idle for too long.
func TestLastCheckEndsThePromptOnAFinishThatIsNotItsLastMessage(t *testing.T) {
	t.Parallel()
	const call = `{"type":"text","data":{"text":"answer"}},` +
		`{"type":"tool_call","data":{"id":"call-1","name":"bash","input":"{}","finished":true}},`
	result := storedMessage(gapSession, "t-1", "tool",
		`{"type":"tool_result","data":{"tool_call_id":"call-1","name":"bash","content":"denied","is_error":true}}`)
	finished := func(reason, message string) []byte {
		return storedMessage(gapSession, "a-1", "assistant",
			call+`{"type":"finish","data":{"reason":"`+reason+`","message":"`+message+`"}}`)
	}
	summary := bytes.Replace(assistantText(gapSession, "s-1", "summary", "end_turn"),
		[]byte(`"role":`), []byte(`"is_summary_message":true,"role":`), 1)
	for _, tt := range []struct {
		name    string
		stored  trace
		want    acp.StopReason
		wantErr string
	}{
		{name: "permission denied", stored: trace{gapPrompt, finished("end_turn", ""), result}, want: acp.StopReasonEndTurn},
		{name: "cancelled during a tool call", stored: trace{gapPrompt, finished("canceled", ""), result}, want: acp.StopReasonCancelled},
		{name: "failed during a tool call", stored: trace{gapPrompt, finished("error", "Provider down"), result}, wantErr: "Provider down"},
		{
			name: "compacted after the answer", want: acp.StopReasonEndTurn,
			stored: trace{gapPrompt, assistantText(gapSession, "a-1", "answer", "end_turn"), summary},
		},
		{
			name: "another turn follows", want: acp.StopReasonEndTurn,
			stored: trace{gapPrompt, finished("end_turn", ""), result, storedMessage(gapSession, "u-2", "user", `{"type":"text","data":{"text":"other"}}`)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := promptThroughAGap(t, trace{gapPrompt}, tt.stored, func(f *fakeCrush) { f.setBusy(gapSession, true) })
			g.stillWaits(t, "crush may carry the run on")
			g.setBusy(gapSession, false)

			r := awaitPrompt(t, g.done)
			if tt.wantErr != "" {
				require.ErrorContains(t, r.err, tt.wantErr)
			} else {
				require.NoError(t, r.err)
				assert.Equal(t, tt.want, r.resp.StopReason)
			}
			assert.Equal(t, 1, strings.Count(agentText(g.ed), "answer"))
			assert.Empty(t, g.cancelled())
		})
	}
}
