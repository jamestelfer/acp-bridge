package bridge_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// permissionLog records the permission requests the editor receives and
// answers each with answer.
type permissionLog struct {
	mu       sync.Mutex
	requests []acp.RequestPermissionRequest
	answer   func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionResponse
}

func (p *permissionLog) handle(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	p.mu.Lock()
	p.requests = append(p.requests, r)
	p.mu.Unlock()
	return p.answer(ctx, r)
}

func (p *permissionLog) all() []acp.RequestPermissionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]acp.RequestPermissionRequest(nil), p.requests...)
}

// grantsMade returns the permission answers the bridge sent Crush.
func (f *fakeCrush) grantsMade() []grant {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]grant(nil), f.grants...)
}

// awaitGrants waits until the bridge has sent Crush n permission answers and
// returns them.
func (f *fakeCrush) awaitGrants(t *testing.T, n int) []grant {
	t.Helper()
	require.Eventually(t, func() bool { return len(f.grantsMade()) >= n }, 5*time.Second, 10*time.Millisecond,
		"%d permission answers never reached Crush", n)
	return f.grantsMade()
}

// finalStatus returns the last status the editor was given for tool call id.
func finalStatus(ed *editor, id acp.ToolCallId) acp.ToolCallStatus {
	var status acp.ToolCallStatus
	for _, u := range ed.snapshot() {
		if c := u.ToolCall; c != nil && c.ToolCallId == id {
			status = c.Status
		}
		if c := u.ToolCallUpdate; c != nil && c.ToolCallId == id {
			if s, ok := c.Status.Value(); ok {
				status = s
			}
		}
	}
	return status
}

// awaitStatus waits until the editor holds a terminal status for id.
func awaitStatus(t *testing.T, ed *editor, id acp.ToolCallId) acp.ToolCallStatus {
	t.Helper()
	require.Eventually(t, func() bool {
		s := finalStatus(ed, id)
		return s == acp.ToolCallStatusCompleted || s == acp.ToolCallStatusFailed
	}, 5*time.Second, 10*time.Millisecond, "tool call %s never finished", id)
	return finalStatus(ed, id)
}

// dispatchChild is the subagent session of dispatch-write.sse and its write.
const (
	dispatchChild = "34d5e0a4-c1f8-43dc-a567-4bf950fb3772$$call_2002331218855365775"
	dispatchWrite = dispatchChild + ":call_846600534403047186"
)

