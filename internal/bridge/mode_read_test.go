package bridge_test

import (
	"context"
	"errors"
	"fmt"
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

// setElsewhere changes the main agent as another Crush client would, without
// the bridge.
func (f *fakeCrush) setElsewhere(agent string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mainAgent = agent
}

// answerReads has answer reply to each MainAgent call from here on.
func (f *fakeCrush) answerReads(answer func(context.Context) (string, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onAgentRead = answer
}

func (f *fakeCrush) agentReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agentReads
}

// awaitRead waits until Crush has been asked for its main agent more than n
// times.
func (f *fakeCrush) awaitRead(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return f.agentReadCount() > n }, 2*time.Second, time.Millisecond,
		"the bridge never read the mode")
}

// opening is a workspace as one open returned it. Like the real client's, its ID
// stays as it was then, so a retried reconnect compares the right IDs.
type opening struct {
	*fakeCrush
	id string
}

func (o opening) ID() string { return o.id }

// modeServer is a bridge on one directory. A prompt in sess-1, its first session,
// ends at once.
func modeServer(t *testing.T, opts ...bridge.Option) (*fakeCrush, *editor, *acp.ClientSideConnection) {
	t.Helper()
	backend := withModels(newFakeCrush("", trace{
		assistantText("sess-1", "msg-1", "hello", "end_turn"), runCompleteEvent("sess-1", "msg-1", ""),
	}))
	backend.ids = []string{"sess-1", "sess-2", "sess-3"}
	ed := &editor{}
	conn := connectWith(t, func(context.Context, string) (bridge.Backend, error) {
		return opening{backend, backend.open().ID()}, nil
	}, ed, opts...)
	initialize(t, conn)
	return backend, ed, conn
}

func newModes(t *testing.T, conn *acp.ClientSideConnection) acp.NewSessionResponse {
	t.Helper()
	resp, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	require.NotNil(t, resp.Modes)
	return resp
}

// A bridge that joins a server another client has switched to plan reports plan
// from the first session on, whichever method opens it.
func TestOpeningASessionReportsTheModeAnotherClientSet(t *testing.T) {
	t.Parallel()
	for name, open := range map[string]func(*testing.T, *acp.ClientSideConnection) (*acp.SessionModeState, []acp.SessionConfigOption){
		"session/new": func(t *testing.T, conn *acp.ClientSideConnection) (*acp.SessionModeState, []acp.SessionConfigOption) {
			resp := newModes(t, conn)
			return resp.Modes, resp.ConfigOptions
		},
		"session/load": func(t *testing.T, conn *acp.ClientSideConnection) (*acp.SessionModeState, []acp.SessionConfigOption) {
			resp, err := conn.LoadSession(t.Context(), acp.LoadSessionRequest{SessionId: "sess-9", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
			require.NoError(t, err)
			return resp.Modes, resp.ConfigOptions
		},
		"session/resume": func(t *testing.T, conn *acp.ClientSideConnection) (*acp.SessionModeState, []acp.SessionConfigOption) {
			resp, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "sess-9", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
			require.NoError(t, err)
			return resp.Modes, resp.ConfigOptions
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			published := make(chan struct{}, 1)
			backend, ed, conn := modeServer(t, bridge.WithModePublishing(func(_ uint64, done bool) {
				if done {
					published <- struct{}{}
				}
			}))
			backend.stored = append(backend.stored, crush.Session{ID: "sess-9", MessageCount: 1})
			backend.setElsewhere("plan")

			modes, options := open(t, conn)

			assert.Equal(t, acp.SessionModeId("plan"), modes.CurrentModeId)
			assert.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, options).CurrentValue)
			assert.Empty(t, backend.agentsSet(), "reading the mode changes nothing in Crush")
			receive(t, published, "the mode was never published")
			assert.Never(t, func() bool { return len(ed.modeUpdates()) > 0 || len(ed.configOptionUpdates()) > 0 },
				50*time.Millisecond, 5*time.Millisecond, "the response carried the mode, so no update repeats it")
		})
	}
}

