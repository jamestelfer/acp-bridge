package bridge_test

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

func withModels(f *fakeCrush) *fakeCrush {
	f.models = crush.Models{
		Current: crush.SelectedModel{Provider: "vertexai", Model: "gemini-4-hydrogen"},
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

	require.Equal(t, []crush.SelectedModel{{Provider: "openrouter", Model: "qwen/qwen3-coder"}}, backend.setModels,
		"model IDs may contain slashes; provider IDs do not")
	require.Equal(t, map[string]crush.SelectedModel{"sess-1": {Provider: "openrouter", Model: "qwen/qwen3-coder"}}, backend.pins,
		"the session's own model is switched")
	require.Equal(t, crush.SelectedModel{Provider: "vertexai", Model: "gemini-4-hydrogen"}, backend.models.Current,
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
	backend.models.Current = crush.SelectedModel{Provider: "custom", Model: "local-llm"}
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
	require.Len(t, resp.ConfigOptions, 1, "only mode is offered when models cannot be listed")
	require.Equal(t, acp.SessionConfigId("mode"), resp.ConfigOptions[0].Select.Id)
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
	backend.models.Current = crush.SelectedModel{}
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
	assert.Equal(t, map[string]crush.SelectedModel{
		"sess-1": {Provider: "anthropic", Model: "claude-sonnet-4-6"},
		"sess-2": {Provider: "openrouter", Model: "qwen/qwen3-coder"},
	}, backend.pins, "each session has its own model")
	assert.Empty(t, ed.configUpdates(), "no other session's model changed, so none is told")
}

// A session already on another model, such as one pinned by an earlier
// bridge or whose last reply used it, is shown that model when reopened.
func TestReopenedSessionShowsItsOwnModel(t *testing.T) {
	t.Parallel()
	pinned := crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6"}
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
			backend.pins = map[string]crush.SelectedModel{"s1": pinned}
			conn := connect(t, backend, &editor{})
			initialize(t, conn)

			opts, err := reopen(conn)
			require.NoError(t, err)

			assert.Equal(t, modelValueOf(pinned.Ref()), modelOption(t, opts).CurrentValue, "not the directory's default")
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

func withReasoningModels(f *fakeCrush) *fakeCrush {
	f.models = crush.Models{
		Current: crush.SelectedModel{
			Provider: "openai",
			Model:    "gpt-5",
		},
		Available: []crush.Model{
			{
				Provider: "anthropic", ProviderName: "Anthropic", ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6",
				DefaultMaxTokens: 64000,
				Reasoning:        crush.Reasoning{Thinking: crush.ThinkingToggleable},
			},
			{
				Provider: "deepseek", ProviderName: "DeepSeek", ID: "deepseek-r1", Name: "DeepSeek R1",
				Reasoning: crush.Reasoning{Thinking: crush.ThinkingAlways},
			},
			{
				Provider: "openai", ProviderName: "OpenAI", ID: "gpt-4o", Name: "GPT-4o",
				Reasoning: crush.Reasoning{Thinking: crush.ThinkingNever},
			},
			{
				Provider: "openai", ProviderName: "OpenAI", ID: "gpt-5", Name: "GPT-5",
				DefaultMaxTokens: 128000,
				Reasoning: crush.Reasoning{
					Thinking:           crush.ThinkingToggleable,
					DefaultEffortLevel: "medium",
					EffortLevels: []crush.EffortLevel{
						{Value: "low", Display: "Low"},
						{Value: "medium", Display: "Medium"},
						{Value: "high", Display: "High"},
						{Value: "xhigh"},
					},
				},
			},
			{
				Provider: "openai", ProviderName: "OpenAI", ID: "o3", Name: "o3",
				Reasoning: crush.Reasoning{
					Thinking:           crush.ThinkingAlways,
					DefaultEffortLevel: "medium",
					EffortLevels: []crush.EffortLevel{
						{Value: "low"},
						{Value: "medium"},
						{Value: "high"},
					},
				},
			},
		},
	}
	return f
}

func configOptionIDs(opts []acp.SessionConfigOption) []acp.SessionConfigId {
	ids := make([]acp.SessionConfigId, 0, len(opts))
	for _, o := range opts {
		switch {
		case o.Select != nil:
			ids = append(ids, o.Select.Id)
		case o.Boolean != nil:
			ids = append(ids, o.Boolean.Id)
		}
	}
	return ids
}

func modeOption(t *testing.T, opts []acp.SessionConfigOption) *acp.SessionConfigOptionSelect {
	t.Helper()
	for _, o := range opts {
		if o.Select != nil && o.Select.Category != nil && *o.Select.Category == acp.SessionConfigOptionCategoryMode {
			return o.Select
		}
	}
	require.FailNow(t, "no mode selector", "options: %v", opts)
	return nil
}

func findThoughtOption(opts []acp.SessionConfigOption) (acp.SessionConfigOption, bool) {
	for _, o := range opts {
		if o.Select != nil && o.Select.Category != nil && *o.Select.Category == acp.SessionConfigOptionCategoryThoughtLevel {
			return o, true
		}
		if o.Boolean != nil && o.Boolean.Category != nil && *o.Boolean.Category == acp.SessionConfigOptionCategoryThoughtLevel {
			return o, true
		}
	}
	return acp.SessionConfigOption{}, false
}

func thoughtSelectOption(t *testing.T, opts []acp.SessionConfigOption) *acp.SessionConfigOptionSelect {
	t.Helper()
	o, ok := findThoughtOption(opts)
	require.True(t, ok, "no thought_level option in %v", opts)
	require.NotNil(t, o.Select, "expected select thought_level option")
	return o.Select
}

func thoughtBooleanOption(t *testing.T, opts []acp.SessionConfigOption) *acp.SessionConfigOptionBoolean {
	t.Helper()
	o, ok := findThoughtOption(opts)
	require.True(t, ok, "no thought_level option in %v", opts)
	require.NotNil(t, o.Boolean, "expected boolean thought_level option")
	return o.Boolean
}

func setThoughtLevel(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, value string) (acp.SetSessionConfigOptionResponse, error) {
	t.Helper()
	return conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: sid, ConfigId: "thought_level", Value: acp.SessionConfigValueId(value),
		},
	})
}

