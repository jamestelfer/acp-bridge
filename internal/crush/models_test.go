package crush_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// workspaceConfig is the shape of GET /config trimmed to what matters here.
var workspaceConfig = map[string]any{
	"models": map[string]any{
		"large": map[string]any{"provider": "vertexai", "model": "gemini-4-hydrogen", "max_tokens": 64000},
		"small": map[string]any{"provider": "vertexai", "model": "gemini-3-flash-preview"},
	},
	"providers": map[string]any{
		"vertexai": map[string]any{
			"id": "vertexai", "name": "Google Vertex AI", "api_key": "secret",
			"models": []any{
				map[string]any{
					"id": "gemini-4-hydrogen", "name": "Gemini 4 Hydrogen", "context_window": 1000000,
					"capabilities": map[string]any{"vision": true, "audio": true},
				},
				map[string]any{"id": "gemini-3-flash-preview", "name": "Gemini 3 Flash"},
			},
		},
		"anthropic": map[string]any{
			"id": "anthropic", "name": "Anthropic",
			"models": []any{map[string]any{"id": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6"}},
		},
		"openai": map[string]any{
			"id": "openai", "name": "OpenAI", "disable": true,
			"models": []any{map[string]any{"id": "gpt-5", "name": "GPT-5"}},
		},
	},
}

func (f *fakeServer) all() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.requests...)
}

// calls lists requests as "METHOD path".
func calls(reqs []request) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

func TestModelsListsConfiguredProvidersAndTheCurrentModel(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/config": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, workspaceConfig)
		},
	})

	models, err := ws.Models(t.Context())
	require.NoError(t, err)

	require.Equal(t, crush.SelectedModel{Provider: "vertexai", Model: "gemini-4-hydrogen", MaxTokens: 64000}, models.Current)
	require.Equal(t, []crush.Model{
		{Provider: "anthropic", ProviderName: "Anthropic", ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
		{Provider: "vertexai", ProviderName: "Google Vertex AI", ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen", Vision: true, Audio: true, Window: 1_000_000},
		{Provider: "vertexai", ProviderName: "Google Vertex AI", ID: "gemini-3-flash-preview", Name: "Gemini 3 Flash"},
	}, models.Available, "providers sorted by ID, disabled ones left out, model order kept")

	current, ok := models.CurrentModel()
	require.True(t, ok)
	require.Equal(t, int64(1_000_000), current.Window)
}

func TestSetSessionModelPinsOnlyThatSession(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent/sessions/{sid}/model": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, ws.SetSessionModel(t.Context(), "sess-1", crush.SelectedModel{Provider: "openrouter", Model: "qwen/qwen3-coder"}))

	reqs := srv.all()[2:] // after opening the workspace and its agent
	require.Equal(t, []string{"POST /v1/workspaces/ws-1/agent/sessions/sess-1/model"}, calls(reqs),
		"the workspace config and agent are left alone, so other sessions keep their models")
	require.Equal(t, map[string]any{
		"model": map[string]any{"provider": "openrouter", "model": "qwen/qwen3-coder"},
	}, reqs[0].Body)
}

func TestSetSessionModelReportsARefusal(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent/sessions/{sid}/model": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"model not found"}`, http.StatusInternalServerError)
		},
	})

	err := ws.SetSessionModel(t.Context(), "sess-1", crush.SelectedModel{Provider: "vertexai", Model: "nope"})

	require.ErrorContains(t, err, "set session model")
	require.ErrorContains(t, err, "model not found")
}

func TestSessionModelReadsTheAgentSession(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		// Crush v0.105.0 proto.AgentSession, trimmed.
		"GET /v1/workspaces/ws-1/agent/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{
				"id": r.PathValue("sid"), "is_busy": false,
				"model": map[string]any{
					"id": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6", "context_window": 200000,
					"capabilities": map[string]any{"vision": true, "audio": true},
				},
				"model_cfg": map[string]any{"provider": "anthropic", "model": "claude-sonnet-4-6", "max_tokens": 64000},
			})
		},
	})

	m, err := ws.SessionModel(t.Context(), "sess-1")
	require.NoError(t, err)

	require.Equal(t, crush.ActiveModel{
		Model:    crush.Model{Provider: "anthropic", ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6", Vision: true, Audio: true, Window: 200_000},
		Selected: crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6", MaxTokens: 64000},
	}, m)
}

