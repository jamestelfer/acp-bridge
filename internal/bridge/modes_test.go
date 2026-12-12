package bridge_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

func modeIDs(m *acp.SessionModeState) []acp.SessionModeId {
	ids := make([]acp.SessionModeId, 0, len(m.AvailableModes))
	for _, mode := range m.AvailableModes {
		ids = append(ids, mode.Id)
	}
	return ids
}

func setMode(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, mode string) error {
	t.Helper()
	_, err := conn.SetSessionMode(t.Context(), acp.SetSessionModeRequest{SessionId: sid, ModeId: acp.SessionModeId(mode)})
	return err
}

// modeUpdates returns the current-mode updates each session received.
func (e *editor) modeUpdates() map[acp.SessionId][]acp.SessionModeId {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[acp.SessionId][]acp.SessionModeId{}
	for i, u := range e.updates {
		if u.CurrentModeUpdate != nil {
			out[e.sessions[i]] = append(out[e.sessions[i]], u.CurrentModeUpdate.CurrentModeId)
		}
	}
	return out
}

func TestNewSessionOffersCrushsCoderAndPlanAgents(t *testing.T) {
	t.Parallel()
	conn := connect(t, newFakeCrush("sess-1", nil), &editor{})

	resp := openSession(t, conn)

	require.NotNil(t, resp.Modes)
	require.Equal(t, []acp.SessionModeId{"coder", "plan"}, modeIDs(resp.Modes))
	require.Equal(t, acp.SessionModeId("coder"), resp.Modes.CurrentModeId, "Crush starts every workspace on coder")
}

func TestChoosingPlanSwitchesCrushAndEverySessionInTheDirectory(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-1", "sess-2", "sess-3"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	require.NoError(t, setMode(t, conn, first, "plan"))

	require.Equal(t, []string{"plan"}, backend.agents)
	require.Eventually(t, func() bool {
		return fmt.Sprint(ed.modeUpdates()[second]) == "[plan]"
	}, 2*time.Second, 10*time.Millisecond, "Crush has one agent per directory, so the other session changed too")
	require.Empty(t, ed.modeUpdates()[first], "the requesting session already knows")

	third, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	require.Equal(t, acp.SessionModeId("plan"), third.Modes.CurrentModeId)
}

func TestUnknownModeIsRejected(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	err := setMode(t, conn, sid, "task")

	var reqErr *acp.RequestError
	require.ErrorAs(t, err, &reqErr)
	require.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
	require.Empty(t, backend.agents)
}

func TestModeChangeDuringATurnFailsAndKeepsTheMode(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.agentErr = fmt.Errorf("set main agent: %w", crush.ErrBusy)
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	err := setMode(t, conn, sid, "plan")

	require.ErrorContains(t, err, "busy")
	next, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	require.Equal(t, acp.SessionModeId("coder"), next.Modes.CurrentModeId)
}

func (f *fakeCrush) agentsSet() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.agents...)
}

func TestReconnectRestoresTheModeOnTheServer(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId
	require.NoError(t, setMode(t, conn, sid, "plan"))

	backend.restart() // a restarted server starts on coder

	require.Eventually(t, func() bool {
		return fmt.Sprint(backend.agentsSet()) == "[plan plan]"
	}, 5*time.Second, 10*time.Millisecond, "the bridge sets plan again, so the reported mode is the real one")
}

func setModeConfig(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, mode string) (acp.SetSessionConfigOptionResponse, error) {
	t.Helper()
	return conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: sid, ConfigId: "mode", Value: acp.SessionConfigValueId(mode),
		},
	})
}

func TestSetModeSynchronizesConfigOptionsOnEverySession(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	var events eventCounter
	conn := connect(t, backend, ed, events.option())
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	// Give each session its own model and thought_level so we verify
	// config_option_update preserves each session's own selections.
	_, err := setThoughtLevel(t, conn, first, "high")
	require.NoError(t, err)
	_, err = setModel(t, conn, second, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	_, err = setThoughtLevel(t, conn, second, "on")
	require.NoError(t, err)

	require.NoError(t, setMode(t, conn, first, "plan"))

	require.Eventually(t, func() bool {
		return len(ed.configOptionUpdates()[first]) == 1 &&
			len(ed.configOptionUpdates()[second]) == 1 &&
			len(ed.modeUpdates()[second]) == 1
	}, 2*time.Second, 10*time.Millisecond)
	events.syncEditor(t, backend, ed, string(first))

	require.Empty(t, ed.modeUpdates()[first], "the requesting session already knows its legacy mode")
	require.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[second])

	firstOpts := ed.configOptionUpdates()[first][0]
	require.Equal(t, acp.SessionConfigValueId("openai/gpt-5"), modelOption(t, firstOpts).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("high"), thoughtSelectOption(t, firstOpts).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, firstOpts).CurrentValue)

	secondOpts := ed.configOptionUpdates()[second][0]
	require.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, secondOpts).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("on"), thoughtSelectOption(t, secondOpts).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, secondOpts).CurrentValue)
}

