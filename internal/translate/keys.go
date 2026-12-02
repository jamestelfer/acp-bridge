package translate

import (
	"encoding/json/v2"
	"fmt"
)

// Keys are the identifiers that say which operation a Crush event belongs to,
// read without translating the event.
type Keys struct {
	// Type is the event's outer type: "message", "permission_request", and so on.
	Type string
	// SessionID is the Crush session the event is about, or "" when it names none.
	SessionID string
	// ParentSessionID is the parent a session event names: the session that
	// started a subagent's session, or "" for a top-level session.
	ParentSessionID string
	// Role is the role of a message event.
	Role string
	// ToolCallIDs are the tool calls a message event carries, in order: a
	// message snapshot holds every call of the turn so far.
	ToolCallIDs []string
	// PermissionID is the permission request a permission_request event raises.
	PermissionID string
	// BatchID is the question batch of a question_batch_request or
	// question_batch_notification event.
	BatchID string
}

// KeysOf reads the routing keys of the data field of one SSE event.
func KeysOf(data []byte) (Keys, error) {
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return Keys{}, fmt.Errorf("decode event envelope: %w", err)
	}
	k := Keys{Type: env.Type}
	raw := env.Payload.Payload

	switch env.Type {
	case "message":
		var m message
		if err := json.Unmarshal(raw, &m); err != nil {
			return k, fmt.Errorf("decode message: %w", err)
		}
		k.SessionID, k.Role = m.SessionID, m.Role
		for _, p := range m.Parts {
			if id := toolCallID(p); id != "" {
				k.ToolCallIDs = append(k.ToolCallIDs, id)
			}
		}
	case "permission_request", "question_batch_request":
		var d struct {
			ID         string `json:"id"`
			SessionID  string `json:"session_id"`
			ToolCallID string `json:"tool_call_id"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return k, fmt.Errorf("decode %s: %w", env.Type, err)
		}
		k.SessionID = d.SessionID
		if d.ToolCallID != "" {
			k.ToolCallIDs = []string{d.ToolCallID}
		}
		if env.Type == "permission_request" {
			k.PermissionID = d.ID
		} else {
			k.BatchID = d.ID
		}
	case "question_batch_notification":
		var d struct {
			BatchID   string `json:"batch_id"`
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return k, fmt.Errorf("decode %s: %w", env.Type, err)
		}
		k.SessionID, k.BatchID = d.SessionID, d.BatchID
	case "session":
		var d struct {
			ID     string `json:"id"`
			Parent string `json:"parent_session_id"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return k, fmt.Errorf("decode session: %w", err)
		}
		k.SessionID, k.ParentSessionID = d.ID, d.Parent
	default:
		var d struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(raw, &d) // an event of a type the bridge does not know may name no session
		k.SessionID = d.SessionID
	}
	return k, nil
}

// toolCallID is the tool call a message part belongs to, or "".
func toolCallID(p part) string {
	var d struct {
		ID         string `json:"id"`
		ToolCallID string `json:"tool_call_id"`
	}
	switch p.Type {
	case "tool_call":
		_ = json.Unmarshal(p.Data, &d)
		return d.ID
	case "tool_result":
		_ = json.Unmarshal(p.Data, &d)
		return d.ToolCallID
	}
	return ""
}
