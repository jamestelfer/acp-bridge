package bridge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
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

// reasoningEffortMeta is one selectable reasoning effort entry in a model's
// _meta.reasoningEfforts list (ADR 20).
type reasoningEffortMeta struct {
	ID      string `json:"id"`
	Value   string `json:"value"`
	Label   string `json:"label"`
	Default bool   `json:"default,omitempty"`
}

// sessionModelInfo is one entry in models.availableModels on session/new,
// session/load, and session/resume responses (ADR 20).
type sessionModelInfo struct {
	ModelID     string   `json:"modelId"`
	Name        string   `json:"name"`
	Description *string  `json:"description,omitempty"`
	Meta        acp.Meta `json:"_meta,omitempty"`
}

// sessionModelState is the unstable models object on session/new, session/load,
// and session/resume responses (ADR 20).
type sessionModelState struct {
	CurrentModelID  string             `json:"currentModelId"`
	AvailableModels []sessionModelInfo `json:"availableModels"`
}

// modelReasoningMeta returns the per-model reasoning metadata attached to
// models.availableModels entries and configOptions model choices (ADR 20).
func modelReasoningMeta(m crush.Model) acp.Meta {
	if !m.Reasoning.CanReason() {
		meta, _ := acp.NewMeta(map[string]any{
			"supportsReasoningEffort": false,
		})
		return meta
	}
	if levels := m.Reasoning.EffortLevels; len(levels) > 0 {
		efforts := make([]reasoningEffortMeta, 0, len(levels))
		def := m.Reasoning.DefaultEffortLevel
		for _, l := range levels {
			efforts = append(efforts, reasoningEffortMeta{
				ID:      l.Value,
				Value:   l.Value,
				Label:   cmp.Or(l.Display, formatEffortLevel(l.Value)),
				Default: def != "" && l.Value == def,
			})
		}
		values := map[string]any{
			"supportsReasoningEffort": true,
			"reasoningEfforts":        efforts,
		}
		if def != "" {
			values["reasoningEffort"] = def
		}
		meta, _ := acp.NewMeta(values)
		return meta
	}
	if m.Reasoning.Thinking == crush.ThinkingToggleable {
		meta, _ := acp.NewMeta(map[string]any{
			"supportsReasoningEffort": true,
			"reasoningEffort":         "off",
			"reasoningEfforts": []reasoningEffortMeta{
				{ID: "off", Value: "off", Label: "Off", Default: true},
				{ID: "on", Value: "on", Label: "On"},
			},
		})
		return meta
	}
	meta, _ := acp.NewMeta(map[string]any{
		"supportsReasoningEffort": false,
	})
	return meta
}

// modelDisplayName is the name the editor shows for a model. T3 Code shows only
// a model's name, so there it includes the provider (ADR 29).
func modelDisplayName(name, provider string, caps clientCaps) string {
	if !caps.providerInName || provider == "" {
		return name
	}
	return name + " (" + provider + ")"
}

// sessionModelsState builds the unstable models object from Crush's model list.
// It returns nil when Crush offers no models.
func sessionModelsState(models crush.Models, caps clientCaps) *sessionModelState {
	if len(models.Available) == 0 {
		return nil
	}
	available := make([]sessionModelInfo, 0, len(models.Available)+1)
	curRef := models.Current.Ref()
	found := false
	for i := range models.Available {
		m := &models.Available[i]
		ref := crush.ModelRef{Provider: m.Provider, Model: m.ID}
		info := sessionModelInfo{
			ModelID: string(modelValue(ref)),
			Name:    modelDisplayName(cmp.Or(m.Name, m.ID), cmp.Or(m.ProviderName, m.Provider), caps),
			Meta:    modelReasoningMeta(*m),
		}
		if m.ProviderName != "" {
			desc := m.ProviderName
			info.Description = &desc
		}
		available = append(available, info)
		found = found || ref == curRef
	}
	current := string(modelValue(curRef))
	switch {
	case curRef.Model == "":
		current = available[0].ModelID
	case !found:
		available = append(available, sessionModelInfo{
			ModelID: current,
			Name:    modelDisplayName(curRef.Model, curRef.Provider, caps),
		})
	}
	return &sessionModelState{
		CurrentModelID:  current,
		AvailableModels: available,
	}
}