// A write subagent asks for permission in a session of its own, which the
// editor does not know. Crush sends the request to the client viewing the
// parent, so the bridge asks the editor in the root session (issue #63).
func TestChildPermissionIsAskedThroughTheRootSession(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	perms := &permissionLog{answer: allow}
	ed := &editor{onPermission: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	grants := backend.awaitGrants(t, 1)
	require.Equal(t, acp.ToolCallStatusCompleted, awaitStatus(t, ed, dispatchWrite))
	reqs := perms.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, sid, reqs[0].SessionId, "asked in the root session")
	assert.Equal(t, acp.ToolCallId(dispatchWrite), reqs[0].ToolCall.ToolCallId)
	require.Len(t, grants, 1)
	assert.Equal(t, crush.Allow, grants[0].Action)
	assert.Contains(t, string(grants[0].Permission), `"session_id":"`+dispatchChild+`"`,
		"Crush gets the child's request back as it sent it")

	out, err := json.Marshal(map[string]any{"permissions": reqs, "updates": ed.snapshot()})
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

// A denied child still reports, failed, and its report starts a turn (08 Q3,
// child-denied.sse). The child's tool call fails in the root session.
func TestDeniedChildPermissionFailsItsToolCall(t *testing.T) {
	t.Parallel()
	const (
		child = "4cd9e230-0491-432f-9ba5-51e333538ea6$$call_18329506582550697006"
		write = child + ":call_9041620383055405684"
	)
	tr := loadTrace(t, "subagents/child-denied.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	perms := &permissionLog{answer: choose(acp.PermissionOptionKindRejectOnce)}
	ed := &editor{onPermission: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	grants := backend.awaitGrants(t, 1)
	require.Equal(t, acp.ToolCallStatusFailed, awaitStatus(t, ed, write))
	for _, g := range grants {
		assert.Equal(t, crush.Deny, g.Action)
	}
	ids := map[acp.ToolCallId]acp.SessionId{}
	for _, r := range perms.all() {
		ids[r.ToolCall.ToolCallId] = r.SessionId
	}
	assert.Equal(t, map[acp.ToolCallId]acp.SessionId{write: sid}, ids, "the child's request, asked through the root")
}

// withoutChildStart drops the session events of the child session id and the
// tool result that started it, as a client that subscribed after they were
// published (one that loaded the session, say) never sees them.
func withoutChildStart(tr trace, id string) trace {
	call, _, _ := strings.Cut(strings.SplitN(id, "$$", 2)[1], ":")
	var out trace
	for _, data := range tr {
		if bytes.Contains(data, []byte(`{"type":"session",`)) && bytes.Contains(data, []byte(`"id":"`+id+`"`)) {
			continue
		}
		if bytes.Contains(data, []byte(`"tool_result"`)) && bytes.Contains(data, []byte(`"tool_call_id":"`+call+`"`)) {
			continue
		}
		out = append(out, data)
	}
	return out
}

// A client that subscribed after the child's session was created (after
// session/load, say) sees no event naming the child's parent. The bridge reads
// it from Crush, once, rather than drop the child's request (08 Q11).
func TestChildOfAnUnseenParentIsFoundThroughCrush(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newFakeCrush(root, withoutChildStart(tr, dispatchChild))
	backend.parents = map[string]string{dispatchChild: root}
	perms := &permissionLog{answer: allow}
	ed := &editor{onPermission: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	backend.awaitGrants(t, 1)
	require.Equal(t, acp.ToolCallStatusCompleted, awaitStatus(t, ed, dispatchWrite))
	require.Len(t, perms.all(), 1)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{dispatchChild}, backend.sessionReads, "one read for the child, which names a tracked parent")
}

// Crush takes the first answer to a request. When another client viewing the
// session answered first, the editor's answer decided nothing; the bridge
// says so in the log rather than drop it silently.
func TestPermissionAnswerLostToAnotherClientIsLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	backend.grantLost = true
	logs := &logCapture{}
	ed := &editor{onPermission: choose(acp.PermissionOptionKindRejectOnce)}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	rec := logs.await(t, "permission answer lost to another client")
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, "deny", rec["action"])
	assert.Equal(t, "write", rec["tool"])
}

// shownCall is a tool call as the editor last saw it.
type shownCall struct {
	ID     acp.ToolCallId     `json:"id"`
	Title  string             `json:"title"`
	Status acp.ToolCallStatus `json:"status"`
}

// shownCalls returns every tool call the editor was shown in sid, in the order
// they were announced, with their last title and status.
func shownCalls(ed *editor) []shownCall {
	var out []shownCall
	at := map[acp.ToolCallId]int{}
	for _, u := range ed.snapshot() {
		if c := u.ToolCall; c != nil {
			at[c.ToolCallId] = len(out)
			out = append(out, shownCall{c.ToolCallId, c.Title, c.Status})
		}
		if c := u.ToolCallUpdate; c != nil {
			i, ok := at[c.ToolCallId]
			if !ok {
				continue
			}
			if title, ok := c.Title.Value(); ok {
				out[i].Title = title
			}
			if status, ok := c.Status.Value(); ok {
				out[i].Status = status
			}
		}
	}
	return out
}

// While a prompt is held for a subagent, the subagent's tool calls appear in
// the root session titled with its label, and its report appears as a
// finished tool call: failed for a stopped subagent, and with the child's
// label before it for a report that lands in the child (issue #64). The
// subagent tools have readable titles. Every tool call is finished when the
// prompt answers.
func TestSubagentWorkIsShownInTheRootSession(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"two-children.sse",     // two write children, each with a permission and a report
		"agent-stop.sse",       // agent_status, agent_stop, and a Stopped report with no turn
		"grandchild-fetch.sse", // a child's backgrounded fetch reports into the child
		"agent-send.sse",       // agent_send reopens the child, which reports again
	} {
		t.Run(strings.TrimSuffix(name, ".sse"), func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "subagents/"+name)
			backend := newFakeCrush(tr.sessionID(t), tr)
			ed := &editor{onPermission: allow}
			conn := connect(t, backend, ed)
			sid := start(t, conn)

			resp := promptFor(t, conn, sid, 5*time.Second)

			require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
			calls := shownCalls(ed)
			for _, c := range calls {
				assert.Contains(t, []acp.ToolCallStatus{acp.ToolCallStatusCompleted, acp.ToolCallStatusFailed}, c.Status,
					"tool call %s (%s) still %s when the prompt answered", c.ID, c.Title, c.Status)
			}
			out, err := json.Marshal(calls)
			require.NoError(t, err)
			snaps.MatchJSON(t, out)
		})
	}
}