func TestSetConfigOptionModeSynchronizesLegacyModesAndOtherSessions(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2", "sess-3"}
	ed := &editor{}
	var events eventCounter
	conn := connect(t, backend, ed, events.option())
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	// Pin second session to a different model so we verify per-session preservation.
	_, err := setModel(t, conn, second, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)

	resp, err := setModeConfig(t, conn, first, "plan")
	require.NoError(t, err)
	require.Equal(t, []string{"plan"}, backend.agents)
	require.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, resp.ConfigOptions).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("openai/gpt-5"), modelOption(t, resp.ConfigOptions).CurrentValue)

	require.Eventually(t, func() bool {
		return len(ed.modeUpdates()[first]) == 1 &&
			len(ed.modeUpdates()[second]) == 1 &&
			len(ed.configOptionUpdates()[second]) == 1
	}, 2*time.Second, 10*time.Millisecond)
	events.syncEditor(t, backend, ed, string(first))

	require.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[first], "requesting session receives current_mode_update")
	require.Empty(t, ed.configOptionUpdates()[first], "requesting session already got configOptions in its response")
	require.Equal(t, []acp.SessionModeId{"plan"}, ed.modeUpdates()[second])

	secondOpts := ed.configOptionUpdates()[second][0]
	require.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, secondOpts).CurrentValue)
	require.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, secondOpts).CurrentValue)

	third, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	require.Equal(t, acp.SessionModeId("plan"), third.Modes.CurrentModeId)
	require.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, third.ConfigOptions).CurrentValue)
}

func TestSetConfigOptionModeRejectsUnknownAndBusy(t *testing.T) {
	t.Parallel()
	t.Run("unknown mode", func(t *testing.T) {
		t.Parallel()
		backend := withModels(newFakeCrush("sess-1", nil))
		conn := connect(t, backend, &editor{})
		sid := openSession(t, conn).SessionId

		_, err := setModeConfig(t, conn, sid, "task")
		var reqErr *acp.RequestError
		require.ErrorAs(t, err, &reqErr)
		require.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
		require.Empty(t, backend.agents)
	})
	t.Run("busy server", func(t *testing.T) {
		t.Parallel()
		backend := withModels(newFakeCrush("sess-1", nil))
		backend.agentErr = fmt.Errorf("set main agent: %w", crush.ErrBusy)
		conn := connect(t, backend, &editor{})
		sid := openSession(t, conn).SessionId

		_, err := setModeConfig(t, conn, sid, "plan")
		require.ErrorContains(t, err, "busy")
		next, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
		require.NoError(t, err)
		require.Equal(t, acp.SessionConfigValueId("coder"), modeOption(t, next.ConfigOptions).CurrentValue)
	})
	t.Run("boolean rejected", func(t *testing.T) {
		t.Parallel()
		backend := withModels(newFakeCrush("sess-1", nil))
		conn := connect(t, backend, &editor{})
		sid := openSession(t, conn).SessionId

		_, err := conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
			Boolean: &acp.SetSessionConfigOptionBoolean{SessionId: sid, ConfigId: "mode", Type: "boolean", Value: true},
		})
		var reqErr *acp.RequestError
		require.ErrorAs(t, err, &reqErr)
		require.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
	})
}

func TestDirectoryModeUpdateShowsASelectionAnotherClientChanged(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	// Another Crush client pins the second session to a model the bridge did
	// not choose.
	pinElsewhere(backend, second)

	require.NoError(t, setMode(t, conn, first, "plan"))

	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 1 }, 2*time.Second, 10*time.Millisecond)
	opts := ed.configOptionUpdates()[second][0]
	assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, opts).CurrentValue)
	assert.Equal(t, acp.SessionConfigValueId("on"), thoughtSelectOption(t, opts).CurrentValue)
}

// setNextIDs names the sessions created from here on.
func (f *fakeCrush) setNextIDs(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = ids
}

// nextConfig reads lines until the session's next config_option_update, and
// returns its options by ID.
func (r *rawBridge) nextConfig(session string) map[string]any {
	r.t.Helper()
	for {
		l := parseRaw(r.t, r.next())
		if l.Params.SessionID != session || l.Params.Update.Kind != "config_option_update" {
			continue
		}
		opts := map[string]any{}
		for _, o := range l.Params.Update.ConfigOptions {
			opts[o.ID] = o.CurrentValue
		}
		return opts
	}
}

