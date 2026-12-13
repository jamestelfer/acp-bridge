// Package translate converts Crush server-sent events into ACP-shaped updates.
//
// Crush publishes whole-message snapshots. The Translator remembers what it
// has already emitted for each message and returns only the new content.
package translate

import (
	"encoding/json/jsontext"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
)

// Kind identifies the type of an Update. A new one is declared here, described
// in kinds, given its fields in Update, and shown by its entry in the bridge's
// updateKinds. A session record that changes in several ways reports them in
// the order the kinds are declared.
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
	// ToolCallProgress is what a running shell command has printed so far:
	// Output holds all of it, or its tail, not only what is new.
	ToolCallProgress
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
	// PermissionResolved reports that Crush settled a permission request:
	// someone answered it, or its run was cancelled. ToolCallID names the call.
	PermissionResolved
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
	// SessionInfoChanged reports a session's new title: Title holds it, and
	// UpdatedAt when Crush recorded the session's last activity.
	SessionInfoChanged
	// UsageUpdated is a session's new context occupancy, Used, in tokens,
	// or its new cumulative Cost in USD. Unchanged values are not repeated.
	UsageUpdated
	// PlanUpdated is a session's todo list after it changed: Todos holds the
	// whole list, empty when it was cleared.
	PlanUpdated
	// CompactionStarted is the first sighting of a summary Crush writes as it
	// compacts a session. MessageID, the summary message's ID, names the
	// compaction.
	CompactionStarted
	// CompactionChunk is new text of a compaction's summary.
	CompactionChunk
	// CompactionEnded closes a compaction: Compaction holds how it ended,
	// Text the summary text not yet sent in a chunk, Summary the whole
	// summary, and ErrorTitle and ErrorDetail Crush's account of a failure.
	CompactionEnded
	// CommandsChanged reports that a workspace's skills or MCP prompts may
	// have changed. It names no session.
	CommandsChanged

	kindCount // one past the last kind; stays last
)

// Scope is what an Update concerns.
type Scope int

const (
	// SessionScope is one session, which the update's SessionID names.
	SessionScope Scope = iota + 1
	// WorkspaceScope is a whole workspace: the update names no session.
	WorkspaceScope
)

// kindInfo describes a Kind.
type kindInfo struct {
	name  string // for logs and snapshots
	scope Scope
	// record is set for a kind read from a session's record. The others are
	// read from messages, requests and notices.
	record *recordKind
}

// recordKind is how a kind is read from a session's record, which Crush sends
// whole on every change and stores for its REST API.
type recordKind struct {
	// same reports whether the record holds what the editor was told, which is
	// the zero Update until it has been told something.
	same func(told *Update, s *crushevent.Session) bool
	// read returns the kind's fields of the Update.
	read func(s *crushevent.Session) Update
	// knownOnCreate is set when the editor has a created session's value
	// already, so it is recorded and not reported.
	knownOnCreate bool
	// listed is set when an editor has the value from the session list before
	// it attaches to the session, so an attach does not report it.
	listed bool
}

// kinds describes every Kind.
var kinds = [kindCount]kindInfo{
	MessageChunk:        {name: "message_chunk", scope: SessionScope},
	ThoughtChunk:        {name: "thought_chunk", scope: SessionScope},
	UserChunk:           {name: "user_chunk", scope: SessionScope},
	ToolCallStarted:     {name: "tool_call_started", scope: SessionScope},
	ToolCallInput:       {name: "tool_call_input", scope: SessionScope},
	ToolCallProgress:    {name: "tool_call_progress", scope: SessionScope},
	ToolCallFinished:    {name: "tool_call_finished", scope: SessionScope},
	PermissionRequested: {name: "permission_requested", scope: SessionScope},
	QuestionAsked:       {name: "question_asked", scope: SessionScope},
	QuestionResolved:    {name: "question_resolved", scope: SessionScope},
	PermissionResolved:  {name: "permission_resolved", scope: SessionScope},
	TurnEnded:           {name: "turn_ended", scope: SessionScope},
	SubagentReported:    {name: "subagent_reported", scope: SessionScope},
	RunCompleted:        {name: "run_completed", scope: SessionScope},
	SessionInfoChanged: {name: "session_info_changed", scope: SessionScope, record: &recordKind{
		same: func(told *Update, s *crushevent.Session) bool {
			return s.Title == "" || told.Title == s.Title
		},
		read: func(s *crushevent.Session) Update {
			u := Update{Title: s.Title}
			if s.UpdatedAt != 0 { // unset, not 1970
				u.UpdatedAt = time.Unix(s.UpdatedAt, 0).UTC()
			}
			return u
		},
		// A created session's title is the one its creator chose, such as the
		// bridge's placeholder.
		knownOnCreate: true,
		listed:        true,
	}},
	UsageUpdated: {name: "usage_updated", scope: SessionScope, record: &recordKind{
		same: func(told *Update, s *crushevent.Session) bool {
			return told.Used == contextTokens(s) && told.Cost == s.Cost
		},
		read: func(s *crushevent.Session) Update { return Update{Used: contextTokens(s), Cost: s.Cost} },
	}},
	PlanUpdated: {name: "plan_updated", scope: SessionScope, record: &recordKind{
		same: func(told *Update, s *crushevent.Session) bool {
			return slices.EqualFunc(told.Todos, s.Todos, func(a Todo, b crushevent.Todo) bool { return a == todoOf(b) })
		},
		read: func(s *crushevent.Session) Update { return Update{Todos: todosOf(s.Todos)} },
	}},
	CompactionStarted: {name: "compaction_started", scope: SessionScope},
	CompactionChunk:   {name: "compaction_chunk", scope: SessionScope},
	CompactionEnded:   {name: "compaction_ended", scope: SessionScope},
	CommandsChanged:   {name: "commands_changed", scope: WorkspaceScope},
}

