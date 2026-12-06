package bridge_test

import (
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

func withModels(f *fakeCrush) *fakeCrush {
	f.models = crush.Models{
		Current: crush.ModelRef{Provider: "vertexai", Model: "gemini-4-hydrogen"},
		Available: []crush.Model{
			{Provider: "anthropic", ProviderName: "Anthropic", ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
			{Provider: "openrouter", ProviderName: "OpenRouter", ID: "qwen/qwen3-coder", Name: ""},
			{Provider: "vertexai", ProviderName: "Google Vertex AI", ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen"},
		},
	}
	return f
}

func openSession(t *testing.T, conn *acp.ClientSideConnection) acp.NewSessionResponse {
	t.Helper()

	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)
	resp, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	return resp
}

func setModel(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, value string) (acp.SetSessionConfigOptionResponse, error) {
	t.Helper()
	return conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: sid, ConfigId: "model", Value: acp.SessionConfigValueId(value),
		},
	})
}

// modelOption returns the model selector from a list of config options.
func modelOption(t *testing.T, opts []acp.SessionConfigOption) *acp.SessionConfigOptionSelect {
	t.Helper()
	for _, o := range opts {
		if o.Select != nil && o.Select.Category != nil && *o.Select.Category == acp.SessionConfigOptionCategoryModel {
			return o.Select
		}
	}
	require.FailNow(t, "no model selector", "options: %v", opts)
	return nil
}

func TestNewSessionOffersCrushsModels(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})

	resp := openSession(t, conn)

	sel := modelOption(t, resp.ConfigOptions)
	require.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), sel.CurrentValue)
	out, err := json.Marshal(resp.ConfigOptions)
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

func TestSelectingAModelSwitchesCrush(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	resp, err := setModel(t, conn, sid, "openrouter/qwen/qwen3-coder")
	require.NoError(t, err)

	require.Equal(t, []crush.ModelRef{{Provider: "openrouter", Model: "qwen/qwen3-coder"}}, backend.setModels,
		"model IDs may contain slashes; provider IDs do not")
	require.Equal(t, map[string]crush.ModelRef{"sess-1": {Provider: "openrouter", Model: "qwen/qwen3-coder"}}, backend.pins,
		"the session's own model is switched")
	require.Equal(t, crush.ModelRef{Provider: "vertexai", Model: "gemini-4-hydrogen"}, backend.models.Current,
		"the directory's default is left alone")
	require.Equal(t, acp.SessionConfigValueId("openrouter/qwen/qwen3-coder"),
		modelOption(t, resp.ConfigOptions).CurrentValue, "the response reflects Crush's new state")
}

func TestUnknownModelIsRejected(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	_, err := setModel(t, conn, sid, "vertexai/not-a-model")

	var reqErr *acp.RequestError
	require.ErrorAs(t, err, &reqErr)
	require.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
	require.Empty(t, backend.setModels)
}

func TestUnknownConfigOptionIsRejected(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	_, err := conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{SessionId: sid, ConfigId: "speed", Value: "fast"},
	})

	var reqErr *acp.RequestError
	require.ErrorAs(t, err, &reqErr)
	require.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
}

func TestCurrentModelMissingFromTheListIsStillOffered(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	backend.models.Current = crush.ModelRef{Provider: "custom", Model: "local-llm"}
	conn := connect(t, backend, &editor{})

	sel := modelOption(t, openSession(t, conn).ConfigOptions)

	require.Equal(t, acp.SessionConfigValueId("custom/local-llm"), sel.CurrentValue)
	require.Contains(t, values(sel), acp.SessionConfigValueId("custom/local-llm"),
		"the current value must be one of the options")
}

func TestSessionStartsWithoutModelsWhenCrushCannotListThem(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.modelsErr = errors.New("GET /config: 500 Internal Server Error")
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))

	resp := openSession(t, conn)

	require.Equal(t, acp.SessionId("sess-1"), resp.SessionId)
	require.Empty(t, resp.ConfigOptions)
	rec := logs.await(t, "crush models not listed")
	require.Equal(t, "WARN", rec["level"])
}

