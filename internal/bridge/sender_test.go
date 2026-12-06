package bridge_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
)

// textOf concatenates the agent message text the editor received.
func textOf(ed *editor) string {
	var b strings.Builder
	for _, u := range ed.snapshot() {
		if c := u.AgentMessageChunk; c != nil && c.Content.Text != nil {
			b.WriteString(c.Content.Text.Text)
		}
	}
	return b.String()
}

// growing is the snapshots Crush sends as an answer grows one character at a
// time: each makes one agent_message_chunk.
func growing(sid string, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = fmt.Appendf(nil, `{"type":"message","payload":{"type":"updated","payload":{"id":"a-1","session_id":%q,"role":"assistant","parts":[{"type":"text","data":{"text":%q}}]}}}`,
			sid, strings.Repeat("x", i+1))
	}
	return out
}

// slowReader takes each write from the bridge after delay, as an editor that
// reads its input slowly does: the pipe holds the bridge's write until then.
type slowReader struct {
	r     io.Reader
	delay time.Duration
}

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.r.Read(p)
}

// serveSlowEditor serves the bridge to an editor that reads each message of
// the bridge's after delay.
func serveSlowEditor(t *testing.T, backend *fakeCrush, ed *editor, delay time.Duration, opts ...bridge.Option) *acp.ClientSideConnection {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Serve(ctx, open, toAgentR, toEditorW, append([]bridge.Option{bridge.WithTiming(shortTiming)}, opts...)...)
	}()
	t.Cleanup(func() {
		cancel()
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-done
	})
	conn := acp.NewClientSideConnection(ed, toAgentW, slowReader{r: toEditorR, delay: delay})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	return conn
}

// An editor that takes 1 ms per message delays the updates behind the one it is
// reading, and nothing else: the event stream is read at its own pace, and
// session/new does not wait for the backlog.
func TestSlowEditorStallsNeitherTheStreamNorSessionNew(t *testing.T) {
	t.Parallel()
	const updates = 2000
	backend := newFakeCrush("sess-1", nil)
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	conn := serveSlowEditor(t, backend, ed, time.Millisecond)
	sid := start(t, conn)

	began := time.Now()
	for _, data := range growing(string(sid), updates) {
		backend.events <- data
	}
	require.Eventually(t, func() bool { return len(backend.events) == 0 }, 5*time.Second, time.Millisecond)
	assert.Less(t, time.Since(began), time.Second, "the stream is read without waiting for the editor")
	require.Less(t, len(textOf(ed)), updates/2, "the editor is still behind")

	began = time.Now()
	newSession(t, conn, "/work/proj")
	assert.Less(t, time.Since(began), 100*time.Millisecond, "session/new does not wait for the backlog")

	require.Eventually(t, func() bool { return len(textOf(ed)) == updates }, 20*time.Second, 10*time.Millisecond)
	assert.Equal(t, strings.Repeat("x", updates), textOf(ed), "the updates arrive in order")
}

// An editor that reads slowly has not received the turn's updates when the
// bridge answers session/prompt unless the answer waits for them.
func TestPromptRespondsAfterItsTurnEndUpdates(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	want := func() int {
		ed := &editor{}
		conn := connect(t, newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")), ed)
		prompt(t, conn, start(t, conn), "explain TCP")
		return len(ed.snapshot())
	}()
	ed := &editor{}
	conn := serveSlowEditor(t, newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")), ed, 5*time.Millisecond)

	resp := prompt(t, conn, start(t, conn), "explain TCP")

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Len(t, ed.snapshot(), want, "every update of the turn reached the editor before the response")
}

// The permission request is written after the updates that announce its tool
// call, though the editor reads slowly.
func TestPermissionRequestFollowsTheToolCallUpdates(t *testing.T) {
	t.Parallel()
	tr, before, after := splitAtPermission(t)
	backend := newFakeCrush(tr.sessionID(t), before)
	asked := make(chan bool, 1)
	ed := &editor{}
	ed.onPermission = func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asked <- hasToolCall(ed.snapshot())
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(r.Options[0].OptionId)}
	}
	conn := serveSlowEditor(t, backend, ed, 10*time.Millisecond)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, bashPrompt)

	select {
	case announced := <-asked:
		assert.True(t, announced, "the tool call was announced before it was asked about")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the permission request never came")
	}
	require.Eventually(t, func() bool { return grants(backend) == 1 }, 3*time.Second, 5*time.Millisecond)
	backend.push(after)
	require.NoError(t, awaitPrompt(t, done).err)
}

func hasToolCall(updates []acp.SessionUpdate) bool {
	for _, u := range updates {
		if u.ToolCall != nil {
			return true
		}
	}
	return false
}

