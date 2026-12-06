package bridge_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// session/load replays history; it does not drive the live turn. The history
// holds the question's tool result and the turn's end, which would withdraw the
// pending batch and settle the prompt if they were handled as live events.
func TestLoadDuringARunningPromptWithAPendingQuestionLeavesBothAlone(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "question-batch.sse")
	backend := backendFor(t, tr)
	backend.history = tr
	asked := make(chan struct{})
	release := make(chan struct{})
	var withdrawn atomic.Bool
	ed := &editor{onElicit: func(ctx context.Context, _ acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		close(asked)
		select {
		case <-release:
			return accept(map[string]acp.ElicitationContentValue{"q0": str("french"), "q1": str("yes"), "q2": str("Ada")}), nil
		case <-ctx.Done():
			withdrawn.Store(true)
			return acp.CreateElicitationResponse{}, ctx.Err()
		}
	}}
	conn, _ := diagServe(t, backend, ed)
	sid := initWith(t, conn, formCaps)
	done := promptAsync(t, conn, sid, questionPrompt)
	select {
	case <-asked:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor was never asked")
	}
	before := len(ed.snapshot())

	_, err := load(t, conn, sid)
	require.NoError(t, err)

	replayed := ed.snapshot()[before:]
	assert.NotEmpty(t, replayed, "the history is shown")
	assert.NotEmpty(t, conversation(replayed), "as conversation")
	assert.False(t, withdrawn.Load(), "the pending question stays pending")
	assert.Empty(t, backend.cancelledBatches())
	select {
	case r := <-done:
		require.FailNow(t, "the load ended the prompt", "%v", r)
	default:
	}

	close(release) // the editor answers the question the load left alone
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Len(t, backend.answeredBatches(), 1, "the answer reaches Crush")
}

// The replay of the editor's own prompt, stored as a user message, does not
// take the prompt's echo: the live echo that follows is still recognised, so
// the prompt is not shown twice and its run is found (it is cancelled on
// session/cancel).
func TestLoadDoesNotTakeTheEchoOfAPromptInFlight(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil) // a run that never ends
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := initWith(t, conn, acp.ClientCapabilities{})
	stored := func(id, text string) []byte {
		return fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":"user","parts":[{"type":"text","data":{"text":%q}}]}}}`, id, sid, text)
	}
	backend.history = trace{stored("user-0", "hi")}
	done := promptAsync(t, conn, sid, "hi")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 1
	}, 3*time.Second, 5*time.Millisecond)

	_, err := load(t, conn, sid)
	require.NoError(t, err)
	assert.Equal(t, 1, userChunksOf(ed, "hi"), "the replay shows the stored message")

	backend.events <- stored("user-1", "hi") // Crush echoes the prompt
	backend.events <- stored("user-2", "later")
	require.Eventually(t, func() bool { return userChunksOf(ed, "later") == 1 }, 3*time.Second, 5*time.Millisecond, "events are handled in order, so the echo has been")
	assert.Equal(t, 1, userChunksOf(ed, "hi"), "the echo is the prompt's own, and is not shown")

	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	assert.Equal(t, acp.StopReasonCancelled, awaitPrompt(t, done).resp.StopReason)
}

func userChunksOf(ed *editor, text string) int {
	n := 0
	for _, u := range ed.snapshot() {
		if c := u.UserMessageChunk; c != nil && c.Content.Text != nil && c.Content.Text.Text == text {
			n++
		}
	}
	return n
}

// A stored subagent report is history, so loading an idle session shows it,
// though a live report outside a prompt is not shown.
func TestLoadShowsAStoredSubagentReportInAnIdleSession(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := initWith(t, conn, acp.ClientCapabilities{})
	backend.history = trace{fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"rep-1","session_id":%q,"role":"user","parts":[{"type":"sub_agent_report","data":{"label":"bianca","output":"all done"}}]}}}`, sid)}

	_, err := load(t, conn, sid)
	require.NoError(t, err)

	var titles []string
	for _, u := range ed.snapshot() {
		if u.ToolCall != nil {
			titles = append(titles, u.ToolCall.Title)
		}
	}
	assert.Equal(t, []string{"Report from bianca"}, titles)
}
