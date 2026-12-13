package bridge_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
	_, err := w.conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: formCaps})
	require.NoError(t, err)
	return w
}

// sendsAfterRead has Crush send events, which the bridge handles, after the
// next attach has read the session and before it goes on.
func (w *loadWindow) sendsAfterRead(t *testing.T, events ...[]byte) {
	t.Helper()
	w.afterRead(func() { w.send(t, events...) })
}

// afterRead runs f once the next attach has read the session and before it goes
// on.
func (w *loadWindow) afterRead(f func()) {
	w.backend.mu.Lock()
	defer w.backend.mu.Unlock()
	w.backend.onCurrent = func(string) {
		w.backend.mu.Lock()
		w.backend.onCurrent = nil
		w.backend.mu.Unlock()
		f()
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

// A catch-up after a stream gap gives the live translator what it read, so the
// replay needs that too. An event that was on its way before the catch-up read is
// older, and does not take its place.
func TestLoadIncludesWhatACatchUpReadWhileItRan(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)
	done := promptAsync(t, w.conn, windowSession, "again")
	require.Eventually(t, func() bool { return w.backend.promptCount() == 1 }, 3*time.Second, 5*time.Millisecond)
	echo := messageOf("u-2", "user", `{"type":"text","data":{"text":"again"}}`)
	answer := func(text string) []byte {
		return messageOf("a-2", "assistant", fmt.Sprintf(`{"type":"text","data":{"text":%q}}`, text))
	}
	w.send(t, echo)
	stored := w.backend.history
	w.backend.history = append(stored[:2:2], echo, answer("D"))
	before := len(w.ed.snapshot())
	w.afterRead(func() {
		w.backend.history = append(stored[:2:2], echo, answer("Done."))
		w.backend.drop()
		w.send(t, answer("Do")) // handled once the catch-up has run
	})

	_, err = load(t, w.conn, windowSession)
	require.NoError(t, err)

	got := transcript(w.ed.snapshot()[before:])
	assert.Equal(t, []string{"user: again", "agent: Done."}, got[len(got)-2:], "%v", got)
	require.NoError(t, w.conn.Cancel(t.Context(), acp.CancelNotification{SessionId: windowSession}))
	awaitPrompt(t, done)
}

// A load that read the session before another did, and replays it afterwards,
// shows what the other read: the live translator has counted it as shown, so its
// event adds nothing.
func TestOverlappingLoadsReplayTheNewestRead(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	result := messageOf("r-1", "tool", callResult)
	w.afterRead(func() {
		w.backend.history = append(w.backend.history[:2:2], result)
		_, err := load(t, w.conn, windowSession)
		assert.NoError(t, err)
	})

	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)

	whole := []string{"user: go", "agent: Buil", "call: in_progress", "update: ", "update: completed built"}
	assert.Equal(t, append(whole, whole...), transcript(w.ed.snapshot()))
}

// Only the conversation waits for the replay. A question whose tool call finishes
// meanwhile, answered in another client, is withdrawn from the editor, which
// would otherwise keep a form that answers nothing.
func TestAToolCallThatFinishesDuringALoadWithdrawsItsQuestion(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	withdrawn := w.asks(t)
	w.sendsAfterRead(t, messageOf("r-1", "tool", callResult))

	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)

	requireClosed(t, withdrawn, "the question stayed open")
}

// asks loads the session and has its tool call ask a question, which the editor
// leaves open. The channel is closed once the question is withdrawn.
func (w *loadWindow) asks(t *testing.T) (withdrawn chan struct{}) {
	t.Helper()
	asked := make(chan struct{})
	withdrawn = make(chan struct{})
	w.ed.onElicit = func(ctx context.Context, _ acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		close(asked)
		<-ctx.Done()
		close(withdrawn)
		return acp.CreateElicitationResponse{}, ctx.Err()
	}
	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)
	w.send(t, fmt.Appendf(nil, `{"type":"question_batch_request","payload":{"type":"created","payload":{"id":"b-1","session_id":%q,`+
		`"tool_call_id":"call-1","questions":[{"id":"q1","type":"yes_no","question":"Go on?"}]}}}`, windowSession))
	requireClosed(t, asked, "the editor was never asked")
	return withdrawn
}