// modelConfigOption describes a session's model choice as an ACP select option.
// It returns false when Crush offers no models.
func modelConfigOption(models crush.Models, caps clientCaps) (acp.SessionConfigOption, bool) {
	if len(models.Available) == 0 {
		return acp.SessionConfigOption{}, false
	}

	choices := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(models.Available)+1)
	curRef := models.Current.Ref()
	found := false
	for i := range models.Available {
		m := &models.Available[i]
		ref := crush.ModelRef{Provider: m.Provider, Model: m.ID}
		choice := acp.SessionConfigSelectOption{
			Value: modelValue(ref),
			Name:  modelDisplayName(cmp.Or(m.Name, m.ID), cmp.Or(m.ProviderName, m.Provider), caps),
			Meta:  modelReasoningMeta(*m),
		}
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
		choices = append(choices, acp.SessionConfigSelectOption{Value: current, Name: modelDisplayName(curRef.Model, curRef.Provider, caps)})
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
	if opt, ok := modelConfigOption(models, caps); ok {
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
// follows. fromCrush is false then.
func (c *dirConfig) withSessionModel(ctx context.Context, backend Backend, sid string, models crush.Models) (_ crush.Models, _ crush.Model, ok, fromCrush bool) {
	read, m, ok, err := sessionModel(ctx, backend, sid, models)
	if err != nil {
		c.a.log.WarnContext(ctx, "session model not read; showing the directory's default", "session_id", sid, "error", err)
		m, ok = models.CurrentModel()
		return models, m, ok, false
	}
	return read, m, ok, true
}

// observePin records sel, the selection Crush reported for a session the
// bridge holds a pin for, as that pin when they differ: another client
// pinned the session, and a restart must restore its choice, not the
// bridge's older one. A read while the pin is due to be restored shows
// Crush's fallback, so it is ignored. s.selMu must be held.
func observePin(s *session, sel crush.SelectedModel) {
	pin := s.pin.Load()
	if pin == nil || s.restoreDue.Load() || sel.Model == "" || reflect.DeepEqual(*pin, sel) {
		return
	}
	s.pin.Store(&sel)
}

// readBack returns the session's selection after a change wrote next for the
// model current. When Crush cannot say, it is next, which Crush accepted.
func (c *dirConfig) readBack(ctx context.Context, backend Backend, sid string, models crush.Models, next crush.SelectedModel, current crush.Model) (crush.Models, crush.Model, bool) {
	models.Current = next
	read, m, ok, err := sessionModel(ctx, backend, sid, models)
	if err != nil {
		c.a.log.WarnContext(ctx, "session model not read back; showing the selection written", "session_id", sid, "error", err)
		return models, current, true
	}
	return read, m, ok
}

// sessionConfigResult holds the configOptions and unstable models state built
// when a session is opened, loaded, or resumed.
type sessionConfigResult struct {
	options []acp.SessionConfigOption
	seq     uint64 // the number of the model and thought_level options among them
	models  *sessionModelState
}

// sessionReasoningSummary extracts the active reasoning settings from a
// session's non-mode config options and selected model for logging.
type sessionReasoningSummary struct {
	reasoningEffort       string
	think                 bool
	thoughtLevelAvailable bool
}

func reasoningSummary(sel crush.SelectedModel, nonMode []acp.SessionConfigOption) sessionReasoningSummary {
	hasThought := slices.ContainsFunc(nonMode, func(o acp.SessionConfigOption) bool {
		return (o.Select != nil && o.Select.Id == thoughtLevelConfigID) ||
			(o.Boolean != nil && o.Boolean.Id == thoughtLevelConfigID)
	})
	return sessionReasoningSummary{
		reasoningEffort:       sel.ReasoningEffort,
		think:                 sel.Think,
		thoughtLevelAvailable: hasThought,
	}
}

func thoughtLevelValue(nonMode []acp.SessionConfigOption) string {
	for _, o := range nonMode {
		switch {
		case o.Select != nil && o.Select.Id == thoughtLevelConfigID:
			return string(o.Select.CurrentValue)
		case o.Boolean != nil && o.Boolean.Id == thoughtLevelConfigID:
			if o.Boolean.CurrentValue {
				return "true"
			}
			return "false"
		}
	}
	return ""
}

// sessionConfig reads the models for a session the editor attaches to, records
// the session's context window, active reasoning, and per-session config
// options, and returns the full configOptions slice (model, thought_level when
// applicable, and mode) together with the unstable models state. A failure to
// list the models is logged and leaves the session with only mode.
func (c *dirConfig) sessionConfig(ctx context.Context, backend Backend, sid string, mode acp.SessionModeId) sessionConfigResult {
	nonMode, models, listed := c.recordNonModeConfig(ctx, backend, sid)
	if !listed {
		c.a.log.InfoContext(ctx, "session config initialized", "session_id", sid, "mode", string(mode))
		return sessionConfigResult{options: []acp.SessionConfigOption{modeConfigOption(mode)}, seq: nonMode.seq}
	}
	modelID := ""
	if models.Current.Model != "" {
		modelID = string(modelValue(models.Current.Ref()))
	}
	c.a.log.InfoContext(ctx, "session config initialized",
		"session_id", sid,
		"model", modelID,
		"thought_level", thoughtLevelValue(nonMode.list),
		"mode", string(mode))
	return sessionConfigResult{
		options: append(nonMode.list, modeConfigOption(mode)),
		seq:     nonMode.seq,
		models:  sessionModelsState(models, c.a.clientCaps()),
	}
}

// recordNonModeConfig reads the session's model and thought_level options,
// records them, the session's context window, and its active reasoning, and
// returns them with the models they were built from. listed is false when Crush
// could not list the models, which leaves the session with no options.
func (c *dirConfig) recordNonModeConfig(ctx context.Context, backend Backend, sid string) (nonMode sessionOptions, models crush.Models, listed bool) {
	s := c.a.session(sid)
	if s != nil {
		s.selMu.Lock()
		defer s.selMu.Unlock()
	}
	models, err := backend.Models(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "crush models not listed", "session_id", sid, "error", err)
		if s != nil {
			nonMode, _ = s.setNonModeConfig(nil)
			s.setReasoning(sessionReasoning{})
		}
		return nonMode, crush.Models{}, false
	}
	models, current, hasCurrent, fromCrush := c.withSessionModel(ctx, backend, sid, models)
	c.a.noteWindow(ctx, sid, current.Window)
	c.a.warnUnusableModel(ctx, sid, models)
	nonMode.list = nonModeOptions(models, current, hasCurrent, c.a.clientCaps())
	if s != nil {
		if fromCrush {
			observePin(s, models.Current)
		}
		nonMode, _ = s.setNonModeConfig(nonMode.list)
		s.setReasoning(sessionReasoning{effort: models.Current.ReasoningEffort, think: models.Current.Think})
	}
	return nonMode, models, true
}

// recordSelection records the session's options and active reasoning after a
// model or thought_level change, and returns the options with their number.
func (s *session) recordSelection(sel crush.SelectedModel, nonMode []acp.SessionConfigOption) sessionOptions {
	recorded, _ := s.setNonModeConfig(nonMode)
	s.setReasoning(sessionReasoning{effort: sel.ReasoningEffort, think: sel.Think})
	return recorded
}

// answerOptions is the session/set_config_option response that carries nonMode
// and the directory's mode. An update with later options or a later mode may
// reach the editor before the response, which puts the older ones back, so the
// session is then sent its options again after it.
func (c *dirConfig) answerOptions(ctx context.Context, sid acp.SessionId, s *session, nonMode sessionOptions) acp.SetSessionConfigOptionResponse {
	mode := c.currentMode(s.cwd)
	c.afterAnswer(ctx, s, s.cwd, func(written writtenState) {
		if written.mode > mode.seq || written.options > nonMode.seq {
			c.sendConfig(ctx, s, string(sid))
		}
	})
	return acp.SetSessionConfigOptionResponse{
		ConfigOptions: append(nonMode.list, modeConfigOption(mode.mode)),
	}
}

// SetSessionConfigOption updates a session's model, thought_level, or workspace
// mode. Model and thought_level changes affect only this session from its next
// turn on; mode changes apply to the whole workspace and keep legacy modes
// synchronized.
func (a *Agent) SetSessionConfigOption(ctx context.Context, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return a.config.setSessionConfigOption(ctx, req)
}

func (c *dirConfig) setSessionConfigOption(ctx context.Context, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	var sid acp.SessionId
	var configID acp.SessionConfigId
	switch {
	case req.ValueId != nil:
		ctx = c.a.adopt(ctx, req.ValueId.Meta)
		sid, configID = req.ValueId.SessionId, req.ValueId.ConfigId
	case req.Boolean != nil:
		ctx = c.a.adopt(ctx, req.Boolean.Meta)
		sid, configID = req.Boolean.SessionId, req.Boolean.ConfigId
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "missing config option parameters",
		})
	}

	switch configID {
	case modelConfigID:
		return c.setModelOption(ctx, sid, req)
	case thoughtLevelConfigID:
		return c.setThoughtLevelOption(ctx, sid, req)
	case modeConfigID:
		return c.setModeOption(ctx, sid, req)
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("unknown config option %q", configID),
		})
	}
}