func setThoughtBool(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, value bool) (acp.SetSessionConfigOptionResponse, error) {
	t.Helper()
	return conn.SetSessionConfigOption(t.Context(), acp.SetSessionConfigOptionRequest{
		Boolean: &acp.SetSessionConfigOptionBoolean{
			SessionId: sid, ConfigId: "thought_level", Type: "boolean", Value: value,
		},
	})
}

func (e *editor) configOptionUpdates() map[acp.SessionId][][]acp.SessionConfigOption {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[acp.SessionId][][]acp.SessionConfigOption{}
	for i, u := range e.updates {
		if u.ConfigOptionUpdate != nil {
			out[e.sessions[i]] = append(out[e.sessions[i]], u.ConfigOptionUpdate.ConfigOptions)
		}
	}
	return out
}

func openSessionWithCaps(t *testing.T, conn *acp.ClientSideConnection, caps acp.ClientCapabilities) acp.NewSessionResponse {
	t.Helper()
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{
		ProtocolVersion:    acp.ProtocolVersionNumber,
		ClientCapabilities: caps,
	})
	require.NoError(t, err)
	resp, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	return resp
}

func TestConfigOptionsEffortLevelsSnapshot(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})

	resp := openSession(t, conn)

	require.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(resp.ConfigOptions))
	sel := thoughtSelectOption(t, resp.ConfigOptions)
	require.Equal(t, acp.SessionConfigValueId("medium"), sel.CurrentValue)
	out, err := json.Marshal(resp.ConfigOptions)
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

func TestConfigOptionsToggleableThinkingGatesBooleanOnClientCapability(t *testing.T) {
	t.Parallel()
	boolCaps := acp.ClientCapabilities{
		Session: &acp.ClientSessionCapabilities{
			ConfigOptions: &acp.SessionConfigOptionsCapabilities{
				Boolean: &acp.BooleanConfigOptionCapabilities{},
			},
		},
	}

	t.Run("boolean when client supports it", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.models.Current = crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6", Think: true}
		conn := connect(t, backend, &editor{})

		resp := openSessionWithCaps(t, conn, boolCaps)

		require.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(resp.ConfigOptions))
		opt := thoughtBooleanOption(t, resp.ConfigOptions)
		assert.True(t, opt.CurrentValue)
		out, err := json.Marshal(resp.ConfigOptions)
		require.NoError(t, err)
		snaps.MatchJSON(t, out)
	})

	t.Run("select fallback without boolean capability", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.models.Current = crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6", Think: false}
		conn := connect(t, backend, &editor{})

		resp := openSession(t, conn)

		require.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(resp.ConfigOptions))
		sel := thoughtSelectOption(t, resp.ConfigOptions)
		assert.Equal(t, acp.SessionConfigValueId("off"), sel.CurrentValue)
		assert.Equal(t, []acp.SessionConfigValueId{"off", "on"}, values(sel))
		out, err := json.Marshal(resp.ConfigOptions)
		require.NoError(t, err)
		snaps.MatchJSON(t, out)
	})
}

