package bridge_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

const windowSession = "sess-1"

// messageOf is a message event of windowSession.
func messageOf(id, role, parts string) []byte { return storedMessage(windowSession, id, role, parts) }

func usageOf(tokens int) []byte {
	return fmt.Appendf(nil, `{"type":"session","payload":{"type":"updated","payload":{"id":%q,"title":"T","prompt_tokens":%d,"message_count":2}}}`,
		windowSession, tokens)
}

const (
	callRunning = `{"type":"tool_call","data":{"id":"call-1","name":"bash","input":"{\"command\":\"make\"}","finished":true}}`
	callResult  = `{"type":"tool_result","data":{"tool_call_id":"call-1","name":"bash","content":"built"}}`
)

// loadWindow is a bridge whose Crush holds a turn that is building, and sends
// events once session/load, or session/resume, has read that: while it reports
// the session it views.
type loadWindow struct {
	backend   *fakeCrush
	ed        *editor
	conn      *acp.ClientSideConnection
	processed eventCounter
}

func newLoadWindow(t *testing.T) *loadWindow {
	t.Helper()
	w := &loadWindow{backend: withWindows(newFakeCrush(windowSession, trace{})), ed: &editor{}}
	w.backend.stored = []crush.Session{{ID: windowSession, Title: "T", MessageCount: 2, PromptTokens: 10}}
	w.backend.history = trace{
		messageOf("u-1", "user", `{"type":"text","data":{"text":"go"}}`),
		messageOf("a-1", "assistant", `{"type":"text","data":{"text":"Buil"}},`+callRunning),
	}
	w.conn = connect(t, w.backend, w.ed, w.processed.option())
	initialize(t, w.conn)
	return w
}

// sendsAfterRead has Crush send events, which the bridge handles, after the
// next attach has read the session and before it goes on.
func (w *loadWindow) sendsAfterRead(t *testing.T, events ...[]byte) {
	t.Helper()
	w.backend.mu.Lock()
	defer w.backend.mu.Unlock()
	w.backend.onCurrent = func(string) {
		w.backend.mu.Lock()
		w.backend.onCurrent = nil
		w.backend.mu.Unlock()
		w.send(t, events...)
	}
}

// send has Crush send events, and waits until the bridge has handled them.
func (w *loadWindow) send(t *testing.T, events ...[]byte) {
	t.Helper()
	handled := w.processed.next(len(events))
	w.backend.push(events)
	handled(t)
}

// transcript is updates as short lines, with the text of consecutive chunks
// joined. It leaves usage out.
func transcript(updates []acp.SessionUpdate) []string {
	var out []string
	for _, u := range conversation(updates) {
		switch {
		case u.UserMessageChunk != nil:
			out = append(out, "user: "+u.UserMessageChunk.Content.Text.Text)
		case u.AgentMessageChunk != nil:
			out = append(out, "agent: "+u.AgentMessageChunk.Content.Text.Text)
		case u.AgentThoughtChunk != nil:
			out = append(out, "thought: "+u.AgentThoughtChunk.Content.Text.Text)
		case u.ToolCall != nil:
			out = append(out, fmt.Sprintf("call: %s", u.ToolCall.Status))
		case u.ToolCallUpdate != nil:
			status, _ := u.ToolCallUpdate.Status.Value()
			line := fmt.Sprintf("update: %s", status)
			if content, ok := u.ToolCallUpdate.Content.Value(); ok {
				line += " " + content[0].Content.Content.Text.Text
			}
			out = append(out, line)
		}
	}
	return out
}

