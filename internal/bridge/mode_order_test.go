package bridge_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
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

// heldAgent holds Crush's answer to one SetMainAgent call that Crush has
// already applied, as a slow response does.
type heldAgent struct {
	applied chan struct{} // closed once Crush has applied the held call
	release chan struct{} // closed by the test to let it answer
	err     error         // what it answers; set before release closes
}

// holdNextAgent holds the answer to the next SetMainAgent call. Later calls
// answer at once.
func (f *fakeCrush) holdNextAgent() *heldAgent {
	h := &heldAgent{applied: make(chan struct{}), release: make(chan struct{})}
	var held atomic.Bool
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onAgentSet = func(ctx context.Context, _ string) error {
		if !held.CompareAndSwap(false, true) {
			return nil
		}
		close(h.applied)
		select {
		case <-h.release:
			return h.err
		case <-ctx.Done(): // the HTTP client gives up; Crush has applied the change all the same
			return ctx.Err()
		}
	}
	return h
}

func (h *heldAgent) awaitApplied(t *testing.T) {
	t.Helper()
	select {
	case <-h.applied:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the mode change never reached Crush")
	}
}

// startRawSessions starts a raw bridge with sessions sess-1 to sess-n open in
// cwds, in order, whose responses have been read. The next request ID is 100.
func startRawSessions(t *testing.T, backend *fakeCrush, cwds []string, opts ...bridge.Option) *rawBridge {
	t.Helper()
	backend.ids = nil
	for i := range cwds {
		backend.ids = append(backend.ids, fmt.Sprintf("sess-%d", i+1))
	}
	r := startRaw(t, backend, opts...)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	for i, cwd := range cwds {
		r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/new","params":{"cwd":%q,"mcpServers":[]}}`, i+2, cwd))
		r.responseTo(i + 2)
	}
	return r
}

func (r *rawBridge) sendSetMode(id int, session, mode string) {
	r.t.Helper()
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/set_mode","params":{"sessionId":%q,"modeId":%q}}`, id, session, mode))
}

func (r *rawBridge) sendSetModeOption(id int, session, mode string) {
	r.t.Helper()
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"mode","value":%q}}`, id, session, mode))
}

// stillOnly checks that Crush is sent no mode change beyond want while one is
// held.
func stillOnly(t *testing.T, backend *fakeCrush, want ...string) {
	t.Helper()
	assert.Never(t, func() bool { return len(backend.agentsSet()) > len(want) }, 50*time.Millisecond, 5*time.Millisecond,
		"a second mode change reached Crush before the first was answered")
}

// Two sessions of one directory change its mode at once, and Crush answers the
// first change late. The bridge records, and shows every session, the mode
// Crush applied last, not the one it answered last.
func TestConcurrentModeChangesRecordTheModeCrushAppliedLast(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-1", "sess-2", "sess-3", "sess-4"}
	held := backend.holdNextAgent()
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")
	watcher := newSession(t, conn, "/work/proj")

	results := make(chan error, 2)
	go func() { results <- setMode(t, conn, first, "plan") }()
	held.awaitApplied(t)
	go func() { results <- setMode(t, conn, second, "coder") }()
	stillOnly(t, backend, "plan")
	close(held.release)
	require.NoError(t, <-results)
	require.NoError(t, <-results)

	require.Equal(t, []string{"plan", "coder"}, backend.agentsSet())
	next, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	assert.Equal(t, acp.SessionModeId("coder"), next.Modes.CurrentModeId, "the recorded mode is Crush's")
	for _, sid := range []acp.SessionId{first, watcher} {
		assert.Eventually(t, func() bool {
			got := ed.modeUpdates()[sid]
			return len(got) > 0 && got[len(got)-1] == "coder"
		}, 2*time.Second, 5*time.Millisecond, "%s ends on the mode Crush applied last", sid)
	}
}

// Mode changes reach Crush in the order the editor sent them, whichever method
// carries them: the library runs each request on a goroutine of its own, so
// the handlers' order says nothing.
func TestModeChangesReachCrushInTheOrderTheyArrive(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	held := backend.holdNextAgent()
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"})

	const changes = 40
	want := make([]string, 0, changes)
	for i := range changes {
		mode := []string{"plan", "coder"}[i%2] // any swap puts two alike side by side
		want = append(want, mode)
		session := fmt.Sprintf("sess-%d", i%3%2+1)
		if i%4 < 2 {
			r.sendSetMode(100+i, session, mode)
		} else {
			r.sendSetModeOption(100+i, session, mode)
		}
	}
	held.awaitApplied(t)
	close(held.release)

	require.Eventually(t, func() bool { return len(backend.agentsSet()) == changes }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, want, backend.agentsSet())
}

func TestModeChangesInDifferentDirectoriesDoNotWaitOnEachOther(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	held := backend.holdNextAgent()
	r := startRawSessions(t, backend, []string{"/work/one", "/work/two"})

	r.sendSetMode(100, "sess-1", "plan")
	held.awaitApplied(t)
	r.sendSetMode(101, "sess-2", "plan")
	r.responseTo(101) // answered while the other directory's change is held

	close(held.release)
	r.responseTo(100)
}

// A change Crush refuses, or one whose request is invalid, lets the next one
// through and records nothing.
func TestAFailedModeChangeLetsTheNextOneThrough(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	held := backend.holdNextAgent()
	held.err = fmt.Errorf("set main agent: %w", crush.ErrBusy)
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"})

	r.sendSetMode(100, "sess-1", "plan")
	held.awaitApplied(t)
	r.send(`{"jsonrpc":"2.0","id":101,"method":"session/set_mode","params":{"sessionId":"sess-1"}}`)
	r.sendSetMode(102, "sess-1", "task")
	r.send(`{"jsonrpc":"2.0","id":103,"method":"session/set_config_option","params":{"sessionId":"sess-1","configId":"mode","type":"boolean","value":true}}`)
	r.sendSetMode(104, "sess-2", "coder")
	close(held.release)

	r.responseTo(104)
	assert.Equal(t, []string{"plan", "coder"}, backend.agentsSet())
}

// A mode change the editor cancels while it waits its turn never reaches
// Crush, and the one behind it goes ahead.
func TestAModeChangeCancelledWhileItWaitsNeverReachesCrush(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	held := backend.holdNextAgent()
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"})

	r.sendSetMode(100, "sess-1", "plan")
	held.awaitApplied(t)
	r.sendSetMode(101, "sess-2", "coder")
	r.sendSetMode(102, "sess-1", "plan")
	r.send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":101}}`)
	r.responseTo(101) // answered without waiting for the change ahead of it
	close(held.release)

	r.responseTo(102)
	assert.Equal(t, []string{"plan", "plan"}, backend.agentsSet())
}