func TestThoughtLevelOmittedWhenNotConfigurable(t *testing.T) {
	t.Parallel()
	cases := map[string]crush.SelectedModel{
		"thinking never":             {Provider: "openai", Model: "gpt-4o"},
		"thinking always, no levels": {Provider: "deepseek", Model: "deepseek-r1"},
	}
	for name, cur := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := withReasoningModels(newFakeCrush("sess-1", nil))
			backend.models.Current = cur
			conn := connect(t, backend, &editor{})

			resp := openSession(t, conn)

			require.Equal(t, []acp.SessionConfigId{"model", "mode"}, configOptionIDs(resp.ConfigOptions))
			_, ok := findThoughtOption(resp.ConfigOptions)
			assert.False(t, ok)

			_, err := setThoughtLevel(t, conn, resp.SessionId, "high")
			var reqErr *acp.RequestError
			require.ErrorAs(t, err, &reqErr)
			assert.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
		})
	}
}

func TestThoughtLevelShownWhenAlwaysThinkingHasEffortLevels(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	backend.models.Current = crush.SelectedModel{Provider: "openai", Model: "o3"}
	conn := connect(t, backend, &editor{})

	resp := openSession(t, conn)

	require.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(resp.ConfigOptions))
	sel := thoughtSelectOption(t, resp.ConfigOptions)
	assert.Equal(t, acp.SessionConfigValueId("medium"), sel.CurrentValue)
	assert.Equal(t, []acp.SessionConfigValueId{"low", "medium", "high"}, values(sel))
}

func TestSetThoughtLevelEffortPreservesSelectedModelFields(t *testing.T) {
	t.Parallel()
	temp := 0.2
	topP := 0.9
	topK := int64(50)
	freq := 0.1
	pres := 0.3
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	backend.models.Current = crush.SelectedModel{
		Provider:         "openai",
		Model:            "gpt-5",
		ReasoningEffort:  "low",
		MaxTokens:        32000,
		Temperature:      &temp,
		TopP:             &topP,
		TopK:             &topK,
		FrequencyPenalty: &freq,
		PresencePenalty:  &pres,
		ProviderOptions:  map[string]any{"service_tier": "priority"},
	}
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := openSession(t, conn).SessionId

	resp, err := setThoughtLevel(t, conn, sid, "xhigh")
	require.NoError(t, err)

	assert.Equal(t, acp.SessionConfigValueId("xhigh"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue)
	require.Len(t, backend.setModels, 1)
	assert.Equal(t, crush.SelectedModel{
		Provider:         "openai",
		Model:            "gpt-5",
		ReasoningEffort:  "xhigh",
		MaxTokens:        32000,
		Temperature:      &temp,
		TopP:             &topP,
		TopK:             &topK,
		FrequencyPenalty: &freq,
		PresencePenalty:  &pres,
		ProviderOptions:  map[string]any{"service_tier": "priority"},
	}, backend.setModels[0], "all non-reasoning SelectedModel fields must be preserved")
	assert.Empty(t, ed.configOptionUpdates(), "thought_level is per-session; no other session is notified")

	// Reject unknown effort level and boolean payload for effort-level model.
	_, err = setThoughtLevel(t, conn, sid, "ultra")
	var reqErr *acp.RequestError
	require.ErrorAs(t, err, &reqErr)
	assert.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)

	_, err = setThoughtBool(t, conn, sid, true)
	require.ErrorAs(t, err, &reqErr)
	assert.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
}

