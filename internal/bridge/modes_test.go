package bridge_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	backend.mu.Lock()
	if backend.pins == nil {
		backend.pins = map[string]crush.SelectedModel{}
	}
	backend.pins[string(second)] = crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6", Think: true}
	backend.mu.Unlock()

	require.NoError(t, setMode(t, conn, first, "plan"))

	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 1 }, 2*time.Second, 10*time.Millisecond)
	opts := ed.configOptionUpdates()[second][0]
	assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, opts).CurrentValue)
	assert.Equal(t, acp.SessionConfigValueId("on"), thoughtSelectOption(t, opts).CurrentValue)
}
