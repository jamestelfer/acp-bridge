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
func (a *Agent) showPlan(ctx context.Context, sid acp.SessionId, u *translate.Update) {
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

// todosOf is a stored session's todo list in the translator's form.
func todosOf(s *crush.Session) []translate.Todo {
	if len(s.Todos) == 0 {
		return nil
	}
	out := make([]translate.Todo, len(s.Todos))
	for i, td := range s.Todos {
		out[i] = translate.Todo{Content: td.Content, Status: translate.TodoStatus(td.Status), ActiveForm: td.ActiveForm}
	}
	return out
}

// restorePlan sends a stored session's plan to an editor that attaches to it,
// and records it in the live translator so the stream does not send it again.
// The caller holds w.trMu.
func (a *Agent) restorePlan(w *workspace, stored crush.Session) {
	todos := todosOf(&stored)
	_ = w.tr.FeedPlan(stored.ID, todos)
	updates := translate.New().FeedPlan(stored.ID, todos)
	for i := range updates {
		a.forward(&updates[i])
	}
}

// catchUpSessions sends the title, usage and plan of each session this bridge
// views in cwd when they changed while events were lost. Crush stores all three
// on the session, so the REST listing has what the lost session events carried.
// It reports whether it could read the listing.
func (a *Agent) catchUpSessions(ctx context.Context, b Backend, cwd string, w *workspace) (caughtUp bool) {
	viewed := a.sessionsIn(cwd)
	if len(viewed) == 0 {
		return true
	}
	sessions, err := b.Sessions(ctx)
	if err != nil {
		a.log.WarnContext(ctx, "sessions not caught up after the event stream closed", "cwd", cwd, "error", err)
		return false
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	for i := range sessions {
		stored := &sessions[i]
		if _, ok := viewed[stored.ID]; !ok {
			continue
		}
		updates := w.tr.FeedTitle(stored.ID, stored.Title, stored.UpdatedAt)
		updates = append(updates, w.tr.Usage(stored.ID, stored.PromptTokens, stored.CompletionTokens, stored.Cost)...)
		updates = append(updates, w.tr.FeedPlan(stored.ID, todosOf(stored))...)
		for i := range updates {
			a.forward(&updates[i])
		}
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
			} else {
				updates = w.tr.CancelCompaction(id, msgID)
			}
			for i := range updates {
				a.forward(&updates[i])
			}
		}
		w.trMu.Unlock()
	}
}