// A request the library answers before its handler runs, because it was
// cancelled while an earlier session/cancel was still being handled, gives its
// turn up as it is answered.
func TestAModeChangeCancelledBeforeItsHandlerLetsTheNextOneThrough(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.cancelLatency = 100 * time.Millisecond
	r := startRawSessions(t, backend, []string{"/work/proj"}, bridge.WithTiming(func(tm *bridge.Timing) {
		tm.ModeTurnWait = time.Minute // the turn must not merely lapse
	}))

	r.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)
	r.sendSetMode(100, "sess-1", "plan")
	r.send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":100}}`)
	r.sendSetMode(101, "sess-1", "coder")

	r.responseTo(101)
	assert.Equal(t, []string{"coder"}, backend.agentsSet())
}

// A line the library drops without an answer, here for its numeric version,
// does not stop the directory's later mode changes.
func TestAModeChangeTheLibraryDropsDoesNotHoldUpTheDirectory(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	r := startRawSessions(t, backend, []string{"/work/proj"}, bridge.WithTiming(func(tm *bridge.Timing) {
		tm.ModeTurnWait = 20 * time.Millisecond
	}))

	r.send(`{"jsonrpc":2.0,"id":100,"method":"session/set_mode","params":{"sessionId":"sess-1","modeId":"plan"}}`)
	r.sendSetMode(101, "sess-1", "coder")

	r.responseTo(101)
	assert.Equal(t, []string{"coder"}, backend.agentsSet())
}

