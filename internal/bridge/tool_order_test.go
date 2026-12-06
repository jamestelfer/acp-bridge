package bridge_test

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// moveBeforeToolCall moves the first event of kind that mentions toolCallID to
// right before the first message event carrying that toolCallID.
func moveBeforeToolCall(t *testing.T, tr trace, kind, toolCallID string) trace {
	t.Helper()
	needle := []byte(toolCallID)
	evIdx, msgIdx := -1, -1
	for i, data := range tr {
		if !bytes.Contains(data, needle) {
			continue
		}
		typ := eventType(t, data)
		if typ == "message" && msgIdx == -1 {
			msgIdx = i
		}
		if typ == kind && evIdx == -1 {
			evIdx = i
		}
	}
	require.NotEqual(t, -1, msgIdx, "no message event mentions %s", toolCallID)
	require.NotEqual(t, -1, evIdx, "no %s event mentions %s", kind, toolCallID)
	require.Greater(t, evIdx, msgIdx, "%s already precedes the message for %s", kind, toolCallID)

	out := slices.Clone(tr)
	ev := out[evIdx]
	out = slices.Delete(out, evIdx, evIdx+1)
	return slices.Insert(out, msgIdx, ev)
}

// assertToolCallOrder checks ACP's rule that every tool call is announced once
// with tool_call (with a non-empty title) before any tool_call_update for it.
func assertToolCallOrder(t *testing.T, updates []acp.SessionUpdate, wantID acp.ToolCallId) {
	t.Helper()
	announced := map[acp.ToolCallId]int{}
	for i, u := range updates {
		if c := u.ToolCall; c != nil {
			assert.NotEmpty(t, c.Title, "update %d: tool_call %s has no title", i, c.ToolCallId)
			announced[c.ToolCallId]++
			assert.Equal(t, 1, announced[c.ToolCallId], "update %d: tool_call %s announced more than once", i, c.ToolCallId)
		}
		if tu := u.ToolCallUpdate; tu != nil {
			assert.Positive(t, announced[tu.ToolCallId], "update %d: tool_call_update for unannounced tool call %s", i, tu.ToolCallId)
		}
	}
	assert.Equal(t, 1, announced[wantID], "tool call %s should be announced exactly once", wantID)
}

func TestQuestionBatchBeforeToolCallStartAnnouncesFirst(t *testing.T) {
	t.Parallel()
	const callID acp.ToolCallId = "call_11050021584769864839"

	tr := loadTrace(t, "question-batch.sse").firstTurn(t, "end_turn")
	before, after := splitAtBatch(t, tr)
	before = moveBeforeToolCall(t, before, "question_batch_request", string(callID))

	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onAnswer = after
	ed := &editor{}
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, questionPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assertToolCallOrder(t, ed.snapshot(), callID)
	assert.Empty(t, settled(t, rec))
	assert.Empty(t, unattributed(rec))
	assert.Empty(t, rec.WireDuplicates())
	snaps.MatchJSON(t, received(t, ed))
}

func TestPermissionBeforeToolCallStartAnnouncesFirst(t *testing.T) {
	t.Parallel()
	t.Run("edit_with_diff", func(t *testing.T) {
		t.Parallel()
		tr := loadTrace(t, "edit-permission.sse").firstTurn(t, "end_turn")
		tr = moveBeforeToolCall(t, tr, "permission_request", string(editCall))
		// Hold the delayed tool_call messages back until the editor has
		// received and answered the edit permission request.
		permIdx := slices.IndexFunc(tr, func(data []byte) bool {
			return eventType(t, data) == "permission_request" && bytes.Contains(data, []byte(editCall))
		})
		require.NotEqual(t, -1, permIdx)
		upToPerm, rest := tr[:permIdx+1], tr[permIdx+1:].withoutSettledNotices()

		backend := newFakeCrush(tr.sessionID(t), upToPerm)
		a := newAsked()
		conn, rec := diagServe(t, backend, a.ed)
		sid := start(t, conn)

		done := promptAsync(t, conn, sid, "edit it")
		require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
		backend.push(rest)
		require.NoError(t, awaitPrompt(t, done).err)

		require.Eventually(t, func() bool { return len(a.sorted()) == 2 }, 2*time.Second, 10*time.Millisecond)
		assertToolCallOrder(t, a.before[editCall], editCall)
		assert.NotEmpty(t, diffs(a.before[editCall], editCall), "diff update should precede permission request")
		assertToolCallOrder(t, a.ed.snapshot(), editCall)
		assert.Empty(t, settled(t, rec))
		assert.Empty(t, unattributed(rec))
		assert.Empty(t, rec.WireDuplicates())
		snaps.MatchJSON(t, received(t, a.ed))
	})

	t.Run("bash_without_diff", func(t *testing.T) {
		t.Parallel()
		const callID acp.ToolCallId = "call_16289287363430000951"

		tr, before, after := splitAtPermission(t)
		before = moveBeforeToolCall(t, before, "permission_request", string(callID))
		// Hold the delayed tool_call messages back until the editor has
		// received and answered the permission request.
		permIdx := slices.IndexFunc(before, func(data []byte) bool { return eventType(t, data) == "permission_request" })
		require.NotEqual(t, -1, permIdx)
		upToPerm, delayed := before[:permIdx+1], before[permIdx+1:]

		backend := newFakeCrush(tr.sessionID(t), upToPerm)
		a := newAsked()
		conn, rec := diagServe(t, backend, a.ed)
		sid := start(t, conn)

		done := promptAsync(t, conn, sid, bashPrompt)
		require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
		backend.push(delayed)
		backend.push(after)
		require.NoError(t, awaitPrompt(t, done).err)

		assertToolCallOrder(t, a.before[callID], callID)
		assertToolCallOrder(t, a.ed.snapshot(), callID)
		assert.Empty(t, settled(t, rec))
		assert.Empty(t, unattributed(rec))
		assert.Empty(t, rec.WireDuplicates())
		snaps.MatchJSON(t, received(t, a.ed))
	})
}

func TestReloadOnSameBridgeReannouncesToolCalls(t *testing.T) {
	t.Parallel()
	const callID acp.ToolCallId = "call_16289287363430000951"

	tr := loadTrace(t, "bash-permission.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, tr)
	backend.stored = []crush.Session{{ID: sid, Title: "trace", MessageCount: 4}}

	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	require.Equal(t, acp.SessionId(sid), start(t, conn))
	prompt(t, conn, acp.SessionId(sid), bashPrompt)

	beforeLoad := len(ed.snapshot())
	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	replayed := ed.snapshot()[beforeLoad:]
	assertToolCallOrder(t, replayed, callID)
}
