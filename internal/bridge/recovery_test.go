package bridge_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// The tests in this file make one call of Crush fail, with fakeCrush.fail, and
// check what the bridge does about it: it logs the failure, and carries on
// with what it can still do. None of them waits for a timeout, so each runs in
// well under a second.

var errCrush = errors.New("crush: internal error")

// subscribe: a workspace whose event stream cannot be opened is not opened, and
// the next call opens it afresh.
func TestSessionNewFailsWhenTheEventStreamCannotOpenAndWorksOnceItCan(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.fail("events", errCrush)
	conn := connect(t, backend, &editor{})
	initialize(t, conn)

	_, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.ErrorContains(t, err, "internal error")

	backend.heal("events")
	assert.NotEmpty(t, newSession(t, conn, "/work/proj"))
}

// catchUp: when the stored messages cannot be read after a drop, the turn is
// not caught up, and the live stream still carries it to its end.
func TestTurnIsNotCaughtUpWhenItsMessagesCannotBeRead(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.fail("messages", errCrush)

	backend.drop()

	rec := logs.await(t, "turn not caught up after the event stream closed")
	assert.Equal(t, "WARN", rec["level"])
	assert.Contains(t, rec["error"], "internal error")
	backend.heal("messages")
	backend.push(turn[midText:])
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

// catchUpTurn: a stored message that cannot be translated is logged and the
// messages after it still reach the editor.
func TestStoredMessageThatCannotBeTranslatedDoesNotStopTheCatchUp(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	bad := fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"bad-1","session_id":%q,"role":"tool","parts":[`+
		`{"type":"tool_result","data":{"tool_call_id":{"x":1}}}]}}}`, tr.sessionID(t))
	late := fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"late-1","session_id":%q,"role":"assistant","parts":[{"type":"text","data":{"text":"AFTER-THE-BAD-ONE"}}]}}}`, tr.sessionID(t))
	backend.history = append(append(trace{}, turn[:midText]...), bad, late)
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)

	backend.drop()

	logs.await(t, "stored message not translated")
	backend.push(turn[midText:])
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Contains(t, agentText(ed), "AFTER-THE-BAD-ONE", "the message stored after the bad one is caught up")
}

// heldAfterADrop starts a prompt that dispatched a child, drops the stream, and
// waits for the catch-up to have read the root's messages: the prompt is held
// for the child, whose messages and busy state the rebuild then reads.
type heldAfterADrop struct {
	backend *fakeCrush
	logs    *logCapture
	ed      *editor
	done    <-chan promptResult
	tr      trace
	written int
	root    string
}

func startHeldAfterADrop(t *testing.T, before func(*fakeCrush)) *heldAfterADrop {
	t.Helper()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	dispatched := eventIndex(t, tr, `"type":"session"`, `"created"`, dispatchChild)
	written := eventIndex(t, tr, `"tool_result"`, `File successfully written`)
	backend := newFakeCrush(root, tr[:dispatched])
	backend.history = tr[:written+1]
	backend.busy = map[string]bool{dispatchChild: true}
	before(backend)
	h := &heldAfterADrop{backend: backend, logs: &logCapture{}, ed: &editor{onPermission: allow}, tr: tr, written: written, root: root}
	conn := connect(t, backend, h.ed, bridge.WithLogger(h.logs.logger()))
	sid := start(t, conn)
	h.done = promptAsync(t, conn, sid, userTextOf(t, tr, root))
	require.Eventually(t, func() bool { return len(h.ed.snapshot()) > 0 }, 2*time.Second, 10*time.Millisecond)
	backend.drop()
	return h
}

// finish lets the held work end, without mending what the test broke, and
// checks the prompt answers.
func (h *heldAfterADrop) finish(t *testing.T) {
	t.Helper()
	h.backend.push(h.tr[h.written+1:])
	r := awaitPrompt(t, h.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

// awaitChildBusyRead waits until the rebuild has asked Crush whether the child
// is busy, which it does after reading the child's messages.
func (h *heldAfterADrop) awaitChildBusyRead(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		h.backend.mu.Lock()
		defer h.backend.mu.Unlock()
		return slices.Contains(h.backend.busyReads, dispatchChild)
	}, 2*time.Second, 5*time.Millisecond, "the rebuild never asked whether the child is busy")
}

// rebuildHold, messages: a held child whose stored messages cannot be read is
// logged, and the hold still waits for what Crush says is busy: the prompt is
// not answered while the child is busy, and is once it is not.
func TestHoldRebuildLogsAChildWhoseMessagesCannotBeRead(t *testing.T) {
	t.Parallel()
	h := startHeldAfterADrop(t, func(f *fakeCrush) { f.fail("messages:"+dispatchChild, errCrush) })

	rec := h.logs.await(t, "held subagent not caught up after the event stream closed")

	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, dispatchChild, rec["child_session_id"])
	h.awaitChildBusyRead(t)
	assert.Empty(t, h.done, "the hold waits while Crush says the child is busy")
	h.backend.mu.Lock()
	h.backend.busy = nil
	h.backend.mu.Unlock()
	h.finish(t)
}

// rebuildHold, busy: a REST is_busy that cannot be read is logged, and the
// hold does not wait on that session for ever: the prompt answers once the
// work shows finished on the stream, with is_busy still failing.
func TestHoldRebuildLogsASessionWhoseBusyStateCannotBeRead(t *testing.T) {
	t.Parallel()
	h := startHeldAfterADrop(t, func(f *fakeCrush) { f.fail("busy", errCrush) })

	rec := h.logs.await(t, "held session's state not read from crush")

	assert.Equal(t, "WARN", rec["level"])
	require.Error(t, h.backend.failure("busy"), "the failure is still in place")
	h.finish(t)
}

