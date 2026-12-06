package bridge_test

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *fakeCrush) cancelled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cancels)
}

// rawPrompt starts a raw bridge, opens a session in it and sends a prompt, and
// waits until Crush has the prompt.
func rawPrompt(t *testing.T, backend *fakeCrush, sessionID string) *rawBridge {
	t.Helper()
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.responseTo(2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + sessionID + `","prompt":[{"type":"text","text":"hi"}]}}`)
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 1
	}, 3*time.Second, 5*time.Millisecond)
	return r
}

// echoPrompt has Crush start the prompt's own run: it echoes the prompt back as a
// user message, which is how the bridge knows the run has begun.
func echoPrompt(r *rawBridge, backend *fakeCrush, sessionID, text string) {
	handled := r.events.n.Load() + 1
	backend.events <- fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"user-1","session_id":%q,"role":"user","parts":[{"type":"text","data":{"text":%q}}]}}}`, sessionID, text)
	r.eventsProcessed(int(handled))
}

// The editor disconnecting mid-turn leaves its prompted run running in a Crush
// that other clients use; the bridge cancels it before it answers the prompt.
func TestDisconnectCancelsThePromptedRun(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil) // a run that never ends
	r := rawPrompt(t, backend, "sess-1")
	echoPrompt(r, backend, "sess-1", "hi")

	began := time.Now()
	require.NoError(t, r.in.Close())
	<-r.done

	assert.Less(t, time.Since(began), time.Second)
	assert.Equal(t, []string{"sess-1"}, backend.cancelled(), "the run the prompt started is cancelled")
	var reply string
	for line := range r.lines {
		if strings.Contains(line, `"id":3`) {
			reply = line
		}
	}
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`, reply)
}

// A prompt held for its subagents has no run of its own left: only the children
// with runs in flight are cancelled.
func TestDisconnectCancelsHeldChildrenWithRunsInFlight(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	runningChild := slices.IndexFunc(tr, func(data []byte) bool {
		return bytes.Contains(data, []byte(`"type":"permission_notification"`)) && bytes.Contains(data, []byte("$$"))
	})
	require.GreaterOrEqual(t, runningChild, 0)
	backend := newFakeCrush(root, tr[:runningChild]) // the child is working, the root's own run has ended
	r := rawPrompt(t, backend, root)
	r.eventsProcessed(runningChild)    // the hold has taken in the child's events
	echoPrompt(r, backend, root, "hi") // the prompt is the root's own turn, which has ended

	require.NoError(t, r.in.Close())
	<-r.done

	cancelled := backend.cancelled()
	require.Len(t, cancelled, 1, "only the child: the root's run ended")
	assert.Contains(t, cancelled[0], "$$")
}

// Before Crush echoes the prompt the bridge cannot tell the editor's run from
// another client's, so a disconnect cancels nothing: the run may be the TUI
// user's, and a wrong cancel costs more than a run left going.
func TestDisconnectBeforeTheEchoCancelsNothing(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	r := rawPrompt(t, backend, "sess-1") // accepted, never echoed

	require.NoError(t, r.in.Close())
	<-r.done

	assert.Empty(t, backend.cancelled())
}

// A prompt queued behind another client's turn has no run of its own yet:
// cancelling the session would stop that client's turn and clear Crush's queue.
func TestDisconnectWhileQueuedBehindAnotherClientsTurnCancelsNothing(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), nil)
	for _, data := range turn[:midText] {
		backend.events <- data // the TUI user's turn is running
	}
	r := rawPrompt(t, backend, tr.sessionID(t)) // Crush accepted the editor's prompt, and queued it
	r.eventsProcessed(midText)

	require.NoError(t, r.in.Close())
	<-r.done

	assert.Empty(t, backend.cancelled())
}

// A turn another client runs is not the editor's to cancel.
func TestDisconnectDuringAnotherClientsTurnCancelsNothing(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), nil)
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.responseTo(2)
	for _, data := range turn[:midText] {
		backend.events <- data
	}
	r.eventsProcessed(midText)

	require.NoError(t, r.in.Close())
	<-r.done

	assert.Empty(t, backend.cancelled())
}

// Permission requests the editor still holds when it disconnects are not
// answered: nobody decided them, and the run's cancel makes Crush cancel them.
func TestDisconnectSendsNothingForHeldPermissions(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	r := rawPrompt(t, backend, tr.sessionID(t))
	for !strings.Contains(r.next(), `"session/request_permission"`) { // until the request reaches the editor
	}

	require.NoError(t, r.in.Close())
	<-r.done

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Empty(t, backend.grants, "no answer is invented for the editor")
}
