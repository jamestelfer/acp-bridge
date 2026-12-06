package bridge_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// diagServe serves the bridge with its diagnostics captured.
func diagServe(t *testing.T, backend *fakeCrush, ed *editor, opts ...bridge.Option) (*acp.ClientSideConnection, *diagtest.Capture) {
	t.Helper()
	base, rec := diagtest.NewUnchecked(t)
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	var runs atomic.Int32
	// Run IDs appear in the snapshots, so they are made in order.
	runIDs := bridge.WithRunIDs(func() string { return fmt.Sprintf("run-%d", runs.Add(1)) })
	return serveIn(t, base, open, ed, nil, append([]bridge.Option{runIDs}, opts...)...).conn, rec
}

// awaitSpanEnd waits for a span of the given op to end. The ask of a question
// ends after the bridge has settled it, so what the bridge was going to do for
// the batch has been done by then.
func awaitSpanEnd(t *testing.T, rec *diagtest.Capture, op string) {
	t.Helper()
	require.Eventually(t, func() bool {
		started := map[string]bool{}
		for _, r := range rec.Records() {
			if r.Msg() == "span.start" && r.String("op") == op {
				started[r.String("span_id")] = true
			}
		}
		for _, r := range rec.Records() {
			if r.Msg() == "span.end" && started[r.String("span_id")] {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "no %s span ended", op)
}

// spanStarts returns the start records of the spans of the given op.
func spanStarts(rec *diagtest.Capture, op string) []diagtest.Record {
	var out []diagtest.Record
	for _, r := range rec.Records() {
		if r.Msg() == "span.start" && r.String("op") == op {
			out = append(out, r)
		}
	}
	return out
}

// awaitSpanStart waits for a span of the given op to start.
func awaitSpanStart(t *testing.T, rec *diagtest.Capture, op string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, r := range rec.Records() {
			if r.Msg() == "span.start" && r.String("op") == op {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "no %s span started", op)
}

// settled waits for the asynchronous spans (a permission waiting on its grant)
// to end, then returns what the capture helper still objects to.
func settled(t *testing.T, rec *diagtest.Capture) []string {
	t.Helper()
	var problems []string
	require.Eventually(t, func() bool {
		problems = rec.Problems()
		return len(problems) == 0
	}, 3*time.Second, 10*time.Millisecond, "unended or unparented spans: %v", problems)
	return rec.Problems()
}

// unattributed returns the reasons of the wire records that belong to no span.
func unattributed(rec *diagtest.Capture) []string {
	var out []string
	for _, w := range rec.Find("wire") {
		if u := w.String("unattributed"); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// splitAtPermission splits the bash trace after its permission request, so a
// test can let the editor's answer reach Crush before the tool result does, as
// it does for real.
func splitAtPermission(t *testing.T) (tr, before, after trace) {
	t.Helper()
	// Events after the run's run_complete arrive beside the prompt's response
	// in no fixed order, so the replay stops at the run's end.
	tr = loadTrace(t, "bash-permission.sse").firstTurn(t, "end_turn")
	for i, data := range tr {
		if eventType(t, data) == "permission_request" {
			return tr, tr[:i+1], tr[i+1:]
		}
	}
	require.FailNow(t, "the trace has no permission request")
	return nil, nil, nil
}

func grants(b *fakeCrush) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.grants)
}

func TestPromptTurnWithAToolCallAndAPermissionIsOneTree(t *testing.T) {
	t.Parallel()
	tr, before, after := splitAtPermission(t)
	backend := newFakeCrush(tr.sessionID(t), before)
	conn, rec := diagServe(t, backend, &editor{onPermission: allow})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, bashPrompt)
	require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
	backend.push(after)
	require.NoError(t, awaitPrompt(t, done).err)

	assert.Empty(t, settled(t, rec))
	assert.Empty(t, unattributed(rec), "every record of the turn is on a span")
	assert.Empty(t, rec.WireDuplicates())
	snaps.MatchJSON(t, rec.Tree())
}

func TestQuestionBatchIsASpanUnderItsToolCall(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, after := splitAtBatch(t, tr)
	backend := newFakeCrush(tr.sessionID(t), before)
	conn, rec := diagServe(t, backend, &editor{})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, questionPrompt)
	// Crush's notification races the reply to the answer. The events after
	// the answer are sent once the question span has ended, so the tree is
	// the same on every run.
	require.Eventually(t, func() bool {
		for _, r := range rec.Find("span.end") {
			if r.String("op") == "question" {
				return true
			}
		}
		return false
	}, 3*time.Second, 5*time.Millisecond)
	backend.push(after)
	require.NoError(t, awaitPrompt(t, done).err)

	assert.Empty(t, settled(t, rec))
	assert.Empty(t, unattributed(rec))
	snaps.MatchJSON(t, rec.Tree())
}

func TestTurnAnotherClientRunsIsACrushTurnRoot(t *testing.T) {
	t.Parallel()
	tr, before, after := splitAtPermission(t)
	backend := newFakeCrush(tr.sessionID(t), nil)
	ed := &editor{onPermission: allow}
	var events eventCounter
	conn, rec := diagServe(t, backend, ed, events.option())
	start(t, conn)
	processed := events.next(len(before) + len(after))

	backend.push(before) // another client's prompt: no prompt request is waiting
	require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
	backend.push(after)
	processed(t) // the bridge has handled every event, and written the updates they made

	require.Eventually(t, func() bool {
		for _, e := range rec.Find("span.end") {
			if e.String("op") == "crush.turn" {
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond, "the turn ends at its finish")
	assert.Empty(t, settled(t, rec))
	for _, reason := range unattributed(rec) {
		assert.Equal(t, "session metadata outside a turn", reason, "only the session's own bookkeeping precedes the turn")
	}
	snaps.MatchJSON(t, rec.Tree())
}

func TestToolCallStillOpenWhenTheTurnEndsIsAbandoned(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse").firstTurn(t, "end_turn")
	var withoutResult trace
	for _, data := range tr {
		// Nobody settles the request in this test: the turn ends first.
		if !strings.Contains(string(data), `"type":"tool_result"`) && !isSettledNotice(data) {
			withoutResult = append(withoutResult, data)
		}
	}
	var before, after trace
	for i, data := range withoutResult {
		if eventType(t, data) == "permission_request" {
			before, after = withoutResult[:i+1], withoutResult[i+1:]
			break
		}
	}
	require.NotEmpty(t, before)
	backend := newFakeCrush(tr.sessionID(t), before)
	asked, release := make(chan struct{}), make(chan struct{})
	conn, rec := diagServe(t, backend, &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		close(asked)
		<-release // the editor has not answered when the turn ends
		return allow(ctx, r)
	}})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, bashPrompt)
	// The turn must not end before the request has reached the editor: the
	// permission goroutine runs on its own, so the request is only certain to be
	// out once the editor has it.
	select {
	case <-asked:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "the editor was never asked")
	}
	backend.push(after)
	require.NoError(t, awaitPrompt(t, done).err)
	close(release)

	assert.Empty(t, settled(t, rec))
	snaps.MatchJSON(t, rec.Tree())
}

func TestEventsOfNoTrackedSessionOrNoJSONGoOnTheStreamWithAReason(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), nil)
	conn, rec := diagServe(t, backend, &editor{})
	start(t, conn)

	backend.push(trace{
		[]byte(`{"type":"message","payload":{"type":"created","payload":{"id":"m","role":"assistant","session_id":"someone-elses","parts":[]}}}`),
		[]byte(`not json`),
		[]byte(`{"type":"client_session","payload":{"type":"updated","payload":{"client_id":"c"}}}`),
	})

	require.Eventually(t, func() bool { return len(unattributed(rec)) == 3 }, 3*time.Second, 10*time.Millisecond)
	reasons := strings.Join(unattributed(rec), "|")
	assert.Contains(t, reasons, "untracked session")
	assert.Contains(t, reasons, "unparseable event")
	assert.Contains(t, reasons, "names no session")
	var streamSpan string
	for _, s := range rec.Find("span.start") {
		// The fake backend opens no crush.stream span of its own, so the
		// stream's span is the subscription's.
		if s.String("op") == "crush.stream" || s.String("op") == "crush.subscribe" {
			streamSpan = s.String("span_id")
		}
	}
	require.NotEmpty(t, streamSpan)
	for _, w := range rec.Find("wire") {
		if w.String("unattributed") != "" {
			assert.Equal(t, streamSpan, w.String("span_id"), "on the stream's span")
		}
	}
}

