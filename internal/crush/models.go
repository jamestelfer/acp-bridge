package crush

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

// ThinkingMode describes whether and how a model reasons, matching
// catwalk.ThinkingMode.
type ThinkingMode string

const (
	ThinkingAlways     ThinkingMode = "always"
	ThinkingNever      ThinkingMode = "never"
	ThinkingToggleable ThinkingMode = "toggleable"
)

// EffortLevel is one selectable reasoning effort level of a model.
type EffortLevel struct {
	Value   string `json:"value"`
	Display string `json:"display,omitzero"`
}

// Reasoning describes a model's reasoning capabilities from Crush's config.
type Reasoning struct {
	Thinking           ThinkingMode  `json:"thinking,omitzero"`
	EffortLevels       []EffortLevel `json:"effort_levels,omitzero"`
	DefaultEffortLevel string        `json:"default_effort_level,omitzero"`
}

// CanReason reports whether the model supports reasoning.
func (r Reasoning) CanReason() bool {
	return r.Thinking != "" && r.Thinking != ThinkingNever
}

// ModelRef names a model by provider and model ID, as Crush's config does.
type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// SelectedModel is Crush's config.SelectedModel: a model choice together with
// its reasoning settings and optional generation overrides.
type SelectedModel struct {
	Provider         string         `json:"provider"`
	Model            string         `json:"model"`
	ReasoningEffort  string         `json:"reasoning_effort,omitzero"`
	Think            bool           `json:"think,omitzero"`
	MaxTokens        int64          `json:"max_tokens,omitzero"`
	Temperature      *float64       `json:"temperature,omitzero"`
	TopP             *float64       `json:"top_p,omitzero"`
	TopK             *int64         `json:"top_k,omitzero"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitzero"`
	PresencePenalty  *float64       `json:"presence_penalty,omitzero"`
	ProviderOptions  map[string]any `json:"provider_options,omitempty"`
	// Extra holds the members Crush sends that this struct does not name, so
	// pinning a selection writes back what a newer Crush added.
	Extra map[string]jsontext.Value `json:",embed"`
}

// Ref returns the provider and model ID of s.
func (s SelectedModel) Ref() ModelRef {
	return ModelRef{Provider: s.Provider, Model: s.Model}
}

// Model is a model offered by a configured provider.
type Model struct {
	Provider         string
	ProviderName     string
	ID               string
	Name             string
	Vision           bool      // the model accepts images, and Crush sends it PDFs
	Audio            bool      // the model accepts audio
	Window           int64     // context window in tokens; 0 when Crush does not know it
	DefaultMaxTokens int64     // default max tokens; 0 when Crush does not report it
	Reasoning        Reasoning // reasoning capabilities
}

// ActiveModel is the model and selection a session's next turn runs on.
type ActiveModel struct {
	Model    Model
	Selected SelectedModel
}

// Models is the workspace's large model selection, the default a session
// follows, and the models a session may switch to.
type Models struct {
	Current   SelectedModel
	Available []Model
}

// CurrentModel returns the offered model that is the current one, and false
// when Crush does not offer it.
func (m Models) CurrentModel() (Model, bool) {
	return m.Model(m.Current.Ref())
}

// Model returns the offered model matching ref, and false when Crush does not
// offer it.
func (m Models) Model(ref ModelRef) (Model, bool) {
	i := slices.IndexFunc(m.Available, func(a Model) bool {
		return a.Provider == ref.Provider && a.ID == ref.Model
	})
	if i < 0 {
		return Model{}, false
	}
	return m.Available[i], true
}

// catwalkModel is the part of a Crush catwalk.Model the bridge reads.
type catwalkModel struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	ContextWindow    int64  `json:"context_window"`
	DefaultMaxTokens int64  `json:"default_max_tokens"`
	Capabilities     struct {
		Vision bool `json:"vision"`
		Audio  bool `json:"audio"`
	} `json:"capabilities"`
	Reasoning Reasoning `json:"reasoning"`
}