func requireClosed(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		require.FailNow(t, msg)
	}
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

// failedTurn is the prompt "again" and the reply that failed.
var failedTurn = trace{
	messageOf("u-2", "user", `{"type":"text","data":{"text":"again"}}`),
	messageOf("a-2", "assistant", `{"type":"text","data":{"text":"Tr"}},{"type":"finish","data":{"reason":"error","message":"Bad Request","details":"no credit"}}`),
}

// promptToFail sends the prompt "again", whose echo the bridge has seen, and has
// Crush store how its turn failed without sending it.
func (w *loadWindow) promptToFail(t *testing.T) <-chan promptResult {
	t.Helper()
	_, err := load(t, w.conn, windowSession)
	require.NoError(t, err)
	done := promptAsync(t, w.conn, windowSession, "again")
	require.Eventually(t, func() bool { return w.backend.promptCount() == 1 }, 3*time.Second, 5*time.Millisecond)
	w.send(t, failedTurn[0])
	w.backend.mu.Lock()
	defer w.backend.mu.Unlock()
	w.backend.history = append(w.backend.history[:2:2], failedTurn...)
	return done
}

// Crush stores how a turn ended before its event reaches the bridge. A load in
// between shows the turn, and the event still ends it, with its error.
func TestATurnsEndThatALoadReadFirstStillEndsThePrompt(t *testing.T) {
	t.Parallel()
	for _, loads := range []int{1, 2} {
		t.Run(fmt.Sprintf("loads %d", loads), func(t *testing.T) {
			t.Parallel()
			w := newLoadWindow(t)
			done := w.promptToFail(t)
			for range loads {
				_, err := load(t, w.conn, windowSession)
				require.NoError(t, err)
			}
			before := len(w.ed.snapshot())

			w.send(t, failedTurn[1], runCompleteEvent(windowSession, "a-2", ""))

			require.ErrorContains(t, awaitPrompt(t, done).err, "no credit")
			assert.Empty(t, transcript(w.ed.snapshot()[before:]), "the load showed the reply")
		})
	}
}

// When the stream drops before that event, the catch-up reads the turn's end
// after the load did, and ends the prompt with it.
func TestATurnsEndThatALoadReadFirstIsStillCaughtUp(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	done := w.promptToFail(t)
	loaded := make(chan error, 1)
	w.backend.onPing = sync.OnceFunc(func() { // the stream is down, and not caught up
		_, err := load(t, w.conn, windowSession)
		loaded <- err
	})

	w.backend.drop()

	require.NoError(t, <-loaded)
	assert.ErrorContains(t, awaitPrompt(t, done).err, "no credit")
}

// The result of a tool call that a load read first withdraws its question when it
// comes, and is not shown again.
func TestAToolResultThatALoadReadFirstStillWithdrawsItsQuestion(t *testing.T) {
	t.Parallel()
	for _, gap := range []bool{false, true} { // a gap leaves the question, and no turn
		t.Run(fmt.Sprintf("after a stream gap %v", gap), func(t *testing.T) {
			t.Parallel()
			w := newLoadWindow(t)
			withdrawn := w.asks(t)
			if gap {
				w.backend.drop()
				w.send(t, usageOf(11)) // handled once the stream is back
			}
			result := messageOf("r-1", "tool", callResult)
			w.backend.mu.Lock()
			w.backend.history = append(w.backend.history[:2:2], result)
			w.backend.mu.Unlock()
			_, err := load(t, w.conn, windowSession)
			require.NoError(t, err)
			before := len(w.ed.snapshot())

			w.send(t, result)

			requireClosed(t, withdrawn, "the question stayed open")
			w.processed.syncEditor(t, w.backend, w.ed, windowSession)
			assert.Empty(t, transcript(w.ed.snapshot()[before:]), "the load showed the result")
		})
	}
}