func TestResubscribeIsATraceOfItsOwnLinkedToTheLostStreamAndTheTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	ed := &editor{}
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		cur := backend.currentSessions()
		return len(cur) == 2
	}, 2*time.Second, 10*time.Millisecond)
	backend.push(turn[midText:])
	require.NoError(t, awaitPrompt(t, done).err)

	assert.Empty(t, settled(t, rec))
	var subscribes int
	for _, s := range rec.Find("span.start") {
		if s.String("op") == "crush.subscribe" {
			subscribes++
		}
	}
	assert.Equal(t, 2, subscribes, "the first subscription and the resubscribe")
	assert.NotEmpty(t, rec.Find("span.link"), "the turn links to the stream that delivers the rest of it")
	// The event text differs run to run only in chunk boundaries; the shape is what matters.
	tree := string(rec.Tree())
	assert.Contains(t, tree, `"links":["crush.subscribe"]`)
}

func TestPromptPathUpdatesAreAttributedToTheTurn(t *testing.T) {
	t.Parallel()
	tr, before, after := splitAtPermission(t)
	backend := newFakeCrush(tr.sessionID(t), before)
	conn, rec := diagServe(t, backend, &editor{onPermission: allow})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, bashPrompt)
	require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
	backend.push(after)
	require.NoError(t, awaitPrompt(t, done).err)

	assert.Empty(t, settled(t, rec))
	for _, w := range rec.Find("wire") {
		assert.NotEqual(t, true, w["one_record_trace"], "nothing of the turn is an orphan: %v", w["payload"])
	}
	var permission, out diagtestRecord
	for _, s := range rec.Find("span.start") {
		switch s.String("op") {
		case "permission":
			permission = s
		case "acp.out":
			out = s
		}
	}
	require.NotNil(t, permission, "the permission has a span")
	require.NotNil(t, out, "the request to the editor has a span")
	assert.Equal(t, permission.String("span_id"), out.String("parent_span_id"), "the request is a child of the permission")
	assert.Equal(t, "session/request_permission", out.String("rpc.method"))
}