func TestSetThoughtLevelToggleableBooleanAndSelectPreserveFields(t *testing.T) {
	t.Parallel()
	temp := 0.5
	boolCaps := acp.ClientCapabilities{
		Session: &acp.ClientSessionCapabilities{
			ConfigOptions: &acp.SessionConfigOptionsCapabilities{
				Boolean: &acp.BooleanConfigOptionCapabilities{},
			},
		},
	}

	t.Run("boolean toggle", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.models.Current = crush.SelectedModel{
			Provider: "anthropic", Model: "claude-sonnet-4-6", Think: false, MaxTokens: 64000, Temperature: &temp,
		}
		conn := connect(t, backend, &editor{})
		sid := openSessionWithCaps(t, conn, boolCaps).SessionId

		resp, err := setThoughtBool(t, conn, sid, true)
		require.NoError(t, err)
		assert.True(t, thoughtBooleanOption(t, resp.ConfigOptions).CurrentValue)
		require.Len(t, backend.setModels, 1)
		assert.Equal(t, crush.SelectedModel{
			Provider: "anthropic", Model: "claude-sonnet-4-6", Think: true, MaxTokens: 64000, Temperature: &temp,
		}, backend.setModels[0])

		resp, err = setThoughtBool(t, conn, sid, false)
		require.NoError(t, err)
		assert.False(t, thoughtBooleanOption(t, resp.ConfigOptions).CurrentValue)
	})

	t.Run("select toggle fallback", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.models.Current = crush.SelectedModel{
			Provider: "anthropic", Model: "claude-sonnet-4-6", Think: false, MaxTokens: 64000, Temperature: &temp,
		}
		conn := connect(t, backend, &editor{})
		sid := openSession(t, conn).SessionId

		resp, err := setThoughtLevel(t, conn, sid, "on")
		require.NoError(t, err)
		assert.Equal(t, acp.SessionConfigValueId("on"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue)
		require.Len(t, backend.setModels, 1)
		assert.True(t, backend.setModels[0].Think)
		assert.Equal(t, int64(64000), backend.setModels[0].MaxTokens)
		assert.Equal(t, &temp, backend.setModels[0].Temperature)

		resp, err = setThoughtLevel(t, conn, sid, "off")
		require.NoError(t, err)
		assert.Equal(t, acp.SessionConfigValueId("off"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue)
		assert.False(t, backend.setModels[1].Think)

		_, err = setThoughtLevel(t, conn, sid, "high")
		var reqErr *acp.RequestError
		require.ErrorAs(t, err, &reqErr)
		assert.Equal(t, acp.NewInvalidParams(nil).Code, reqErr.Code)
	})
}

func TestSwitchingModelUpdatesAndRemovesThoughtLevel(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})
	resp := openSession(t, conn)
	sid := resp.SessionId

	// Starts on openai/gpt-5 (effort levels, default medium).
	assert.Equal(t, acp.SessionConfigValueId("medium"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue)

	// Switch to toggleable thinking model -> 2-value select off/on, MaxTokens populated.
	setResp, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	assert.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(setResp.ConfigOptions))
	assert.Equal(t, acp.SessionConfigValueId("off"), thoughtSelectOption(t, setResp.ConfigOptions).CurrentValue)
	assert.Equal(t, crush.SelectedModel{
		Provider: "anthropic", Model: "claude-sonnet-4-6", MaxTokens: 64000,
	}, backend.setModels[0])

	// Enable thinking, then re-selecting the SAME model preserves Think=true.
	_, err = setThoughtLevel(t, conn, sid, "on")
	require.NoError(t, err)
	sameResp, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	assert.Equal(t, acp.SessionConfigValueId("on"), thoughtSelectOption(t, sameResp.ConfigOptions).CurrentValue)
	assert.True(t, backend.setModels[2].Think)

	// Switch to non-reasoning model -> thought_level removed.
	noReasonResp, err := setModel(t, conn, sid, "openai/gpt-4o")
	require.NoError(t, err)
	assert.Equal(t, []acp.SessionConfigId{"model", "mode"}, configOptionIDs(noReasonResp.ConfigOptions))

	// Switch to always-thinking model without effort levels -> thought_level still omitted.
	alwaysResp, err := setModel(t, conn, sid, "deepseek/deepseek-r1")
	require.NoError(t, err)
	assert.Equal(t, []acp.SessionConfigId{"model", "mode"}, configOptionIDs(alwaysResp.ConfigOptions))

	// Switch back to effort-level model -> thought_level restored with default effort and DefaultMaxTokens.
	backResp, err := setModel(t, conn, sid, "openai/gpt-5")
	require.NoError(t, err)
	assert.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(backResp.ConfigOptions))
	assert.Equal(t, acp.SessionConfigValueId("medium"), thoughtSelectOption(t, backResp.ConfigOptions).CurrentValue)
	assert.Equal(t, crush.SelectedModel{
		Provider: "openai", Model: "gpt-5", ReasoningEffort: "medium", MaxTokens: 128000,
	}, backend.setModels[len(backend.setModels)-1])
}

