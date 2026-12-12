// Package crushevent decodes the events of Crush's server-sent event stream,
// and the messages its REST API stores, in one pass each. The bridge's
// translator and subagent tracker read the decoded form instead of decoding
// the same bytes again.
//
// It imports no other package of this module.
package crushevent

import "encoding/json/jsontext"

// Event is one Crush SSE event, decoded once.
type Event struct {
	// Type is the outer type: "message", "session", "permission_request", and
	// so on. Change is the inner type: "created", "updated" or "deleted".
	Type, Change string
	// Data is the SSE data field as received.
	Data []byte

	// Exactly one of these is set, by Type; the others are nil.
	Message     *Message          // "message"
	Session     *Session          // "session"
	Permission  *Permission       // "permission_request"
	Questions   *QuestionBatch    // "question_batch_request"
	Resolved    *QuestionResolved // "question_batch_notification"
	Notified    *PermissionNotice // "permission_notification"
	RunComplete *RunComplete      // "run_complete"
	Progress    *ToolProgress     // "tool_progress"

	// SessionID is the session an event of any other type names, or "".
	SessionID string
}

// Keys are the identifiers that say which operation a Crush event belongs to.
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

// Keys reads the routing keys of the event. It decodes nothing.
func (e *Event) Keys() Keys {
	k := Keys{Type: e.Type, SessionID: e.SessionID}
	switch {
	case e.Message != nil:
		k.SessionID, k.Role = e.Message.SessionID, e.Message.Role
		for i := range e.Message.Parts {
			if id := e.Message.Parts[i].ToolCallID(); id != "" {
				k.ToolCallIDs = append(k.ToolCallIDs, id)
			}
		}
	case e.Permission != nil:
		k.SessionID, k.PermissionID = e.Permission.SessionID, e.Permission.ID
		if e.Permission.ToolCallID != "" {
			k.ToolCallIDs = []string{e.Permission.ToolCallID}
		}
	case e.Questions != nil:
		k.SessionID, k.BatchID = e.Questions.SessionID, e.Questions.ID
		if e.Questions.ToolCallID != "" {
			k.ToolCallIDs = []string{e.Questions.ToolCallID}
		}
	case e.Resolved != nil:
		k.SessionID, k.BatchID = e.Resolved.SessionID, e.Resolved.BatchID
	case e.Notified != nil:
		k.SessionID = e.Notified.SessionID
		if e.Notified.ToolCallID != "" {
			k.ToolCallIDs = []string{e.Notified.ToolCallID}
		}
	case e.Session != nil:
		k.SessionID, k.ParentSessionID = e.Session.ID, e.Session.ParentID
	case e.RunComplete != nil:
		k.SessionID = e.RunComplete.SessionID
	case e.Progress != nil:
		k.SessionID = e.Progress.SessionID
		if e.Progress.ToolCallID != "" {
			k.ToolCallIDs = []string{e.Progress.ToolCallID}
		}
	}
	return k
}

// Message is a Crush message, as events and the stored message list carry it.
type Message struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Parts     []Part `json:"parts"`
	// IsSummary marks the message Crush writes when it compacts a session.
	IsSummary bool `json:"is_summary_message"`
}

// Part is one message part. Its data is decoded by Type in the same pass as the
// message; a type the bridge does not read is skipped.
type Part struct {
	Type       string
	Text       *Text       // "text"
	Reasoning  *Reasoning  // "reasoning"
	ToolCall   *ToolCall   // "tool_call"
	ToolResult *ToolResult // "tool_result"
	Finish     *Finish     // "finish"
	Report     *Report     // "sub_agent_report"
	// Err is set when the part's data did not fit its type's shape. The other
	// fields are then unset, and the rest of the message is still decoded.
	Err error

	// callID is the tool call a part of the wrong shape named, when it could
	// still be read, so routing by tool call is unchanged.
	callID string
}

// ToolCallID is the tool call the part belongs to, or "".
func (p *Part) ToolCallID() string {
	switch {
	case p.ToolCall != nil:
		return p.ToolCall.ID
	case p.ToolResult != nil:
		return p.ToolResult.ToolCallID
	}
	return p.callID
}

