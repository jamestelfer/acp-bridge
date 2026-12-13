package bridge

import (
	"cmp"
	"context"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// showPlan sends a session's todo list to the editor as its plan, which the
// editor replaces whole. The todos tool call that changed the list is shown
// as well, as any other tool call.
func (a *Agent) showPlan(ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	a.send(ctx, sid, acp.UpdatePlan(planEntries(u.Todos)...))
}

// planEntries maps Crush todos to ACP plan entries. The entry is the todo's
// imperative content, which stays the same as the todo moves through its
// statuses, so the editor shows one task changing state rather than its text
// changing. Crush has no priority.
func planEntries(todos []translate.Todo) []acp.PlanEntry {
	entries := make([]acp.PlanEntry, len(todos))
	for i, td := range todos {
		entries[i] = acp.PlanEntry{
			Content:  cmp.Or(td.Content, td.ActiveForm),
			Status:   planStatus(td.Status),
			Priority: acp.PlanEntryPriorityMedium,
		}
	}
	return entries
}

func planStatus(s translate.TodoStatus) acp.PlanEntryStatus {
	switch s {
	case translate.TodoInProgress:
		return acp.PlanEntryStatusInProgress
	case translate.TodoCompleted:
		return acp.PlanEntryStatusCompleted
	default:
		return acp.PlanEntryStatusPending
	}
}

// recordOf is a stored session in the form a session event carries it, so one
// translation serves both.
func recordOf(s *crush.Session) *crushevent.Session {
	rec := &crushevent.Session{
		ID: s.ID, ParentID: s.ParentID, Title: s.Title,
		PromptTokens: s.PromptTokens, CompletionTokens: s.CompletionTokens, Cost: s.Cost,
	}
	if !s.UpdatedAt.IsZero() {
		rec.UpdatedAt = s.UpdatedAt.Unix()
	}
	for _, td := range s.Todos {
		rec.Todos = append(rec.Todos, crushevent.Todo(td))
	}
	return rec
}

// attachRecord sends what Crush stores on a session, such as its usage and plan,
// to an editor that attaches to it, or what the stream brought since it was read.
// The directory's translator records it, so the stream does not send it again.
// The caller holds w.trMu.
func (a *Agent) attachRecord(w *workspace, stored *storedSession) {
	a.forwardAll(w, w.tr.AttachSession(recordOf(&stored.Session), stored.records))
}

// catchUpSessions sends what changed on the record of each session this bridge
// views in cwd, its title, usage and plan, while events were lost. The REST
// listing has what the lost session events carried.
// It reports whether it could read the listing.
func (a *Agent) catchUpSessions(ctx context.Context, b Backend, cwd string, w *workspace) (caughtUp bool) {
	viewed := a.sessionsIn(cwd)
	if len(viewed) == 0 {
		return true
	}
	sessions, err := a.listStored(ctx, w, b)
	if err != nil {
		a.log.WarnContext(ctx, "sessions not caught up after the event stream closed", "cwd", cwd, "error", err)
		return false
	}
	a.dropMissing(ctx, b, w, viewed, sessions)
	w.trMu.Lock()
	defer w.trMu.Unlock()
	for i := range sessions {
		stored := &sessions[i]
		if _, ok := viewed[stored.ID]; !ok || a.isDeleted(w, stored.ID) {
			continue
		}
		a.forwardAll(w, w.tr.FeedSession(recordOf(stored)))
	}
	return true
}

// catchUpCompactions ends the compactions the editor saw start in cwd's
// sessions and that ended while events were lost: as stored, when Crush
// kept the summary, else as cancelled, since Crush deletes the summary of a
// compaction that was cancelled.
func (a *Agent) catchUpCompactions(ctx context.Context, b Backend, cwd string, w *workspace) {
	for id := range a.sessionsIn(cwd) {
		w.trMu.Lock()
		open := w.tr.OpenCompactions(id)
		w.trMu.Unlock()
		if len(open) == 0 {
			continue
		}
		raws, err := b.Messages(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "compaction not caught up after the event stream closed", "session_id", id, "error", err)
			continue
		}
		stored := map[string]*crushevent.Message{}
		for _, m := range a.parseStored(ctx, id, raws) {
			if m.IsSummary {
				stored[m.ID] = m
			}
		}
		w.trMu.Lock()
		for _, msgID := range open {
			var updates []translate.Update
			if m, ok := stored[msgID]; ok {
				updates, _ = w.tr.FeedMessage(m)
				w.noteStored(id, m)
			} else {
				updates = w.tr.CancelCompaction(id, msgID)
				w.noteEvent(id, &crushevent.Event{Type: "message", Change: "deleted", Message: &crushevent.Message{ID: msgID, SessionID: id, IsSummary: true}})
			}
			a.forwardAll(w, updates)
		}
		w.trMu.Unlock()
	}
}