// Kinds returns every Kind, in the order they are declared.
func Kinds() []Kind {
	out := make([]Kind, 0, kindCount-1)
	for k := Kind(1); k < kindCount; k++ {
		out = append(out, k)
	}
	return out
}

// info returns the kind's description, or the zero kindInfo for a value that
// is not a Kind.
func (k Kind) info() kindInfo {
	if k < 0 || k >= kindCount {
		return kindInfo{}
	}
	return kinds[k]
}

// Scope returns what an Update of the kind concerns, or 0 for a value that is
// not a Kind.
func (k Kind) Scope() Scope { return k.info().scope }

// String returns the kind's name, for logs and snapshots.
func (k Kind) String() string {
	if name := k.info().name; name != "" {
		return name
	}
	return fmt.Sprintf("kind(%d)", int(k))
}

// CompactionStatus is how a compaction ended.
type CompactionStatus string

// The ways a compaction ends.
const (
	CompactionCompleted CompactionStatus = "completed"
	CompactionFailed    CompactionStatus = "failed"
	CompactionCancelled CompactionStatus = "cancelled"
)

// Update is a single incremental change derived from a Crush event.
type Update struct {
	Kind      Kind
	SessionID string
	MessageID string
	Text      string
	// Replayed is set when a replay showed the editor this update before the
	// stream brought it (Translator.Replay): only the turn's state has yet to have
	// it.
	Replayed bool

	// Tool call fields, set for ToolCallStarted, ToolCallInput and
	// ToolCallFinished. ToolCallProgress sets ToolCallID and Output.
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

	// Compaction and Summary are set for CompactionEnded.
	Compaction CompactionStatus
	Summary    string
}

// QuestionType is the kind of answer a Question expects.
type QuestionType = crushevent.QuestionType

// The question types Crush's question tool asks.
const (
	YesNo        = crushevent.YesNo
	SingleChoice = crushevent.SingleChoice
	MultiChoice  = crushevent.MultiChoice
	FreeText     = crushevent.FreeText
)

// Question is one question of a batch, as Crush's proto.QuestionItem encodes
// it.
type Question = crushevent.Question

// Choice is one option of a single_choice or multi_choice Question.
type Choice = crushevent.Choice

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
	// summaries are the compactions seen, by summary message ID: true once
	// the compaction's end was emitted.
	summaries map[string]bool
	// owed is what a replay showed and the stream has not brought yet.
	owed map[owedUpdate]bool
	// told is what the editor has of the session's record, by kind: the last
	// update emitted, or what it already knew. It is nil for a kind the editor
	// has been told nothing of.
	told [kindCount]*Update
	// record is the session's record as last read, and records how many were.
	record  *crushevent.Session
	records int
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
		summaries:   map[string]bool{},
		owed:        map[owedUpdate]bool{},
	}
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
// them that arrive later are translated as if the sessions were new.
func (t *Translator) Forget(ids ...string) {
	for _, id := range ids {
		delete(t.sessions, id)
	}
}

// Feed consumes one parsed event and returns any updates.
func (t *Translator) Feed(ev *crushevent.Event) ([]Update, error) {
	switch ev.Type {
	case "message":
		return t.message(ev.Change, ev.Message)
	case "permission_request":
		return t.permission(ev.Permission)
	case "question_batch_request":
		return question(ev.Questions), nil
	case "question_batch_notification":
		return questionResolved(ev.Resolved), nil
	case "permission_notification":
		return permissionResolved(ev.Notified), nil
	case "run_complete":
		return runComplete(ev.RunComplete), nil
	case "tool_progress":
		return t.progress(ev.Progress), nil
	case "session":
		return t.session(ev.Change, ev.Session), nil
	case "skills_event", "mcp_event":
		return []Update{{Kind: CommandsChanged}}, nil
	default:
		return nil, nil
	}
}