// Text is a "text" part.
type Text struct {
	Text   string `json:"text"`
	Hidden bool   `json:"hidden"`
}

// Reasoning is a "reasoning" part.
type Reasoning struct {
	Thinking string `json:"thinking"`
}

// ToolCall is a "tool_call" part. Input is a JSON document stored in a string.
type ToolCall struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Input    string `json:"input"`
	Finished bool   `json:"finished"`
}

// ToolResult is a "tool_result" part. Metadata is a JSON document stored in a
// string.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	Metadata   string `json:"metadata"`
	IsError    bool   `json:"is_error"`
}

// Finish is a "finish" part.
type Finish struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Details string `json:"details"`
}

// Report is a "sub_agent_report" part: the report of a subagent's work.
type Report struct {
	Label  string `json:"label"`
	Output string `json:"output"`
	Failed bool   `json:"failed"`
	Job    string `json:"job"`
}

// Session is the part of Crush's proto.Session the bridge reads from a session
// event.
type Session struct {
	ID               string  `json:"id"`
	ParentID         string  `json:"parent_session_id"`
	Title            string  `json:"title"`
	UpdatedAt        int64   `json:"updated_at"` // Unix seconds; 0 is unset
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
	Todos            []Todo  `json:"todos"`
}

// Todo is one item of a session's todo list.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"active_form,omitzero"`
}

// Permission is a permission_request event's payload.
type Permission struct {
	ID          string         `json:"id"`
	SessionID   string         `json:"session_id"`
	ToolCallID  string         `json:"tool_call_id"`
	ToolName    string         `json:"tool_name"`
	Description string         `json:"description"`
	Params      jsontext.Value `json:"params"`
	// Raw is the payload as received, a sub-slice of Event.Data, for Grant.
	Raw jsontext.Value `json:"-"`
}

// QuestionBatch is a question_batch_request event's payload.
type QuestionBatch struct {
	ID                 string     `json:"id"`
	SessionID          string     `json:"session_id"`
	ToolCallID         string     `json:"tool_call_id"`
	Questions          []Question `json:"questions"`
	ConfirmTitle       string     `json:"confirm_title"`
	ConfirmDescription string     `json:"confirm_description"`
}

// QuestionType is the kind of answer a Question takes.
type QuestionType string

// The kinds of question Crush asks.
const (
	YesNo        QuestionType = "yes_no"
	SingleChoice QuestionType = "single_choice"
	MultiChoice  QuestionType = "multi_choice"
	FreeText     QuestionType = "free_text"
)

// Question is one question of a batch, as Crush's proto.QuestionItem encodes it.
type Question struct {
	ID          string       `json:"id"`
	Type        QuestionType `json:"type"`
	Label       string       `json:"label,omitzero"`
	Text        string       `json:"question"`
	Description string       `json:"description,omitzero"`
	Choices     []Choice     `json:"choices,omitzero"`
}

// Choice is one option of a single_choice or multi_choice Question.
type Choice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitzero"`
}

// QuestionResolved is a question_batch_notification event's payload.
type QuestionResolved struct {
	BatchID   string `json:"batch_id"`
	SessionID string `json:"session_id"`
}

// PermissionNotice is a permission_notification event's payload: a permission
// request was raised (all three flags false) or settled. Crush names the tool
// call, not the request.
type PermissionNotice struct {
	SessionID  string `json:"session_id"`
	ToolCallID string `json:"tool_call_id"`
	Granted    bool   `json:"granted"`
	Denied     bool   `json:"denied"`
	Cancelled  bool   `json:"cancelled"`
}

// RunComplete is a run_complete event's payload. Its text is the run's final
// assistant text, which the message events deliver; it is not read.
type RunComplete struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
	MessageID string `json:"message_id"`
	Error     string `json:"error"`
	Cancelled bool   `json:"cancelled"`
}

// ToolProgress is a tool_progress event's payload: what a running shell command
// has printed so far, or the tail of it, whole in every event. Crush stores
// none of them.
type ToolProgress struct {
	SessionID  string `json:"session_id"`
	ToolCallID string `json:"tool_call_id"`
	Output     string `json:"output"`
}