// Opening a session finds that another client changed the mode, so the
// directory's other sessions are told.
func TestOpeningASessionTellsTheOthersOfAModeChangedElsewhere(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	first := newModes(t, conn)
	require.Equal(t, acp.SessionModeId("coder"), first.Modes.CurrentModeId)
	backend.setElsewhere("plan")

	second := newModes(t, conn)

	assert.Equal(t, acp.SessionModeId("plan"), second.Modes.CurrentModeId)
	require.Eventually(t, func() bool {
		return len(ed.modeUpdates()[first.SessionId]) == 1 && len(ed.configOptionUpdates()[first.SessionId]) == 1
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[first.SessionId])
	assert.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, ed.configOptionUpdates()[first.SessionId][0]).CurrentValue)
	assert.Empty(t, ed.modeUpdates()[second.SessionId])
}

// Loading a session the editor already has open carries the mode in the response
// and sends that session no update.
func TestLoadingAnOpenSessionCarriesAModeChangedElsewhere(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	first, second := newModes(t, conn).SessionId, newModes(t, conn).SessionId
	backend.setElsewhere("plan")

	resp, err := conn.LoadSession(t.Context(), acp.LoadSessionRequest{SessionId: first, Cwd: "/work/proj", McpServers: []acp.McpServer{}})

	require.NoError(t, err)
	assert.Equal(t, acp.SessionModeId("plan"), resp.Modes.CurrentModeId)
	require.Eventually(t, func() bool { return len(ed.modeUpdates()[second]) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Never(t, func() bool { return len(ed.modeUpdates()[first]) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
}

// A prompt finds that another client changed the mode. Every session of the
// directory is told once, the prompted one included, and a prompt that finds
// nothing new tells nobody.
func TestAPromptShowsAModeChangedElsewhereOnce(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	first, second := newModes(t, conn).SessionId, newModes(t, conn).SessionId
	backend.setElsewhere("plan")

	for range 3 {
		reads := backend.agentReadCount()
		prompt(t, conn, first, "hello")
		backend.awaitRead(t, reads)
	}

	for _, sid := range []acp.SessionId{first, second} {
		require.Eventually(t, func() bool {
			return len(ed.modeUpdates()[sid]) > 0 && len(ed.configOptionUpdates()[sid]) > 0
		}, 2*time.Second, 5*time.Millisecond, "%s is told", sid)
	}
	assert.Never(t, func() bool {
		return len(ed.modeUpdates()[first]) > 1 || len(ed.modeUpdates()[second]) > 1 ||
			len(ed.configOptionUpdates()[first]) > 1 || len(ed.configOptionUpdates()[second]) > 1
	}, 50*time.Millisecond, 5*time.Millisecond, "each session is told once")
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[first])
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[second])
	assert.Empty(t, backend.agentsSet())
}

// The mode is read once Crush has the prompt: from then until the turn ends it
// refuses a change, so what is read is the mode the turn runs in.
func TestAPromptReadsTheModeAfterCrushAcceptsIt(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	sid := newModes(t, conn).SessionId
	reads := backend.agentReadCount()
	backend.beforePrompt = func() {
		assert.Equal(t, reads, backend.agentReadCount(), "no read before Crush has the prompt")
		backend.setElsewhere("plan") // the last moment another client can change it
	}

	prompt(t, conn, sid, "hello")

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[sid])
}

// A Crush that does not answer the read neither fails nor holds up a prompt.
func TestAStalledModeReadDoesNotHoldUpAPrompt(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t, bridge.WithTiming(func(tm *bridge.Timing) { tm.ModeReadWait = time.Minute }))
	sid := newModes(t, conn).SessionId
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	reads := backend.agentReadCount()
	backend.answerReads(func(ctx context.Context) (string, error) {
		select {
		case <-stall:
		case <-ctx.Done():
		}
		return "", errors.New("main agent: stalled")
	})

	resp := prompt(t, conn, sid, "hello")

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	backend.awaitRead(t, reads)
	assert.Empty(t, ed.modeUpdates()[sid])
}

// When Crush cannot name a mode the bridge knows, a session reports the mode
// last recorded and nothing is sent.
func TestAModeThatCannotBeReadFallsBackToTheRecordedOne(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(context.Context) (string, error){
		"the agent is not ready": func(context.Context) (string, error) { return "", nil },
		"an unknown agent":       func(context.Context) (string, error) { return "task", nil },
		"an error":               func(context.Context) (string, error) { return "", errors.New("main agent: 500") },
		"no answer in time": func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend, ed, conn := modeServer(t, bridge.WithTiming(func(tm *bridge.Timing) { tm.ModeReadWait = 20 * time.Millisecond }))
			backend.answerReads(answer)
			first := newModes(t, conn)
			assert.Equal(t, acp.SessionModeId("coder"), first.Modes.CurrentModeId)
			require.NoError(t, setMode(t, conn, first.SessionId, "plan"))

			second := newModes(t, conn)

			assert.Equal(t, acp.SessionModeId("plan"), second.Modes.CurrentModeId)
			assert.Empty(t, ed.modeUpdates()[first.SessionId])
		})
	}
}

