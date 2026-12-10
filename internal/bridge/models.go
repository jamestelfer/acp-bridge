package bridge

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// Config option IDs advertised by the bridge, displayed in order:
// model, thought_level (when configurable for the active model), mode.
const (
	modelConfigID        acp.SessionConfigId = "model"
	thoughtLevelConfigID acp.SessionConfigId = "thought_level"
)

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

// formatEffortLevel turns a raw effort value into a display label when Crush's
// catalogue omits Display, matching Crush's TUI formatting.
func formatEffortLevel(effort string) string {
	if effort == "xhigh" {
		return "X-High"
	}
	r, size := utf8.DecodeRuneInString(effort)
	if r == utf8.RuneError && size <= 1 {
		return effort
	}
	return string(unicode.ToTitle(r)) + effort[size:]
}

// modelConfigOption describes a session's model choice as an ACP select option.
// It returns false when Crush offers no models.
func modelConfigOption(models crush.Models) (acp.SessionConfigOption, bool) {
	if len(models.Available) == 0 {
		return acp.SessionConfigOption{}, false
	}

	choices := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(models.Available)+1)
	curRef := models.Current.Ref()
	found := false
	for i := range models.Available {
		m := &models.Available[i]
		ref := crush.ModelRef{Provider: m.Provider, Model: m.ID}
		choice := acp.SessionConfigSelectOption{Value: modelValue(ref), Name: cmp.Or(m.Name, m.ID)}
		if m.ProviderName != "" {
			desc := m.ProviderName
			choice.Description = &desc
		}
		choices = append(choices, choice)
		found = found || ref == curRef
	}
	// ACP requires the current value to be one of the options.
	current := modelValue(curRef)
	switch {
	case curRef.Model == "":
		current = choices[0].Value // Crush has no model set; show the first it offers
	case !found:
		choices = append(choices, acp.SessionConfigSelectOption{Value: current, Name: curRef.Model})
	}

	opt := acp.NewSessionConfigOptionSelect(current, acp.SessionConfigSelectOptions{Ungrouped: &choices})
	category := acp.SessionConfigOptionCategoryModel
	description := "The model Crush uses for this session. Changing it affects only this session, from its next turn."
	opt.Select.Id = modelConfigID
	opt.Select.Name = "Model"
	opt.Select.Category = &category
	opt.Select.Description = &description
	return opt, true
}

// thoughtLevelOption describes the active model's configurable reasoning or
// thinking setting. It is omitted when the model does not reason or when
// thinking is always on with no selectable effort levels.
func thoughtLevelOption(current crush.Model, sel crush.SelectedModel, caps clientCaps) (acp.SessionConfigOption, bool) {
	if !current.Reasoning.CanReason() {
		return acp.SessionConfigOption{}, false
	}
	category := acp.SessionConfigOptionCategoryThoughtLevel
	if levels := current.Reasoning.EffortLevels; len(levels) > 0 {
		choices := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(levels)+1)
		curVal := cmp.Or(sel.ReasoningEffort, current.Reasoning.DefaultEffortLevel)
		found := false
		for _, l := range levels {
			choices = append(choices, acp.SessionConfigSelectOption{
				Value: acp.SessionConfigValueId(l.Value),
				Name:  cmp.Or(l.Display, formatEffortLevel(l.Value)),
			})
			if l.Value == curVal {
				found = true
			}
		}
		// ACP requires the current value to be one of the options.
		currentVal := acp.SessionConfigValueId(curVal)
		switch {
		case curVal == "":
			currentVal = choices[0].Value
		case !found:
			choices = append(choices, acp.SessionConfigSelectOption{
				Value: currentVal,
				Name:  formatEffortLevel(curVal),
			})
		}
		opt := acp.NewSessionConfigOptionSelect(currentVal, acp.SessionConfigSelectOptions{Ungrouped: &choices})
		description := "The reasoning effort Crush uses for this session. Changing it affects only this session, from its next turn."
		opt.Select.Id = thoughtLevelConfigID
		opt.Select.Name = "Reasoning Effort"
		opt.Select.Category = &category
		opt.Select.Description = &description
		return opt, true
	}
	if current.Reasoning.Thinking != crush.ThinkingToggleable {
		return acp.SessionConfigOption{}, false
	}
	description := "Whether Crush enables thinking for this session. Changing it affects only this session, from its next turn."
	if caps.configBoolean {
		opt := acp.NewSessionConfigOptionBoolean(sel.Think)
		opt.Boolean.Id = thoughtLevelConfigID
		opt.Boolean.Name = "Thinking"
		opt.Boolean.Category = &category
		opt.Boolean.Description = &description
		return opt, true
	}
	choices := acp.SessionConfigSelectOptionsUngrouped{
		{Value: "off", Name: "Off"},
		{Value: "on", Name: "On"},
	}
	currentVal := acp.SessionConfigValueId("off")
	if sel.Think {
		currentVal = "on"
	}
	opt := acp.NewSessionConfigOptionSelect(currentVal, acp.SessionConfigSelectOptions{Ungrouped: &choices})
	opt.Select.Id = thoughtLevelConfigID
	opt.Select.Name = "Thinking"
	opt.Select.Category = &category
	opt.Select.Description = &description
	return opt, true
}