func (m catwalkModel) toModel(provider, providerName string) Model {
	return Model{
		Provider:         provider,
		ProviderName:     providerName,
		ID:               m.ID,
		Name:             m.Name,
		Vision:           m.Capabilities.Vision,
		Audio:            m.Capabilities.Audio,
		Window:           m.ContextWindow,
		DefaultMaxTokens: m.DefaultMaxTokens,
		Reasoning:        m.Reasoning,
	}
}

// workspaceConfig is the part of GET /config the bridge reads. The full
// document carries credentials, so nothing else is decoded.
type workspaceConfig struct {
	Models    map[string]SelectedModel `json:"models"`
	Providers map[string]struct {
		Name    string         `json:"name"`
		Disable bool           `json:"disable"`
		Models  []catwalkModel `json:"models"`
	} `json:"providers"`
}

func (w *Workspace) config(ctx context.Context) (workspaceConfig, error) {
	var cfg workspaceConfig
	err := w.c.do(ctx, http.MethodGet, w.path("/config"), nil, &cfg)
	return cfg, err
}

// Models returns the models of every enabled provider, sorted by provider ID
// with each provider's own model order kept, and the current large model.
func (w *Workspace) Models(ctx context.Context) (Models, error) {
	cfg, err := w.config(ctx)
	if err != nil {
		return Models{}, fmt.Errorf("models: %w", err)
	}

	ids := make([]string, 0, len(cfg.Providers))
	for id, p := range cfg.Providers {
		if !p.Disable {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, cmp.Compare)

	out := Models{Current: cfg.Models["large"]}
	for _, id := range ids {
		p := cfg.Providers[id]
		for _, m := range p.Models {
			out.Available = append(out.Available, m.toModel(id, p.Name))
		}
	}
	return out, nil
}

// SessionModel returns the model and selection a session's next turn runs on:
// its pin, else its last reply's model, else the workspace's large model. It is
// zero when Crush has no agent or cannot build the model. ProviderName is not
// reported.
func (w *Workspace) SessionModel(ctx context.Context, sessionID string) (ActiveModel, error) {
	var out struct {
		Model    catwalkModel  `json:"model"`
		Selected SelectedModel `json:"model_cfg"`
	}
	if err := w.c.do(ctx, http.MethodGet, w.path("/agent/sessions/"+url.PathEscape(sessionID)), nil, &out); err != nil {
		return ActiveModel{}, fmt.Errorf("session model: %w", err)
	}
	if out.Selected.Model == "" {
		return ActiveModel{}, nil
	}
	m := out.Model.toModel(out.Selected.Provider, "")
	m.ID = out.Selected.Model
	return ActiveModel{Model: m, Selected: out.Selected}, nil
}

// SetSessionModel pins a session to m from its next turn on, leaving the
// workspace's models, which other sessions follow, unchanged. Crush holds the
// pin in memory; a restarted server falls back to the last reply's model.
func (w *Workspace) SetSessionModel(ctx context.Context, sessionID string, m SelectedModel) error {
	body := struct {
		Model SelectedModel `json:"model"`
	}{m}
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/sessions/"+url.PathEscape(sessionID)+"/model"), body, nil); err != nil {
		return fmt.Errorf("set session model: %w", err)
	}
	return nil
}

// SetMainAgent switches the workspace's active agent, "coder" or "plan". The
// server holds the choice in memory for the whole workspace (MainAgent reads it).
// It returns ErrBusy while a turn runs.
func (w *Workspace) SetMainAgent(ctx context.Context, agentID string) error {
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/main"), map[string]string{"agent_id": agentID}, nil); err != nil {
		return fmt.Errorf("set main agent: %w", err)
	}
	return nil
}

// MainAgent returns the workspace's active agent, "coder" or "plan", whichever
// client set it. It is empty when Crush has no agent ready.
func (w *Workspace) MainAgent(ctx context.Context) (string, error) {
	var out struct {
		MainAgent string `json:"main_agent"`
	}
	if err := w.c.do(ctx, http.MethodGet, w.path("/agent"), nil, &out); err != nil {
		return "", fmt.Errorf("main agent: %w", err)
	}
	return out.MainAgent, nil
}