// session/new gives up waiting behind a slow mode change, reports the recorded
// mode, and is told the new one when the change is made.
func TestASlowModeChangeDoesNotHoldUpANewSession(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t, bridge.WithTiming(func(tm *bridge.Timing) { tm.ModeReadWait = 20 * time.Millisecond }))
	first := newModes(t, conn).SessionId
	held := backend.holdNextAgent()
	result := make(chan error, 1)
	go func() { result <- setMode(t, conn, first, "plan") }()
	held.awaitApplied(t)
	reads := backend.agentReadCount()

	second := newModes(t, conn)

	assert.Equal(t, acp.SessionModeId("coder"), second.Modes.CurrentModeId)
	assert.Equal(t, reads, backend.agentReadCount(), "the read waits its turn behind the change")
	close(held.release)
	require.NoError(t, receive(t, result, "session/set_mode never answered"))
	assert.Eventually(t, func() bool {
		got := ed.modeUpdates()[second.SessionId]
		return len(got) == 1 && got[0] == "plan"
	}, 2*time.Second, 5*time.Millisecond)
}

// A mode change sent while a read is under way waits for it, so a stale answer
// never replaces the change.
func TestAModeReadDoesNotReplaceALaterChange(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	first := newModes(t, conn).SessionId
	reading, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	backend.answerReads(func(context.Context) (string, error) {
		backend.answerReads(nil)
		close(reading)
		<-release
		return "coder", nil // what Crush had before the change below
	})
	opened := make(chan error, 1)
	go func() {
		_, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
		opened <- err
	}()
	receive(t, reading, "session/new never read the mode")
	result := make(chan error, 1)
	go func() { result <- setMode(t, conn, first, "plan") }()
	stillOnly(t, backend)
	letGo()
	require.NoError(t, receive(t, opened, "session/new never answered"))
	require.NoError(t, receive(t, result, "session/set_mode never answered"))

	assert.Equal(t, acp.SessionModeId("plan"), newModes(t, conn).Modes.CurrentModeId)
	assert.Eventually(t, func() bool {
		got := ed.modeUpdates()[acp.SessionId("sess-2")]
		return len(got) == 1 && got[0] == "plan"
	}, 2*time.Second, 5*time.Millisecond)
}

// After a server restart the bridge restores a plan it only read, which the
// editor was shown.
func TestReconnectRestoresAPlanReadFromCrush(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	sid := newModes(t, conn).SessionId
	require.NoError(t, setMode(t, conn, sid, "coder"))
	backend.setElsewhere("plan")
	require.Equal(t, acp.SessionModeId("plan"), newModes(t, conn).Modes.CurrentModeId)

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == 1 }, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[sid])

	backend.restart() // a restarted server starts on coder

	require.Eventually(t, func() bool { return len(backend.agentsSet()) == 2 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"coder", "plan"}, backend.agentsSet())
	require.Equal(t, acp.SessionModeId("plan"), newModes(t, conn).Modes.CurrentModeId)
	assert.Never(t, func() bool { return len(ed.modeUpdates()[sid]) > 1 }, 50*time.Millisecond, 5*time.Millisecond,
		"the restart shows the editor nothing")
}

// A fresh server refuses the plan the bridge only read while another client's
// turn runs, or when it has no provider. The reconnect goes on in Crush's mode.
func TestReconnectIsNotHeldUpByAPlanItOnlyRead(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refusal error
		agent   string // what Crush names when asked
		updates []acp.SessionModeId
	}{
		"another client's turn runs": {crush.ErrBusy, "coder", []acp.SessionModeId{"coder"}},
		"no agent is ready":          {errors.New("agent coordinator not initialized"), "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend, ed, conn := modeServer(t)
			backend.setElsewhere("plan")
			sid := newModes(t, conn).SessionId
			backend.answerReads(func(context.Context) (string, error) { return tc.agent, nil })
			backend.mu.Lock()
			backend.agentErr = fmt.Errorf("set main agent: %w", tc.refusal)
			backend.mu.Unlock()
			subscribes := backend.subscribes.Load()

			backend.restart()

			require.Eventually(t, func() bool { return backend.subscribes.Load() > subscribes }, 5*time.Second, 5*time.Millisecond)
			assert.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == len(tc.updates) }, 2*time.Second, 5*time.Millisecond)
			assert.Equal(t, tc.updates, ed.modeUpdates()[sid])
			assert.Equal(t, acp.StopReasonEndTurn, prompt(t, conn, sid, "hello").StopReason)
		})
	}
}