// A turn that came before the prompt, which a load shows, does not end it, even
// when a stream gap hides the prompt's own message and the earlier one has the
// same text.
func TestATurnThatALoadShowedDoesNotEndALaterPrompt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		resumed bool // the prompt begins before the bridge has read any history
		running bool // the earlier turn runs as the prompt begins
	}{{name: "stored before the load"}, {name: "stored before a resume", resumed: true}, {name: "another client's, still running", running: true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newLoadWindow(t)
			stored := append(w.backend.history[:2:2], failedTurn...)
			if !tt.running {
				w.backend.history = stored
			}
			var err error
			if tt.resumed {
				w.backend.stored[0].MessageCount = int64(len(stored))
				_, err = w.conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: windowSession, Cwd: "/work/proj"})
			} else {
				_, err = load(t, w.conn, windowSession)
			}
			require.NoError(t, err)
			if tt.running {
				w.send(t, failedTurn[0])
			}
			done := promptAsync(t, w.conn, windowSession, "again")
			require.Eventually(t, func() bool { return w.backend.promptCount() == 1 }, 3*time.Second, 5*time.Millisecond)
			if tt.running || tt.resumed {
				w.backend.mu.Lock()
				w.backend.history = stored
				w.backend.mu.Unlock()
				_, err = load(t, w.conn, windowSession)
				require.NoError(t, err)
			}

			w.backend.drop()
			w.send(t, // handled once the catch-up has run
				messageOf("u-3", "user", `{"type":"text","data":{"text":"again"}}`),
				assistantText(windowSession, "a-3", "Done.", "end_turn"), runCompleteEvent(windowSession, "a-3", ""))

			require.NoError(t, awaitPrompt(t, done).err)
		})
	}
}

// What Crush deletes after the bridge attached, such as a compaction another
// client undid, leaves the prompt's own turn where older messages were. A catch-up
// still knows it for the prompt's.
func TestAPromptIsCaughtUpAfterAMessageWasDeleted(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	w.backend.stored[0].MessageCount = 3
	_, err := w.conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: windowSession, Cwd: "/work/proj"})
	require.NoError(t, err)
	w.send(t, summaryEvent(windowSession, "deleted", `{"type":"finish","data":{"reason":"end_turn"}}`))
	done := promptAsync(t, w.conn, windowSession, "again")
	require.Eventually(t, func() bool { return w.backend.promptCount() == 1 }, 3*time.Second, 5*time.Millisecond)
	w.backend.mu.Lock()
	w.backend.history = append(w.backend.history[:2:2], failedTurn...)
	w.backend.mu.Unlock()

	w.backend.drop()

	require.ErrorContains(t, awaitPrompt(t, done).err, "no credit")
}

// Crush stores no user message for /compact. A catch-up shows the summary it
// stored in a stream gap, and takes no earlier turn for the command's.
func TestACompactionThatEndsInAStreamGapIsShown(t *testing.T) {
	t.Parallel()
	w := newLoadWindow(t)
	w.backend.mu.Lock()
	w.backend.history = append(w.backend.history, failedTurn...)
	w.backend.stored[0].MessageCount = 4
	w.backend.onSummarize = func(context.Context, string) error {
		w.backend.mu.Lock()
		w.backend.history = append(w.backend.history[:4:4],
			summaryEvent(windowSession, "created", `{"type":"text","data":{"text":"short"}},{"type":"finish","data":{"reason":"end_turn"}}`))
		w.backend.mu.Unlock()
		w.backend.drop()
		w.send(t, usageOf(11)) // handled once the catch-up has run
		return nil
	}
	w.backend.mu.Unlock()
	_, err := w.conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: windowSession, Cwd: "/work/proj"})
	require.NoError(t, err)

	require.NoError(t, awaitPrompt(t, promptAsync(t, w.conn, windowSession, "/compact")).err)

	assert.Equal(t, []string{"agent: shortContext compacted"}, transcript(w.ed.snapshot()))
}
