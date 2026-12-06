// Package translate converts Crush server-sent events into ACP-shaped updates.
//
// Crush publishes whole-message snapshots. The Translator remembers what it
// has already emitted for each message and returns only the new content.
package translate

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"time"
)

// Kind identifies the type of an Update.
type Kind int

const (
	// MessageChunk is new assistant text.
	MessageChunk Kind = iota + 1
	// ThoughtChunk is new assistant reasoning.
	ThoughtChunk
	// UserChunk is a user message, whoever sent it.
	UserChunk
	// ToolCallStarted is the first sighting of a tool call.
	ToolCallStarted
	// ToolCallInput carries a tool call's complete input, which arrives after
	// the call is first seen.
	ToolCallInput
	// ToolCallFinished carries a tool call's result.
	ToolCallFinished
	// PermissionRequested asks the client to approve a tool call.
	PermissionRequested
	// QuestionAsked carries a batch of questions from Crush's question tool,
	// which waits for the user's answers.
	QuestionAsked
	// QuestionResolved reports that a question batch is no longer pending,
	// whoever answered or cancelled it.
	QuestionResolved
	// TurnEnded closes a prompt turn; StopReason holds the ACP stop reason.
	TurnEnded
	// SubagentReported is a subagent's report, or a background job's, landing
	// in the session that started the work: Label names the work, Text is
	// its output, IsError says it failed or was stopped, and Job is set for a
	// background job.
	SubagentReported
	// RunCompleted is Crush's end of a run: a top-level run in a session
	// whose queue has drained, or a run started by a prompt that carried a
	// run ID. RunID, MessageID, Cancelled and RunError describe it.
	RunCompleted
	// UsageUpdated is a session's new context occupancy, Used, in tokens,
	// or its new cumulative Cost in USD. Unchanged values are not repeated.
	UsageUpdated
	// PlanUpdated is a session's todo list after it changed: Todos holds the
	// whole list, empty when it was cleared.
	PlanUpdated
	// SessionInfoChanged reports a new title for a top-level session: Title
	// holds it, and UpdatedAt when Crush recorded the session's last activity.
	SessionInfoChanged
)

var kindNames = map[Kind]string{
	MessageChunk:        "message_chunk",
	ThoughtChunk:        "thought_chunk",
	UserChunk:           "user_chunk",
	ToolCallStarted:     "tool_call_started",
	ToolCallInput:       "tool_call_input",
	ToolCallFinished:    "tool_call_finished",
	PermissionRequested: "permission_requested",
	QuestionAsked:       "question_asked",
	QuestionResolved:    "question_resolved",
	TurnEnded:           "turn_ended",
	SubagentReported:    "subagent_reported",
	RunCompleted:        "run_completed",
	UsageUpdated:        "usage_updated",
	PlanUpdated:         "plan_updated",
	SessionInfoChanged:  "session_info_changed",
}