// The client that set a mode may reconnect first and restore it. A bridge that
// only ever read the mode shows what the fresh server has, and does not undo it.
func TestReconnectDoesNotForceACoderItOnlyRead(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	ed := &editor{}
	restarted := false
	conn := connectWith(t, func(context.Context, string) (bridge.Backend, error) {
		backend.open()
		if restarted {
			backend.setElsewhere("plan") // another client was here first
		}
		restarted = true
		return backend, nil
	}, ed)
	initialize(t, conn)
	sid := newModes(t, conn).SessionId

	backend.restart()

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[sid])
	assert.Empty(t, backend.agentsSet())
}

// A mode the bridge set is its own to restore, even after a read confirmed it.
func TestReconnectRestoresItsOwnCoder(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	restarted := false
	conn := connectWith(t, func(context.Context, string) (bridge.Backend, error) {
		backend.open()
		if restarted {
			backend.setElsewhere("plan") // the server's default_mode
		}
		restarted = true
		return backend, nil
	}, &editor{})
	initialize(t, conn)
	require.NoError(t, setMode(t, conn, newModes(t, conn).SessionId, "coder"))
	newModes(t, conn)

	backend.restart()

	require.Eventually(t, func() bool { return len(backend.agentsSet()) == 2 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"coder", "coder"}, backend.agentsSet())
}

// A fresh server already in the recorded mode is not sent it: the change could
// only be refused, when another client's turn runs there.
func TestReconnectSendsNoModeTheServerAlreadyHas(t *testing.T) {
	t.Parallel()
	backend, _, conn := modeServer(t)
	require.NoError(t, setMode(t, conn, newModes(t, conn).SessionId, "coder"))
	subscribes := backend.subscribes.Load()

	backend.restart() // a restarted server starts on coder

	require.Eventually(t, func() bool { return backend.subscribes.Load() > subscribes }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"coder"}, backend.agentsSet(), "only the editor's own change")
}

// A reconnect to a server that kept the workspace finds the mode there as it
// is, so a change another client made meanwhile is shown, not undone.
func TestReconnectKeepsAModeChangedElsewhereWhenTheServerKeptTheWorkspace(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	sid := newModes(t, conn).SessionId
	require.NoError(t, setMode(t, conn, sid, "coder"))
	backend.setElsewhere("plan")

	backend.kill() // nothing answers for a while, but no state is lost

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[sid])
	assert.Equal(t, []string{"coder"}, backend.agentsSet(), "the bridge sets nothing again")
}

// A read that failed when the session opened leaves no record. A reconnect to the
// workspace Crush kept reads the mode all the same.
func TestReconnectReadsAModeNeverReadBefore(t *testing.T) {
	t.Parallel()
	backend, ed, conn := modeServer(t)
	backend.answerReads(func(context.Context) (string, error) { return "", errors.New("main agent: 500") })
	sid := newModes(t, conn).SessionId
	backend.setElsewhere("plan")
	backend.answerReads(nil)

	backend.kill()

	require.Eventually(t, func() bool { return len(ed.modeUpdates()[sid]) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[sid])
	assert.Empty(t, backend.agentsSet())
}

// When a later mode reaches a session before a session/set_config_option
// response that carries the older one, the session's options are sent again.
func TestAModePublishedBeforeAConfigResponseIsSentAgainAfterIt(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"}, bridge.WithConfigAnswering(func() {
		close(entered)
		<-release
	}))
	r.sendSetModeOption(100, "sess-1", "coder")
	receive(t, entered, "the response was never built")
	r.sendSetMode(101, "sess-2", "plan")

	isPlan := func(line string) bool {
		return strings.Contains(line, `"config_option_update"`) && strings.Contains(line, `"sess-1"`) && strings.Contains(line, `"currentValue":"plan"`)
	}
	for !isPlan(r.next()) { // the update overtakes the response
	}
	letGo()
	for {
		line := r.next()
		if l := parseRaw(t, line); l.ID != nil && *l.ID == 100 {
			require.Contains(t, line, `"currentValue":"coder"`)
			break
		}
	}
	for !isPlan(r.next()) { // next fails the test when nothing more arrives
	}
}

