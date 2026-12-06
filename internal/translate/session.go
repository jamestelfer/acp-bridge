package translate

import (
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
)

// session reads a session event. Crush resends the whole session on every
// change to it, so its title, usage and todo list are each reported only when
// they changed.
func (t *Translator) session(change string, s *crushevent.Session) []Update {
	if change == "deleted" {
		if st := t.sessions[s.ID]; st != nil {
			st.usage, st.plan, st.title = usage{}, nil, ""
		}
		return nil
	}
	updates := t.title(change, s)
	updates = append(updates, t.Usage(s.ID, s.PromptTokens, s.CompletionTokens, s.Cost)...)
	return append(updates, t.FeedPlan(s.ID, todosOf(s.Todos))...)
}

// todosOf converts the todo list of a parsed session.
func todosOf(in []crushevent.Todo) []Todo {
	if len(in) == 0 {
		return nil
	}
	out := make([]Todo, len(in))
	for i, td := range in {
		out[i] = Todo{Content: td.Content, Status: TodoStatus(td.Status), ActiveForm: td.ActiveForm}
	}
	return out
}

// KnowTitle records title as the one the editor already has for the session,
// so a session event that repeats it reports nothing.
func (t *Translator) KnowTitle(sessionID, title string) {
	t.state(sessionID).title = title
}

// Title returns the session's title as the translator last saw or was told it.
func (t *Translator) Title(sessionID string) string {
	if st := t.sessions[sessionID]; st != nil {
		return st.title
	}
	return ""
}

// title reads a session event's title. A created session's title is the one
// its creator chose, such as the bridge's placeholder, and a subagent's
// session is not an ACP session.
func (t *Translator) title(change string, s *crushevent.Session) []Update {
	switch {
	case s.ParentID != "" || s.Title == "":
		return nil
	case change == "created":
		t.KnowTitle(s.ID, s.Title)
		return nil
	}
	var updatedAt time.Time
	if s.UpdatedAt != 0 {
		updatedAt = time.Unix(s.UpdatedAt, 0)
	}
	return t.FeedTitle(s.ID, s.Title, updatedAt)
}

// FeedTitle returns a SessionInfoChanged update for a top-level session's
// title, unless the editor already has it. A zero updatedAt is no time.
func (t *Translator) FeedTitle(sessionID, title string, updatedAt time.Time) []Update {
	st := t.state(sessionID)
	if title == "" || st.title == title {
		return nil
	}
	st.title = title
	return []Update{{Kind: SessionInfoChanged, SessionID: sessionID, Title: title, UpdatedAt: updatedAt.UTC()}}
}