// What Crush sends after session/load has read the stored messages, and before
// it replays them, is part of the replay: the call that finished is shown
// finished, and no text is missing or shown twice. Before the session is
// attached the bridge shows none of its events, and afterwards it shows them at
// once, so both are covered.
func TestLoadIncludesWhatCrushSentWhileItRan(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("session open %v", open), func(t *testing.T) {
			t.Parallel()
			w := newLoadWindow(t)
			if open {
				_, err := load(t, w.conn, windowSession)
				require.NoError(t, err)
			}
			before := len(w.ed.snapshot())
			w.sendsAfterRead(t,
				messageOf("a-1", "assistant", `{"type":"text","data":{"text":"Building."}},`+callRunning),
				messageOf("r-1", "tool", callResult),
				messageOf("a-2", "assistant", `{"type":"reasoning","data":{"thinking":"good"}},{"type":"text","data":{"text":"Do"}}`),
				messageOf("a-2", "assistant", `{"type":"reasoning","data":{"thinking":"good"}},{"type":"text","data":{"text":"Done."}},{"type":"finish","data":{"reason":"end_turn"}}`),
			)

			_, err := load(t, w.conn, windowSession)
			require.NoError(t, err)

			assert.Equal(t, []string{
				"user: go", "agent: Building.", "call: in_progress", "update: ", "update: completed built",
				"thought: good", "agent: Done.",
			}, transcript(w.ed.snapshot()[before:]))
		})
	}
}

// A load that fails replays nothing, so what it kept back is shown as it would
// have been without it: not the echo of the editor's own prompt.
func TestAFailedLoadShowsWhatItKeptBack(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)
	before := len(w.ed.snapshot())
	done := promptAsync(t, w.conn, windowSession, "again")
	require.Eventually(t, func() bool { return w.backend.promptCount() == 1 }, 3*time.Second, 5*time.Millisecond)
	w.backend.mu.Lock()
	w.backend.onMessagesRead = func() {
		w.send(t, messageOf("u-2", "user", `{"type":"text","data":{"text":"again"}}`), messageOf("r-1", "tool", callResult), messageOf("a-2", "assistant", `{"type":"text","data":{"text":"Done."}}`))
	}
	w.backend.currentErr = errors.New("timeout")
	w.backend.mu.Unlock()

	_, err = load(t, w.conn, windowSession)
	require.Error(t, err)

	w.processed.syncEditor(t, w.backend, w.ed, windowSession)
	assert.Equal(t, []string{"update: completed built", "agent: Done."}, transcript(w.ed.snapshot()[before:]))
	require.NoError(t, w.conn.Cancel(t.Context(), acp.CancelNotification{SessionId: windowSession}))
	awaitPrompt(t, done)
}

// Crush stores no live output, and a command may print nothing more, so the
// output that came during the load follows the replay.
func TestLoadShowsTheOutputOfACommandStillRunning(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)
	before := len(w.ed.snapshot())
	w.sendsAfterRead(t, progress(windowSession, "call-1", "1"), progress(windowSession, "call-1", "1\n2"))

	_, err = load(t, w.conn, windowSession)
	require.NoError(t, err)

	w.processed.syncEditor(t, w.backend, w.ed, windowSession)
	got := transcript(w.ed.snapshot()[before:])
	assert.Equal(t, "update: in_progress 1\n2", got[len(got)-1], "%v", got)
}

// The usage an attach sends is the newest the bridge knows, not the listing's,
// which it read first: the turn's last session event may be the one that came
// in between, and then nothing would correct it.
func TestAttachSendsUsageNewerThanTheListing(t *testing.T) {
	t.Parallel()
	attach := map[string]func(t *testing.T, conn *acp.ClientSideConnection) error{
		"load": func(t *testing.T, conn *acp.ClientSideConnection) error {
			t.Helper()
			_, err := load(t, conn, windowSession)
			return err
		},
		"resume": func(t *testing.T, conn *acp.ClientSideConnection) error {
			t.Helper()
			_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: windowSession, Cwd: "/work/proj"})
			return err
		},
	}
	for name, attach := range attach {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newLoadWindow(t)
			w.sendsAfterRead(t, usageOf(25))

			require.NoError(t, attach(t, w.conn))

			got := w.ed.usageUpdates()
			require.NotEmpty(t, got)
			assert.Equal(t, int64(25), got[len(got)-1].Used)
		})
	}
}