// nonModeOptions builds the per-session config options (model and, when
// configurable for the active model, thought_level).
func nonModeOptions(models crush.Models, current crush.Model, hasCurrent bool, caps clientCaps) []acp.SessionConfigOption {
	var opts []acp.SessionConfigOption
	if opt, ok := modelConfigOption(models); ok {
		opts = append(opts, opt)
	}
	if hasCurrent {
		if opt, ok := thoughtLevelOption(current, models.Current, caps); ok {
			opts = append(opts, opt)
		}
	}
	return opts
}

// sessionModel returns models with the session's selection as Current, and the
// model that selection runs on: the one Crush offers, else the one Crush
// reports for the session, such as a pin to a model that a changed
// configuration no longer lists. ok is false when neither is known.
func sessionModel(ctx context.Context, backend Backend, sid string, models crush.Models) (crush.Models, crush.Model, bool, error) {
	running, err := backend.SessionModel(ctx, sid)
	if err != nil {
		return models, crush.Model{}, false, err
	}
	if running.Selected.Model == "" {
		m, ok := models.CurrentModel()
		return models, m, ok, nil
	}
	models.Current = running.Selected
	if m, ok := models.CurrentModel(); ok {
		return models, m, true, nil
	}
	return models, running.Model, true, nil
}

// withSessionModel is sessionModel for display: a session whose model cannot
// be read is shown the directory's default, which a session with no replies
// follows.
func (a *Agent) withSessionModel(ctx context.Context, backend Backend, sid string, models crush.Models) (crush.Models, crush.Model, bool) {
	read, m, ok, err := sessionModel(ctx, backend, sid, models)
	if err != nil {
		a.log.WarnContext(ctx, "session model not read; showing the directory's default", "session_id", sid, "error", err)
		m, ok = models.CurrentModel()
		return models, m, ok
	}
	return read, m, ok
}

// readBack returns the session's selection after a change wrote next for the
// model current. When Crush cannot say, it is next, which Crush accepted.
func (a *Agent) readBack(ctx context.Context, backend Backend, sid string, models crush.Models, next crush.SelectedModel, current crush.Model) (crush.Models, crush.Model, bool) {
	models.Current = next
	read, m, ok, err := sessionModel(ctx, backend, sid, models)
	if err != nil {
		a.log.WarnContext(ctx, "session model not read back; showing the selection written", "session_id", sid, "error", err)
		return models, current, true
	}
	return read, m, ok
}

