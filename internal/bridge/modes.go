package bridge

import (
	"context"
	"errors"
	"fmt"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// Crush's main agents. Crush starts every workspace on coder; plan analyses
// and plans without modifying files.
const (
	modeCoder acp.SessionModeId = "coder"
	modePlan  acp.SessionModeId = "plan"
)

// modeConfigID identifies the mode selector among a session's config options.
const modeConfigID acp.SessionConfigId = "mode"

var (
	coderDescription = "Executes coding tasks, with every tool available."
	planDescription  = "Analyses and prepares implementation plans without modifying files."
	crushModes       = []acp.SessionMode{
		{Id: modeCoder, Name: "Coder", Description: &coderDescription},
		{Id: modePlan, Name: "Plan", Description: &planDescription},
	}
)

func modeState(current acp.SessionModeId) *acp.SessionModeState {
	return &acp.SessionModeState{AvailableModes: crushModes, CurrentModeId: current}
}

// modeConfigOption describes Crush's main agent as an ACP session config option.
func modeConfigOption(current acp.SessionModeId) acp.SessionConfigOption {
	choices := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(crushModes))
	for _, m := range crushModes {
		choices = append(choices, acp.SessionConfigSelectOption{
			Value:       acp.SessionConfigValueId(m.Id),
			Name:        m.Name,
			Description: m.Description,
		})
	}
	opt := acp.NewSessionConfigOptionSelect(acp.SessionConfigValueId(current), acp.SessionConfigSelectOptions{Ungrouped: &choices})
	category := acp.SessionConfigOptionCategoryMode
	description := "The main agent Crush uses for this workspace. Changing it affects every session in the workspace."
	opt.Select.Id = modeConfigID
	opt.Select.Name = "Mode"
	opt.Select.Category = &category
	opt.Select.Description = &description
	return opt
}

// modeLocked returns Crush's active agent for cwd. Crush offers no way to read
// it, so the bridge tracks what it set; a.mu must be held.
func (a *Agent) modeLocked(cwd string) acp.SessionModeId {
	if m, ok := a.modes[cwd]; ok {
		return m
	}
	return modeCoder
}

// currentMode returns Crush's tracked active agent for cwd.
func (a *Agent) currentMode(cwd string) acp.SessionModeId {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modeLocked(cwd)
}

// SetSessionMode switches Crush's main agent. Crush keeps one agent per
// directory, so every session there changes mode, and the others are told.
func (a *Agent) SetSessionMode(ctx context.Context, req acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	if err := a.applyMode(ctx, req.SessionId, req.ModeId, false); err != nil {
		return acp.SetSessionModeResponse{}, err
	}
	return acp.SetSessionModeResponse{}, nil
}

// spanKey is the key of the message whose handler runs in ctx, an adopted
// context: what messageKey reads from its params.
func spanKey(ctx context.Context) string {
	sc, _ := diag.SpanFrom(ctx)
	return sc.SpanID
}

// restoreMode sets the mode recorded for cwd on b, a workspace just opened. It
// takes a turn, so it sets what a change still under way has recorded, and no
// later change is overtaken by it.
func (a *Agent) restoreMode(ctx context.Context, b Backend, cwd string) error {
	finish, err := a.modeTurns.take(ctx, "", cwd)
	if err != nil {
		return err
	}
	defer finish()
	a.mu.Lock()
	mode, ok := a.modes[cwd]
	a.mu.Unlock()
	if !ok {
		return nil
	}
	if err := b.SetMainAgent(ctx, string(mode)); err != nil {
		return fmt.Errorf("restore mode %s in %s: %w", mode, cwd, err)
	}
	return nil
}

// applyMode validates and switches Crush's main agent for the directory of sid,
// then notifies sessions in that directory so legacy modes and configOptions
// stay synchronized. The changes of one directory run one at a time, in the
// order they arrived (modeTurns), so the mode recorded is the one Crush applied
// last. A change that fails leaves the recorded mode as it was.
func (a *Agent) applyMode(ctx context.Context, sid acp.SessionId, mode acp.SessionModeId, viaConfig bool) error {
	if mode != modeCoder && mode != modePlan {
		return acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush has no %q mode", mode),
		})
	}
	s, err := a.lookup(sid)
	if err != nil {
		return err
	}

	finish, err := a.modeTurns.take(ctx, spanKey(ctx), s.cwd)
	if err != nil {
		return err // Crush was not asked
	}
	defer finish()
	// From here the change is seen through even if the editor cancels it:
	// Crush applies a change it has received whether or not the caller waits,
	// and giving up would leave the mode unknown and let the next change
	// overtake this one. The Crush client bounds the call.
	ctx = context.WithoutCancel(ctx)
	if err := a.backend(s.cwd).SetMainAgent(ctx, string(mode)); err != nil {
		a.log.WarnContext(ctx, "mode change failed", "session_id", string(sid), "mode", string(mode), "error", err)
		if errors.Is(err, crush.ErrBusy) {
			return internalError("crush is busy; change mode when the turn ends")
		}
		return err
	}

	a.mu.Lock()
	a.modes[s.cwd] = mode
	a.modeSeq++
	seq := a.modeSeq
	a.mu.Unlock()
	a.log.InfoContext(ctx, "mode changed", "session_id", string(sid), "mode", string(mode), "cwd", s.cwd)

	go a.publishMode(ctx, s.cwd, string(sid), mode, seq, viaConfig)
	return nil
}