func TestUnlistedCurrentEffortLevelIsStillOffered(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	backend.models.Current = crush.SelectedModel{Provider: "openai", Model: "gpt-5", ReasoningEffort: "custom"}
	conn := connect(t, backend, &editor{})

	sel := thoughtSelectOption(t, openSession(t, conn).ConfigOptions)
	assert.Equal(t, acp.SessionConfigValueId("custom"), sel.CurrentValue)
	assert.Contains(t, values(sel), acp.SessionConfigValueId("custom"))
}

// A change is never built on the directory's default, which the bridge shows
// only for display when it cannot read the session's own selection.
func TestSelectionIsNotChangedWhenTheSessionModelCannotBeRead(t *testing.T) {
	t.Parallel()
	pinned := crush.SelectedModel{Provider: "openai", Model: "o3", ReasoningEffort: "low"}
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	backend.pins = map[string]crush.SelectedModel{"sess-1": pinned}
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId
	backend.mu.Lock()
	backend.sessionModelErr = errors.New("GET /agent/sessions/sess-1: 500 Internal Server Error")
	backend.mu.Unlock()

	_, err := setThoughtLevel(t, conn, sid, "high")
	require.Error(t, err, "the default, gpt-5, offers high too")
	_, err = setModel(t, conn, sid, "openai/gpt-5")
	require.Error(t, err, "re-selecting the default would keep its settings, not the session's")

	assert.Empty(t, backend.setModels)
	assert.Equal(t, pinned, backend.pins["sess-1"])
}

// When Crush accepts a change but cannot report the session's selection
// afterwards, the response shows the selection written.
func TestChangeShowsTheSelectionWrittenWhenItCannotBeReadBack(t *testing.T) {
	t.Parallel()
	readBack := errors.New("GET /agent/sessions/sess-1: 500 Internal Server Error")

	t.Run("thought level", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.models.Current.ReasoningEffort = "low"
		backend.readBackErr = readBack
		logs := &logCapture{}
		conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
		sid := openSession(t, conn).SessionId

		resp, err := setThoughtLevel(t, conn, sid, "high")
		require.NoError(t, err)

		assert.Equal(t, acp.SessionConfigValueId("high"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue)
		rec := logs.await(t, "session model not read back; showing the selection written")
		assert.Equal(t, "WARN", rec["level"])
	})

	t.Run("model", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.readBackErr = readBack
		conn := connect(t, backend, &editor{})
		sid := openSession(t, conn).SessionId

		resp, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
		require.NoError(t, err)

		assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, resp.ConfigOptions).CurrentValue)
		assert.Equal(t, acp.SessionConfigValueId("off"), thoughtSelectOption(t, resp.ConfigOptions).CurrentValue,
			"the new model's thinking toggle replaces gpt-5's effort levels")
	})
}

// A session pinned to a model that Crush runs but no longer lists keeps the
// reasoning control that model's metadata describes.
func TestSessionOnAnUnlistedModelKeepsItsReasoningOption(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	backend.unlisted = []crush.Model{{
		Provider: "retired", ID: "thinker",
		Reasoning: crush.Reasoning{
			Thinking:           crush.ThinkingAlways,
			DefaultEffortLevel: "low",
			EffortLevels:       []crush.EffortLevel{{Value: "low"}, {Value: "high"}},
		},
	}}
	backend.pins = map[string]crush.SelectedModel{"sess-1": {Provider: "retired", Model: "thinker", ReasoningEffort: "low"}}
	conn := connect(t, backend, &editor{})

	resp := openSession(t, conn)

	require.Equal(t, []acp.SessionConfigId{"model", "thought_level", "mode"}, configOptionIDs(resp.ConfigOptions))
	sel := thoughtSelectOption(t, resp.ConfigOptions)
	assert.Equal(t, acp.SessionConfigValueId("low"), sel.CurrentValue)
	assert.Equal(t, []acp.SessionConfigValueId{"low", "high"}, values(sel))

	setResp, err := setThoughtLevel(t, conn, resp.SessionId, "high")
	require.NoError(t, err)
	assert.Equal(t, acp.SessionConfigValueId("high"), thoughtSelectOption(t, setResp.ConfigOptions).CurrentValue)
	assert.Equal(t, []crush.SelectedModel{{Provider: "retired", Model: "thinker", ReasoningEffort: "high"}}, backend.setModels)
}

