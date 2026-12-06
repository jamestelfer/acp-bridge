package subagent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"slices"
	"sync"
)

// Tracker follows, from the event stream, the subagent work that held prompts
// wait for (ADR 15). For each held prompt it records:
//
//   - the held children: sessions descending from the prompt's root that were
//     started or reopened during the hold, namely an agent_dispatch child, a
//     backgrounded agentic_fetch child (called by the root or a held child),
//     and a child an agent_send reopened;
//   - the reports owed, keyed by the calling session and the label in the
//     tool result's metadata, each paid by one sub_agent_report without a job
//     field that lands in that session with that label.
//
// Across prompts it records which sessions have a run in flight: an assistant
// message created in a session starts one; the session's run_complete ends it,
// or, for an agentic_fetch sub-session, which publishes no run_complete, its
// assistant finish that ends the turn.
//
// It is safe for concurrent use.
type Tracker struct {
	tree *Tree

	mu        sync.Mutex
	toolName  map[string]string // tool call ID -> tool name
	callMsg   map[string]string // tool call ID -> the assistant message that made it
	callChild map[string]string // tool call ID -> the child session it started
	// callSession is the session whose message made each tool call.
	callSession map[string]string
	// labelChild is the child session each (caller, label) started, for an
	// agent_send that reopens it later.
	labelChild map[Debt]string
	fetch      map[string]bool // agentic_fetch sub-sessions: their runs end at a finish
	busy       map[string]bool // sessions with a run in flight
	holds      map[string]*Hold
}

// Debt names a report owed: the session that called the tool that started the
// work, and the label Crush gave the work. The report carries the same label.
type Debt struct{ Session, Label string }

// Hold is the work one held prompt waits for. The Tracker guards it.
type Hold struct {
	root    string
	held    map[string]bool // held children
	calls   map[string]bool // tool calls whose child session is held, once it appears
	debts   map[Debt]int
	counted map[string]bool   // tool results already counted, by tool call ID
	paid    map[string]string // report messages already counted, by message ID: the session each landed in
}

// NewTracker returns a tracker that reads parents from tree.
func NewTracker(tree *Tree) *Tracker {
	return &Tracker{
		tree:     tree,
		toolName: map[string]string{}, callMsg: map[string]string{}, callChild: map[string]string{}, callSession: map[string]string{},
		labelChild: map[Debt]string{}, fetch: map[string]bool{}, busy: map[string]bool{},
		holds: map[string]*Hold{},
	}
}

// Begin starts holding for a prompt in root, replacing any earlier hold there.
func (t *Tracker) Begin(root string) *Hold {
	h := &Hold{
		root: root, held: map[string]bool{}, calls: map[string]bool{}, debts: map[Debt]int{},
		counted: map[string]bool{}, paid: map[string]string{},
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.holds[root] = h
	return h
}

// End stops holding h. Work it started carries on, untracked.
func (t *Tracker) End(h *Hold) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.holds[h.root] == h {
		delete(t.holds, h.root)
	}
}

// Idle reports whether h's work has finished as far as the stream shows:
// the root has no run in flight, no held child has one, and no report is
// owed. When it has not, it says what is still under way.
func (t *Tracker) Idle(h *Hold) (bool, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.busy[h.root] {
		return false, "root run in flight"
	}
	for _, c := range slices.Sorted(maps.Keys(h.held)) {
		if t.busy[c] {
			return false, "held child run in flight: " + c
		}
	}
	for _, d := range slices.SortedFunc(maps.Keys(h.debts), compareDebts) {
		if h.debts[d] > 0 {
			return false, "report owed: " + d.Label
		}
	}
	return true, ""
}

func compareDebts(a, b Debt) int {
	if a.Session != b.Session {
		if a.Session < b.Session {
			return -1
		}
		return 1
	}
	switch {
	case a.Label < b.Label:
		return -1
	case a.Label > b.Label:
		return 1
	}
	return 0
}

// Sessions returns h's root and held children, for the REST check.
func (t *Tracker) Sessions(h *Hold) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string{h.root}, slices.Sorted(maps.Keys(h.held))...)
}

// Held returns h's held children.
func (t *Tracker) Held(h *Hold) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(h.held))
}

// BusyChildren returns h's held children that have a run in flight.
func (t *Tracker) BusyChildren(h *Hold) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, c := range slices.Sorted(maps.Keys(h.held)) {
		if t.busy[c] {
			out = append(out, c)
		}
	}
	return out
}

// Label returns the label Crush gave the work that started child session id,
// from the tool result that started it, or "".
func (t *Tracker) Label(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, d := range slices.SortedFunc(maps.Keys(t.labelChild), compareDebts) {
		if t.labelChild[d] == id {
			return d.Label
		}
	}
	return ""
}