func (c *dirConfig) setModelOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "model option expects a string value",
		})
	}
	s, err := c.a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	nonMode, err := c.pinSessionModel(ctx, sid, s, req.ValueId.Value)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	return c.answerOptions(ctx, sid, s, nonMode), nil
}

// setSessionModel handles the unstable session/set_model request (ADR 20). It
// pins the session's model using the same logic as setModelOption (resetting
// reasoning to the target model's default and ignoring any _meta), returns {},
// and emits a config_option_update so editors tracking configOptions stay
// synchronized. The update is built as it is written, so it carries the
// session's options then, as a directory's config_option_update does.
func (c *dirConfig) setSessionModel(ctx context.Context, req setSessionModelRequest) (setSessionModelResponse, error) {
	ctx = c.a.adopt(ctx, req.Meta)
	s, err := c.a.lookup(req.SessionID)
	if err != nil {
		return setSessionModelResponse{}, err
	}
	if _, err := c.pinSessionModel(ctx, req.SessionID, s, acp.SessionConfigValueId(req.ModelID)); err != nil {
		return setSessionModelResponse{}, err
	}
	c.a.sendBuilt(ctx, req.SessionID, &s.configMu, func() acp.SessionUpdate { return c.configUpdate(s) })
	return setSessionModelResponse{}, nil
}