// When a later mode reaches an open session while it is being loaded, the load's
// response still carries the older one, so the later mode is sent again after it.
func TestAModePublishedDuringALoadIsSentAgainAfterTheResponse(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"})
	// The first Models call from here is the load's, after it has read the mode.
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	var held atomic.Bool
	backend.mu.Lock()
	backend.onModels = func() {
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	backend.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":100,"method":"session/load","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
	receive(t, entered, "the load never read the models")
	r.sendSetMode(101, "sess-2", "plan")

	isPlan := func(line string) bool {
		return strings.Contains(line, `"current_mode_update"`) && strings.Contains(line, `"sess-1"`) && strings.Contains(line, `"plan"`)
	}
	for !isPlan(r.next()) { // the update overtakes the response
	}
	letGo()
	for {
		line := r.next()
		if l := parseRaw(t, line); l.ID != nil && *l.ID == 100 {
			require.Contains(t, line, `"currentModeId":"coder"`)
			break
		}
	}
	for !isPlan(r.next()) { // next fails the test when nothing more arrives
	}
}

// A session that changes its own mode while it is being loaded is sent the mode
// too when the change is published only after the load's response.
func TestAModeSetDuringALoadIsSentToItsOwnSessionAfterTheResponse(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	publish, advertised := make(chan struct{}), make(chan string, 4)
	letPublish := sync.OnceFunc(func() { close(publish) })
	t.Cleanup(letPublish)
	r := startRawSessions(t, backend, []string{"/work/proj"},
		bridge.WithCommandsAdvertised(func(id string) { advertised <- id }),
		bridge.WithModePublishing(func(_ uint64, done bool) {
			if !done {
				<-publish
			}
		}))
	receive(t, advertised, "session/new was never followed up")
	entered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	var held atomic.Bool
	backend.mu.Lock()
	backend.onModels = func() {
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	backend.mu.Unlock()
	r.send(`{"jsonrpc":"2.0","id":100,"method":"session/load","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
	receive(t, entered, "the load never read the models")
	r.sendSetMode(101, "sess-1", "plan")
	r.responseTo(101)
	letGo()
	for line := r.next(); ; line = r.next() {
		if l := parseRaw(t, line); l.ID != nil && *l.ID == 100 {
			require.Contains(t, line, `"currentModeId":"coder"`)
			break
		}
	}
	// The load's follow-up runs with the change still unpublished.
	receive(t, advertised, "the load was never followed up")
	letPublish()

	for line := r.next(); !strings.Contains(line, `"current_mode_update"`); line = r.next() {
	}
}

// The directory's cached mode can be older than the one a new session's response
// carries, while the newer one waits to be published. The older one must not
// follow the response.
func TestANewSessionIsNotSentAModeOlderThanItsResponse(t *testing.T) {
	t.Parallel()
	advertised := make(chan string, 4)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	backend, ed, conn := modeServer(t,
		bridge.WithCommandsAdvertised(func(id string) { advertised <- id }),
		bridge.WithModePublishing(func(seq uint64, done bool) {
			if seq == 2 && !done {
				<-release
			}
		}))
	first := newModes(t, conn).SessionId
	require.Equal(t, string(first), receive(t, advertised, "session/new was never followed up"))
	require.NoError(t, setMode(t, conn, first, "coder"))
	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[first]) == 1 }, 2*time.Second, 5*time.Millisecond)
	backend.setElsewhere("plan")

	second := newModes(t, conn)

	assert.Equal(t, acp.SessionModeId("plan"), second.Modes.CurrentModeId)
	require.Equal(t, string(second.SessionId), receive(t, advertised, "session/new was never followed up"))
	assert.Never(t, func() bool {
		return len(ed.modeUpdates()[second.SessionId]) > 0 || len(ed.configOptionUpdates()[second.SessionId]) > 0
	}, 50*time.Millisecond, 5*time.Millisecond)
	letGo()
}
