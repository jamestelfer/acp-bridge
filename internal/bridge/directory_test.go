package bridge_test

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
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
			Kind string `json:"sessionUpdate"`
			Mode string `json:"currentModeId"`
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

func modeUpdatesOf(lines []rawLine, session string) []string {
	var out []string
	for _, l := range lines {
		if l.Method == "session/update" && l.Params.SessionID == session && l.Params.Update.Kind == "current_mode_update" {
			out = append(out, l.Params.Update.Mode)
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
	var once sync.Once
	backend.mu.Lock()
	backend.onModels = func() {
		once.Do(func() {
			r.send(`{"jsonrpc":"2.0","id":4,"method":"session/set_mode","params":{"sessionId":"sess-A","modeId":"plan"}}`)
			<-released
		})
	}
	backend.mu.Unlock()

	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	beforeSetMode := r.responseTo(4)
	assert.Empty(t, modeUpdatesOf(beforeSetMode, "sess-B"), "the new session's ID is not known to the editor yet")
	select { // the change has reached the directory before B's response is let go
	case <-published:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the mode change was never published")
	}
	close(released)

	beforeNew := r.responseTo(3)
	assert.Empty(t, modeUpdatesOf(beforeNew, "sess-B"), "B's response comes before any update for B")
	next := parseRaw(t, r.next())
	assert.Equal(t, "session/update", next.Method)
	assert.Equal(t, "sess-B", next.Params.SessionID)
	assert.Equal(t, "current_mode_update", next.Params.Update.Kind)
	assert.Equal(t, "plan", next.Params.Update.Mode)
	select {
	case line := <-r.lines:
		assert.Failf(t, "a second line followed", "%s", line) // no other change is in flight
	case <-time.After(150 * time.Millisecond):
	}
}

// A session attached after the mode changed learns it from its response, and
// is sent no update for it.
func TestSessionAttachedAfterAModeChangeGetsNoModeUpdate(t *testing.T) {
	for _, attach := range []string{"session/load", "session/resume"} {
		t.Run(attach, func(t *testing.T) {
			backend := newFakeCrush("", nil)
			backend.ids = []string{"sess-A"}
			backend.stored = append(backend.stored, crush.Session{ID: "sess-old", Title: "old"})
			ed := &editor{}
			published := make(chan struct{}, 2)
			conn := connect(t, backend, ed, bridge.WithModePublishing(func(_ uint64, done bool) {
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
			time.Sleep(100 * time.Millisecond) // a late update would arrive by now
			assert.Empty(t, ed.modeUpdates()["sess-old"])
		})
	}
}

// session/set_mode answers while an editor write holds the directory's lock:
// the other sessions are told apart from the request.
func TestSetModeDoesNotWaitForAnEditorWrite(t *testing.T) {
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-A", "sess-B"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	release, arrived := ed.holdUpdates()
	defer release()
	done := make(chan error, 1)
	go func() { done <- setMode(t, conn, first, "plan") }()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "session/set_mode waited")
	}
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the other session was never sent the mode")
	}
	release()
	require.Eventually(t, func() bool { return fmt.Sprint(ed.modeUpdates()[second]) == "[plan]" }, 2*time.Second, 10*time.Millisecond)
}

// Two mode changes whose publications run in the reverse order leave the
// directory, and a session the editor knows, on the later change: the older
// one, arriving late, is dropped rather than shown over it.
func TestAnOlderModeChangePublishedLateDoesNotOverrideALaterOne(t *testing.T) {
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-A", "sess-B"}
	ed := &editor{}
	first := make(chan struct{}) // lets change 1 publish
	published := make(chan uint64, 4)
	conn := connect(t, backend, ed, bridge.WithModePublishing(func(seq uint64, done bool) {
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
	time.Sleep(100 * time.Millisecond) // a late update from the older change would be here by now
	assert.Equal(t, []acp.SessionModeId{"coder"}, ed.modeUpdates()[b], "only the later change is shown, and the older never replaces it")
}

// A response is written before the functions registered with afterReply run:
// a session is not marked known to the editor while its response is still
// being written.
func TestSessionIsNotShownUntilItsResponseHasBeenWritten(t *testing.T) {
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
	time.Sleep(200 * time.Millisecond) // the handler has returned; its response cannot be written yet
	assert.False(t, agent.Load().SessionShown("sess-A"), "shown before the response was written")

	require.True(t, lines.Scan()) // the response is written now
	require.Eventually(t, func() bool { return agent.Load().SessionShown("sess-A") }, 2*time.Second, 5*time.Millisecond)
}
