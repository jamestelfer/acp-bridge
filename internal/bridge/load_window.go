package bridge

import (
	"slices"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// loadWindow is what the event stream brings for a session from before a
// session/load reads its stored messages until it replays them. The events are
// handled as they come, so a turn's state keeps up, but their conversation is
// shown by the replay: in its place, as new as the bridge has it, and once.
// The directory's trMu guards it.
type loadWindow struct {
	loads int // the loads of the session that have not replayed yet
	// messages and output are the latest event of each message, and of each
	// running command's output, oldest first by when the first of them came.
	messages []*crushevent.Event
	output   []*crushevent.Event
	// read are the messages that a catch-up, or another load, read from Crush
	// and gave the live translator. They are kept apart from the events, since
	// either can be the older.
	read []*crushevent.Message
	// held are the conversation's updates not shown, for a load that fails.
	held []translate.Update
}

// openWindow starts holding back the session's conversation for a load. replay
// or abandonWindow ends it.
func (w *workspace) openWindow(sid string) {
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if w.windows == nil {
		w.windows = map[string]*loadWindow{}
	}
	if w.windows[sid] == nil {
		w.windows[sid] = &loadWindow{}
	}
	w.windows[sid].loads++
}

// leaveWindow takes one load out of the session's window, which ends with the
// last. The caller holds w.trMu.
func (w *workspace) leaveWindow(sid string) (win *loadWindow, ended bool) {
	win = w.windows[sid]
	win.loads--
	if win.loads == 0 {
		delete(w.windows, sid)
	}
	return win, win.loads == 0
}

// abandonWindow ends the window of a load that failed. When no other load is to
// replay the session, the editor is sent what was held back.
func (a *Agent) abandonWindow(w *workspace, sid string) {
	w.trMu.Lock()
	defer w.trMu.Unlock()
	win, ended := w.leaveWindow(sid)
	s := a.visibleSession(sid)
	if !ended || s == nil {
		return
	}
	for i := range win.held {
		u := &win.held[i]
		ctx, _ := a.spans.ctxFor(s, "", u.ToolCallID)
		a.renderHistory(ctx, s, u)
	}
	a.showWindowOutput(w, win)
}

// noteEvent records ev for the session's load, if one has yet to replay it. The
// caller holds w.trMu.
func (w *workspace) noteEvent(sid string, ev *crushevent.Event) {
	win := w.windows[sid]
	if win == nil {
		return
	}
	switch {
	case ev.Message != nil:
		win.messages = putLatest(win.messages, ev, func(e *crushevent.Event) string { return e.Message.ID })
	case ev.Progress != nil:
		win.output = putLatest(win.output, ev, func(e *crushevent.Event) string { return e.Progress.ToolCallID })
	}
}

// noteStored records m, which a catch-up or another load read from Crush, for the
// session's load, as noteEvent does an event. The caller holds w.trMu.
func (w *workspace) noteStored(sid string, m *crushevent.Message) {
	if win := w.windows[sid]; win != nil {
		win.read = append(win.read, m)
	}
}

// putLatest puts ev in place of the event of events with its key, or last.
func putLatest(events []*crushevent.Event, ev *crushevent.Event, key func(*crushevent.Event) string) []*crushevent.Event {
	id := key(ev)
	if i := slices.IndexFunc(events, func(e *crushevent.Event) bool { return key(e) == id }); i >= 0 {
		events[i] = ev
		return events
	}
	return append(events, ev)
}

// merge returns the session's history: the stored messages, then those that came
// since they were read, each as every snapshot the window has of it. Crush sends
// a message whole, and a translator takes only what is new from each snapshot, so
// an older one adds nothing. The stream's goes first, then the latest read, as the
// newest is most often first that way and shows the message's text in one piece;
// but a deletion follows the message it deletes.
func (win *loadWindow) merge(stored []*crushevent.Message) []*crushevent.Event {
	var order []string
	first, rest, last := map[string]*crushevent.Event{}, map[string][]*crushevent.Event{}, map[string]*crushevent.Event{}
	for _, m := range slices.Concat(stored, win.read) {
		if rest[m.ID] == nil {
			order = append(order, m.ID)
		}
		rest[m.ID] = slices.Insert(rest[m.ID], 0, &crushevent.Event{Type: "message", Message: m})
	}
	for _, ev := range win.messages {
		id := ev.Message.ID
		switch {
		case ev.Change == "deleted":
			last[id] = ev
			continue // one not read is gone, and is not shown
		case rest[id] == nil:
			order = append(order, id)
		}
		first[id] = ev
	}
	out := make([]*crushevent.Event, 0, len(stored)+len(win.read)+len(win.messages))
	for _, id := range order {
		if first[id] != nil {
			out = append(out, first[id])
		}
		out = append(out, rest[id]...)
		if last[id] != nil {
			out = append(out, last[id])
		}
	}
	return out
}

// holdBack handles an update of the conversation in s that a load is to replay:
// the turn's state changes now, and the update is kept in case the load fails.
func (a *Agent) holdBack(win *loadWindow, s *session, u *translate.Update) {
	if a.settle(s, u) {
		win.held = append(win.held, *u)
	}
}

// settle changes the turn of s for an update without showing it, and reports
// whether the editor is to be shown it.
func (a *Agent) settle(s *session, u *translate.Update) (show bool) {
	settle := updateKinds[u.Kind].settle
	return settle == nil || settle(a, s, u)
}

// showWindowOutput shows the live output that came during a load, which Crush
// does not store, of the commands that still run. The caller holds w.trMu.
func (a *Agent) showWindowOutput(w *workspace, win *loadWindow) {
	for _, ev := range win.output {
		updates, err := w.tr.Feed(ev)
		if err == nil {
			a.forwardAll(w, updates)
		}
	}
}

// What each kind's live handler changes in the turn, apart from what it shows
// (updateKind.settle).

func settleUserChunk(_ *Agent, s *session, u *translate.Update) bool {
	return !s.takeSent(u.Text, u.MessageID)
}

func settleToolStart(a *Agent, s *session, u *translate.Update) bool {
	a.spans.startTool(s, u)
	return true
}

func settleToolResult(a *Agent, s *session, u *translate.Update) bool {
	s.withdrawQuestions(func(k *ask) bool { return k.toolCallID == u.ToolCallID })
	a.spans.endTool(s, u.ToolCallID, u.IsError)
	return true
}

func settleReport(_ *Agent, s *session, _ *translate.Update) bool { return s.status().active() }

func settleCompaction(_ *Agent, s *session, u *translate.Update) bool {
	s.noteCompaction(u.Kind != translate.CompactionEnded)
	return true
}
