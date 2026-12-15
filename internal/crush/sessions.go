package crush

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Session is a stored Crush session.
type Session struct {
	ID           string
	ParentID     string // set for a sub-agent's session
	Title        string
	MessageCount int64
	UpdatedAt    time.Time
	Busy         bool // a turn is running
	// PromptTokens and CompletionTokens are the latest step's: together they
	// are the tokens in the context window, not a total across turns.
	PromptTokens     int64
	CompletionTokens int64
	Cost             float64 // cumulative, in USD, subagents' costs included
	Todos            []Todo  // the list the agent's todos tool keeps, in order
}

// Todo is one entry of a session's todo list. Status is pending, in_progress
// or completed; ActiveForm is the task in the present continuous.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"active_form"`
}

// storedSession is a session as Crush's session endpoints return it.
type storedSession struct {
	ID           string `json:"id"`
	ParentID     string `json:"parent_session_id"`
	Title        string `json:"title"`
	MessageCount int64  `json:"message_count"`
	UpdatedAt    int64  `json:"updated_at"` // Unix seconds
	Busy         bool   `json:"is_busy"`

	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
	Todos            []Todo  `json:"todos"`
}

func (s storedSession) session() Session {
	out := Session{ID: s.ID, ParentID: s.ParentID, Title: s.Title, MessageCount: s.MessageCount, Busy: s.Busy,
		PromptTokens: s.PromptTokens, CompletionTokens: s.CompletionTokens, Cost: s.Cost, Todos: s.Todos,
	}
	if s.UpdatedAt != 0 { // unset, not 1970
		out.UpdatedAt = time.Unix(s.UpdatedAt, 0)
	}
	return out
}

// Sessions lists the workspace's sessions, including sub-agent sessions.
func (w *Workspace) Sessions(ctx context.Context) ([]Session, error) {
	return w.c.sessionsAt(ctx, w.path("/sessions"))
}

// WorkspaceSessions lists the sessions of an already-open workspace by ID,
// without opening it or registering this client on it.
func (c *Client) WorkspaceSessions(ctx context.Context, workspaceID string) ([]Session, error) {
	return c.sessionsAt(ctx, "/workspaces/"+url.PathEscape(workspaceID)+"/sessions")
}

func (c *Client) sessionsAt(ctx context.Context, path string) ([]Session, error) {
	var raw []storedSession
	if err := c.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	out := make([]Session, len(raw))
	for i, s := range raw {
		out[i] = s.session()
	}
	return out, nil
}

// Session returns one stored session, its parent included, or ErrNoSession when
// the workspace has no such session. Crush's
// GET /agent/sessions/{id} cannot serve for the parent: it fills in only the
// ID, title and is_busy.
func (w *Workspace) Session(ctx context.Context, sessionID string) (Session, error) {
	var raw storedSession
	if err := w.c.do(ctx, http.MethodGet, w.path("/sessions/"+url.PathEscape(sessionID)), nil, &raw); err != nil {
		return Session{}, fmt.Errorf("get session: %w", err)
	}
	return raw.session(), nil
}

// SessionBusy reports whether a session has a run in flight, from
// GET …/agent/sessions/{id}. Unlike the is_busy of a session event, which is
// always false, it tracks runs, a subagent's and a backgrounded fetch's
// included.
func (w *Workspace) SessionBusy(ctx context.Context, sessionID string) (bool, error) {
	var out struct {
		Busy bool `json:"is_busy"`
	}
	if err := w.c.do(ctx, http.MethodGet, w.path("/agent/sessions/"+url.PathEscape(sessionID)), nil, &out); err != nil {
		return false, fmt.Errorf("agent session: %w", err)
	}
	return out.Busy, nil
}

// Messages returns a session's messages in order, each in the form the event
// stream carries.
func (w *Workspace) Messages(ctx context.Context, sessionID string) ([]jsontext.Value, error) {
	var out []jsontext.Value
	if err := w.c.do(ctx, http.MethodGet, w.path("/sessions/"+url.PathEscape(sessionID)+"/messages"), nil, &out); err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	return out, nil
}

// DeleteSession removes a session from Crush with its descendants, their messages
// and their file history. Crush does not stop a run in the session first. It
// returns ErrNoSession when the workspace has no such session.
func (w *Workspace) DeleteSession(ctx context.Context, sessionID string) error {
	if err := w.c.do(ctx, http.MethodDelete, w.path("/sessions/"+url.PathEscape(sessionID)), nil, nil); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}
