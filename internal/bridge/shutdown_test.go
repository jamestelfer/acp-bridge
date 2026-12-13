package bridge_test

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// toolSpanHold stops the bridge as it records the start of a tool call's span:
// part-way through the Crush event that brings the call, after its session was
// looked up and before its updates are sent.
type toolSpanHold struct {
	slog.Handler
	reached, release chan struct{}
}

func (h *toolSpanHold) Handle(ctx context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if r.Message == "span.start" && a.Key == "tool_call_id" {
			close(h.reached)
			<-h.release
			return false
		}
		return true
	})
	return h.Handler.Handle(ctx, r)
}

// midEvent is a bridge stopped part-way through the event of a tool call.
type midEvent struct {
	agent      *bridge.Agent
	session    string
	editor     *editor
	input      *gatedReader // what the editor reads
	signal     func()
	disconnect func()
	finish     func() // lets the event go on
	served     chan struct{}
}

// serveMidEvent serves the bridge to an editor, which stops reading before the
// event unless reading is set.
func serveMidEvent(t *testing.T, reading bool) *midEvent {
	t.Helper()
	backend := newFakeCrush("sess-1", nil)
	hold := &toolSpanHold{Handler: (&logCapture{}).logger().Handler(), reached: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(diag.WithLogger(t.Context(), slog.New(hold)))
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	m := &midEvent{
		editor: &editor{}, input: &gatedReader{r: toEditorR, release: make(chan struct{})},
		signal: cancel, disconnect: func() { _ = toAgentW.Close() },
		finish: sync.OnceFunc(func() { close(hold.release) }), served: make(chan struct{}),
	}
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	go func() {
		defer close(m.served)
		_ = bridge.Serve(ctx, open, toAgentR, toEditorW, bridge.WithTiming(shortTiming),
			bridge.WithAgent(func(a *bridge.Agent) { m.agent = a }))
	}()
	t.Cleanup(func() {
		m.finish()
		m.input.unstall()
		cancel()
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-m.served
	})
	conn := acp.NewClientSideConnection(m.editor, toAgentW, m.input)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	m.session = string(start(t, conn))

	if !reading {
		m.input.stalled.Store(true)
		for _, data := range growing(m.session, 4) { // the read already under way takes the first
			backend.events <- data
		}
		require.Eventually(t, func() bool { return m.agent.QueuedWrites("/work/proj") > 0 }, 3*time.Second, time.Millisecond)
	}
	backend.events <- []byte(`{"type":"message","payload":{"type":"updated","payload":{"id":"a-1","session_id":"sess-1","role":"assistant","parts":[` +
		`{"type":"tool_call","data":{"id":"call-1","name":"bash","input":"{\"command\":\"make\"}","finished":true}}]}}}`)
	select {
	case <-hold.reached:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "the event never came")
	}
	return m
}

// The bridge shuts down while it handles an event and the editor has stopped
// reading. No write of the event's updates may hold up the exit.
func TestShutdownMidEventDoesNotWaitForAnEditorThatStoppedReading(t *testing.T) {
	t.Parallel()
	m := serveMidEvent(t, false)

	m.signal()
	assert.Never(t, func() bool { return !m.agent.Tracked(m.session) }, 500*time.Millisecond, 5*time.Millisecond,
		"the session is not dropped from under the event")
	m.finish()

	select {
	case <-m.served:
	case <-time.After(5 * time.Second):
		assert.Fail(t, "the bridge never exits")
	}
}

// An editor that closes the bridge's stdin still reads, so it gets the whole of
// the event under way, though its connection counts as closed and its session
// is being dropped.
func TestShutdownMidEventWritesTheWholeEvent(t *testing.T) {
	t.Parallel()
	m := serveMidEvent(t, true)
	release := m.agent.HoldWrites("/work/proj")

	m.disconnect()
	time.Sleep(50 * time.Millisecond) // the shutdown comes to the drop
	m.finish()
	time.AfterFunc(50*time.Millisecond, release)
	<-m.served

	assert.Zero(t, m.agent.QueuedWrites("/work/proj"), "nothing is left to write when the bridge exits")
	assert.Eventually(t, func() bool {
		return slices.ContainsFunc(m.editor.snapshot(), func(u acp.SessionUpdate) bool { return u.ToolCallUpdate != nil })
	}, 3*time.Second, time.Millisecond, "the tool call's input, the last update of the event, reached the editor")
}
