package translate

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"
)

// sessionPayload is the part of Crush's proto.Session the bridge reads from a
// session event.
type sessionPayload struct {
	ID               string  `json:"id"`
	ParentID         string  `json:"parent_session_id"`
	Title            string  `json:"title"`
	UpdatedAt        int64   `json:"updated_at"` // Unix seconds; 0 is unset
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
	Todos            []Todo  `json:"todos"`
}

// session reads a session event. Crush resends the whole session on every
// change to it, so its title, usage and todo list are each reported only when
// they changed.
func (t *Translator) session(change string, raw jsontext.Value) ([]Update, error) {
	var s sessionPayload
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decode session: %w", err)
	}
	if change == "deleted" {
		if st := t.sessions[s.ID]; st != nil {
			st.usage, st.plan, st.title = usage{}, nil, ""
		}
		return nil, nil
	}
	updates := t.title(change, &s)
	updates = append(updates, t.Usage(s.ID, s.PromptTokens, s.CompletionTokens, s.Cost)...)
	return append(updates, t.FeedPlan(s.ID, s.Todos)...), nil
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
func (t *Translator) title(change string, s *sessionPayload) []Update {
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
