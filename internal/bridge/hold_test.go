package bridge_test

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
)

// lastRootText is the reply of the last assistant message created in the
// trace's session that a run_complete reports: the reply of the last turn the
// prompt's work started. A run_complete is not always the last event of its
// turn: Crush reports the run that drained a queued report turn after it.
func lastRootText(t *testing.T, tr trace) string {
	t.Helper()
	sid := tr.sessionID(t)
	replies := map[string]string{}
	var order []string
	for _, data := range tr {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string `json:"type"`
				Payload struct {
					ID        string `json:"id"`
					Role      string `json:"role"`
					SessionID string `json:"session_id"`
					MessageID string `json:"message_id"`
					Text      string `json:"text"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		p := ev.Payload.Payload
		if p.SessionID != sid {
			continue
		}
		switch {
		case ev.Type == "run_complete" && p.Text != "":
			replies[p.MessageID] = p.Text
		case ev.Type == "message" && ev.Payload.Type == "created" && p.Role == "assistant":
			order = append(order, p.ID)
		}
	}
	for _, id := range slices.Backward(order) {
		if text, ok := replies[id]; ok {
			return text
		}
	}
	return ""
}

// eventIndex returns the index of the first event of tr that contains every
// one of parts.
func eventIndex(t *testing.T, tr trace, parts ...string) int {
	t.Helper()
	for i, data := range tr {
		found := true
		for _, p := range parts {
			found = found && strings.Contains(string(data), p)
		}
		if found {
			return i
		}
	}
	require.FailNow(t, "no event contains "+strings.Join(parts, ", "))
	return -1
}

// promptFor sends a prompt that may be held for up to wait.
func promptFor(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, wait time.Duration) acp.PromptResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	resp, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("go")}})
	require.NoError(t, err)
	return resp
}

// A prompt that dispatches subagents is held until the work it started has
// finished: the children's runs, their reports and the turns those reports
// start in the root (ADR 15). Every update of that work reaches the editor
// inside the prompt, and the prompt ends with the last root turn's stop
// reason. The traces are the spike's recordings (08 Q11).
func TestPromptIsHeldUntilTheWorkItStartedHasFinished(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		trace string
		why   string
	}{
		{"dispatch-write.sse", "a write child asks permission, reports, and its report starts a turn"},
		{"two-children.sse", "two reports, the second queued behind the first report turn"},
		{"child-denied.sse", "a denied child still reports; the parent writes the file itself"},
		{"agent-stop.sse", "a Stopped report starts no turn"},
		{"child-error-provider.sse", "a failed child reports after the parent's own turn"},
		{"nested.sse", "a write child that cannot dispatch further"},
		{"fetch-background.sse", "a backgrounded fetch publishes no run_complete"},
		{"grandchild-fetch.sse", "a grandchild's report wakes the child, which owes nothing"},
		{"agent-send.sse", "agent_send reopens the child, which reports again"},
		{"model-gemini-3-flash-preview-two-children.sse", "the second report folds into the first report turn"},
		{"collide-child-running.sse", "another prompt's turn runs while the child works"},
		{"parent-cancelled.sse", "the parent's run was cancelled from outside; its child carried on and reported"},
	} {
		t.Run(strings.TrimSuffix(c.trace, ".sse"), func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "subagents/"+c.trace)
			backend := newFakeCrush(tr.sessionID(t), tr)
			ed := &editor{onPermission: allow}
			conn := connect(t, backend, ed)
			sid := start(t, conn)

			resp := promptFor(t, conn, sid, 5*time.Second)

			assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason, "the stop reason of the last root turn")
			assert.True(t, strings.HasSuffix(agentText(ed), lastRootText(t, tr)),
				"the prompt answers after the last root turn's reply (%s): %q", c.why, agentText(ed))
		})
	}
}

// A prompt that starts no subagent work answers after its own run and the
// quiet period: there is nothing else to wait for.
func TestPromptWithoutSubagentsAnswersAfterTheQuietPeriod(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	conn := connect(t, backend, &editor{}, bridge.WithTiming(func(tm *bridge.Timing) { tm.HoldQuiet = bridge.DefaultTiming().HoldQuiet }))
	sid := start(t, conn)

	began := time.Now()
	resp := promptFor(t, conn, sid, 5*time.Second)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.GreaterOrEqual(t, time.Since(began), bridge.DefaultTiming().HoldQuiet)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{tr.sessionID(t)}, backend.busyReads, "Crush confirms the root is idle")
}

// The stream's account can look finished while Crush still runs the work, as
// when an event was missed. Crush's is_busy then keeps the prompt held, and
// the quiet period starts again, until it reports the session idle.
func TestCrushStillBusyKeepsThePromptHeld(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	sidCrush := tr.sessionID(t)
	backend := newFakeCrush(sidCrush, tr.firstTurn(t, "end_turn"))
	backend.busy = map[string]bool{sidCrush: true}
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "go")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.busyReads) >= 2
	}, 5*time.Second, 10*time.Millisecond, "the check repeats while Crush reports the root busy")
	assert.Empty(t, done)
	backend.mu.Lock()
	backend.busy = nil
	backend.mu.Unlock()

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

// session/cancel during a hold stops the root and every held child with a run
// in flight: Crush leaves children running when only their parent is
// cancelled. The prompt answers cancelled once the child's run has ended,
// without waiting for its Stopped report (08 Q3, Q11).
func TestCancelStopsTheHeldSubagents(t *testing.T) {
	t.Parallel()
	const child = "ab7f3c30-b27b-4622-a6dd-eb3098203c63$$call_5831698945219865582"
	tr := loadTrace(t, "subagents/child-cancelled.sse")
	root := tr.sessionID(t)
	cut := eventIndex(t, tr, `"tool_result"`, `"Error: user cancelled assistant tool calling"`)
	backend := newFakeCrush(root, tr[:cut])
	backend.onCancelOf = map[string]trace{root: nil, child: tr[cut:]}
	backend.cancelLatency, backend.cancelDelay = 20*time.Millisecond, 300*time.Millisecond
	ed := &editor{onPermission: allow}
	grace := 2 * time.Second
	conn := connect(t, backend, ed, bridge.WithTiming(func(tm *bridge.Timing) { tm.CancelGrace = grace }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "go")
	require.Eventually(t, func() bool { return agentText(ed) == "dispatched" }, 2*time.Second, 10*time.Millisecond)
	backend.awaitGrants(t, 1) // the child's bash is running
	assert.Never(t, func() bool { return len(done) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"held while the child runs")

	cancelled := time.Now()
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
	assert.GreaterOrEqual(t, time.Since(cancelled), backend.cancelDelay, "answered once the child's run ended")
	assert.Less(t, time.Since(cancelled), grace, "not at the cancel grace")
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{root, child}, backend.cancels)
}

// With a limit set, a prompt whose subagent waits on a permission nobody
// answers is held only until the limit, then answers with its stop reason so
// far (ADR 15, "Bound"). Without one it stays held.
func TestHoldLimitAnswersAHeldPromptAtTheLimit(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/child-permission-unanswered.sse")
	for _, c := range []struct {
		name  string
		limit time.Duration
	}{{"limited", 150 * time.Millisecond}, {"unlimited", 0}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(tr.sessionID(t), tr)
			unanswered := make(chan struct{})
			t.Cleanup(func() { close(unanswered) })
			asked := make(chan struct{}, 1)
			ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
				asked <- struct{}{}
				<-unanswered
				return allow(ctx, r)
			}}
			conn := connect(t, backend, ed, bridge.WithHoldLimit(c.limit))
			sid := start(t, conn)

			done := promptAsync(t, conn, sid, "go")
			receive(t, asked, "the child's permission request never reached the editor")
			if c.limit == 0 {
				assert.Never(t, func() bool { return len(done) > 0 }, 300*time.Millisecond, 10*time.Millisecond)
				return
			}
			r := awaitPrompt(t, done)
			require.NoError(t, r.err)
			assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
		})
	}
}

// The stream drops after the prompt dispatched a subagent and before the
// subagent reports: the dispatch result, the child's session event and the
// prompt's own run_complete are lost. Catch-up rebuilds the held work from the
// stored messages and Crush's is_busy (ADR 15, "Lost stream"), so the prompt
// is still held for the report and the turn it starts.
func TestHoldIsRebuiltAfterTheStreamDrops(t *testing.T) {
	t.Parallel()
	const child = dispatchChild
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	dispatched := eventIndex(t, tr, `"type":"session"`, `"created"`, child)
	written := eventIndex(t, tr, `"tool_result"`, `File successfully written`)
	backend := newFakeCrush(root, tr[:dispatched])
	backend.history = tr[:written+1]
	backend.busy = map[string]bool{child: true}
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, userTextOf(t, tr, root))
	require.Eventually(t, func() bool { return len(ed.snapshot()) > 0 }, 2*time.Second, 10*time.Millisecond)
	reads := backend.messageReads.Load()
	backend.drop()
	require.Eventually(t, func() bool { return backend.messageReads.Load() >= reads+2 }, 5*time.Second, 10*time.Millisecond,
		"catch-up reads the root's and the dispatched child's stored messages")
	require.Eventually(t, func() bool { return agentText(ed) == "dispatched" }, 2*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"held for the child dispatched in the gap")

	backend.mu.Lock()
	backend.busy = nil
	backend.mu.Unlock()
	backend.push(tr[written+1:])

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, "dispatchedDone: `/tmp/crushtrace/dispatch/notes.txt` was created containing `hi`.", agentText(ed))
}