// Crush applies a mode change it has received whether or not the caller waits
// for the answer, so a request cancelled by then is seen through: the bridge
// records the change, and answers with it.
func TestAModeChangeCancelledAtCrushIsStillRecorded(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	held := backend.holdNextAgent()
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"})

	r.sendSetModeOption(100, "sess-1", "plan")
	held.awaitApplied(t)
	r.send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":100}}`)
	r.sendSetMode(101, "nowhere", "plan") // its answer follows the cancel
	r.responseTo(101)
	close(held.release)

	for {
		line := r.next()
		l := parseRaw(t, line)
		if l.ID == nil || *l.ID != 100 {
			continue
		}
		assert.Contains(t, line, `"currentValue":"plan"`, "the change was made, so the response carries it")
		assert.Contains(t, line, `"id":"model"`, "the session keeps its other options")
		break
	}
	r.send(`{"jsonrpc":"2.0","id":102,"method":"session/resume","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
	for {
		line := r.next()
		if l := parseRaw(t, line); l.ID != nil && *l.ID == 102 {
			assert.Contains(t, line, `"currentModeId":"plan"`)
			break
		}
	}
}

// A reconnect restores the recorded mode after a change in flight has been
// recorded, so it never puts back the mode that change replaced.
func TestReconnectRestoresTheModeAChangeInFlightSets(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId
	require.NoError(t, setMode(t, conn, sid, "coder"))

	held := backend.holdNextAgent()
	result := make(chan error, 1)
	go func() { result <- setMode(t, conn, sid, "plan") }()
	held.awaitApplied(t)
	backend.restart()
	require.Eventually(t, func() bool { return !backend.stale.Load() }, 5*time.Second, time.Millisecond,
		"the bridge opens the workspace again")
	stillOnly(t, backend, "coder", "plan")
	close(held.release)
	require.NoError(t, <-result)

	require.Eventually(t, func() bool { return len(backend.agentsSet()) == 3 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"coder", "plan", "plan"}, backend.agentsSet())
}

// Two sessions change the mode almost together, and the older change is
// published once the newer one has been answered. Both forms of the mode end on
// the newer one in every session, the one that set it included: no later update
// would correct that one.
func TestAnOlderModePublishedAfterASessionsOwnChangeDoesNotReplaceIt(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*testing.T, *acp.ClientSideConnection, acp.SessionId, string) error{
		"session/set_mode": setMode,
		"session/set_config_option": func(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, mode string) error {
			t.Helper()
			_, err := setModeConfig(t, conn, sid, mode)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := withModels(newFakeCrush("", nil))
			backend.ids = []string{"sess-1", "sess-2", "sess-3"}
			ed := &editor{}
			publish := map[uint64]chan struct{}{1: make(chan struct{}), 2: make(chan struct{})}
			published := make(chan uint64, 2)
			var events eventCounter
			var agent atomic.Pointer[bridge.Agent]
			conn := connect(t, backend, ed, events.option(), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }), bridge.WithModePublishing(func(seq uint64, done bool) {
				if done {
					published <- seq
					return
				}
				<-publish[seq]
			}))
			older := openSession(t, conn).SessionId
			newer := newSession(t, conn, "/work/proj")
			watcher := newSession(t, conn, "/work/proj")
			for _, sid := range []acp.SessionId{older, newer, watcher} { // one shown later is sent the mode after the updates checked below
				require.Eventually(t, func() bool { return agent.Load().SessionShown(string(sid)) }, 5*time.Second, time.Millisecond)
			}

			require.NoError(t, setMode(t, conn, older, "plan"))
			require.NoError(t, change(t, conn, newer, "coder"))
			for _, seq := range []uint64{1, 2} {
				close(publish[seq])
				require.Equal(t, seq, receive(t, published, "the change was never published"))
			}
			events.syncEditor(t, backend, ed, string(older))

			// What each session shows before the updates: the first change's own
			// session shows plan, and the others coder.
			for sid, mode := range map[acp.SessionId]acp.SessionModeId{older: "plan", newer: "coder", watcher: "coder"} {
				config := acp.SessionConfigValueId(mode)
				for _, m := range ed.modeUpdates()[sid] {
					mode = m
				}
				for _, opts := range ed.configOptionUpdates()[sid] {
					config = modeOption(t, opts).CurrentValue
				}
				assert.Equal(t, acp.SessionModeId("coder"), mode, "%s: modes", sid)
				assert.Equal(t, acp.SessionConfigValueId("coder"), config, "%s: the mode option", sid)
			}
		})
	}
}

// A session/set_mode response written after that of the session's own later
// change is followed by the later mode: an editor that shows a mode once it is
// accepted would stay on the older one.
func TestASetModeAnsweredAfterALaterOneIsFollowedByTheLaterMode(t *testing.T) {
	t.Parallel()
	var answer answerHold
	r := startRawSessions(t, withModels(newFakeCrush("", nil)), []string{"/work/proj"}, answer.option())
	entered, letGo := answer.hold(t)
	r.sendSetMode(100, "sess-1", "coder")
	receive(t, entered, "the response was never built")
	r.sendSetMode(101, "sess-1", "plan")
	r.responseTo(101)
	letGo()
	r.lineTo(100)
	r.awaitMode("sess-1", "plan")
}

// An editor may show a mode as it asks for it, and an update sent before the
// change was made may reach it after that. A session that was last sent another
// mode is sent the one it set.
func TestASessionSentAnotherModeIsSentTheOneItSets(t *testing.T) {
	t.Parallel()
	r := startRawSessions(t, withModels(newFakeCrush("", nil)), []string{"/work/proj", "/work/proj"})
	r.sendSetMode(100, "sess-2", "plan")
	r.awaitMode("sess-1", "plan")
	r.sendSetMode(101, "sess-1", "coder")
	r.lineTo(101)
	r.awaitMode("sess-1", "coder")
}

// A session/resume or session/load response names a mode as an update does, and
// may reach the editor after it asked for another. The session is sent the one it
// set.
func TestAModeSetWhileASessionIsReopenedIsSentAfterItsResponse(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	r := startRawSessions(t, backend, []string{"/work/proj"})
	var reading atomic.Bool // the mode is read before the change is sent, and the response written after
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	backend.mu.Lock()
	backend.onModels = func() {
		if reading.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	backend.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":100,"method":"session/resume","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
	receive(t, entered, "the resume never read the models")
	held := backend.holdNextAgent()
	r.sendSetMode(101, "sess-1", "plan")
	held.awaitApplied(t)
	letGo()
	require.Contains(t, r.lineTo(100), `"currentModeId":"coder"`)
	close(held.release)
	r.lineTo(101)
	r.awaitMode("sess-1", "plan")
}

// awaitMode reads lines until a current_mode_update sends session mode. It
// fails the test when none arrives.
func (r *rawBridge) awaitMode(session, mode string) {
	r.t.Helper()
	for {
		line := r.next()
		if strings.Contains(line, `"current_mode_update"`) && strings.Contains(line, strconv.Quote(session)) &&
			strings.Contains(line, `"currentModeId":`+strconv.Quote(mode)) {
			return
		}
	}
}