// sessionConfig reads the models for a session the editor attaches to, records
// the session's context window and per-session config options, and returns the
// full configOptions slice (model, thought_level when applicable, and mode). A
// failure to list the models is logged and leaves the session with only mode.
func (a *Agent) sessionConfig(ctx context.Context, backend Backend, sid string, mode acp.SessionModeId) []acp.SessionConfigOption {
	return append(a.recordNonModeConfig(ctx, backend, sid), modeConfigOption(mode))
}

// recordNonModeConfig reads the session's model and thought_level options,
// records them and the session's context window, and returns them. A failure to
// list the models is logged and leaves the session with none.
func (a *Agent) recordNonModeConfig(ctx context.Context, backend Backend, sid string) []acp.SessionConfigOption {
	s := a.session(sid)
	if s != nil {
		s.selMu.Lock()
		defer s.selMu.Unlock()
	}
	models, err := backend.Models(ctx)
	if err != nil {
		a.log.WarnContext(ctx, "crush models not listed", "session_id", sid, "error", err)
		if s != nil {
			s.setNonModeConfig(nil)
		}
		return nil
	}
	models, current, hasCurrent := a.withSessionModel(ctx, backend, sid, models)
	a.noteWindow(ctx, sid, current.Window)
	a.warnUnusableModel(ctx, sid, models)
	nonMode := nonModeOptions(models, current, hasCurrent, a.clientCaps())
	if s != nil {
		s.setNonModeConfig(nonMode)
	}
	return nonMode
}

// answerSelection records the session's options after a model or thought_level
// change and returns them, with the directory's mode, for the response.
func (a *Agent) answerSelection(s *session, nonMode []acp.SessionConfigOption) acp.SetSessionConfigOptionResponse {
	s.setNonModeConfig(nonMode)
	return acp.SetSessionConfigOptionResponse{
		ConfigOptions: append(nonMode, modeConfigOption(a.currentMode(s.cwd))),
	}
}

// SetSessionConfigOption updates a session's model, thought_level, or workspace
// mode. Model and thought_level changes affect only this session from its next
// turn on; mode changes apply to the whole workspace and keep legacy modes
// synchronized.
func (a *Agent) SetSessionConfigOption(ctx context.Context, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	var sid acp.SessionId
	var configID acp.SessionConfigId
	switch {
	case req.ValueId != nil:
		ctx = a.adopt(ctx, req.ValueId.Meta)
		sid, configID = req.ValueId.SessionId, req.ValueId.ConfigId
	case req.Boolean != nil:
		ctx = a.adopt(ctx, req.Boolean.Meta)
		sid, configID = req.Boolean.SessionId, req.Boolean.ConfigId
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "missing config option parameters",
		})
	}

	switch configID {
	case modelConfigID:
		return a.setModelOption(ctx, sid, req)
	case thoughtLevelConfigID:
		return a.setThoughtLevelOption(ctx, sid, req)
	case modeConfigID:
		return a.setModeOption(ctx, sid, req)
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("unknown config option %q", configID),
		})
	}
}

func (a *Agent) setModelOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "model option expects a string value",
		})
	}
	s, err := a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	be := a.backend(s.cwd)
	s.selMu.Lock()
	defer s.selMu.Unlock()

	models, err := be.Models(ctx)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	ref, ok := parseModelValue(req.ValueId.Value)
	target, offered := models.Model(ref)
	if !ok || !offered {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush does not offer model %q", req.ValueId.Value),
		})
	}

	models, _, _, err = sessionModel(ctx, be, string(sid), models)
	if err != nil {
		a.log.ErrorContext(ctx, "model change failed", "session_id", string(sid), "model", string(req.ValueId.Value), "error", err)
		return acp.SetSessionConfigOptionResponse{}, err
	}
	var next crush.SelectedModel
	if models.Current.Ref() == ref {
		next = models.Current
	} else {
		next = crush.SelectedModel{
			Provider:  ref.Provider,
			Model:     ref.Model,
			MaxTokens: target.DefaultMaxTokens,
		}
		if target.Reasoning.CanReason() {
			next.ReasoningEffort = target.Reasoning.DefaultEffortLevel
		}
	}

	if err := be.SetSessionModel(ctx, string(sid), next); err != nil {
		a.log.ErrorContext(ctx, "model change failed", "session_id", string(sid), "model", string(req.ValueId.Value), "error", err)
		return acp.SetSessionConfigOptionResponse{}, err
	}
	a.log.InfoContext(ctx, "model changed", "session_id", string(sid), "model", string(req.ValueId.Value))

	models, current, hasCurrent := a.readBack(ctx, be, string(sid), models, next, target)
	a.noteWindow(ctx, string(sid), current.Window)
	return a.answerSelection(s, nonModeOptions(models, current, hasCurrent, a.clientCaps())), nil
}

