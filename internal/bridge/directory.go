package bridge

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/coder/acp-go-sdk"
)

// dirSlot names one value that concerns a whole directory and that every root
// session in it is shown.
type dirSlot uint8

const (
	slotMode       dirSlot = iota + 1 // Crush's main agent, as current_mode_update
	slotModeConfig                    // Crush's main agent in configOptions, as config_option_update
	slotCommands                      // the commands, as available_commands_update
)

// dirValue is a slot's latest value.
type dirValue struct {
	gen    uint64 // the directory's count of values published when this one was
	seq    uint64 // the order the value was set in, so a late publish cannot undo a later one
	render func(*session) acp.SessionUpdate
	// config is set when render reads the session's config options, so the
	// write holds the session's configMu.
	config bool
}

// dirState is what concerns the whole directory, as last shown. The
// workspace's trMu guards it, and the shown and seen fields of its sessions.
type dirState struct {
	gen  uint64
	last map[dirSlot]dirValue
}

// publish records v as slot's value in the directory and sends it to each root
// session the editor knows there, in ID order. origin, when set, is the session
// whose own response carries the value. A value older than the one held is
// dropped. The caller holds w.trMu.
// It returns the sessions it sent v to.
func (a *Agent) publish(ctx context.Context, cwd string, w *workspace, slot dirSlot, v dirValue, origin string) map[string]bool {
	if old, ok := w.dir.last[slot]; ok && old.seq >= v.seq {
		return nil
	}
	w.dir.gen++
	v.gen = w.dir.gen
	if w.dir.last == nil {
		w.dir.last = map[dirSlot]dirValue{}
	}
	w.dir.last[slot] = v
	sent := map[string]bool{}
	sessions := a.sessionsIn(cwd)
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		s := sessions[id]
		switch {
		case id == origin && v.seq > s.overtaken || s.carries(slot, v):
			s.markSeen(slot, v.gen)
		case s.shown:
			a.sendDir(ctx, s, id, slot, v)
			sent[id] = true
		} // a session the editor does not know yet is sent it by show
	}
	return sent
}

// show marks s as known to the editor and sends it each directory value it has
// not seen. It reports whether the session's config options were among them.
// The caller holds w.trMu.
func (a *Agent) show(ctx context.Context, w *workspace, id string, s *session) (config bool) {
	s.shown = true
	for _, slot := range slices.Sorted(maps.Keys(w.dir.last)) {
		if v := w.dir.last[slot]; s.seen[slot] < v.gen && !s.carries(slot, v) {
			a.sendDir(ctx, s, id, slot, v)
			config = config || v.config
		}
	}
	return config
}

// carries reports whether an attach response of s carries v, or a later mode, so
// v must not follow it. The caller holds w.trMu.
func (s *session) carries(slot dirSlot, v dirValue) bool {
	return (slot == slotMode || slot == slotModeConfig) && v.seq <= s.carried
}

func (s *session) markSeen(slot dirSlot, gen uint64) {
	if s.seen == nil {
		s.seen = map[dirSlot]uint64{}
	}
	s.seen[slot] = max(s.seen[slot], gen)
}

// sendDir sends v to the session, in its turn's trace when it has one, else in
// ctx's, the operation that changed or showed the value.
func (a *Agent) sendDir(ctx context.Context, s *session, id string, slot dirSlot, v dirValue) {
	if turn, ok := a.spans.ctxFor(s, "", ""); ok {
		ctx = turn
	}
	s.markSeen(slot, v.gen)
	var guard sync.Locker
	if v.config {
		guard = &s.configMu
	}
	a.sendBuilt(ctx, acp.SessionId(id), guard, func() acp.SessionUpdate { return v.render(s) })
}

// modeValue is the directory value for Crush's main agent as a legacy mode update.
func modeValue(mode acp.SessionModeId, seq uint64) dirValue {
	return dirValue{seq: seq, render: func(*session) acp.SessionUpdate {
		return acp.SessionUpdate{CurrentModeUpdate: &acp.SessionCurrentModeUpdate{
			CurrentModeId: mode, SessionUpdate: "current_mode_update",
		}}
	}}
}

// modeConfigValue is the directory value for Crush's main agent as a full
// config_option_update built from each session's own model and thought_level.
func modeConfigValue(mode acp.SessionModeId, seq uint64) dirValue {
	return dirValue{seq: seq, config: true, render: func(s *session) acp.SessionUpdate {
		return acp.SessionUpdate{ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
			ConfigOptions: s.configWithMode(mode), SessionUpdate: "config_option_update",
		}}
	}}
}