// Held writes: session/load responds after the history it replays.
func TestLoadRespondsAfterItsHistory(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	prompt(t, conn, sid, "explain TCP")
	before := len(ed.snapshot())
	release, arrived := ed.holdUpdates()

	loaded := make(chan error, 1)
	go func() { _, err := load(t, conn, sid); loaded <- err }()
	<-arrived
	select {
	case err := <-loaded:
		require.FailNow(t, "the load answered before its history was written", "%v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()

	select {
	case err := <-loaded:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "the load never answered")
	}
	assert.Greater(t, len(ed.snapshot()), before, "the history was written")
}

// session/set_mode answers without waiting for the editor to read the updates
// queued before it: a backlog that takes 2 s to read does not delay it.
func TestSetModeDoesNotWaitForEditorWrites(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	ed := &editor{}
	conn := serveSlowEditor(t, backend, ed, 5*time.Millisecond)
	sid := start(t, conn)
	for _, data := range growing(string(sid), 400) {
		backend.events <- data
	}
	require.Eventually(t, func() bool { return len(backend.events) == 0 }, 5*time.Second, time.Millisecond)

	began := time.Now()
	_, err := conn.SetSessionMode(t.Context(), acp.SetSessionModeRequest{SessionId: sid, ModeId: "coder"})

	require.NoError(t, err)
	assert.Less(t, time.Since(began), 500*time.Millisecond)
	assert.Less(t, len(textOf(ed)), 400, "the backlog was still being read")
}

// An update a request queues is written even when the request has returned by
// then: the sender is still writing earlier updates when set_config_option
// answers, and the request's context ends with its answer.
func TestUpdateQueuedByARequestSurvivesTheRequestEnding(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	ed := &editor{onPermission: allow}
	conn := serveSlowEditor(t, backend, ed, 40*time.Millisecond)
	sid := start(t, conn)
	prompt(t, conn, sid, bashPrompt)
	awaitUsage(t, ed, 3)
	for _, data := range growing(string(sid), 8) {
		backend.events <- data // the sender is busy for about 300 ms
	}
	require.Eventually(t, func() bool { return len(backend.events) == 0 }, 2*time.Second, time.Millisecond)

	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)

	got := awaitUsage(t, ed, 4)
	assert.Equal(t, usageUpdate{Session: sid, Used: 42408, Size: 200_000, Cost: usd(0.000213)}, got[len(got)-1])
}

// The question form is written after the updates queued before the batch,
// though the editor reads slowly.
func TestQuestionFormFollowsTheUpdatesBeforeIt(t *testing.T) {
	t.Parallel()
	ed := newFormEditor(accept(map[string]acp.ElicitationContentValue{
		"q0": str("french"), "q1": str("yes"), "q2": str("Ada"),
	}), nil)
	seen := make(chan int, 1)
	inner := ed.onElicit
	ed.onElicit = func(ctx context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		seen <- len(ed.snapshot())
		return inner(ctx, r)
	}
	conn := serveSlowEditor(t, questionBackend(t), ed.editor, 10*time.Millisecond)
	sid := initWith(t, conn, formCaps)
	want := func() int {
		quick := newFormEditor(accept(map[string]acp.ElicitationContentValue{
			"q0": str("french"), "q1": str("yes"), "q2": str("Ada"),
		}), nil)
		got := make(chan int, 1)
		in := quick.onElicit
		quick.onElicit = func(ctx context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
			got <- len(quick.snapshot())
			return in(ctx, r)
		}
		c := connect(t, questionBackend(t), quick.editor)
		prompt(t, c, initWith(t, c, formCaps), questionPrompt)
		return <-got
	}()
	require.Positive(t, want, "the batch follows updates")

	prompt(t, conn, sid, questionPrompt)

	assert.Equal(t, want, <-seen, "every update before the batch reached the editor before it was asked")
}

// countingWriter counts the writes the bridge makes to the editor.
type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n.Add(1)
	return c.w.Write(p)
}

// Shutdown waits for the updates already queued, within ReplyWait, so the
// editor is not left with a truncated turn.
func TestShutdownWritesTheQueuedUpdates(t *testing.T) {
	t.Parallel()
	const updates = 10
	backend := newFakeCrush("sess-1", nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	out := &countingWriter{w: toEditorW}
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = bridge.Serve(ctx, open, toAgentR, out, bridge.WithTiming(shortTiming))
	}()
	t.Cleanup(func() {
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-served
	})
	ed := &editor{}
	conn := acp.NewClientSideConnection(ed, toAgentW, slowReader{r: toEditorR, delay: 5 * time.Millisecond})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	sid := start(t, conn)

	for _, data := range growing(string(sid), updates) {
		backend.events <- data
	}
	require.Eventually(t, func() bool { return len(backend.events) == 0 && len(ed.snapshot()) > 0 }, 3*time.Second, time.Millisecond)
	cancel()
	<-served

	atReturn := out.n.Load()
	time.Sleep(100 * time.Millisecond) // an absence over time: a queue left running would write within this
	assert.Equal(t, atReturn, out.n.Load(), "nothing is written after Serve returns")
	require.Eventually(t, func() bool { return len(textOf(ed)) == updates }, 3*time.Second, 5*time.Millisecond, "every queued update reached the editor")
}

// gatedReader reads as the editor's input does until stalled, then blocks
// until released: an editor that has stopped reading.
type gatedReader struct {
	r       io.Reader
	stalled atomic.Bool
	release chan struct{}
	once    sync.Once
}

func (g *gatedReader) unstall() { g.once.Do(func() { close(g.release) }) }

func (g *gatedReader) Read(p []byte) (int, error) {
	if g.stalled.Load() {
		<-g.release
	}
	return g.r.Read(p)
}

// An editor that stops reading holds the turn's updates in the queue. The
// prompt does not wait for them for ever: after ReplyWait it logs that they
// are unfinished and goes on to answer.
func TestPromptStopsWaitingForAStuckEditor(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	logs := &logCapture{}
	ctx, cancel := context.WithCancel(t.Context())
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = bridge.Serve(ctx, open, toAgentR, toEditorW, bridge.WithTiming(shortTiming), bridge.WithLogger(logs.logger()))
	}()
	gate := &gatedReader{r: toEditorR, release: make(chan struct{})}
	t.Cleanup(func() {
		gate.unstall()
		cancel()
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-served
	})
	conn := acp.NewClientSideConnection(&editor{}, toAgentW, gate)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	sid := start(t, conn)

	gate.stalled.Store(true)
	done := promptAsync(t, conn, sid, "explain TCP")

	logs.await(t, "editor writes not finished in time")
	gate.unstall()
	assert.Equal(t, acp.StopReasonEndTurn, awaitPrompt(t, done).resp.StopReason, "the prompt answers once the editor reads again")
}