// String returns the kind's name, for logs and snapshots.
func (k Kind) String() string {
	if name, ok := kindNames[k]; ok {
		return name
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// Update is a single incremental change derived from a Crush event.
type Update struct {
	Kind      Kind
	SessionID string
	MessageID string
	Text      string

	// Tool call fields, set for ToolCallStarted, ToolCallInput and
	// ToolCallFinished.
	ToolCallID string
	ToolName   string
	Output     string
	IsError    bool
	// RawInput is the tool's JSON arguments: set for ToolCallInput, and for
	// ToolCallFinished when the call's input was seen.
	RawInput jsontext.Value
	// Metadata is the tool result's JSON metadata, set for ToolCallFinished.
	// Edit tools record the file's content before and after in it.
	Metadata jsontext.Value

	// Permission fields, set for PermissionRequested.
	PermissionID  string
	Description   string
	RawPermission jsontext.Value // the request as sent; echoed back to grant it
	// RawParams is the tool's parameters as shown in a permission request: set
	// for PermissionRequested, and for ToolCallFinished when Crush asked.
	RawParams jsontext.Value

	// Question fields, set for QuestionAsked. BatchID names the batch when it
	// is answered or cancelled, and is also set for QuestionResolved;
	// ToolCallID is the question tool's call.
	BatchID            string
	Questions          []Question
	ConfirmTitle       string
	ConfirmDescription string

	// StopReason is set for TurnEnded: end_turn, cancelled, max_tokens or error.
	StopReason string
	// Provider is the Crush provider of the model that ran the turn, set for
	// TurnEnded when Crush records it.
	Provider string
	// Model is the model that ran the turn, set for TurnEnded when Crush
	// records it.
	Model string
	// ErrorTitle and ErrorDetail are Crush's account of a turn that ended in
	// an error, set for TurnEnded when Crush gives one.
	ErrorTitle  string
	ErrorDetail string

	// Label and Job are set for SubagentReported: the label Crush gave the
	// work, and the background job's ID when a job reported.
	Label string
	Job   string

	// RunID is the run ID the prompt that started the run carried, set for
	// RunCompleted; empty when that prompt carried none. MessageID names the
	// run's last assistant message, when it has one.
	RunID string
	// Cancelled is set for a RunCompleted run that was cancelled.
	Cancelled bool
	// RunError is the error a RunCompleted run ended with, if any.
	RunError string

	// Used and Cost are set for UsageUpdated.
	Used int64
	Cost float64

	// Todos is the session's whole todo list, set for PlanUpdated.
	Todos []Todo

	// Title and UpdatedAt are set for SessionInfoChanged. UpdatedAt is zero
	// when Crush recorded no time.
	Title     string
	UpdatedAt time.Time
}

// QuestionType is the kind of answer a Question expects.
type QuestionType string

// The question types Crush's question tool asks.
const (
	YesNo        QuestionType = "yes_no"
	SingleChoice QuestionType = "single_choice"
	MultiChoice  QuestionType = "multi_choice"
	FreeText     QuestionType = "free_text"
)

// Question is one question of a batch, as Crush's proto.QuestionItem encodes
// it.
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

// Translator turns a stream of Crush events into Updates. It is not safe for
// concurrent use. What it remembers it keeps per session: Crush's tool call
// IDs are unique only within a session, so two sessions may share one.
type Translator struct {
	sessions map[string]*sessionState // created on first use
}

// sessionState is what the translator has seen, and what it has told the
// editor, of one session.
type sessionState struct {
	sentText    map[string]int // by message ID
	sentThought map[string]int
	sentUser    map[string]int
	startedTool map[string]bool // by tool call ID
	inputTool   map[string]bool
	doneTool    map[string]bool
	// input and params hold a running call's input and permission
	// parameters until its result arrives.
	input    map[string]jsontext.Value
	params   map[string]jsontext.Value
	ended    map[string]bool // messages whose turn end was emitted
	reported map[string]bool // messages whose report was emitted
	usage    usage           // the last usage emitted
	plan     []Todo          // the last non-empty todo list
	title    string          // the title the editor has
}

func newSessionState() *sessionState {
	return &sessionState{
		sentText:    map[string]int{},
		sentThought: map[string]int{},
		sentUser:    map[string]int{},
		startedTool: map[string]bool{},
		inputTool:   map[string]bool{},
		doneTool:    map[string]bool{},
		input:       map[string]jsontext.Value{},
		params:      map[string]jsontext.Value{},
		ended:       map[string]bool{},
		reported:    map[string]bool{},
	}
}

type usage struct {
	used int64
	cost float64
}

// New returns a Translator with no history.
func New() *Translator {
	return &Translator{sessions: map[string]*sessionState{}}
}

// state returns what the translator holds for the session, starting it when
// there is none.
func (t *Translator) state(id string) *sessionState {
	s := t.sessions[id]
	if s == nil {
		s = newSessionState()
		t.sessions[id] = s
	}
	return s
}

// Forget drops everything the translator recorded for the sessions. Events for
// them that arrive later are translated as if the sessions were new. Nothing
// calls it yet: the one teardown for a session does.
func (t *Translator) Forget(ids ...string) {
	for _, id := range ids {
		delete(t.sessions, id)
	}
}

// envelope is the shape every Crush event shares: the outer type names the
// stream, the inner type the change (created, updated or deleted).
type envelope struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string         `json:"type"`
		Payload jsontext.Value `json:"payload"`
	} `json:"payload"`
}

type message struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Parts     []part `json:"parts"`
}

type part struct {
	Type string         `json:"type"`
	Data jsontext.Value `json:"data"`
}

// Feed consumes the data field of one SSE event and returns any updates.
func (t *Translator) Feed(data []byte) ([]Update, error) {
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decode event envelope: %w", err)
	}

	switch env.Type {
	case "message":
		return t.message(env.Payload.Payload)
	case "permission_request":
		return t.permission(env.Payload.Payload)
	case "question_batch_request":
		return question(env.Payload.Payload)
	case "question_batch_notification":
		return questionResolved(env.Payload.Payload)
	case "run_complete":
		return runComplete(env.Payload.Payload)
	case "session":
		return t.session(env.Payload.Type, env.Payload.Payload)
	default:
		return nil, nil
	}
}

// FeedMessage consumes one stored message, as the server's message list
// returns it, and returns any updates. It replays a session's history.
func (t *Translator) FeedMessage(raw jsontext.Value) ([]Update, error) {
	return t.message(raw)
}