// tellMode records, under the directory's lock, that the session's attach
// response carries mode in both modes and configOptions.
func (a *Agent) tellMode(id string, mode modeRecord) {
	s := a.visibleSession(id)
	if s == nil {
		return
	}
	w := a.dir(s.cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	s.carried = max(s.carried, mode.seq)
}

// showSession makes the directory's values the session has not seen reach the
// editor, once the editor has the response that attached the session. Options a
// mode publication refreshed meanwhile may be newer than the response's, so they
// are sent too, when no such value carried them.
func (a *Agent) showSession(ctx context.Context, id string) {
	s := a.visibleSession(id)
	if s == nil {
		return
	}
	w := a.dir(s.cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if sent := a.show(ctx, w, id, s); s.configDue && !sent {
		a.sendConfig(ctx, s, id)
	}
	s.configDue = false
}

// correctMode makes up for a session/load or session/resume response that
// carries mode, once it is written. An update with a later mode may have reached
// the editor first, and the response put the older mode back, so the later one is
// sent again. written is the number of the mode recorded when the response was
// written: a change after that follows the response anyway. Nothing overtakes a session/new response, which tells the editor
// the session's ID.
func (a *Agent) correctMode(ctx context.Context, id string, mode modeRecord, written uint64) {
	if written <= mode.seq {
		return
	}
	s := a.visibleSession(id)
	if s == nil {
		return
	}
	w := a.dir(s.cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	s.carried = mode.seq  // what the editor has now, whatever another attach is to send
	s.overtaken = written // when it is still to be published, publish sends it
	delete(s.seen, slotMode)
	delete(s.seen, slotModeConfig)
	if a.show(ctx, w, id, s) {
		s.configDue = false // sent after the response, so showSession need not
	}
}

// modeCarriers names the session whose own response carries a mode change, as
// its current mode and in its configOptions. Each is empty when no response
// does.
type modeCarriers struct{ modes, config string }

// publishMode shows the directory's new main agent to its sessions, keeping
// legacy modes and configOptions synchronized. The session that asked through
// session/set_mode already knows the mode and receives only
// config_option_update; one that asked through session/set_config_option has
// configOptions in its response and receives only current_mode_update; one that
// is attaching has both and receives neither. Every other session receives both.
// It runs apart from the request that changed or read the mode, so that request
// never waits for the directory's lock, which an editor write may hold.
func (a *Agent) publishMode(ctx context.Context, cwd string, carriers modeCarriers, mode acp.SessionModeId, seq uint64) {
	defer a.publishing(seq, true)
	a.publishing(seq, false)
	w := a.dir(cwd)
	if w == nil {
		return
	}
	changed := a.refreshConfigs(ctx, cwd)
	w.trMu.Lock()
	defer w.trMu.Unlock()
	a.publish(ctx, cwd, w, slotMode, modeValue(mode, seq), carriers.modes)
	sent := a.publish(ctx, cwd, w, slotModeConfig, modeConfigValue(mode, seq), carriers.config)
	// A session whose options the refresh changed, and that this publication
	// did not reach (the origin, whose response may predate the refresh, or
	// every session when a newer publication superseded this one), is sent
	// them on their own, with the directory's mode as it is now.
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		s := a.visibleSession(id)
		switch {
		case s == nil || sent[id]:
		case id == carriers.config:
			// It follows the response that carries the older options, or
			// the editor would end on those.
			a.tap.afterReply(ctx, func() { a.sendConfig(ctx, s, id) })
		case !s.shown:
			s.configDue = true // showSession sends them once the editor knows the session
		default:
			a.sendConfig(ctx, s, id)
		}
	}
	a.log.DebugContext(ctx, "mode shown to the directory's sessions", "cwd", cwd, "mode", string(mode))
}

// sendConfig sends the session its config options, built as the update is
// written, with the directory's mode then.
func (a *Agent) sendConfig(ctx context.Context, s *session, id string) {
	if turn, ok := a.spans.ctxFor(s, "", ""); ok {
		ctx = turn
	}
	a.sendBuilt(ctx, acp.SessionId(id), &s.configMu, func() acp.SessionUpdate {
		return acp.SessionUpdate{ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
			ConfigOptions: s.configWithMode(a.currentMode(s.cwd).mode), SessionUpdate: "config_option_update",
		}}
	})
}

// showDirectory is what an attach that carries its own state does, with the
// directory's lock held: it records that the response carries mode and sends
// the editor the other values it has not seen, before the response.
func (a *Agent) showDirectory(ctx context.Context, w *workspace, id string, mode modeRecord) {
	s := a.visibleSession(id)
	if s == nil || a.dir(s.cwd) != w {
		return // the session belongs to another directory's lock
	}
	s.carried = max(s.carried, mode.seq)
	a.show(ctx, w, id, s)
}