// An editor can change the mode as soon as it has a session/new response, before
// the bridge knows the response was written. The new session's update still shows
// the selection another client has made since the session's options were read.
func TestAModeChangeBeforeANewSessionIsShownRefreshesItsOptions(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	published := make(chan struct{})
	r := startRawSessions(t, backend, []string{"/work/proj"}, bridge.WithModePublishing(func(_ uint64, done bool) {
		if done {
			close(published)
		}
	}))
	backend.setNextIDs("sess-2")
	written, release := r.holdReply(100)
	r.send(`{"jsonrpc":"2.0","id":100,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	receive(t, written, "session/new was never answered")

	pinElsewhere(backend, "sess-2")
	r.sendSetMode(101, "sess-1", "plan")
	receive(t, published, "the mode change was never published")
	release()

	opts := r.nextConfig("sess-2")
	assert.Equal(t, "anthropic/claude-sonnet-4-6", opts["model"])
	assert.Equal(t, "on", opts["thought_level"])
	assert.Equal(t, "plan", opts["mode"])
}

// A new session whose response already carries the mode being published is not
// sent that mode again, but it is sent the options the publication refreshed.
func TestANewSessionIsSentOptionsRefreshedForAModeItAlreadyHas(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	publish, published := make(chan struct{}), make(chan struct{})
	letPublish := sync.OnceFunc(func() { close(publish) })
	r := startRawSessions(t, backend, []string{"/work/proj"}, bridge.WithModePublishing(func(_ uint64, done bool) {
		if done {
			close(published)
			return
		}
		<-publish
	}))
	t.Cleanup(letPublish)
	r.sendSetMode(100, "sess-1", "plan")
	r.responseTo(100) // the change is made and not yet published
	backend.setNextIDs("sess-2")
	written, release := r.holdReply(101)
	r.send(`{"jsonrpc":"2.0","id":101,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	receive(t, written, "session/new was never answered")

	pinElsewhere(backend, "sess-2")
	letPublish()
	receive(t, published, "the mode change was never published")
	release()

	opts := r.nextConfig("sess-2")
	assert.Equal(t, "anthropic/claude-sonnet-4-6", opts["model"])
	assert.Equal(t, "plan", opts["mode"])
}

// pinElsewhere pins sid as another Crush client would, without the bridge.
func pinElsewhere(backend *fakeCrush, sid acp.SessionId) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.pins == nil {
		backend.pins = map[string]crush.SelectedModel{}
	}
	backend.pins[string(sid)] = crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6", Think: true}
}

func TestModeChangeOriginIsSentASelectionChangedAfterItsResponse(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	answered := make(chan struct{})
	conn := connect(t, backend, ed, bridge.WithModePublishing(func(_ uint64, done bool) {
		if !done {
			<-answered // the publication starts after the response is read
		}
	}))
	first := openSession(t, conn).SessionId
	newSession(t, conn, "/work/proj")

	resp, err := setModeConfig(t, conn, first, "plan")
	require.NoError(t, err)
	require.Equal(t, acp.SessionConfigValueId("openai/gpt-5"), modelOption(t, resp.ConfigOptions).CurrentValue)
	pinElsewhere(backend, first)
	close(answered)

	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[first]) == 1 }, 2*time.Second, 10*time.Millisecond)
	opts := ed.configOptionUpdates()[first][0]
	assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, opts).CurrentValue)
	assert.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, opts).CurrentValue)
}

func TestSupersededModePublicationStillShowsARefreshedSelection(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})
	conn := connect(t, backend, ed, bridge.WithModePublishing(func(seq uint64, done bool) {
		switch {
		case seq == 1 && !done:
			<-releaseFirst
		case seq == 2 && done:
			close(secondDone)
		}
	}))
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	require.NoError(t, setMode(t, conn, first, "plan"))
	require.NoError(t, setMode(t, conn, first, "coder"))
	<-secondDone
	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 1 }, 2*time.Second, 10*time.Millisecond,
		"the newer publication reaches the editor")
	pinElsewhere(backend, second)
	close(releaseFirst) // the older one refreshes, then is dropped

	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 2 }, 2*time.Second, 10*time.Millisecond)
	opts := ed.configOptionUpdates()[second][1]
	assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, opts).CurrentValue)
	assert.Equal(t, acp.SessionConfigValueId("coder"), modeOption(t, opts).CurrentValue, "the directory's mode now, not the dropped one")
}

func TestStalledModelReadDoesNotHoldBackAModeChange(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithTiming(func(tm *bridge.Timing) { tm.RefreshWait = 50 * time.Millisecond }))
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	backend.mu.Lock()
	backend.modelsStall = stall
	backend.mu.Unlock()

	require.NoError(t, setMode(t, conn, first, "plan"))

	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 1 }, time.Second, 10*time.Millisecond)
	opts := ed.configOptionUpdates()[second][0]
	assert.Equal(t, acp.SessionConfigValueId("openai/gpt-5"), modelOption(t, opts).CurrentValue, "the cached options")
	assert.Equal(t, acp.SessionConfigValueId("plan"), modeOption(t, opts).CurrentValue)
}