// A thought_level change that read the session's selection before a model
// change landed does not write that older selection back over it.
func TestConcurrentSelectionChangesDoNotUndoEachOther(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	conn := connect(t, backend, &editor{})
	sid := openSession(t, conn).SessionId

	read, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	backend.mu.Lock()
	backend.onSessionModel = func() {
		if first.CompareAndSwap(false, true) { // only the first read waits, so later ones are not held behind it
			close(read)
			<-release
		}
	}
	backend.mu.Unlock()

	thought := make(chan error, 1)
	go func() {
		_, err := setThoughtLevel(t, conn, sid, "high")
		thought <- err
	}()
	select { // the thought_level change holds gpt-5, the selection it read
	case <-read:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the thought_level change never read the session's model")
	}
	model := make(chan error, 1)
	go func() {
		_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
		model <- err
	}()
	var modelErr error
	modelDone := false
	select { // a model change that is not held back lands now
	case modelErr = <-model:
		modelDone = true
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-thought)
	if !modelDone {
		modelErr = <-model
	}
	require.NoError(t, modelErr)

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, crush.ModelRef{Provider: "anthropic", Model: "claude-sonnet-4-6"}, backend.pins["sess-1"].Ref(),
		"the model change is not undone")
}

// A mode change through session/set_config_option answers with the mode the
// directory is on once its model reads finish, not the one it asked for, when
// another session changed the mode meanwhile.
func TestModeConfigResponseCarriesALaterModeChange(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-A", "sess-B"}
	conn := connect(t, backend, &editor{})
	a := openSession(t, conn).SessionId
	b := newSession(t, conn, "/work/proj")

	reading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	backend.mu.Lock()
	backend.onModels = func() {
		once.Do(func() {
			close(reading)
			<-release
		})
	}
	backend.mu.Unlock()

	type answer struct {
		resp acp.SetSessionConfigOptionResponse
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := setModeConfig(t, conn, a, "plan")
		answered <- answer{resp, err}
	}()
	select {
	case <-reading:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the mode change never read the models")
	}
	require.NoError(t, setMode(t, conn, b, "coder"))
	close(release)

	got := <-answered
	require.NoError(t, got.err)
	assert.Equal(t, acp.SessionConfigValueId("coder"), modeOption(t, got.resp.ConfigOptions).CurrentValue)
}

// wireResponse decodes a JSON-RPC response line into its result and error.
type wireResponse struct {
	ID     int               `json:"id"`
	Result map[string]any    `json:"result"`
	Error  *acp.RequestError `json:"error"`
}

func decodeWireResponse(t *testing.T, line string) wireResponse {
	t.Helper()
	var resp wireResponse
	require.NoError(t, json.Unmarshal([]byte(line), &resp))
	return resp
}