// Crush reports a zero model for a workspace without an agent, or one whose
// model fails to build, rather than fail the request.
func TestSessionModelIsZeroWhenCrushCannotSay(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/agent/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"id": r.PathValue("sid"), "is_busy": false, "model": map[string]any{}, "model_cfg": map[string]any{}})
		},
	})

	m, err := ws.SessionModel(t.Context(), "sess-1")
	require.NoError(t, err)
	require.Equal(t, crush.ActiveModel{}, m)
}

func TestSessionModelOfAnUnknownSessionIsNotFound(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/agent/sessions/{sid}": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"session not found"}`, http.StatusNotFound)
		},
	})

	_, err := ws.SessionModel(t.Context(), "nope")
	require.ErrorIs(t, err, crush.ErrNotFound)
}

func TestSetMainAgentSwitchesCrushsAgent(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent/main": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, ws.SetMainAgent(t.Context(), "plan"))

	require.Equal(t, map[string]any{"agent_id": "plan"}, srv.last().Body)
}

func TestSetMainAgentWhileBusyReturnsErrBusy(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent/main": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"agent is busy"}`, http.StatusConflict)
		},
	})

	require.ErrorIs(t, ws.SetMainAgent(t.Context(), "plan"), crush.ErrBusy)
}

func TestMainAgentReadsCrushsAgent(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"plan":                    {`{"is_busy":false,"is_ready":true,"main_agent":"plan"}`, "plan"},
		"an agent not ready":      {`{"is_busy":false,"is_ready":false}`, ""},
		"a server without a name": {`{"is_busy":false,"is_ready":true}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ws, _ := openFake(t, map[string]http.HandlerFunc{
				"GET /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) },
			})

			got, err := ws.MainAgent(t.Context())

			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestModelsDecodesReasoningAndFullSelectedModel(t *testing.T) {
	temp := 0.0
	topP := 0.9
	topK := int64(40)
	freqPen := 0.1
	presPen := 0.2
	cfg := map[string]any{
		"models": map[string]any{
			"large": map[string]any{
				"provider":          "openai",
				"model":             "gpt-5",
				"reasoning_effort":  "high",
				"think":             true,
				"max_tokens":        32000,
				"temperature":       temp,
				"top_p":             topP,
				"top_k":             topK,
				"frequency_penalty": freqPen,
				"presence_penalty":  presPen,
				"provider_options":  map[string]any{"service_tier": "priority"},
			},
		},
		"providers": map[string]any{
			"openai": map[string]any{
				"id": "openai", "name": "OpenAI",
				"models": []any{
					map[string]any{
						"id":                 "gpt-5",
						"name":               "GPT-5",
						"context_window":     400000,
						"default_max_tokens": 128000,
						"reasoning": map[string]any{
							"thinking":             "toggleable",
							"default_effort_level": "medium",
							"effort_levels": []any{
								map[string]any{"value": "low", "display": "Low"},
								map[string]any{"value": "medium", "display": "Medium"},
								map[string]any{"value": "high", "display": "High"},
							},
						},
					},
				},
			},
		},
	}

	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/config": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, cfg)
		},
	})

	models, err := ws.Models(t.Context())
	require.NoError(t, err)
	require.Equal(t, crush.SelectedModel{
		Provider:         "openai",
		Model:            "gpt-5",
		ReasoningEffort:  "high",
		Think:            true,
		MaxTokens:        32000,
		Temperature:      &temp,
		TopP:             &topP,
		TopK:             &topK,
		FrequencyPenalty: &freqPen,
		PresencePenalty:  &presPen,
		ProviderOptions:  map[string]any{"service_tier": "priority"},
	}, models.Current)
	require.Len(t, models.Available, 1)
	require.Equal(t, int64(128000), models.Available[0].DefaultMaxTokens)
	require.Equal(t, crush.Reasoning{
		Thinking:           crush.ThinkingToggleable,
		DefaultEffortLevel: "medium",
		EffortLevels: []crush.EffortLevel{
			{Value: "low", Display: "Low"},
			{Value: "medium", Display: "Medium"},
			{Value: "high", Display: "High"},
		},
	}, models.Available[0].Reasoning)
}

func TestSessionModelAndSetSessionModelPreserveSelectedModelFields(t *testing.T) {
	temp := 0.0
	topP := 0.95
	topK := int64(32)
	freqPen := 0.25
	presPen := 0.5
	sel := crush.SelectedModel{
		Provider:         "anthropic",
		Model:            "claude-sonnet-4-6",
		ReasoningEffort:  "high",
		Think:            true,
		MaxTokens:        64000,
		Temperature:      &temp,
		TopP:             &topP,
		TopK:             &topK,
		FrequencyPenalty: &freqPen,
		PresencePenalty:  &presPen,
		ProviderOptions:  map[string]any{"beta": "interleaved"},
	}

	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/agent/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{
				"id": r.PathValue("sid"), "is_busy": false,
				"model": map[string]any{
					"id": "claude-sonnet-4-6", "name": "Claude Sonnet 4.6", "context_window": 200000,
					"default_max_tokens": 64000,
					"capabilities":       map[string]any{"vision": true},
					"reasoning":          map[string]any{"thinking": "toggleable"},
				},
				"model_cfg": sel,
			})
		},
		"POST /v1/workspaces/ws-1/agent/sessions/{sid}/model": func(http.ResponseWriter, *http.Request) {},
	})

	active, err := ws.SessionModel(t.Context(), "sess-1")
	require.NoError(t, err)
	require.Equal(t, sel, active.Selected)
	require.Equal(t, crush.ThinkingToggleable, active.Model.Reasoning.Thinking)
	require.Equal(t, int64(64000), active.Model.DefaultMaxTokens)

	require.NoError(t, ws.SetSessionModel(t.Context(), "sess-1", sel))
	require.Equal(t, map[string]any{
		"model": map[string]any{
			"provider":          "anthropic",
			"model":             "claude-sonnet-4-6",
			"reasoning_effort":  "high",
			"think":             true,
			"max_tokens":        float64(64000),
			"temperature":       float64(0),
			"top_p":             0.95,
			"top_k":             float64(32),
			"frequency_penalty": 0.25,
			"presence_penalty":  0.5,
			"provider_options":  map[string]any{"beta": "interleaved"},
		},
	}, srv.last().Body)
}

func TestReasoningCanReason(t *testing.T) {
	require.True(t, (crush.Reasoning{Thinking: crush.ThinkingAlways}).CanReason())
	require.True(t, (crush.Reasoning{Thinking: crush.ThinkingToggleable}).CanReason())
	require.False(t, (crush.Reasoning{Thinking: crush.ThinkingNever}).CanReason())
	require.False(t, (crush.Reasoning{}).CanReason())
}

func TestSetSessionModelWritesBackMembersItDoesNotName(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/agent/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{
				"id":    r.PathValue("sid"),
				"model": map[string]any{"id": "m", "name": "M"},
				"model_cfg": map[string]any{
					"provider": "p", "model": "m", "reasoning_effort": "high",
					"future_knob": map[string]any{"depth": 3},
				},
			})
		},
		"POST /v1/workspaces/ws-1/agent/sessions/{sid}/model": func(http.ResponseWriter, *http.Request) {},
	})

	active, err := ws.SessionModel(t.Context(), "sess-1")
	require.NoError(t, err)
	active.Selected.ReasoningEffort = "low"
	require.NoError(t, ws.SetSessionModel(t.Context(), "sess-1", active.Selected))

	require.Equal(t, map[string]any{
		"model": map[string]any{
			"provider": "p", "model": "m", "reasoning_effort": "low",
			"future_knob": map[string]any{"depth": float64(3)},
		},
	}, srv.last().Body)
}
