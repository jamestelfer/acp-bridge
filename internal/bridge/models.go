package bridge

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// modelConfigID identifies the model selector among a session's config
// options.
const modelConfigID acp.SessionConfigId = "model"

// modelValue is the selector value for a model: "provider/model". Provider IDs
// contain no slash, so the first one separates the parts.
func modelValue(m crush.ModelRef) acp.SessionConfigValueId {
	return acp.SessionConfigValueId(m.Provider + "/" + m.Model)
}

func parseModelValue(v acp.SessionConfigValueId) (crush.ModelRef, bool) {
	provider, model, ok := strings.Cut(string(v), "/")
	if !ok || provider == "" || model == "" {
		return crush.ModelRef{}, false
	}
	return crush.ModelRef{Provider: provider, Model: model}, true
}

// configOptions describes a session's model choice as ACP config options, with
// models.Current as the session's model. It returns none when Crush offers no
// models.
func configOptions(models crush.Models) []acp.SessionConfigOption {
	if len(models.Available) == 0 {
		return nil
	}

	choices := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(models.Available)+1)
	found := false
	for _, m := range models.Available {
		ref := crush.ModelRef{Provider: m.Provider, Model: m.ID}
		choice := acp.SessionConfigSelectOption{Value: modelValue(ref), Name: cmp.Or(m.Name, m.ID)}
		if m.ProviderName != "" {
			choice.Description = &m.ProviderName
		}
		choices = append(choices, choice)
		found = found || ref == models.Current
	}
	// ACP requires the current value to be one of the options.
	current := modelValue(models.Current)
	switch {
	case models.Current.Model == "":
		current = choices[0].Value // Crush has no model set; show the first it offers
	case !found:
		choices = append(choices, acp.SessionConfigSelectOption{Value: current, Name: models.Current.Model})
	}

	opt := acp.NewSessionConfigOptionSelect(current, acp.SessionConfigSelectOptions{Ungrouped: &choices})
	category := acp.SessionConfigOptionCategoryModel
	description := "The model Crush uses for this session. Changing it affects only this session, from its next turn."
	opt.Select.Id = modelConfigID
	opt.Select.Name = "Model"
	opt.Select.Category = &category
	opt.Select.Description = &description
	return []acp.SessionConfigOption{opt}
}

// withSessionModel returns models with the session's model as Current, and
// that model when Crush offers it. A session whose model cannot be read is
// shown the directory's default, which a session with no replies follows.
func (a *Agent) withSessionModel(ctx context.Context, backend Backend, sid string, models crush.Models) (crush.Models, crush.Model, bool) {
	running, err := backend.SessionModel(ctx, sid)
	if err != nil {
		a.log.WarnContext(ctx, "session model not read; showing the directory's default", "session_id", sid, "error", err)
	}
	if running.ID != "" {
		models.Current = crush.ModelRef{Provider: running.Provider, Model: running.ID}
	}
	m, ok := models.CurrentModel()
	return models, m, ok
}

// sessionConfig reads the models for a session the editor attaches to, and
// records the session's context window, reporting usage again when it changed.
// A failure to list the models is logged and leaves the session without a
// model selector.
func (a *Agent) sessionConfig(ctx context.Context, backend Backend, sid string) []acp.SessionConfigOption {
	models, err := backend.Models(ctx)
	if err != nil {
		a.log.WarnContext(ctx, "crush models not listed", "session_id", sid, "error", err)
		return nil
	}
	models, current, _ := a.withSessionModel(ctx, backend, sid, models)
	a.noteWindow(ctx, sid, current.Window)
	a.warnUnusableModel(ctx, sid, models)
	return configOptions(models)
}

// SetSessionConfigOption switches the session's model in Crush from its next
// turn on. Other sessions and the directory's default model are unchanged.
func (a *Agent) SetSessionConfigOption(ctx context.Context, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	set := req.ValueId
	if set != nil {
		ctx = a.adopt(ctx, set.Meta)
	} else if req.Boolean != nil {
		ctx = a.adopt(ctx, req.Boolean.Meta)
	}
	if set == nil || set.ConfigId != modelConfigID {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{"error": "only the model option can be set"})
	}
	sid := string(set.SessionId)
	s, err := a.lookup(set.SessionId)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	be := a.backend(s.cwd)

	models, err := be.Models(ctx)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	ref, ok := parseModelValue(set.Value)
	if !ok || !offered(models, ref) {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush does not offer model %q", set.Value),
		})
	}

	if err := be.SetSessionModel(ctx, sid, ref); err != nil {
		a.log.ErrorContext(ctx, "model change failed", "session_id", sid, "model", string(set.Value), "error", err)
		return acp.SetSessionConfigOptionResponse{}, err
	}
	a.log.InfoContext(ctx, "model changed", "session_id", sid, "model", string(set.Value))

	models, current, _ := a.withSessionModel(ctx, be, sid, models)
	a.noteWindow(ctx, sid, current.Window)
	return acp.SetSessionConfigOptionResponse{ConfigOptions: configOptions(models)}, nil
}

func offered(models crush.Models, ref crush.ModelRef) bool {
	for _, m := range models.Available {
		if m.Provider == ref.Provider && m.ID == ref.Model {
			return true
		}
	}
	return false
}
