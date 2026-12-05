package crush

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

// ModelRef names a model by provider and model ID, as Crush's config does.
type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Model is a model offered by a configured provider.
type Model struct {
	Provider     string
	ProviderName string
	ID           string
	Name         string
	Vision       bool  // the model accepts images
	Window       int64 // context window in tokens; 0 when Crush does not know it
}

// Models is the workspace's large model, the default a session follows, and
// the models a session may switch to.
type Models struct {
	Current   ModelRef
	Available []Model
}

// CurrentModel returns the offered model that is the current one, and false
// when Crush does not offer it.
func (m Models) CurrentModel() (Model, bool) {
	i := slices.IndexFunc(m.Available, func(a Model) bool {
		return a.Provider == m.Current.Provider && a.ID == m.Current.Model
	})
	if i < 0 {
		return Model{}, false
	}
	return m.Available[i], true
}

// workspaceConfig is the part of GET /config the bridge reads. The full
// document carries credentials, so nothing else is decoded.
type workspaceConfig struct {
	Models    map[string]ModelRef `json:"models"`
	Providers map[string]struct {
		Name    string `json:"name"`
		Disable bool   `json:"disable"`
		Models  []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			ContextWindow int64  `json:"context_window"`
			Capabilities  struct {
				Vision bool `json:"vision"`
			} `json:"capabilities"`
		} `json:"models"`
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
			out.Available = append(out.Available, Model{Provider: id, ProviderName: p.Name, ID: m.ID, Name: m.Name, Vision: m.Capabilities.Vision, Window: m.ContextWindow})
		}
	}
	return out, nil
}

// SessionModel returns the model a session's next turn runs on: its pin, else
// its last reply's model, else the workspace's large model. It is zero when
// Crush has no agent or cannot build the model. ProviderName is not reported.
func (w *Workspace) SessionModel(ctx context.Context, sessionID string) (Model, error) {
	var out struct {
		Model struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			ContextWindow int64  `json:"context_window"`
			Capabilities  struct {
				Vision bool `json:"vision"`
			} `json:"capabilities"`
		} `json:"model"`
		Selected ModelRef `json:"model_cfg"`
	}
	if err := w.c.do(ctx, http.MethodGet, w.path("/agent/sessions/"+url.PathEscape(sessionID)), nil, &out); err != nil {
		return Model{}, fmt.Errorf("session model: %w", err)
	}
	if out.Selected.Model == "" {
		return Model{}, nil
	}
	m := out.Model
	return Model{Provider: out.Selected.Provider, ID: out.Selected.Model, Name: m.Name, Vision: m.Capabilities.Vision, Window: m.ContextWindow}, nil
}

// SetSessionModel pins a session to m from its next turn on, leaving the
// workspace's models, which other sessions follow, unchanged. Crush holds the
// pin in memory; a restarted server falls back to the last reply's model.
func (w *Workspace) SetSessionModel(ctx context.Context, sessionID string, m ModelRef) error {
	body := struct {
		Model ModelRef `json:"model"`
	}{m}
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/sessions/"+url.PathEscape(sessionID)+"/model"), body, nil); err != nil {
		return fmt.Errorf("set session model: %w", err)
	}
	return nil
}

// SetMainAgent switches the workspace's active agent, "coder" or "plan". The
// server holds the choice in memory for the whole workspace, offers no way to
// read it back, and starts on "coder". It returns ErrBusy while a turn runs.
func (w *Workspace) SetMainAgent(ctx context.Context, agentID string) error {
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/main"), map[string]string{"agent_id": agentID}, nil); err != nil {
		return fmt.Errorf("set main agent: %w", err)
	}
	return nil
}