// reportSessions: a session that cannot be reported to Crush after a
// resubscribe is logged, and the stream still resumes.
func TestSessionThatCannotBeReportedAfterAResubscribeIsLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	backend.mu.Lock()
	backend.currentErr = errCrush
	backend.mu.Unlock()

	backend.drop()

	rec := logs.await(t, "session not reported after reconnect")
	assert.Equal(t, string(sid), rec["session_id"])
	logs.await(t, "crush event stream resumed")
}

// cancelHeld: a held child that Crush will not cancel is logged, and the prompt
// still answers cancelled once the child's run ends.
func TestCancelOfAHeldChildThatFailsIsLogged(t *testing.T) {
	t.Parallel()
	const child = "ab7f3c30-b27b-4622-a6dd-eb3098203c63$$call_5831698945219865582"
	tr := loadTrace(t, "subagents/child-cancelled.sse")
	root := tr.sessionID(t)
	cut := eventIndex(t, tr, `"tool_result"`, `"Error: user cancelled assistant tool calling"`)
	backend := newFakeCrush(root, tr[:cut])
	backend.fail("cancel", errCrush)
	logs := &logCapture{}
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "go")
	require.Eventually(t, func() bool { return agentText(ed) == "dispatched" }, 2*time.Second, 10*time.Millisecond)
	backend.awaitGrants(t, 1)

	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))

	rec := logs.await(t, "held subagent not cancelled")
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, child, rec["child_session_id"])
	backend.push(tr[cut:]) // the child's run ends on its own
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
}

// held stream loss: a prompt held for its subagents ends with an error when the
// stream is lost and Crush does not come back, instead of waiting for ever.
func TestHeldPromptEndsWhenTheStreamIsLostForGood(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/child-permission-unanswered.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			return nil, errors.New("dial unix crush.sock: connect: connection refused")
		}
		return backend.open(), nil
	}
	unanswered := make(chan struct{})
	t.Cleanup(func() { close(unanswered) })
	asked := make(chan struct{}, 1)
	conn := connectWith(t, open, &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asked <- struct{}{}
		<-unanswered
		return allow(ctx, r)
	}})
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "go")
	receive(t, asked, "the child's permission request never reached the editor")

	backend.kill()

	require.ErrorContains(t, awaitPrompt(t, done).err, "lost")
}

// restBusy: a REST check of a held prompt that cannot be read is logged, and
// the stream's own account, which shows the work finished, answers the prompt.
func TestRestCheckThatFailsLetsTheStreamsAccountAnswerThePrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	backend.fail("busy", errCrush)
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	resp := promptFor(t, conn, sid, 5*time.Second)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	rec := logs.await(t, "held session's state not read from crush")
	assert.Equal(t, "WARN", rec["level"])
}

// learnParents: a child whose parent Crush cannot report is logged and the
// prompt is not left waiting. Only a not-found answer is recorded as no parent.
func TestChildWhoseParentCannotBeReadIsLoggedAndTheTurnCarriesOn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newFakeCrush(root, withoutChildStart(tr, dispatchChild))
	backend.fail("session", errCrush)
	logs := &logCapture{}
	conn := connect(t, backend, &editor{onPermission: allow}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	resp := promptFor(t, conn, sid, 5*time.Second)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	rec := logs.await(t, "subagent session's parent not found")
	assert.Equal(t, dispatchChild, rec["session_id"])
	assert.Contains(t, rec["error"], "internal error")
}

// deleteEmpty: sessions that cannot be listed at exit are logged, and nothing
// is deleted.
func TestExitLogsWhenTheSessionListCannotBeRead(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	backend.fail("sessions", errCrush)
	logs := &logCapture{}
	srv := serveOne(t, backend, bridge.WithLogger(logs.logger()))
	start(t, srv.conn)

	srv.disconnect(t)

	rec := logs.await(t, "empty sessions not deleted")
	assert.Equal(t, "WARN", rec["level"])
	assert.Empty(t, backend.deletedSessions())
}

// deleteEmpty: a session Crush will not delete is logged, and stays stored.
func TestExitLogsASessionThatCannotBeDeleted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	backend.deleteErr = errCrush
	logs := &logCapture{}
	srv := serveOne(t, backend, bridge.WithLogger(logs.logger()))
	start(t, srv.conn)

	srv.disconnect(t)

	rec := logs.await(t, "empty session not deleted")
	assert.Equal(t, "sess-1", rec["session_id"])
	assert.Len(t, backend.stored, 1)
}

// The fake itself: a deleted session is gone from the list, a scripted session
// replays its own script, and a restart loses the pins.
func TestFakeCrushDeleteScriptsAndRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFakeCrush("a", trace{[]byte(`{"type":"x"}`)})
	f.stored = []crush.Session{{ID: "a"}, {ID: "b"}}
	f.scripts = map[string]trace{"b": {[]byte(`{"type":"y"}`), []byte(`{"type":"z"}`)}}

	require.NoError(t, f.DeleteSession(ctx, "a"))
	listed, err := f.Sessions(ctx)
	require.NoError(t, err)
	assert.Equal(t, []crush.Session{{ID: "b"}}, listed)

	assert.Len(t, f.scriptFor("a"), 1)
	assert.Len(t, f.scriptFor("b"), 2)

	require.NoError(t, f.SetSessionModel(ctx, "b", crush.SelectedModel{Provider: "p", Model: "m"}))
	f.restart()
	assert.Empty(t, f.pins)

	f.fail("sessions", errCrush)
	_, err = f.Sessions(ctx)
	require.ErrorIs(t, err, errCrush)
	f.heal("sessions")
	_, err = f.Sessions(ctx)
	require.NoError(t, err)
}