func TestElicitationRequestIsAChildOfItsQuestionSpan(t *testing.T) {
	t.Parallel()
	ed := newFormEditor(accept(map[string]acp.ElicitationContentValue{"q0": str("french")}), nil)
	backend := questionBackend(t)
	base, rec := diagtest.NewUnchecked(t)
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	conn := serveIn(t, base, open, ed.editor, nil).conn
	sid := initWith(t, conn, formCaps)

	prompt(t, conn, sid, questionPrompt)

	assert.Empty(t, settled(t, rec))
	var question, out diagtestRecord
	for _, s := range rec.Find("span.start") {
		switch s.String("op") {
		case "question":
			question = s
		case "acp.out":
			out = s
		}
	}
	require.NotNil(t, question)
	require.NotNil(t, out)
	assert.Equal(t, question.String("span_id"), out.String("parent_span_id"))
	assert.Equal(t, "elicitation/create", out.String("rpc.method"))
}

func TestPromptEndRecordCarriesTheModelThatRanTheTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	conn, rec := diagServe(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, tcpPrompt)

	_, end := spanOf(t, rec, "acp.in", "session/prompt")
	assert.NotEmpty(t, end.String("provider"))
	assert.NotEmpty(t, end.String("model"))
	assert.Equal(t, "end_turn", end.String("stop_reason"))
}

type diagtestRecord = diagtest.Record

