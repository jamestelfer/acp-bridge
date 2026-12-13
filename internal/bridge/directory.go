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
	s.markSeen(slot, v.gen)
	var guard sync.Locker
	if v.config {
		guard = &s.configMu
	}
	a.sendState(ctx, s, id, guard, v.render)
}

// modeValue is the directory value for Crush's main agent as a legacy mode update.
func (a *Agent) modeValue(seq uint64) dirValue {
	return dirValue{seq: seq, render: a.modeUpdate}
}

// modeConfigValue is the directory value for Crush's main agent as a full
// config_option_update built from each session's own model and thought_level.
func (a *Agent) modeConfigValue(seq uint64) dirValue {
	return dirValue{seq: seq, config: true, render: a.configUpdate}
}

// modeUpdate is the session's current_mode_update, with the mode recorded for its
// directory now. Built as it is written, it never shows a session an older mode
// than one the session has set since the update was queued. The mode is noted
// under the lock it is read under, so once a change is recorded, sentMode names
// any other mode that is still being written.
func (a *Agent) modeUpdate(s *session) acp.SessionUpdate {
	a.mu.Lock()
	defer a.mu.Unlock()
	s.sentMode = a.modeLocked(s.cwd).mode
	return acp.SessionUpdate{CurrentModeUpdate: &acp.SessionCurrentModeUpdate{
		CurrentModeId: s.sentMode, SessionUpdate: "current_mode_update",
	}}
}

// configUpdate is the session's config_option_update, with its options and its
// directory's mode now. The caller holds s.configMu until the update is written.
func (a *Agent) configUpdate(s *session) acp.SessionUpdate {
	return acp.SessionUpdate{ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
		ConfigOptions: s.configWithMode(a.currentMode(s.cwd).mode), SessionUpdate: "config_option_update",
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

// answerSeqs numbers the mode and the options a response to the editor carries, or
// those recorded at some moment. A higher number is a later change.
type answerSeqs struct {
	mode    uint64 // modeRecord.seq
	options uint64 // sessionOptions.seq
}

// writtenState is what was recorded just before a response to the editor was
// written.
type writtenState struct {
	answerSeqs
	sentMode acp.SessionModeId // session.sentMode
}

// afterAnswer runs then once a response that carries the session's options or the
// mode of cwd, or accepts a mode, has been written. written is what was recorded
// just before that write.
// An update with anything later than the response carries may have reached the
// editor first, and the response then puts the older value back, so then sends
// the later one again. A change made after the write needs no such care: its
// update follows the response.
func (a *Agent) afterAnswer(ctx context.Context, s *session, cwd string, then func(written writtenState)) {
	var written writtenState
	a.tap.beforeReply(ctx, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		written = writtenState{mode: a.modeLocked(cwd).seq, options: s.optionsSeq(), sentMode: s.sentMode}
	})
	a.tap.afterReply(ctx, func() { then(written) })
	if a.answering != nil {
		a.answering()
	}
}

// showSession makes the directory's values the session has not seen reach the
// editor, once the editor has the response that attached the session. answer is
// what that response carries and written is as for afterAnswer.
//
// The session's options are sent too when the response carried older ones, or a
// refresh changed them before the editor knew the session, and no directory value
// carried them.
func (a *Agent) showSession(ctx context.Context, id string, answer answerSeqs, written writtenState) {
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
	if written.mode > answer.mode {
		s.carried = answer.mode    // what the editor has now, whatever another attach is to send
		s.overtaken = written.mode // when it is still to be published, publish sends it
		delete(s.seen, slotMode)
		delete(s.seen, slotModeConfig)
	}
	if sent := a.show(ctx, w, id, s); !sent && (s.configDue || written.options > answer.options) {
		a.sendConfig(ctx, s, id)
	}
	s.configDue = false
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
// Updates around a response can still leave its session on another mode, which
// SetSessionMode, answerOptions and showSession put right after it.
// It runs apart from the request that changed or read the mode, so that request
// never waits for the directory's lock, which an editor write may hold.
func (a *Agent) publishMode(ctx context.Context, cwd string, carriers modeCarriers, seq uint64) {
	defer a.publishing(seq, true)
	a.publishing(seq, false)
	w := a.dir(cwd)
	if w == nil {
		return
	}
	changed := a.refreshConfigs(ctx, cwd)
	w.trMu.Lock()
	defer w.trMu.Unlock()
	a.publish(ctx, cwd, w, slotMode, a.modeValue(seq), carriers.modes)
	sent := a.publish(ctx, cwd, w, slotModeConfig, a.modeConfigValue(seq), carriers.config)
	// A session whose options the refresh changed, and that this publication
	// did not reach (the origin, whose response may predate the refresh, or
	// every session when a newer publication superseded this one), is sent
	// them on their own, with the directory's mode as it is now.
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		s := a.visibleSession(id)
		switch {
		case s == nil || sent[id]:
		case !s.shown:
			s.configDue = true // showSession sends them once the editor knows the session
		case id == carriers.config && a.tap.unanswered(ctx):
			// The check made when its response is written (afterAnswer) sends
			// them after it, if it carries older ones. A response written just
			// before this point has been checked too, so the default case may
			// send the same options a second time, which changes nothing.
		default:
			a.sendConfig(ctx, s, id)
		}
	}
	a.log.DebugContext(ctx, "mode shown to the directory's sessions", "cwd", cwd, "mode", string(a.currentMode(cwd).mode))
}

// sendConfig sends the session its config options, built as the update is
// written, with the directory's mode then.
func (a *Agent) sendConfig(ctx context.Context, s *session, id string) {
	a.sendState(ctx, s, id, &s.configMu, a.configUpdate)
}

// sendState sends the session an update render builds from its state as it is
// written, in its turn's trace when it has one, else in ctx's. guard is as for
// sendBuilt.
func (a *Agent) sendState(ctx context.Context, s *session, id string, guard sync.Locker, render func(*session) acp.SessionUpdate) {
	if turn, ok := a.spans.ctxFor(s, "", ""); ok {
		ctx = turn
	}
	a.sendBuilt(ctx, acp.SessionId(id), guard, func() acp.SessionUpdate { return render(s) })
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
	a.mu.Lock()
	s.sentMode = mode.mode
	a.mu.Unlock()
	a.show(ctx, w, id, s)
}