func TestSessionResponsesIncludeModelsWithPerModelReasoningMeta(t *testing.T) {
	t.Parallel()

	t.Run("session/new", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		r := startRaw(t, backend)
		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		r.next()

		r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
		resp := decodeWireResponse(t, r.next())
		require.Nil(t, resp.Error)

		modelsJSON, err := json.Marshal(resp.Result["models"], json.Deterministic(true))
		require.NoError(t, err)
		snaps.MatchJSON(t, modelsJSON)
	})

	t.Run("session/load", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.stored = []crush.Session{{ID: "sess-1", Title: "Stored"}}
		r := startRaw(t, backend)
		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		r.next()

		r.send(`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
		resp := decodeWireResponse(t, r.next())
		require.Nil(t, resp.Error)

		models, ok := resp.Result["models"].(map[string]any)
		require.True(t, ok, "session/load must include models: %v", resp.Result)
		assert.Equal(t, "openai/gpt-5", models["currentModelId"])
		avail, ok := models["availableModels"].([]any)
		require.True(t, ok)
		assert.Len(t, avail, 5)
	})

	t.Run("session/resume", func(t *testing.T) {
		t.Parallel()
		backend := withReasoningModels(newFakeCrush("sess-1", nil))
		backend.stored = []crush.Session{{ID: "sess-1", Title: "Stored"}}
		r := startRaw(t, backend)
		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		r.next()

		r.send(`{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`)
		resp := decodeWireResponse(t, r.next())
		require.Nil(t, resp.Error)

		models, ok := resp.Result["models"].(map[string]any)
		require.True(t, ok, "session/resume must include models: %v", resp.Result)
		assert.Equal(t, "openai/gpt-5", models["currentModelId"])
		avail, ok := models["availableModels"].([]any)
		require.True(t, ok)
		assert.Len(t, avail, 5)
	})

	t.Run("names include the provider for T3 Code", func(t *testing.T) {
		t.Parallel()
		r := startRaw(t, withModels(newFakeCrush("sess-1", nil)))
		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientInfo":{"name":"t3-code-provider-test","version":"0.0.0"}}}`)
		r.next()

		r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
		resp := decodeWireResponse(t, r.next())
		require.Nil(t, resp.Error)

		models, ok := resp.Result["models"].(map[string]any)
		require.True(t, ok)
		avail, ok := models["availableModels"].([]any)
		require.True(t, ok)
		require.NotEmpty(t, avail)
		first, ok := avail[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "Claude Sonnet 4.6 (Anthropic)", first["name"])
		assert.Equal(t, "anthropic/claude-sonnet-4-6", first["modelId"])
	})

	t.Run("omitted when Crush offers no models", func(t *testing.T) {
		t.Parallel()
		backend := newFakeCrush("sess-1", nil)
		r := startRaw(t, backend)
		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		r.next()

		r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
		resp := decodeWireResponse(t, r.next())
		require.Nil(t, resp.Error)
		assert.NotContains(t, resp.Result, "models")
	})
}

func TestSessionSetModelPinsModelAndEmitsConfigOptionUpdate(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.next()

	// Switch to toggleable model; _meta.reasoningEffort is ignored per ADR 20.
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/set_model","params":{"sessionId":"sess-1","modelId":"anthropic/claude-sonnet-4-6","_meta":{"reasoningEffort":"high"}}}`)
	first := r.next()
	second := r.next()

	var setResp wireResponse
	var updateLine string
	if strings.Contains(first, `"method":"session/update"`) {
		updateLine = first
		setResp = decodeWireResponse(t, second)
	} else {
		setResp = decodeWireResponse(t, first)
		updateLine = second
	}

	require.Nil(t, setResp.Error)
	assert.Empty(t, setResp.Result, "session/set_model returns {}")
	require.Len(t, backend.setModels, 1)
	assert.Equal(t, crush.SelectedModel{
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-6",
		MaxTokens: 64000,
		Think:     false,
	}, backend.setModels[0], "reasoning resets to target default and _meta.reasoningEffort is ignored")

	var notif struct {
		Params acp.SessionNotification `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(updateLine), &notif))
	require.NotNil(t, notif.Params.Update.ConfigOptionUpdate)
	opts := notif.Params.Update.ConfigOptionUpdate.ConfigOptions
	assert.Equal(t, acp.SessionConfigValueId("anthropic/claude-sonnet-4-6"), modelOption(t, opts).CurrentValue)
	assert.Equal(t, acp.SessionConfigValueId("off"), thoughtSelectOption(t, opts).CurrentValue)
}

func TestSessionSetModelErrors(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.next()

	cases := map[string]struct {
		params string
		code   int
	}{
		"missing modelId": {params: `{"sessionId":"sess-1"}`, code: -32602},
		"missing session": {params: `{"modelId":"openai/gpt-5"}`, code: -32602},
		"unknown model":   {params: `{"sessionId":"sess-1","modelId":"openai/does-not-exist"}`, code: -32602},
		"unknown session": {params: `{"sessionId":"no-such","modelId":"openai/gpt-5"}`, code: -32603},
	}
	id := 10
	for name, tc := range cases {
		id++
		r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/set_model","params":%s}`, id, tc.params))
		resp := decodeWireResponse(t, r.next())
		require.NotNil(t, resp.Error, "case %s should return an error", name)
		assert.Equal(t, tc.code, resp.Error.Code, "case %s error code", name)
	}
}