// Busy reports whether the stream shows a run in flight in session id.
func (t *Tracker) Busy(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.busy[id]
}

// SetBusy records whether session id has a run in flight, as Crush's REST
// is_busy reports it. The stream's own record can go stale when events are
// lost.
func (t *Tracker) SetBusy(id string, busy bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.busy[id] = busy
}

// event is what the tracker reads of a Crush event.
type event struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string         `json:"type"` // created or updated
		Payload jsontext.Value `json:"payload"`
	} `json:"payload"`
}

// message is a Crush message, as events and the stored message list carry it.
type message struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
	Parts     []struct {
		Type string `json:"type"`
		Data struct {
			ID         string `json:"id"`           // tool_call
			Name       string `json:"name"`         // tool_call, tool_result
			ToolCallID string `json:"tool_call_id"` // tool_result
			Metadata   string `json:"metadata"`     // tool_result: a JSON document in a string
			Label      string `json:"label"`        // sub_agent_report
			Job        string `json:"job"`          // sub_agent_report of a background job
			Reason     string `json:"reason"`       // finish
		} `json:"data"`
	} `json:"parts"`
}

// workMetadata is what a tool result that starts or reopens work says of it.
type workMetadata struct {
	Label        string `json:"label"`
	Backgrounded bool   `json:"backgrounded"`
	Reopened     bool   `json:"reopened"`
}

// Observe updates the tracker from the data field of one event and returns the
// roots of the holds whose work the event may have changed.
func (t *Tracker) Observe(data []byte) []string {
	var ev event
	if json.Unmarshal(data, &ev) != nil {
		return nil
	}
	switch ev.Type {
	case "session":
		var s struct {
			ID     string `json:"id"`
			Parent string `json:"parent_session_id"`
		}
		if json.Unmarshal(ev.Payload.Payload, &s) != nil {
			return nil
		}
		t.tree.Learn(s.ID, s.Parent)
		return t.observeSession(s.ID)
	case "message":
		var m message
		if json.Unmarshal(ev.Payload.Payload, &m) != nil {
			return nil
		}
		return t.observeMessage(&m, ev.Payload.Type == "created")
	case "run_complete":
		var rc struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(ev.Payload.Payload, &rc) != nil {
			return nil
		}
		return t.observeRunComplete(rc.SessionID)
	}
	return nil
}

// ObserveStored updates the tracker from one stored message, as Crush's
// message list returns it, after events were lost. A stored message says
// nothing of runs in flight; SetBusy records those.
func (t *Tracker) ObserveStored(raw []byte) []string {
	var m message
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return t.observeMessage(&m, false)
}

// holdOfLocked returns the hold that session id's work belongs to, or nil.
func (t *Tracker) holdOfLocked(id string) *Hold {
	root := t.tree.Root(id, func(s string) bool { return t.holds[s] != nil })
	if root == "" {
		return nil
	}
	return t.holds[root]
}

// Forget drops the holds rooted at, and every record keyed by or naming, the
// given sessions: their runs in flight, the fetches among them, the labels of
// the work they started or it started, and the tool calls they made. It does
// not touch the Tree.
func (t *Tracker) Forget(ids ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetLocked(ids)
}

func (t *Tracker) forgetLocked(ids []string) {
	gone := make(map[string]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
		delete(t.holds, id)
		delete(t.busy, id)
		delete(t.fetch, id)
	}
	// The surviving holds are cleaned before the records they are read against.
	for _, h := range t.holds {
		t.forgetFromHoldLocked(h, gone)
	}
	for d, child := range t.labelChild {
		if gone[d.Session] || gone[child] {
			delete(t.labelChild, d)
		}
	}
	for call, session := range t.callSession {
		if gone[session] {
			delete(t.toolName, call)
			delete(t.callMsg, call)
			delete(t.callChild, call)
			delete(t.callSession, call)
		}
	}
	for call, child := range t.callChild {
		if gone[child] {
			delete(t.callChild, call)
		}
	}
}

// forgetFromHoldLocked drops what h holds of the gone sessions. A debt is
// settled when the session that owed the report is gone, or when the work it
// waits on ran in a session that is: that report will not come, and a hold
// must not wait for it. counted stays: it is what keeps a replayed tool result,
// from the stream or the stored messages, from owing the report again.
func (t *Tracker) forgetFromHoldLocked(h *Hold, gone map[string]bool) {
	for id := range gone {
		delete(h.held, id)
	}
	for d := range h.debts {
		if gone[d.Session] || gone[t.labelChild[d]] {
			delete(h.debts, d)
		}
	}
	for call := range h.calls {
		if gone[t.callSession[call]] || gone[t.callChild[call]] {
			delete(h.calls, call)
		}
	}
	for msg, session := range h.paid {
		if gone[session] {
			delete(h.paid, msg)
		}
	}
}

