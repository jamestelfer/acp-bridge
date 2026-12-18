package bridge

import (
	"context"
	"errors"
	"fmt"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// Crush's main agents. Crush starts a workspace on coder, unless its
// default_mode option is plan; plan analyses and plans without modifying files.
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

// modeRecord is what the bridge knows of a directory's mode.
type modeRecord struct {
	mode acp.SessionModeId
	own  bool // this bridge set it; false when it was only read from Crush
	// seq orders the directory's modes: a later change has a higher number. It
	// is zero until the mode first differs from coder or the bridge sets it.
	seq uint64
}

// modeLocked returns Crush's active agent for cwd as the bridge last set or read
// it, or coder before it has done either; a.mu must be held.
func (c *dirConfig) modeLocked(cwd string) modeRecord {
	if r, ok := c.modes[cwd]; ok {
		return r
	}
	return modeRecord{mode: modeCoder}
}

// currentMode returns Crush's active agent for cwd, as last recorded.
func (c *dirConfig) currentMode(cwd string) modeRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.modeLocked(cwd)
}

// SetSessionMode switches Crush's main agent. Crush keeps one agent per
// directory, so every session there changes mode, and the others are told.
//
// The response does not say which mode it accepts, and the editor may show the
// mode as it asks for it or once the response arrives. So the session is sent the
// directory's mode after the response when another change was recorded before it
// was written, or when the last mode it was sent is another one, which may have
// reached the editor after it asked.
func (a *Agent) SetSessionMode(ctx context.Context, req acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return a.config.setSessionMode(ctx, req)
}

func (c *dirConfig) setSessionMode(ctx context.Context, req acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	ctx = c.a.adopt(ctx, req.Meta)
	s, set, err := c.applyMode(ctx, req.SessionId, req.ModeId, false)
	if err != nil {
		return acp.SetSessionModeResponse{}, err
	}
	c.afterAnswer(ctx, s, s.cwd, func(written writtenState) {
		if written.mode > set.seq || written.sentMode != "" && written.sentMode != set.mode {
			c.sendState(ctx, s, string(req.SessionId), nil, c.modeUpdate)
		}
	})
	return acp.SetSessionModeResponse{}, nil
}

// readMode asks Crush for the main agent of the workspace b has open, within
// ModeReadWait. It reports false when Crush does not answer, has no agent ready,
// or names one that is not among crushModes. The caller holds a turn in the
// directory, or the answer could be older than the mode recorded.
func (c *dirConfig) readMode(ctx context.Context, b Backend, cwd string) (acp.SessionModeId, bool) {
	ctx, cancel := context.WithTimeout(ctx, c.a.timing.ModeReadWait)
	defer cancel()
	agent, err := b.MainAgent(ctx)
	mode := acp.SessionModeId(agent)
	switch {
	case err != nil:
		c.a.log.WarnContext(ctx, "mode not read from crush", "cwd", cwd, "error", err)
	case agent == "":
		c.a.log.DebugContext(ctx, "mode not read from crush: no agent is ready", "cwd", cwd)
	case !knownMode(mode):
		c.a.log.WarnContext(ctx, "mode not read from crush: unknown agent", "cwd", cwd, "mode", agent)
	default:
		return mode, true
	}
	return "", false
}

// syncMode reads cwd's main agent from Crush, where another client may have
// changed it, and returns it, or the mode last recorded when it cannot be read
// within ModeReadWait. Crush publishes no event for a change, so this is how the
// bridge learns of one. attaching, when set, is the session whose response will
// carry the mode.
//
// It takes a turn, so its answer never replaces a later change, and so must not
// be called with one held. Waiting for the turn counts towards ModeReadWait: a
// slow change ahead is shown to the sessions once it is made.
func (c *dirConfig) syncMode(ctx context.Context, b Backend, cwd, attaching string) modeRecord {
	wait, cancel := context.WithTimeout(ctx, c.a.timing.ModeReadWait)
	defer cancel()
	finish, err := c.turns.take(wait, "", cwd)
	if err != nil {
		c.a.log.DebugContext(ctx, "mode not read from crush: a mode change is under way", "cwd", cwd)
		return c.currentMode(cwd)
	}
	defer finish()
	mode, ok := c.readMode(wait, b, cwd)
	if !ok {
		return c.currentMode(cwd)
	}
	return c.adoptMode(ctx, cwd, mode, attaching)
}