func (a *Agent) setThoughtLevelOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	s, err := a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	be := a.backend(s.cwd)
	s.selMu.Lock()
	defer s.selMu.Unlock()

	models, err := be.Models(ctx)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	models, current, hasCurrent, err := sessionModel(ctx, be, string(sid), models)
	if err != nil {
		a.log.ErrorContext(ctx, "thought level change failed", "session_id", string(sid), "error", err)
		return acp.SetSessionConfigOptionResponse{}, err
	}
	if !hasCurrent || !current.Reasoning.CanReason() {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "current model does not support reasoning",
		})
	}

	next := models.Current
	next.Provider = current.Provider
	next.Model = current.ID

	switch {
	case len(current.Reasoning.EffortLevels) > 0:
		if req.ValueId == nil {
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
				"error": "thought_level expects an effort level value",
			})
		}
		val := string(req.ValueId.Value)
		valid := slices.ContainsFunc(current.Reasoning.EffortLevels, func(l crush.EffortLevel) bool {
			return l.Value == val
		})
		if !valid {
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
				"error": fmt.Sprintf("model %q does not support thought level %q", current.ID, val),
			})
		}
		next.ReasoningEffort = val
	case current.Reasoning.Thinking == crush.ThinkingToggleable:
		switch {
		case req.Boolean != nil:
			next.Think = req.Boolean.Value
		case req.ValueId != nil:
			switch req.ValueId.Value {
			case "on":
				next.Think = true
			case "off":
				next.Think = false
			default:
				return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
					"error": fmt.Sprintf("invalid thought level %q; expected \"on\" or \"off\"", req.ValueId.Value),
				})
			}
		}
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "current model thinking cannot be changed",
		})
	}

	if err := be.SetSessionModel(ctx, string(sid), next); err != nil {
		a.log.ErrorContext(ctx, "thought level change failed", "session_id", string(sid), "model", string(modelValue(next.Ref())), "error", err)
		return acp.SetSessionConfigOptionResponse{}, err
	}
	a.log.InfoContext(ctx, "thought level changed", "session_id", string(sid), "model", string(modelValue(next.Ref())),
		"reasoning_effort", next.ReasoningEffort, "think", next.Think)

	models, current, hasCurrent = a.readBack(ctx, be, string(sid), models, next, current)
	return a.answerSelection(s, nonModeOptions(models, current, hasCurrent, a.clientCaps())), nil
}

func (a *Agent) setModeOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "mode option expects a string value",
		})
	}
	mode := acp.SessionModeId(req.ValueId.Value)
	if err := a.applyMode(ctx, sid, mode, true); err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	s, err := a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	nonMode := a.recordNonModeConfig(ctx, a.backend(s.cwd), string(sid))
	// The mode is read after Crush's models: another change may have replaced
	// this one meanwhile, and the response must not undo it.
	return acp.SetSessionConfigOptionResponse{
		ConfigOptions: append(nonMode, modeConfigOption(a.currentMode(s.cwd))),
	}, nil
}