func (t *Translator) message(raw jsontext.Value) ([]Update, error) {
	var msg message
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}

	var updates []Update
	for _, p := range msg.Parts {
		u, err := t.part(msg, p)
		if err != nil {
			return nil, fmt.Errorf("decode %s part: %w", p.Type, err)
		}
		updates = append(updates, u...)
	}
	for i := range updates {
		updates[i].SessionID = msg.SessionID
	}
	return updates, nil
}

func (t *Translator) part(msg message, p part) ([]Update, error) {
	assistant := msg.Role == "assistant"

	if msg.Role == "user" {
		return t.userPart(msg, p)
	}

	switch p.Type {
	case "tool_call":
		return t.toolCall(msg.SessionID, p.Data)
	case "tool_result":
		return t.toolResult(msg.SessionID, p.Data)
	case "finish":
		if assistant {
			return t.finish(msg, p.Data)
		}
	case "text":
		if assistant {
			var d struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(p.Data, &d); err != nil {
				return nil, err
			}
			return delta(MessageChunk, msg.ID, d.Text, t.state(msg.SessionID).sentText), nil
		}
	case "reasoning":
		if assistant {
			var d struct {
				Thinking string `json:"thinking"`
			}
			if err := json.Unmarshal(p.Data, &d); err != nil {
				return nil, err
			}
			return delta(ThoughtChunk, msg.ID, d.Thinking, t.state(msg.SessionID).sentThought), nil
		}
	}
	return nil, nil
}

// userPart reads a part of a user message: its visible text, or a subagent's
// report that Crush posted as the message.
func (t *Translator) userPart(msg message, p part) ([]Update, error) {
	switch p.Type {
	case "sub_agent_report":
		return t.report(msg, p.Data)
	case "text":
		var d struct {
			Text   string `json:"text"`
			Hidden bool   `json:"hidden"`
		}
		if err := json.Unmarshal(p.Data, &d); err != nil {
			return nil, err
		}
		if d.Hidden {
			return nil, nil
		}
		return delta(UserChunk, msg.ID, d.Text, t.state(msg.SessionID).sentUser), nil
	}
	return nil, nil
}

// report reads a sub_agent_report part: Crush posts it, in a user message, into
// the session that dispatched or backgrounded the work when the work ends.
func (t *Translator) report(msg message, data jsontext.Value) ([]Update, error) {
	st := t.state(msg.SessionID)
	if st.reported[msg.ID] {
		return nil, nil
	}
	var d struct {
		Label  string `json:"label"`
		Output string `json:"output"`
		Failed bool   `json:"failed"`
		Job    string `json:"job"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	st.reported[msg.ID] = true
	return []Update{{
		Kind: SubagentReported, MessageID: msg.ID, Label: d.Label, Text: d.Output, IsError: d.Failed, Job: d.Job,
	}}, nil
}

func (t *Translator) toolCall(sessionID string, data jsontext.Value) ([]Update, error) {
	var d struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Input    string `json:"input"`
		Finished bool   `json:"finished"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}

	st := t.state(sessionID)
	var updates []Update
	if !st.startedTool[d.ID] {
		st.startedTool[d.ID] = true
		updates = append(updates, Update{Kind: ToolCallStarted, ToolCallID: d.ID, ToolName: d.Name})
	}
	if d.Finished && d.Input != "" && !st.inputTool[d.ID] {
		st.inputTool[d.ID] = true
		st.input[d.ID] = jsontext.Value(d.Input)
		updates = append(updates, Update{
			Kind: ToolCallInput, ToolCallID: d.ID, ToolName: d.Name, RawInput: jsontext.Value(d.Input),
		})
	}
	return updates, nil
}

