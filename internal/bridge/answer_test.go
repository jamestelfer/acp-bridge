package bridge_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// answeringBridge is a bridge whose editor writes a test stalls, to put Crush
// events at a chosen point around a prompt's answer.
type answeringBridge struct {
	conn    *acp.ClientSideConnection
	ed      *editor
	backend *fakeCrush
	rec     *diagtest.Capture
	agent   atomic.Pointer[bridge.Agent]
	marks   atomic.Int64
}

func startAnswering(t *testing.T, backend *fakeCrush) *answeringBridge {
	t.Helper()
	base, rec := diagtest.NewUnchecked(t)
	b := &answeringBridge{ed: &editor{onPermission: allow}, backend: backend, rec: rec}
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	b.conn = serveIn(t, base, open, b.ed, nil,
		bridge.WithLogger(diag.LoggerFrom(base)),
		bridge.WithAgent(func(a *bridge.Agent) { b.agent.Store(a) }),
		bridge.WithTiming(func(tm *bridge.Timing) {
			tm.CancelGrace = 5 * time.Second
			tm.ReplyWait = 5 * time.Second // the stalled writes end when the test says, not at the wait
		})).conn
	return b
}

// deliver pushes events and waits until the bridge has handled them, without
// waiting for the updates they made to be written. The bridge handles a
// directory's events one at a time, so once it has received the one after
// them, it is done with them.
func (b *answeringBridge) deliver(t *testing.T, events ...[]byte) {
	t.Helper()
	mark := fmt.Sprintf("mark-%d", b.marks.Add(1))
	b.backend.push(append(trace(events), titleEvent(t, "updated", mark, "", mark, 1)))
	require.Eventually(t, func() bool {
		for _, w := range b.rec.Find("wire") {
			if w.String("protocol") != "crush_sse" {
				continue
			}
			ev, _ := w["payload"].(map[string]any)
			inner, _ := ev["payload"].(map[string]any)
			session, _ := inner["payload"].(map[string]any)
			if session["id"] == mark {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "the bridge never received the events")
}

// shown waits until the editor has every update the bridge has queued for it,
// and returns the tool calls it was shown whose ID contains part.
func (b *answeringBridge) shown(t *testing.T, sid acp.SessionId, part string) []string {
	t.Helper()
	title := fmt.Sprintf("%s%d", syncMarker, b.marks.Add(1))
	arrived := b.ed.expectMarker(title)
	b.backend.push(trace{titleEvent(t, "updated", string(sid), "", title, 1)})
	receive(t, arrived, "the editor never received the marker")
	var out []string
	for _, u := range b.ed.snapshot() {
		if u.ToolCall != nil && strings.Contains(string(u.ToolCall.ToolCallId), part) {
			out = append(out, string(u.ToolCall.ToolCallId))
		}
	}
	return out
}

// subagentReport is the user message that carries a subagent's report into
// the session that started it.
func subagentReport(sessionID, id string) []byte {
	return storedMessage(sessionID, id, "user",
		`{"type":"sub_agent_report","data":{"label":"late","output":"Stopped: cancelled by the user.","failed":true}}`)
}

// A subagent's update that Crush sends while the prompt is being answered, its
// last updates on their way to the editor, is not shown: the answer has been
// decided, so the update would follow it (issue #258). The test writes the
// response before anything queued after the prompt's last updates, which is
// the order the editor must never see the update in.
func TestSubagentUpdateDuringTheAnswerIsNotShown(t *testing.T) {
	t.Parallel()
	const cwd = "/work/proj"
	const child = "ab7f3c30-b27b-4622-a6dd-eb3098203c63$$call_5831698945219865582"
	tr := loadTrace(t, "subagents/child-cancelled.sse")
	root := tr.sessionID(t)
	cut := eventIndex(t, tr, `"tool_result"`, `"Error: user cancelled assistant tool calling"`)
	ended := eventIndex(t, tr, `"type":"run_complete"`, child)
	for name, c := range map[string]struct {
		late []byte
		id   string // part of the tool call ID that would show it
	}{
		"report": {subagentReport(root, "r-late"), "report:"},
		"tool call": {storedMessage(child, "a-late", "assistant",
			`{"type":"tool_call","data":{"id":"call_late","name":"bash","input":"{}","finished":true}}`), "call_late"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(root, tr[:cut])
			backend.onCancelOf = map[string]trace{root: nil, child: tr[cut : ended+1]}
			b := startAnswering(t, backend)
			sid := start(t, b.conn)
			done := promptAsync(t, b.conn, sid, "go")
			require.Eventually(t, func() bool { return agentText(b.ed) == "dispatched" }, 5*time.Second, time.Millisecond)
			backend.awaitGrants(t, 1) // the child's bash is running
			b.deliver(t)
			agent := b.agent.Load()

			flushing := agent.HoldWrites(cwd)
			t.Cleanup(flushing)
			require.NoError(t, b.conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
			require.Eventually(t, func() bool { return agent.QueuedWrites(cwd) >= 2 }, 5*time.Second, time.Millisecond,
				"the prompt never waited for its last update, the child's cancelled tool call")
			after, _ := agent.HoldWritesBehind(cwd)
			t.Cleanup(after)
			b.deliver(t, c.late)
			flushing()

			r := awaitPrompt(t, done)
			require.NoError(t, r.err)
			assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
			after()
			assert.Empty(t, b.shown(t, sid, c.id), "shown after the prompt's response")
		})
	}
}

// A prompt that Crush refuses is answered after the updates it already showed,
// as any other is.
func TestRefusedPromptIsAnsweredAfterTheUpdatesItShowed(t *testing.T) {
	t.Parallel()
	const root, cwd = "sess-1", "/work/proj"
	backend := newFakeCrush(root, nil)
	backend.promptErr = &crush.BusyError{Message: "workspace is closing."}
	b := startAnswering(t, backend)
	posted, refuse := make(chan struct{}), make(chan struct{})
	backend.beforePrompt = func() {
		close(posted)
		<-refuse
	}
	sid := start(t, b.conn)

	done := promptAsync(t, b.conn, sid, "go")
	receive(t, posted, "the prompt never reached Crush")
	release := b.agent.Load().HoldWrites(cwd)
	t.Cleanup(release)
	b.deliver(t, subagentReport(root, "r-1"))
	close(refuse)
	require.Eventually(t, func() bool { return b.agent.Load().QueuedWrites(cwd) >= 2 }, 5*time.Second, time.Millisecond,
		"the refusal does not wait for the report")
	assert.Empty(t, done, "answered before the report was written")
	release()

	r := awaitPrompt(t, done)
	require.Error(t, r.err)
	assert.NotEmpty(t, b.shown(t, sid, "report:r-1"))
}

// A prompt that Crush refuses started no work, so the tool calls open in the
// session are not its own: one of an earlier prompt's subagent, asked about out
// of turn, carries on and finishes with its result.
func TestRefusedPromptLeavesAnEarlierSubagentsToolCallOpen(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newFakeCrush(root, nil)
	backend.promptErr = &crush.BusyError{Message: "workspace is closing."}
	b := startAnswering(t, backend)
	asked, answer := make(chan struct{}), make(chan struct{})
	b.ed.onPermission = func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		close(asked)
		<-answer
		return allow(ctx, r)
	}
	sid := start(t, b.conn)
	b.deliver(t, tr[eventIndex(t, tr, `"type":"session"`, `"created"`, dispatchChild)],
		tr[eventIndex(t, tr, `"type":"permission_request"`, dispatchChild)])
	receive(t, asked, "the subagent's permission request never reached the editor")

	r := awaitPrompt(t, promptAsync(t, b.conn, sid, "go"))

	require.Error(t, r.err)
	assert.Equal(t, acp.ToolCallStatusPending, finalStatus(b.ed, dispatchWrite), "the editor is still being asked about it")
	close(answer)
	backend.awaitGrants(t, 1)
	b.deliver(t, tr[eventIndex(t, tr, `"tool_result"`, "File successfully written")])
	assert.Equal(t, acp.ToolCallStatusCompleted, awaitStatus(t, b.ed, dispatchWrite))
}
