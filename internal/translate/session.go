package translate

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
)

// sessionPayload is the part of Crush's proto.Session the bridge reads from a
// session event.
type sessionPayload struct {
	ID               string  `json:"id"`
	ParentID         string  `json:"parent_session_id"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
	Todos            []Todo  `json:"todos"`
}

// session reads a session event. Crush resends the whole session on every
// change to it, so its usage and todo list are each reported only when they
// changed.
func (t *Translator) session(change string, raw jsontext.Value) ([]Update, error) {
	var s sessionPayload
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decode session: %w", err)
	}
	if change == "deleted" {
		delete(t.usage, s.ID)
		delete(t.plans, s.ID)
		return nil, nil
	}
	updates := t.Usage(s.ID, s.PromptTokens, s.CompletionTokens, s.Cost)
	return append(updates, t.FeedPlan(s.ID, s.Todos)...), nil
}