func TestConfigTelemetryAtInfoLevel(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "http-bash-allow.sse").firstTurn(t, "end_turn")
	sid := tr.sessionID(t)
	backend := withReasoningModels(newFakeCrush(sid, tr))
	r := startRaw(t, backend, bridge.WithRunIDs(func() string { return "run-1" }))
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.next()

	// Initial session config log.
	initLogs := r.rec.Find("session config initialized")
	require.Len(t, initLogs, 1)
	assert.Equal(t, sid, initLogs[0].String("session_id"))
	assert.Equal(t, "openai/gpt-5", initLogs[0].String("model"))
	assert.Equal(t, "medium", initLogs[0].String("thought_level"))
	assert.Equal(t, "coder", initLogs[0].String("mode"))

	// session/set_config_option records config_id on its acp.in span.
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"thought_level","value":"high"}}`, sid))
	r.next()
	start, _ := spanOf(t, r.rec, "acp.in", "session/set_config_option")
	assert.Equal(t, "thought_level", start.String("config_id"))

	// Prompt span.end includes active reasoning_effort.
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"hi"}]}}`, sid))
	for {
		line := r.next()
		if strings.Contains(line, `"id":4`) {
			break
		}
	}
	_, promptEnd := spanOf(t, r.rec, "acp.in", "session/prompt")
	assert.Equal(t, "high", promptEnd.String("reasoning_effort"))

	// model changed logs reasoning_effort, think, and thought_level_available.
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":%q,"configId":"model","value":"openai/gpt-4o"}}`, sid))
	r.next()
	modelLogs := r.rec.Find("model changed")
	require.Len(t, modelLogs, 1)
	assert.Equal(t, "openai/gpt-4o", modelLogs[0].String("model"))
	assert.Empty(t, modelLogs[0].String("reasoning_effort"))
	assert.Equal(t, false, modelLogs[0]["think"])
	assert.Equal(t, false, modelLogs[0]["thought_level_available"])
}

func openSessionAs(t *testing.T, conn *acp.ClientSideConnection, client *acp.Implementation) acp.NewSessionResponse {
	t.Helper()
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo:      client,
	})
	require.NoError(t, err)
	resp, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	return resp
}

func choiceNames(sel *acp.SessionConfigOptionSelect) []string {
	var out []string
	if sel.Options.Ungrouped != nil {
		for _, o := range *sel.Options.Ungrouped {
			out = append(out, o.Name)
		}
	}
	return out
}

func TestModelNamesIncludeTheProviderForT3Code(t *testing.T) {
	t.Parallel()
	plain := []string{"Claude Sonnet 4.6", "qwen/qwen3-coder", "Gemini 4 Hydrogen", "local-llm"}
	labelled := []string{
		"Claude Sonnet 4.6 (Anthropic)", "qwen/qwen3-coder (openrouter)",
		"Gemini 4 Hydrogen (Google Vertex AI)", "local-llm (custom)",
	}
	for name, c := range map[string]struct {
		client *acp.Implementation
		want   []string
	}{
		"T3 Code chat":            {&acp.Implementation{Name: "t3-code", Version: "0.0.0"}, labelled},
		"T3 Code catalogue probe": {&acp.Implementation{Name: "t3-code-provider-test", Version: "0.0.0"}, labelled},
		"another editor":          {&acp.Implementation{Name: "zed", Version: "1.0.0"}, plain},
		"a similar name":          {&acp.Implementation{Name: "t3-codex", Version: "1.0.0"}, plain},
		"no client info":          {nil, plain},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := withModels(newFakeCrush("sess-1", nil))
			backend.models.Available[1].ProviderName = ""
			backend.models.Current = crush.SelectedModel{Provider: "custom", Model: "local-llm"}
			conn := connect(t, backend, &editor{})

			resp := openSessionAs(t, conn, c.client)

			sel := modelOption(t, resp.ConfigOptions)
			assert.Equal(t, c.want, choiceNames(sel))
			assert.Equal(t, []acp.SessionConfigValueId{
				"anthropic/claude-sonnet-4-6", "openrouter/qwen/qwen3-coder",
				"vertexai/gemini-4-hydrogen", "custom/local-llm",
			}, values(sel), "model IDs do not change")

			changed, err := setModel(t, conn, resp.SessionId, "anthropic/claude-sonnet-4-6")
			require.NoError(t, err)
			assert.Equal(t, c.want[:3], choiceNames(modelOption(t, changed.ConfigOptions)),
				"a model change keeps the same names")
		})
	}
}