// adoptMode records mode, just read from Crush, for cwd, and tells the
// directory's sessions when it is not the one they were shown. attaching is as
// for syncMode. It returns the record. The caller holds the turn the mode was
// read in.
func (c *dirConfig) adoptMode(ctx context.Context, cwd string, mode acp.SessionModeId, attaching string) modeRecord {
	c.mu.Lock()
	was := c.modeLocked(cwd)
	if was.mode == mode {
		c.modes[cwd] = was
		c.mu.Unlock()
		return was
	}
	c.modeSeq++
	now := modeRecord{mode: mode, seq: c.modeSeq}
	c.modes[cwd] = now
	c.mu.Unlock()
	c.a.log.InfoContext(ctx, "mode changed outside the bridge", "mode", string(mode), "was", string(was.mode), "cwd", cwd)
	go c.publishMode(context.WithoutCancel(ctx), cwd, modeCarriers{modes: attaching, config: attaching}, now.seq)
	return now
}

// restoreMode makes the mode of b, a workspace just opened in cwd, and the mode
// recorded for cwd agree. kept says that Crush still had the workspace.
//
// A workspace opened afresh has forgotten the mode, so a mode this bridge set is
// set again, and so is a plan it read: the user last saw plan, which changes no
// files. Otherwise Crush's mode is recorded, as it is for a workspace Crush kept.
// A coder the bridge only read is never forced on Crush: the client that set the
// mode there may already have restored a newer plan. Nor does a plan it only read
// hold up the reconnect when Crush refuses it, as it does while another client's
// turn runs or when it has no provider: Crush's mode stands.
//
// It takes a turn, so it restores what a change still under way has recorded, and
// no later change is overtaken by it.
func (c *dirConfig) restoreMode(ctx context.Context, b Backend, cwd string, kept bool) error {
	finish, err := c.turns.take(ctx, "", cwd)
	if err != nil {
		return err
	}
	defer finish()
	c.mu.Lock()
	recorded, ok := c.modes[cwd]
	c.mu.Unlock()
	if !ok && !kept {
		return nil
	}
	mode, read := c.readMode(ctx, b, cwd)
	if kept || (!recorded.own && recorded.mode != modePlan) {
		if read {
			c.adoptMode(ctx, cwd, mode, "")
		}
		return nil
	}
	if read && mode == recorded.mode {
		return nil
	}
	if err := b.SetMainAgent(ctx, string(recorded.mode)); err != nil {
		if !recorded.own && ctx.Err() == nil {
			c.a.log.WarnContext(ctx, "mode read from crush not restored", "cwd", cwd, "mode", string(recorded.mode), "error", err)
			if read {
				c.adoptMode(ctx, cwd, mode, "")
			}
			return nil
		}
		return fmt.Errorf("restore mode %s in %s: %w", recorded.mode, cwd, err)
	}
	return nil
}

func knownMode(mode acp.SessionModeId) bool { return mode == modeCoder || mode == modePlan }

// applyMode validates and switches Crush's main agent for the directory of sid,
// then notifies sessions in that directory so legacy modes and configOptions
// stay synchronized. The changes of one directory run one at a time, in the
// order they arrived (dirConfig.turns), so the mode recorded is the one Crush applied
// last. A change that fails leaves the recorded mode as it was. It returns the
// session and the record of the change.
func (c *dirConfig) applyMode(ctx context.Context, sid acp.SessionId, mode acp.SessionModeId, viaConfig bool) (*session, modeRecord, error) {
	if !knownMode(mode) {
		return nil, modeRecord{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush has no %q mode", mode),
		})
	}
	s, err := c.a.lookup(sid)
	if err != nil {
		return nil, modeRecord{}, err
	}

	finish, err := c.turns.take(ctx, spanKey(ctx), s.cwd)
	if err != nil {
		return nil, modeRecord{}, err // Crush was not asked
	}
	defer finish()
	// From here the change is seen through even if the editor cancels it:
	// Crush applies a change it has received whether or not the caller waits,
	// and giving up would leave the mode unknown and let the next change
	// overtake this one. The Crush client bounds the call.
	ctx = context.WithoutCancel(ctx)
	if err := c.a.backend(s.cwd).SetMainAgent(ctx, string(mode)); err != nil {
		c.a.log.WarnContext(ctx, "mode change failed", "session_id", string(sid), "mode", string(mode), "error", err)
		if errors.Is(err, crush.ErrBusy) {
			return nil, modeRecord{}, internalError("crush is busy; change mode when the turn ends")
		}
		return nil, modeRecord{}, err
	}

	c.mu.Lock()
	c.modeSeq++
	now := modeRecord{mode: mode, own: true, seq: c.modeSeq}
	c.modes[s.cwd] = now
	c.mu.Unlock()
	c.a.log.InfoContext(ctx, "mode changed", "session_id", string(sid), "mode", string(mode), "cwd", s.cwd)

	carriers := modeCarriers{modes: string(sid)}
	if viaConfig {
		carriers = modeCarriers{config: string(sid)}
	}
	go c.publishMode(ctx, s.cwd, carriers, now.seq)
	return s, now, nil
}