// FeedMessage consumes one stored message, as the server's message list
// returns it once parsed, and returns any updates. It replays a session's
// history.
func (t *Translator) FeedMessage(msg *crushevent.Message) ([]Update, error) {
	return t.message(storedChange, msg)
}

// storedChange is the change a stored message or session is fed with: it is a
// complete snapshot, not a created, updated or deleted event.
const storedChange = ""

// message reads one message snapshot. change is the event's inner type
// (created, updated or deleted), or storedChange for a stored message.
func (t *Translator) message(change string, msg *crushevent.Message) ([]Update, error) {
	if msg.IsSummary {
		return t.summary(change, msg), nil
	}
	var updates []Update
	for i := range msg.Parts {
		var err error
		updates, err = t.part(updates, msg, &msg.Parts[i])
		if err != nil {
			return nil, fmt.Errorf("decode %s part: %w", msg.Parts[i].Type, err)
		}
	}
	for i := range updates {
		updates[i].SessionID = msg.SessionID
	}
	return updates, nil
}

// part appends the updates of the part of msg it reads for the message's role.
// A part that did not decode is an error only when it is one this role reads.
func (t *Translator) part(out []Update, msg *crushevent.Message, p *crushevent.Part) ([]Update, error) {
	if msg.Role == "user" {
		return t.userPart(out, msg, p)
	}
	return t.assistantPart(out, msg, p)
}

// assistantPart reads a part of any message not from the user: tool calls and
// results whoever made them, and an assistant's text, reasoning and finish.
func (t *Translator) assistantPart(out []Update, msg *crushevent.Message, p *crushevent.Part) ([]Update, error) {
	assistant := msg.Role == "assistant"
	switch p.Type {
	case "tool_call", "tool_result":
	case "finish", "text", "reasoning":
		if !assistant {
			return out, nil
		}
	default:
		return out, nil
	}
	if p.Err != nil {
		return out, p.Err
	}
	switch p.Type {
	case "tool_call":
		return t.toolCall(out, msg.SessionID, p.ToolCall), nil
	case "tool_result":
		return t.toolResult(out, msg.SessionID, p.ToolResult), nil
	case "finish":
		return t.finish(out, msg, p.Finish), nil
	case "text":
		return delta(out, MessageChunk, msg.ID, p.Text.Text, t.state(msg.SessionID).sentText), nil
	case "reasoning":
		return delta(out, ThoughtChunk, msg.ID, p.Reasoning.Thinking, t.state(msg.SessionID).sentThought), nil
	}
	return out, nil
}

// userPart reads a part of a user message: its visible text, or a subagent's
// report that Crush posted as the message.
func (t *Translator) userPart(out []Update, msg *crushevent.Message, p *crushevent.Part) ([]Update, error) {
	switch p.Type {
	case "sub_agent_report":
		if p.Err != nil {
			return out, p.Err
		}
		return t.report(out, msg, p.Report), nil
	case "text":
		if p.Err != nil {
			return out, p.Err
		}
		if p.Text.Hidden {
			return out, nil
		}
		return delta(out, UserChunk, msg.ID, p.Text.Text, t.state(msg.SessionID).sentUser), nil
	}
	return out, nil
}

// report reads a sub_agent_report part: Crush posts it, in a user message, into
// the session that dispatched or backgrounded the work when the work ends.
func (t *Translator) report(out []Update, msg *crushevent.Message, d *crushevent.Report) []Update {
	st := t.state(msg.SessionID)
	if st.reported[msg.ID] {
		return out
	}
	st.reported[msg.ID] = true
	return append(out, Update{
		Kind: SubagentReported, MessageID: msg.ID, Label: d.Label, Text: d.Output, IsError: d.Failed, Job: d.Job,
	})
}

func (t *Translator) toolCall(out []Update, sessionID string, d *crushevent.ToolCall) []Update {
	st := t.state(sessionID)
	if replayed := st.startedTool[d.ID]; !replayed || st.takeOwed(ToolCallStarted, d.ID) {
		st.startedTool[d.ID] = true
		out = append(out, Update{Kind: ToolCallStarted, ToolCallID: d.ID, ToolName: d.Name, Replayed: replayed})
	}
	if d.Finished && d.Input != "" && !st.inputTool[d.ID] {
		st.inputTool[d.ID] = true
		st.input[d.ID] = jsontext.Value(d.Input)
		out = append(out, Update{
			Kind: ToolCallInput, ToolCallID: d.ID, ToolName: d.Name, RawInput: jsontext.Value(d.Input),
		})
	}
	return out
}