func (t *Translator) toolResult(sessionID string, data jsontext.Value) ([]Update, error) {
	var d struct {
		ToolCallID string `json:"tool_call_id"`
		Name       string `json:"name"`
		Content    string `json:"content"`
		Metadata   string `json:"metadata"`
		IsError    bool   `json:"is_error"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	st := t.state(sessionID)
	if st.doneTool[d.ToolCallID] {
		return nil, nil
	}
	st.doneTool[d.ToolCallID] = true

	u := Update{
		Kind: ToolCallFinished, ToolCallID: d.ToolCallID, ToolName: d.Name,
		Output: d.Content, IsError: d.IsError,
		RawInput: st.input[d.ToolCallID], RawParams: st.params[d.ToolCallID],
	}
	delete(st.input, d.ToolCallID)
	delete(st.params, d.ToolCallID)
	// Crush stores the metadata as a JSON document inside a string.
	if meta := jsontext.Value(d.Metadata); meta.IsValid() && len(meta) > 0 {
		u.Metadata = meta
	}
	return []Update{u}, nil
}

func (t *Translator) finish(msg message, data jsontext.Value) ([]Update, error) {
	st := t.state(msg.SessionID)
	if st.ended[msg.ID] {
		return nil, nil
	}
	var d struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Details string `json:"details"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	reason, ok := stopReason(d.Reason)
	if !ok {
		return nil, nil
	}
	st.ended[msg.ID] = true
	u := Update{Kind: TurnEnded, MessageID: msg.ID, StopReason: reason, Provider: msg.Provider, Model: msg.Model}
	if d.Reason == "error" {
		u.ErrorTitle, u.ErrorDetail = stripEscapes(d.Message), stripEscapes(d.Details)
	}
	return []Update{u}, nil
}

// escapes matches terminal escape sequences: OSC strings such as hyperlinks,
// CSI sequences such as colour, and other two-byte escapes.
var escapes = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b[@-Z\\-_]`)

// stripEscapes removes the terminal styling Crush renders into some error
// details, such as the lipgloss hyperlink in its Copilot "model not enabled"
// finish, so an editor shows plain text.
func stripEscapes(s string) string {
	return escapes.ReplaceAllString(s, "")
}

func (t *Translator) permission(raw jsontext.Value) ([]Update, error) {
	var d struct {
		ID          string         `json:"id"`
		SessionID   string         `json:"session_id"`
		ToolCallID  string         `json:"tool_call_id"`
		ToolName    string         `json:"tool_name"`
		Description string         `json:"description"`
		Params      jsontext.Value `json:"params"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("decode permission request: %w", err)
	}
	if st := t.state(d.SessionID); len(d.Params) > 0 && !st.doneTool[d.ToolCallID] {
		st.params[d.ToolCallID] = d.Params
	}
	return []Update{{
		Kind: PermissionRequested, SessionID: d.SessionID, PermissionID: d.ID, ToolCallID: d.ToolCallID,
		ToolName: d.ToolName, Description: d.Description, RawPermission: raw, RawParams: d.Params,
	}}, nil
}

func question(raw jsontext.Value) ([]Update, error) {
	var d struct {
		ID                 string     `json:"id"`
		SessionID          string     `json:"session_id"`
		ToolCallID         string     `json:"tool_call_id"`
		Questions          []Question `json:"questions"`
		ConfirmTitle       string     `json:"confirm_title"`
		ConfirmDescription string     `json:"confirm_description"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("decode question batch: %w", err)
	}
	return []Update{{
		Kind: QuestionAsked, SessionID: d.SessionID, BatchID: d.ID, ToolCallID: d.ToolCallID, Questions: d.Questions,
		ConfirmTitle: d.ConfirmTitle, ConfirmDescription: d.ConfirmDescription,
	}}, nil
}

func questionResolved(raw jsontext.Value) ([]Update, error) {
	var d struct {
		BatchID   string `json:"batch_id"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("decode question batch notification: %w", err)
	}
	return []Update{{Kind: QuestionResolved, SessionID: d.SessionID, BatchID: d.BatchID}}, nil
}

// runComplete reads Crush's proto.RunComplete. Its text is the run's final
// assistant text, which the message events deliver; it is not used.
func runComplete(raw jsontext.Value) ([]Update, error) {
	var d struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
		MessageID string `json:"message_id"`
		Error     string `json:"error"`
		Cancelled bool   `json:"cancelled"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("decode run_complete: %w", err)
	}
	return []Update{{
		Kind: RunCompleted, SessionID: d.SessionID, RunID: d.RunID, MessageID: d.MessageID,
		Cancelled: d.Cancelled, RunError: d.Error,
	}}, nil
}

// Usage returns a UsageUpdated update for a session record's token counts and
// cost, unless they give the usage last returned for the session. A session
// starts with none, so zero usage is never returned. Crush's prompt_tokens and
// completion_tokens are the latest step's, so their sum is what the context
// window holds, as Crush counts it to auto-summarise.
func (t *Translator) Usage(sessionID string, promptTokens, completionTokens int64, cost float64) []Update {
	used := promptTokens + completionTokens
	u := usage{used, cost}
	st := t.state(sessionID)
	if st.usage == u {
		return nil
	}
	st.usage = u
	return []Update{{Kind: UsageUpdated, SessionID: sessionID, Used: used, Cost: cost}}
}

// delta returns the part of full not yet emitted for id, and records it as sent.
func delta(kind Kind, id, full string, sent map[string]int) []Update {
	n := sent[id]
	if n >= len(full) {
		return nil
	}
	sent[id] = len(full)
	return []Update{{Kind: kind, MessageID: id, Text: full[n:]}}
}

// stopReason maps a Crush finish reason to an ACP stop reason. The second
// result is false when the finish does not end the turn (a tool round trip).
func stopReason(finish string) (string, bool) {
	switch finish {
	case "end_turn":
		return "end_turn", true
	case "canceled":
		return "cancelled", true
	case "max_tokens":
		return "max_tokens", true
	case "error", "content_filter", "unknown":
		return "error", true
	default:
		return "", false
	}
}