// pinSessionModel pins sid to modelID ("provider/model"), preserving reasoning
// settings when re-selecting the active model and resetting to defaults when
// switching to a different model. It returns the options it recorded.
func (c *dirConfig) pinSessionModel(ctx context.Context, sid acp.SessionId, s *session, modelID acp.SessionConfigValueId) (sessionOptions, error) {
	be := c.a.backend(s.cwd)
	s.selMu.Lock()
	defer s.selMu.Unlock()

	models, err := be.Models(ctx)
	if err != nil {
		return sessionOptions{}, err
	}
	ref, ok := parseModelValue(modelID)
	target, offered := models.Model(ref)
	if !ok || !offered {
		return sessionOptions{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush does not offer model %q", modelID),
		})
	}

	models, _, _, err = sessionModel(ctx, be, string(sid), models)
	if err != nil {
		c.a.log.ErrorContext(ctx, "model change failed", "session_id", string(sid), "model", string(modelID), "error", err)
		return sessionOptions{}, err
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
		c.a.log.ErrorContext(ctx, "model change failed", "session_id", string(sid), "model", string(modelID), "error", err)
		return sessionOptions{}, err
	}
	s.pin.Store(&next)

	models, current, hasCurrent := c.readBack(ctx, be, string(sid), models, next, target)
	c.a.noteWindow(ctx, string(sid), current.Window)
	nonMode := nonModeOptions(models, current, hasCurrent, c.a.clientCaps())
	summary := reasoningSummary(models.Current, nonMode)
	c.a.log.InfoContext(ctx, "model changed",
		"session_id", string(sid),
		"model", string(modelID),
		"reasoning_effort", summary.reasoningEffort,
		"think", summary.think,
		"thought_level_available", summary.thoughtLevelAvailable)
	return s.recordSelection(models.Current, nonMode), nil
}