func TestEventTrailingAFinishedTurnIsMarkedAsAfterItsEnd(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	sessionID := tr.sessionID(t)
	backend := newFakeCrush(sessionID, tr.firstTurn(t, "end_turn"))
	conn, rec := diagServe(t, backend, &editor{})
	sid := start(t, conn)
	prompt(t, conn, sid, tcpPrompt)
	promptSpan, _ := spanOf(t, rec, "acp.in", "session/prompt")

	backend.push(trace{[]byte(`{"type":"agent_event","payload":{"type":"created","payload":{"session_id":"` + sessionID + `"}}}`)})

	var late diagtest.Record
	require.Eventually(t, func() bool {
		for _, w := range rec.Find("wire") {
			if w["after_turn_end"] == true {
				late = w
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, promptSpan.String("span_id"), late.String("span_id"), "it is on the turn it trails")
	assert.GreaterOrEqual(t, late["ms_since_turn_end"], float64(0))
	assert.Empty(t, late.String("unattributed"))
}

func TestSessionBookkeepingAfterATurnIsUnattributedAndNamesTheTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	sessionID := tr.sessionID(t)
	backend := newFakeCrush(sessionID, tr.firstTurn(t, "end_turn"))
	conn, rec := diagServe(t, backend, &editor{})
	sid := start(t, conn)
	prompt(t, conn, sid, tcpPrompt)

	backend.push(trace{[]byte(`{"type":"session","payload":{"type":"updated","payload":{"id":"` + sessionID + `","title":"A new title"}}}`)})

	var late diagtest.Record
	require.Eventually(t, func() bool {
		for _, w := range rec.Find("wire") {
			if strings.Contains(w.String("unattributed"), "follows the acp.in turn that ended") {
				late = w
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	assert.Contains(t, late.String("unattributed"), "ms earlier")
	assert.Nil(t, late["after_turn_end"], "it is not placed on the old turn")
}

// answerThenWait answers the batch, then keeps running until Crush's notification
// that the batch is resolved cancels its context, as a handler that is slow to
// return does.
type answerThenWait struct{ answered chan struct{} }

func (h answerThenWait) Handle(ctx context.Context, backend bridge.Backend, u translate.Update) error {
	if _, err := backend.AnswerQuestions(ctx, u.BatchID, nil); err != nil {
		return err
	}
	close(h.answered)
	<-ctx.Done()
	return nil
}

func TestQuestionAnsweredBeforeCrushsNotificationEndsOkNotAbandoned(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, after := splitAtBatch(t, tr)
	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onAnswer = after // the notification arrives as the answer lands
	h := answerThenWait{answered: make(chan struct{})}
	conn, rec := diagServe(t, backend, &editor{}, bridge.WithQuestionHandler(h))
	sid := start(t, conn)

	prompt(t, conn, sid, questionPrompt)

	assert.Empty(t, settled(t, rec))
	var end diagtest.Record
	for _, s := range rec.Find("span.start") {
		if s.String("op") == "question" {
			for _, e := range rec.Find("span.end") {
				if e.String("span_id") == s.String("span_id") {
					end = e
				}
			}
		}
	}
	require.NotNil(t, end)
	assert.Equal(t, "ok", end.String("status"), "it was answered; the notification came after")
	assert.Equal(t, "answered", end.String("outcome"))
	assert.Equal(t, true, end["resolved"], "Crush's reply: this answer resolved the batch")
}

func TestQuestionWithdrawnBeforeItWasAnsweredEndsAbandoned(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, _ := splitAtBatch(t, tr)
	backend := newFakeCrush(tr.sessionID(t), before)
	h := blockingHandler{started: make(chan struct{}), ended: make(chan error, 1)}
	conn, rec := diagServe(t, backend, &editor{}, bridge.WithQuestionHandler(h))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, questionPrompt)
	<-h.started
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	require.NoError(t, <-h.ended)
	backend.push(trace{finishEvent(t, tr)})
	require.NoError(t, awaitPrompt(t, done).err)

	var reason string
	require.Eventually(t, func() bool {
		for _, s := range rec.Find("span.start") {
			if s.String("op") != "question" {
				continue
			}
			for _, e := range rec.Find("span.end") {
				if e.String("span_id") == s.String("span_id") {
					reason = e.String("reason")
					return e.String("status") == "abandoned"
				}
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	assert.Contains(t, reason, "withdrawn before it was answered")
}

// finishEvent is the message that ends the turn in the trace.
func finishEvent(t *testing.T, tr trace) []byte {
	t.Helper()
	for _, data := range slices.Backward(tr) {
		if strings.Contains(string(data), `"reason":"end_turn"`) {
			return data
		}
	}
	require.FailNow(t, "no end_turn finish in the trace")
	return nil
}

// settleWith runs the question handler of a one-batch turn and returns the end
// record of the question span.
func settleWith(t *testing.T, notResolved bool, h bridge.QuestionHandler) diagtest.Record {
	t.Helper()
	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, after := splitAtBatch(t, tr)
	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onAnswer, backend.onCancelQ, backend.notResolved = after, after, notResolved
	conn, rec := diagServe(t, backend, &editor{}, bridge.WithQuestionHandler(h))
	sid := start(t, conn)

	prompt(t, conn, sid, questionPrompt)

	assert.Empty(t, settled(t, rec))
	for _, s := range rec.Find("span.start") {
		if s.String("op") == "question" {
			for _, e := range rec.Find("span.end") {
				if e.String("span_id") == s.String("span_id") {
					return e
				}
			}
		}
	}
	require.FailNow(t, "no question span ended")
	return nil
}

type postHandler struct{ cancel bool }

func (h postHandler) Handle(ctx context.Context, backend bridge.Backend, u translate.Update) error {
	if h.cancel {
		_, err := backend.CancelQuestions(ctx, u.BatchID)
		return err
	}
	_, err := backend.AnswerQuestions(ctx, u.BatchID, nil)
	return err
}

func TestQuestionSpanEndsWithWhatWasPostedAndWhatCrushSaid(t *testing.T) {
	t.Parallel()
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		end := settleWith(t, false, postHandler{cancel: true})
		assert.Equal(t, "ok", end.String("status"))
		assert.Equal(t, "cancelled", end.String("outcome"))
		assert.Equal(t, true, end["resolved"])
	})
	t.Run("answered, but another client had resolved it", func(t *testing.T) {
		t.Parallel()
		end := settleWith(t, true, postHandler{})
		assert.Equal(t, "ok", end.String("status"))
		assert.Equal(t, "answered", end.String("outcome"))
		assert.Equal(t, false, end["resolved"])
	})
}

type postIgnoringError struct{}

// Handle posts the answer and ignores a failed call, as the chat fallback does
// when Crush's notification has already cancelled the batch.
func (postIgnoringError) Handle(ctx context.Context, backend bridge.Backend, u translate.Update) error {
	_, _ = backend.AnswerQuestions(ctx, u.BatchID, nil)
	return nil
}

func TestQuestionAnswerWhoseReplyWasNotReadSaysSoInsteadOfClaimingAnotherClientWon(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, after := splitAtBatch(t, tr)
	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onAnswer = after
	backend.answerErr = context.Canceled
	conn, rec := diagServe(t, backend, &editor{}, bridge.WithQuestionHandler(postIgnoringError{}))
	sid := start(t, conn)

	prompt(t, conn, sid, questionPrompt)

	assert.Empty(t, settled(t, rec))
	var end diagtest.Record
	for _, s := range rec.Find("span.start") {
		if s.String("op") == "question" {
			for _, e := range rec.Find("span.end") {
				if e.String("span_id") == s.String("span_id") {
					end = e
				}
			}
		}
	}
	require.NotNil(t, end)
	assert.Equal(t, "answered", end.String("outcome"))
	assert.Equal(t, "lost", end.String("reply"))
	assert.NotContains(t, end, "resolved", "nothing is claimed about a reply that was not read")
}