func values(sel *acp.SessionConfigOptionSelect) []acp.SessionConfigValueId {
	var out []acp.SessionConfigValueId
	if sel.Options.Ungrouped != nil {
		for _, o := range *sel.Options.Ungrouped {
			out = append(out, o.Value)
		}
	}
	return out
}

func TestUnsetCurrentModelDefaultsToTheFirstOffered(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	backend.models.Current = crush.ModelRef{}
	conn := connect(t, backend, &editor{})

	sel := modelOption(t, openSession(t, conn).ConfigOptions)

	require.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), sel.CurrentValue)
	require.Len(t, values(sel), 3, "no placeholder option is added")
}

// configUpdates returns the current model each session was told of.
func (e *editor) configUpdates() map[acp.SessionId][]acp.SessionConfigValueId {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[acp.SessionId][]acp.SessionConfigValueId{}
	for i, u := range e.updates {
		if u.ConfigOptionUpdate == nil {
			continue
		}
		for _, o := range u.ConfigOptionUpdate.ConfigOptions {
			if o.Select != nil && o.Select.Id == "model" {
				out[e.sessions[i]] = append(out[e.sessions[i]], o.Select.CurrentValue)
			}
		}
	}
	return out
}

func TestSelectingAModelLeavesTheDirectorysOtherSessionsAlone(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2", "sess-3"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")

	_, err := setModel(t, conn, first, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	third, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)

	assert.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), modelOption(t, third.ConfigOptions).CurrentValue,
		"a new session starts on the directory's default")
	_, err = setModel(t, conn, second, "openrouter/qwen/qwen3-coder")
	require.NoError(t, err)
	assert.Equal(t, map[string]crush.ModelRef{
		"sess-1": {Provider: "anthropic", Model: "claude-sonnet-4-6"},
		"sess-2": {Provider: "openrouter", Model: "qwen/qwen3-coder"},
	}, backend.pins, "each session has its own model")
	assert.Empty(t, ed.configUpdates(), "no other session's model changed, so none is told")
}

// A session already on another model, such as one pinned by an earlier
// bridge or whose last reply used it, is shown that model when reopened.
func TestReopenedSessionShowsItsOwnModel(t *testing.T) {
	t.Parallel()
	pinned := crush.ModelRef{Provider: "anthropic", Model: "claude-sonnet-4-6"}
	for name, reopen := range map[string]func(*acp.ClientSideConnection) ([]acp.SessionConfigOption, error){
		"load": func(conn *acp.ClientSideConnection) ([]acp.SessionConfigOption, error) {
			resp, err := load(t, conn, "s1")
			return resp.ConfigOptions, err
		},
		"resume": func(conn *acp.ClientSideConnection) ([]acp.SessionConfigOption, error) {
			resp, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "s1", Cwd: "/work/proj"})
			return resp.ConfigOptions, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := withModels(newFakeCrush("s1", nil))
			backend.stored = []crush.Session{{ID: "s1", MessageCount: 2}}
			backend.pins = map[string]crush.ModelRef{"s1": pinned}
			conn := connect(t, backend, &editor{})
			initialize(t, conn)

			opts, err := reopen(conn)
			require.NoError(t, err)

			assert.Equal(t, modelValueOf(pinned), modelOption(t, opts).CurrentValue, "not the directory's default")
		})
	}
}

func TestSessionWhoseModelCannotBeReadShowsTheDefault(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	backend.sessionModelErr = errors.New("GET /agent/sessions/sess-1: 500 Internal Server Error")
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))

	sel := modelOption(t, openSession(t, conn).ConfigOptions)

	assert.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), sel.CurrentValue)
	rec := logs.await(t, "session model not read; showing the directory's default")
	assert.Equal(t, "WARN", rec["level"])
}

func modelValueOf(m crush.ModelRef) acp.SessionConfigValueId {
	return acp.SessionConfigValueId(m.Provider + "/" + m.Model)
}