func (c *dirConfig) setThoughtLevelOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	s, err := c.a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	nonMode, err := c.pinThoughtLevel(ctx, sid, s, req)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	return c.answerOptions(ctx, sid, s, nonMode), nil
}

// pinThoughtLevel pins sid to its current model with the thought_level req asks
// for, and returns the options it recorded.
func (c *dirConfig) pinThoughtLevel(ctx context.Context, sid acp.SessionId, s *session, req acp.SetSessionConfigOptionRequest) (sessionOptions, error) {
	be := c.a.backend(s.cwd)
	s.selMu.Lock()
	defer s.selMu.Unlock()

	models, err := be.Models(ctx)
	if err != nil {
		return sessionOptions{}, err
	}
	models, current, hasCurrent, err := sessionModel(ctx, be, string(sid), models)
	if err != nil {
		c.a.log.ErrorContext(ctx, "thought level change failed", "session_id", string(sid), "error", err)
		return sessionOptions{}, err
	}
	if !hasCurrent || !current.Reasoning.CanReason() {
		return sessionOptions{}, acp.NewInvalidParams(map[string]string{
			"error": "current model does not support reasoning",
		})
	}

	next := models.Current
	next.Provider = current.Provider
	next.Model = current.ID

	switch {
	case len(current.Reasoning.EffortLevels) > 0:
		if req.ValueId == nil {
			return sessionOptions{}, acp.NewInvalidParams(map[string]string{
				"error": "thought_level expects an effort level value",
			})
		}
		val := string(req.ValueId.Value)
		valid := slices.ContainsFunc(current.Reasoning.EffortLevels, func(l crush.EffortLevel) bool {
			return l.Value == val
		})
		if !valid {
			return sessionOptions{}, acp.NewInvalidParams(map[string]string{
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
				return sessionOptions{}, acp.NewInvalidParams(map[string]string{
					"error": fmt.Sprintf("invalid thought level %q; expected \"on\" or \"off\"", req.ValueId.Value),
				})
			}
		}
	default:
		return sessionOptions{}, acp.NewInvalidParams(map[string]string{
			"error": "current model thinking cannot be changed",
		})
	}

	if err := be.SetSessionModel(ctx, string(sid), next); err != nil {
		c.a.log.ErrorContext(ctx, "thought level change failed", "session_id", string(sid), "model", string(modelValue(next.Ref())), "error", err)
		return sessionOptions{}, err
	}
	s.pin.Store(&next)
	c.a.log.InfoContext(ctx, "thought level changed", "session_id", string(sid), "model", string(modelValue(next.Ref())),
		"reasoning_effort", next.ReasoningEffort, "think", next.Think)

	models, current, hasCurrent = c.readBack(ctx, be, string(sid), models, next, current)
	return s.recordSelection(models.Current, nonModeOptions(models, current, hasCurrent, c.a.clientCaps())), nil
}

func (c *dirConfig) setModeOption(ctx context.Context, sid acp.SessionId, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil {
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]string{
			"error": "mode option expects a string value",
		})
	}
	mode := acp.SessionModeId(req.ValueId.Value)
	if _, _, err := c.applyMode(ctx, sid, mode, true); err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	// The mode has changed, so the response carries it and the session's other
	// options, even if the editor cancelled the request meanwhile.
	ctx = context.WithoutCancel(ctx)
	s, err := c.a.lookup(sid)
	if err != nil {
		return acp.SetSessionConfigOptionResponse{}, err
	}
	nonMode, _, _ := c.recordNonModeConfig(ctx, c.a.backend(s.cwd), string(sid))
	// The mode is read after Crush's models: another change may have replaced
	// this one meanwhile, and the response must not undo it.
	return c.answerOptions(ctx, sid, s, nonMode), nil
}