func (t *Translator) toolResult(out []Update, sessionID string, d *crushevent.ToolResult) []Update {
	st := t.state(sessionID)
	replayed := st.doneTool[d.ToolCallID]
	if replayed && !st.takeOwed(ToolCallFinished, d.ToolCallID) {
		return out
	}
	st.doneTool[d.ToolCallID] = true

	u := Update{
		Kind: ToolCallFinished, ToolCallID: d.ToolCallID, ToolName: d.Name, Replayed: replayed,
		Output: d.Content, IsError: d.IsError,
		RawInput: st.input[d.ToolCallID], RawParams: st.params[d.ToolCallID],
	}
	delete(st.input, d.ToolCallID)
	delete(st.params, d.ToolCallID)
	// Crush stores the metadata as a JSON document inside a string.
	if meta := jsontext.Value(d.Metadata); meta.IsValid() && len(meta) > 0 {
		u.Metadata = meta
	}
	return append(out, u)
}

// progress reads a running command's output so far. Crush publishes it apart
// from the messages, so it can trail the result, which replaces it; it counts
// only for a call seen to start and not to finish.
func (t *Translator) progress(d *crushevent.ToolProgress) []Update {
	st := t.sessions[d.SessionID]
	if st == nil || !st.startedTool[d.ToolCallID] || st.doneTool[d.ToolCallID] || d.Output == "" {
		return nil
	}
	return []Update{{Kind: ToolCallProgress, SessionID: d.SessionID, ToolCallID: d.ToolCallID, Output: d.Output}}
}

func (t *Translator) finish(out []Update, msg *crushevent.Message, d *crushevent.Finish) []Update {
	st := t.state(msg.SessionID)
	reason, ok := stopReason(d.Reason)
	if !ok {
		return out
	}
	replayed := st.ended[msg.ID]
	if replayed && !st.takeOwed(TurnEnded, msg.ID) {
		return out
	}
	st.ended[msg.ID] = true
	u := Update{Kind: TurnEnded, MessageID: msg.ID, Replayed: replayed, StopReason: reason, Provider: msg.Provider, Model: msg.Model}
	u.ErrorTitle, u.ErrorDetail = errorAccount(d)
	return append(out, u)
}

// errorAccount is Crush's account of an error finish, as plain text; empty
// for any other finish.
func errorAccount(d *crushevent.Finish) (title, detail string) {
	if d.Reason != "error" {
		return "", ""
	}
	return stripEscapes(d.Message), stripEscapes(d.Details)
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

func (t *Translator) permission(d *crushevent.Permission) ([]Update, error) {
	if st := t.state(d.SessionID); len(d.Params) > 0 && !st.doneTool[d.ToolCallID] {
		st.params[d.ToolCallID] = d.Params
	}
	return []Update{{
		Kind: PermissionRequested, SessionID: d.SessionID, PermissionID: d.ID, ToolCallID: d.ToolCallID,
		ToolName: d.ToolName, Description: d.Description, RawPermission: d.Raw, RawParams: d.Params,
	}}, nil
}

func question(d *crushevent.QuestionBatch) []Update {
	return []Update{{
		Kind: QuestionAsked, SessionID: d.SessionID, BatchID: d.ID, ToolCallID: d.ToolCallID, Questions: d.Questions,
		ConfirmTitle: d.ConfirmTitle, ConfirmDescription: d.ConfirmDescription,
	}}
}

// permissionResolved reports a settled request; the notification Crush sends when
// it raises one carries no outcome and is not reported.
func permissionResolved(n *crushevent.PermissionNotice) []Update {
	if n == nil || (!n.Granted && !n.Denied && !n.Cancelled) {
		return nil
	}
	return []Update{{Kind: PermissionResolved, SessionID: n.SessionID, ToolCallID: n.ToolCallID}}
}

func questionResolved(d *crushevent.QuestionResolved) []Update {
	return []Update{{Kind: QuestionResolved, SessionID: d.SessionID, BatchID: d.BatchID}}
}

// runComplete reads Crush's proto.RunComplete. Its text is the run's final
// assistant text, which the message events deliver; it is not used.
func runComplete(d *crushevent.RunComplete) []Update {
	return []Update{{
		Kind: RunCompleted, SessionID: d.SessionID, RunID: d.RunID, MessageID: d.MessageID,
		Cancelled: d.Cancelled, RunError: d.Error,
	}}
}

// delta returns the part of full not yet emitted for id, and records it as sent.
func delta(out []Update, kind Kind, id, full string, sent map[string]int) []Update {
	n := sent[id]
	if n >= len(full) {
		return out
	}
	sent[id] = len(full)
	return append(out, Update{Kind: kind, MessageID: id, Text: full[n:]})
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

// EndsTurn reports whether a message that finished with Crush's finish reason
// ended its turn.
func EndsTurn(finish string) bool {
	_, ends := stopReason(finish)
	return ends
}