func (t *Tracker) observeSession(id string) []string {
	call, ok := ToolCallOf(id)
	if !ok {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.childStartedLocked(call, id)
	if h := t.holdOfLocked(id); h != nil {
		return []string{h.root}
	}
	return nil
}

// childStartedLocked records that tool call call started child session id.
func (t *Tracker) childStartedLocked(call, id string) {
	t.callChild[call] = id
	if t.toolName[call] == "agentic_fetch" {
		t.fetch[id] = true
	}
	for _, h := range t.holds {
		if h.calls[call] {
			h.held[id] = true
		}
	}
}

// childOfLocked returns the child session tool call call started, from its
// session event or, when that was lost, from the message that made the call.
func (t *Tracker) childOfLocked(call string) string {
	if c := t.callChild[call]; c != "" {
		return c
	}
	if msg := t.callMsg[call]; msg != "" {
		return ChildID(msg, call)
	}
	return ""
}

func (t *Tracker) observeMessage(m *message, created bool) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := t.holdOfLocked(m.SessionID)
	for i := range m.Parts {
		t.observePartLocked(h, m, i)
	}
	if created && m.Role == "assistant" {
		t.busy[m.SessionID] = true
	}
	if h == nil {
		return nil
	}
	return []string{h.root}
}

// observePartLocked reads part i of message m, whose session's work belongs
// to h, when it is held.
func (t *Tracker) observePartLocked(h *Hold, m *message, i int) {
	p := &m.Parts[i]
	switch p.Type {
	case "tool_call":
		t.toolName[p.Data.ID] = p.Data.Name
		t.callMsg[p.Data.ID] = m.ID
		t.callSession[p.Data.ID] = m.SessionID
		if c := t.callChild[p.Data.ID]; c != "" && p.Data.Name == "agentic_fetch" {
			t.fetch[c] = true
		}
	case "tool_result":
		t.observeResultLocked(h, m.SessionID, p.Data.ToolCallID, p.Data.Name, p.Data.Metadata)
	case "sub_agent_report":
		// A report from a background job (job set) is not held for, and
		// one with no matching debt, from a child of an earlier prompt,
		// pays nothing.
		if h == nil || p.Data.Job != "" || h.paid[m.ID] != "" {
			return
		}
		if d := (Debt{m.SessionID, p.Data.Label}); h.debts[d] > 0 {
			h.debts[d]--
			h.paid[m.ID] = m.SessionID
		}
	case "finish":
		if m.Role == "assistant" && t.fetch[m.SessionID] && fetchEnds(p.Data.Reason) {
			t.busy[m.SessionID] = false
		}
	}
}

// fetchEnds reports whether a fetch sub-session's assistant finish ends its
// run. Crush builds the fetch agent without the publisher of run_complete.
func fetchEnds(reason string) bool {
	return reason == "end_turn" || reason == "canceled" || reason == "error"
}

// observeResultLocked counts the work a tool result in session sid starts or
// reopens, for the hold h when sid is its root or one of its held children.
func (t *Tracker) observeResultLocked(h *Hold, sid, call, name, metadata string) {
	var meta workMetadata
	if metadata == "" || json.Unmarshal([]byte(metadata), &meta) != nil || meta.Label == "" {
		return
	}
	d := Debt{sid, meta.Label}
	starts := name == "agent_dispatch" || (name == "agentic_fetch" && meta.Backgrounded)
	if c := t.childOfLocked(call); starts && c != "" {
		t.labelChild[d] = c
	}
	if h == nil || h.counted[call] || (sid != h.root && !h.held[sid]) {
		return
	}
	switch {
	case starts:
		h.counted[call] = true
		h.debts[d]++
		h.calls[call] = true
		t.holdChildLocked(h, sid, t.childOfLocked(call), name == "agentic_fetch")
	case name == "agent_send" && meta.Reopened:
		// A follow-up folded into a running run adds nothing: that run's
		// report covers it.
		h.counted[call] = true
		h.debts[d]++
		t.holdChildLocked(h, sid, t.labelChild[d], false)
	}
}

// holdChildLocked holds child, started or reopened from session caller, for
// h. A child whose session event the stream lost, after a resubscribe, takes
// its parent from the call.
func (t *Tracker) holdChildLocked(h *Hold, caller, child string, fetch bool) {
	if child == "" {
		return
	}
	if !t.tree.Known(child) {
		t.tree.Learn(child, caller)
	}
	h.held[child] = true
	if fetch {
		t.fetch[child] = true
	}
}

func (t *Tracker) observeRunComplete(sid string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.busy[sid] = false
	if h := t.holdOfLocked(sid); h != nil {
		return []string{h.root}
	}
	return nil
}