// refreshConfigs re-reads the model and thought_level options of each session
// of cwd, so a directory's config_option_update shows a selection another Crush
// client has changed since the bridge last read it. It returns the sessions
// whose options changed.
//
// The models are read once, and every read shares one RefreshWait deadline;
// past it, or when Crush cannot answer, a session keeps the options it has. A
// session with a change of its own in progress is skipped: that change records
// fresh options and answers with them. So is one being opened that has yet to
// read its options. One that has read them is refreshed although the editor may
// not know it yet, because its response may already hold the older options.
func (c *dirConfig) refreshConfigs(ctx context.Context, cwd string) map[string]bool {
	sessions := c.a.sessionsIn(cwd)
	maps.DeleteFunc(sessions, func(_ string, s *session) bool { return s.nonModeConfig.Load() == nil })
	if len(sessions) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.a.timing.RefreshWait)
	defer cancel()
	backend := c.a.backend(cwd)
	models, err := backend.Models(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "session options not refreshed", "cwd", cwd, "error", err)
		return nil
	}
	changed := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		if c.refreshConfig(ctx, backend, id, sessions[id], models) {
			changed[id] = true
		}
	}
	return changed
}

func (c *dirConfig) refreshConfig(ctx context.Context, backend Backend, sid string, s *session, listed crush.Models) bool {
	if !s.selMu.TryLock() {
		return false
	}
	defer s.selMu.Unlock()
	changed, _ := c.rereadConfigLocked(ctx, backend, sid, s, listed)
	return changed
}

// rereadConfigLocked reads the session's selection from Crush and records its
// options, context window and reasoning, with s.selMu held. It reports whether
// the options changed, and whether Crush answered. When Crush cannot answer,
// the session keeps the options it has.
func (c *dirConfig) rereadConfigLocked(ctx context.Context, backend Backend, sid string, s *session, listed crush.Models) (changed, read bool) {
	models, current, hasCurrent, err := sessionModel(ctx, backend, sid, listed)
	if err != nil {
		c.a.log.WarnContext(ctx, "session options not refreshed", "session_id", sid, "error", err)
		return false, false
	}
	observePin(s, models.Current)
	c.a.noteWindow(ctx, sid, current.Window)
	s.setReasoning(sessionReasoning{effort: models.Current.ReasoningEffort, think: models.Current.Think})
	_, changed = s.setNonModeConfig(nonModeOptions(models, current, hasCurrent, c.a.clientCaps()))
	return changed, true
}

// workspaceID is the ID Crush gave the workspace b opened, or "" when b
// cannot say.
func workspaceID(b Backend) string {
	if w, ok := b.(interface{ ID() string }); ok {
		return w.ID()
	}
	return ""
}

// sameWorkspace reports whether b opened the workspace with the ID prevID, which
// the bridge had open before. Crush gives a workspace it opens afresh a new ID, and
// answers a reopen of one it still holds, with its pins and its main agent, with
// the same ID. A reconnect that reaches a workspace with an unknown or new ID
// restores both.
func sameWorkspace(b Backend, prevID string) bool {
	id := workspaceID(b)
	return id != "" && id == prevID
}

// pinsLost marks the pins of cwd's sessions due to be restored, after a
// reconnect to a server that lost them with the workspace (#159).
func (c *dirConfig) pinsLost(cwd string) {
	for _, s := range c.a.sessionsIn(cwd) {
		if s.pin.Load() != nil {
			s.restoreDue.Store(true)
		}
	}
}

