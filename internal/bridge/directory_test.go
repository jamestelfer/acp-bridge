package bridge_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// rawLine is the part of an ACP line these tests read.
type rawLine struct {
	ID     *int   `json:"id"`
	Method string `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind          string `json:"sessionUpdate"`
			Mode          string `json:"currentModeId"`
			ConfigOptions []struct {
				ID           string `json:"id"`
				CurrentValue any    `json:"currentValue"`
			} `json:"configOptions"`
		} `json:"update"`
	} `json:"params"`
}

func parseRaw(t *testing.T, line string) rawLine {
	t.Helper()
	var l rawLine
	require.NoError(t, json.Unmarshal([]byte(line), &l), line)
	return l
}

// responseTo reads lines until the response to request id, and returns the
// ones before it.
func (r *rawBridge) responseTo(id int) (before []rawLine) {
	r.t.Helper()
	for {
		l := parseRaw(r.t, r.next())
		if l.ID != nil && *l.ID == id && l.Method == "" {
			return before
		}
		before = append(before, l)
	}
}

func updatesFor(lines []rawLine, session string) []rawLine {
	var out []rawLine
	for _, l := range lines {
		if l.Method == "session/update" && l.Params.SessionID == session {
			out = append(out, l)
		}
	}
	return out
}

// A session/set_mode that lands while another session's session/new is
// attaching does not show the new session its update ahead of its response:
// the editor learns the session's ID from the response, and only then is the
// session sent the mode the response did not carry. With no other change in
// flight that is exactly one update; a session may also get a first update equal
// to the mode its response carried when changes overlap, which is idempotent.
func TestModeChangeDuringAnotherSessionsNewSessionFollowsItsResponse(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-A", "sess-B"}
	published := make(chan struct{}, 4)
	r := startRaw(t, backend, bridge.WithModePublishing(func(_ uint64, done bool) {
		if done {
			published <- struct{}{}
		}
	}))
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.responseTo(2)

	released := make(chan struct{})
	var held atomic.Bool // only the first Models call is held; a concurrent one, such as a refresh, goes on
	backend.mu.Lock()
	backend.onModels = func() {
		if held.CompareAndSwap(false, true) {
			r.send(`{"jsonrpc":"2.0","id":4,"method":"session/set_mode","params":{"sessionId":"sess-A","modeId":"plan"}}`)
			<-released
		}
	}
	backend.mu.Unlock()

	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	beforeSetMode := r.responseTo(4)
	assert.Empty(t, updatesFor(beforeSetMode, "sess-B"), "the new session's ID is not known to the editor yet")
	select { // the change has reached the directory before B's response is let go
	case <-published:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the mode change was never published")
	}
	close(released)

	beforeNew := r.responseTo(3)
	assert.Empty(t, updatesFor(beforeNew, "sess-B"), "B's response comes before any update for B")
	var gotB []rawLine
	for len(gotB) < 2 {
		l := parseRaw(t, r.next())
		if l.Params.SessionID == "sess-A" && l.Params.Update.Kind == "config_option_update" {
			continue // sess-A's own config_option_update from session/set_mode
		}
		gotB = append(gotB, l)
	}
	assert.Equal(t, "session/update", gotB[0].Method)
	assert.Equal(t, "sess-B", gotB[0].Params.SessionID)
	assert.Equal(t, "current_mode_update", gotB[0].Params.Update.Kind)
	assert.Equal(t, "plan", gotB[0].Params.Update.Mode)
	assert.Equal(t, "session/update", gotB[1].Method)
	assert.Equal(t, "sess-B", gotB[1].Params.SessionID)
	assert.Equal(t, "config_option_update", gotB[1].Params.Update.Kind)
	select {
	case line := <-r.lines:
		l := parseRaw(t, line)
		if l.Params.SessionID != "sess-A" || l.Params.Update.Kind != "config_option_update" {
			assert.Failf(t, "an unexpected line followed", "%s", line) // no other change is in flight
		}
	case <-time.After(150 * time.Millisecond):
	}
}

// A config_option_update queued for a session before its model changes, and
// written after the change's response, carries the new model: the editor does
// not end on the one the response replaced.
func TestConfigUpdateWrittenAfterAModelChangeCarriesTheNewModel(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-A", "sess-B"}
	published := make(chan struct{}, 4)
	var agent atomic.Pointer[bridge.Agent]
	r := startRaw(t, backend, bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }),
		bridge.WithModePublishing(func(_ uint64, done bool) {
			if done {
				published <- struct{}{}
			}
		}))
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.responseTo(2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.responseTo(3)

	release := agent.Load().HoldWrites("/work/proj")
	t.Cleanup(release)
	r.send(`{"jsonrpc":"2.0","id":4,"method":"session/set_mode","params":{"sessionId":"sess-A","modeId":"plan"}}`)
	r.responseTo(4)
	select { // sess-B's config_option_update is queued, on the default model
	case <-published:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the mode change was never published")
	}
	r.send(`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"sess-B","configId":"model","value":"anthropic/claude-sonnet-4-6"}}`)
	r.responseTo(5)
	release()

	var models []any
	for len(models) == 0 {
		l := parseRaw(t, r.next())
		if l.Params.SessionID != "sess-B" || l.Params.Update.Kind != "config_option_update" {
			continue
		}
		for _, o := range l.Params.Update.ConfigOptions {
			if o.ID == "model" {
				models = append(models, o.CurrentValue)
			}
		}
	}
	assert.Equal(t, []any{"anthropic/claude-sonnet-4-6"}, models)
}

// A session attached after the mode changed learns it from its response, and
// is sent no update for it.
func TestSessionAttachedAfterAModeChangeGetsNoModeUpdate(t *testing.T) {
	t.Parallel()
	for _, attach := range []string{"session/load", "session/resume"} {
		t.Run(attach, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("", nil)
			backend.ids = []string{"sess-A"}
			backend.stored = append(backend.stored, crush.Session{ID: "sess-old", Title: "old"})
			ed := &editor{}
			published := make(chan struct{}, 2)
			var events eventCounter
			conn := connect(t, backend, ed, events.option(), bridge.WithModePublishing(func(_ uint64, done bool) {
				if done {
					published <- struct{}{}
				}
			}))
			first := openSession(t, conn).SessionId
			require.NoError(t, setMode(t, conn, first, "plan"))
			select { // the change is cached before the session attaches: the case this test is about
			case <-published:
			case <-time.After(2 * time.Second):
				require.FailNow(t, "the mode change was never published")
			}

			var modes *acp.SessionModeState
			if attach == "session/load" {
				resp, err := conn.LoadSession(t.Context(), acp.LoadSessionRequest{SessionId: "sess-old", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
				require.NoError(t, err)
				modes = resp.Modes
			} else {
				resp, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "sess-old", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
				require.NoError(t, err)
				modes = resp.Modes
			}

			require.NotNil(t, modes)
			assert.Equal(t, acp.SessionModeId("plan"), modes.CurrentModeId)
			events.syncEditor(t, backend, ed, "sess-A") // every update queued before the marker has arrived
			assert.Empty(t, ed.modeUpdates()["sess-old"])
			assert.Empty(t, ed.configOptionUpdates()["sess-old"])
		})
	}
}

// responseTap reports the first write the bridge makes to the editor after it
// is armed that carries a JSON-RPC result: the response to the one request in
// flight.
type responseTap struct {
	w     io.Writer
	armed atomic.Bool
	seen  chan struct{}
	once  sync.Once
}

func (r *responseTap) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if r.armed.Load() && bytes.Contains(p, []byte(`"result"`)) {
		r.once.Do(func() { close(r.seen) })
	}
	return n, err
}

// session/set_mode answers while an editor holds the updates it is sent: the
// other sessions are told apart from the request. The answer is seen on the
// wire; the editor's client delivers a response after the notifications that
// arrived before it, so a held update that happens to be written first would
// hide the answer from the caller.
func TestSetModeDoesNotWaitForAnEditorWrite(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-A", "sess-B"}
	ed := &editor{}
	ctx, cancel := context.WithCancel(t.Context())
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	tap := &responseTap{w: toEditorW, seen: make(chan struct{})}
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = bridge.Serve(ctx, open, toAgentR, tap, bridge.WithTiming(shortTiming))
	}()
	conn := acp.NewClientSideConnection(ed, toAgentW, toEditorR)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	release := func() {}
	t.Cleanup(func() {
		release()
		cancel()
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-served
	})
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	release, arrived := ed.holdUpdates()
	tap.armed.Store(true)
	done := make(chan error, 1)
	go func() { done <- setMode(t, conn, first, "plan") }()

	select {
	case <-tap.seen:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "session/set_mode waited")
	}
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the other session was never sent the mode")
	}
	release()
	require.NoError(t, <-done)
	require.Eventually(t, func() bool { return fmt.Sprint(ed.modeUpdates()[second]) == "[plan]" }, 2*time.Second, 10*time.Millisecond)
}

// session/set_mode is not held up by the updates queued for a slow editor: it
// answers after the write in flight, not after the backlog. A flush before it
// would wait for the backlog, up to ReplyWait.
func TestSetModeAnswersAheadOfAnEditorBacklog(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	ed := &editor{}
	conn := serveSlowEditor(t, backend, ed, 20*time.Millisecond, bridge.WithTiming(func(tm *bridge.Timing) {
		shortTiming(tm)
		tm.ReplyWait = 3 * time.Second
	}))
	sid := start(t, conn)
	for _, data := range growing(string(sid), 200) { // 4 s of writes for the editor to read
		backend.events <- data
	}
	require.Eventually(t, func() bool { return len(backend.events) == 0 }, 5*time.Second, time.Millisecond)
	require.Less(t, len(textOf(ed)), 100, "the editor is far behind")

	began := time.Now()
	require.NoError(t, setMode(t, conn, sid, "plan"))

	assert.Less(t, time.Since(began), time.Second, "the answer does not wait for the backlog")
}

// Two mode changes whose publications run in the reverse order leave the
// directory, and a session the editor knows, on the later change: the older
// one, arriving late, is dropped rather than shown over it.
func TestAnOlderModeChangePublishedLateDoesNotOverrideALaterOne(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-A", "sess-B"}
	ed := &editor{}
	first := make(chan struct{}) // lets change 1 publish
	published := make(chan uint64, 4)
	var events eventCounter
	conn := connect(t, backend, ed, events.option(), bridge.WithModePublishing(func(seq uint64, done bool) {
		if !done && seq == 1 {
			<-first
		}
		if done {
			published <- seq
		}
	}))
	a := openSession(t, conn).SessionId
	b := newSession(t, conn, "/work/proj")

	require.NoError(t, setMode(t, conn, a, "plan"))  // change 1, held before it publishes
	require.NoError(t, setMode(t, conn, a, "coder")) // change 2, published first
	require.Equal(t, uint64(2), <-published)
	close(first)
	require.Equal(t, uint64(1), <-published)

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[b]) > 0 }, 2*time.Second, 5*time.Millisecond)
	events.syncEditor(t, backend, ed, string(a)) // a late update from the older change would be ahead of the marker
	assert.Equal(t, []acp.SessionModeId{"coder"}, ed.modeUpdates()[b], "only the later change is shown, and the older never replaces it")
	require.Len(t, ed.configOptionUpdates()[b], 1)
	assert.Equal(t, acp.SessionConfigValueId("coder"), modeOption(t, ed.configOptionUpdates()[b][0]).CurrentValue)
}

// A response is written before the functions registered with afterReply run:
// a session is not marked known to the editor while its response is still
// being written.
func TestSessionIsNotShownUntilItsResponseHasBeenWritten(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-A", nil)
	var agent atomic.Pointer[bridge.Agent]
	inR, inW := io.Pipe()
	outR, outW := io.Pipe() // nothing reads outR yet, so the response write blocks
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Serve(ctx, func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }, inR, outW,
			bridge.WithTiming(shortTiming), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
		_ = outR.Close()
		<-done
	})
	lines := bufio.NewScanner(outR)
	send := func(line string) {
		_, err := io.WriteString(inW, line+"\n")
		require.NoError(t, err)
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	require.True(t, lines.Scan())
	send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)

	require.Eventually(t, func() bool { return agent.Load() != nil && backend.currentSessionCount() > 0 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // an absence that nothing orders: the response write is blocked on the pipe, and the handler's return is not observable
	assert.False(t, agent.Load().SessionShown("sess-A"), "shown before the response was written")

	require.True(t, lines.Scan()) // the response is written now
	require.Eventually(t, func() bool { return agent.Load().SessionShown("sess-A") }, 2*time.Second, 5*time.Millisecond)
}