// A subagent tool call the prompt showed but did not see finish, as when the
// limit answers the prompt while the subagent waits on a permission, is failed
// when the prompt answers, so no tool call is left pending in the editor.
func TestUnfinishedSubagentToolCallsFailWhenThePromptAnswers(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/child-permission-unanswered.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	unanswered := make(chan struct{})
	t.Cleanup(func() { close(unanswered) })
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		<-unanswered
		return allow(ctx, r)
	}}
	conn := connect(t, backend, ed, bridge.WithHoldLimit(200*time.Millisecond))
	sid := start(t, conn)

	resp := promptFor(t, conn, sid, 5*time.Second)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	var child []shownCall
	for _, c := range shownCalls(ed) {
		if strings.Contains(string(c.ID), "$$") {
			child = append(child, c)
		}
	}
	require.NotEmpty(t, child)
	for _, c := range child {
		assert.Equal(t, acp.ToolCallStatusFailed, c.Status, "tool call %s", c.ID)
	}
}

// What only says how a subagent's own turn goes does not reach the root: its
// finish and run_complete do not end the prompt, and its question and
// compaction are not shown. The child's finish reuses the root's message ID
// and its run_complete the root's run ID, so either one taken for the root's
// would change how the prompt ends.
func TestSubagentTurnLeavesTheRootsAlone(t *testing.T) {
	t.Parallel()
	const root, child = "sess-1", "m1$$call_1"
	finish := assistantText(root, "a-1", "working", "end_turn")
	complete := runCompleteEvent(root, "a-1", "")
	for name, ending := range map[string]trace{
		// Each order exposes one of the child's events taken for the root's.
		"run_complete first": {complete, finish}, // the child's finish would answer it
		"finish first":       {finish, complete}, // the child's run_complete would be waiting for it
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(root, trace{
				storedMessage(root, "u-1", "user", `{"type":"text","data":{"text":"hi"}}`),
				assistantText(root, "a-1", "working", ""),
			})
			ed := &editor{}
			var events eventCounter
			conn := connect(t, backend, ed, events.option(), bridge.WithRunIDs(func() string { return "run-1" }))
			sid := start(t, conn)
			done := promptAsync(t, conn, sid, "hi")
			require.Eventually(t, func() bool { return agentText(ed) == "working" }, 5*time.Second, 10*time.Millisecond)
			before := ed.snapshot()

			backend.push(trace{titleEvent(t, "created", child, root, "Subagent: notes", 1)})
			backend.push(trace{
				[]byte(`{"type":"question_batch_request","payload":{"type":"created","payload":{"id":"b-1","session_id":"` + child +
					`","tool_call_id":"call_q","questions":[{"id":"q1","type":"yes_no","question":"Go on?"}]}}}`),
				assistantText(child, "a-1", "child text", "max_tokens"),
				runCompleteEvent(child, "a-1", `,"run_id":"run-1","cancelled":true`),
			})
			backend.push(summaryEvents(child, `{"type":"finish","data":{"reason":"end_turn"}}`))
			events.syncEditor(t, backend, ed, root)

			assert.Equal(t, before, ed.snapshot(), "the editor is shown nothing of the subagent's turn")
			assert.Empty(t, done, "the prompt still runs")

			backend.push(ending)
			r := awaitPrompt(t, done)
			require.NoError(t, r.err)
			assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
		})
	}
}