// restorePins restores the pins of cwd's sessions that are due, within
// CatchUpWait, after a reconnect. A session whose selection the bridge is
// changing or restoring meanwhile is left to that; one the bound cuts off stays
// due, and its next prompt restores it. It stops when the bridge does.
func (c *dirConfig) restorePins(ctx context.Context, b Backend, cwd string) {
	ctx, cancel := context.WithTimeout(ctx, c.a.timing.CatchUpWait)
	defer cancel()
	defer context.AfterFunc(c.a.serveCtx, cancel)()
	sessions := c.a.sessionsIn(cwd)
	ids := slices.DeleteFunc(slices.Sorted(maps.Keys(sessions)), func(id string) bool {
		return !sessions[id].restoreDue.Load()
	})
	defer c.a.log.DebugContext(ctx, "model pins restored after the reconnect", "cwd", cwd, "sessions", ids)
	if len(ids) == 0 {
		return
	}
	models, err := b.Models(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "model pins not restored after the reconnect", "cwd", cwd, "sessions", ids, "error", err)
		return
	}
	for _, id := range ids {
		s := sessions[id]
		if !s.selMu.TryLock() {
			continue
		}
		changed := c.restorePinLocked(ctx, b, id, s, models)
		s.selMu.Unlock()
		if changed {
			c.sendConfig(ctx, s, id)
		}
	}
}

// restoreBeforePrompt restores the session's pin when it is still due, so
// the prompt runs on the model the editor shows. A pin that cannot be
// restored does not stop the prompt.
func (c *dirConfig) restoreBeforePrompt(ctx context.Context, s *session, sid string) {
	if !s.restoreDue.Load() {
		return
	}
	b := c.a.backend(s.cwd)
	models, err := b.Models(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "model pin not restored before the prompt", "session_id", sid, "error", err)
		return
	}
	s.selMu.Lock()
	changed := c.restorePinLocked(ctx, b, sid, s, models)
	s.selMu.Unlock()
	if changed {
		c.sendConfig(ctx, s, sid)
	}
}

// restorePinLocked pins s to its recorded selection again, with s.selMu held,
// then reads the session's selection back. A selection Crush no longer
// offers, or one it refuses, is dropped: the session keeps Crush's model. The
// restore stays due until Crush has settled the pin and answered the read, so
// a pin that timed out or went unanswered is tried again, and a dropped one is
// read again, by the next prompt. It reports whether the session's options
// changed, as they do when the pin is dropped.
func (c *dirConfig) restorePinLocked(ctx context.Context, b Backend, sid string, s *session, models crush.Models) bool {
	if !s.restoreDue.Load() || c.a.session(sid) != s {
		return false // restored meanwhile, or the session is gone
	}
	if pin := s.pin.Load(); pin != nil && !c.applyPinLocked(ctx, b, sid, s, *pin, models) {
		return false
	}
	changed, read := c.rereadConfigLocked(ctx, b, sid, s, models)
	if read {
		s.restoreDue.Store(false)
	}
	return changed
}

// applyPinLocked pins sid to pin, with s.selMu held. A selection Crush no
// longer offers, or one Crush refuses, is dropped. It reports whether the pin
// was settled, restored or dropped; one Crush did not answer in time is not.
func (c *dirConfig) applyPinLocked(ctx context.Context, b Backend, sid string, s *session, pin crush.SelectedModel, models crush.Models) bool {
	model := string(modelValue(pin.Ref()))
	if _, offered := models.Model(pin.Ref()); !offered {
		c.a.log.WarnContext(ctx, "model pin not restored: crush no longer offers the model", "session_id", sid, "model", model)
		s.pin.Store(nil)
		return true
	}
	err := b.SetSessionModel(ctx, sid, pin)
	switch {
	case err == nil:
		c.a.log.InfoContext(ctx, "model pin restored", "session_id", sid, "model", model,
			"reasoning_effort", pin.ReasoningEffort, "think", pin.Think)
		return true
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		c.a.log.WarnContext(ctx, "model pin not restored in time; the next prompt restores it", "session_id", sid, "model", model, "error", err)
		return false
	}
	// A Crush that answers a read of the session refused the pin; one that
	// does not may never have received it.
	if _, _, _, rerr := sessionModel(ctx, b, sid, models); rerr != nil {
		c.a.log.WarnContext(ctx, "model pin not restored: crush did not answer; the next prompt restores it", "session_id", sid, "model", model, "error", err)
		return false
	}
	c.a.log.WarnContext(ctx, "model pin not restored: crush refused it", "session_id", sid, "model", model, "error", err)
	s.pin.Store(nil)
	return true
}
