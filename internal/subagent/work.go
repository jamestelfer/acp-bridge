package subagent

import (
	"encoding/json/v2"
	"maps"
	"slices"
	"sync"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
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
	// results holds what each tool result's metadata said, read once. A message
	// snapshot repeats every tool result so far, so reading the metadata each
	// time would read it again with every snapshot of a long turn.
	results map[resultKey]workMetadata
}

// resultKey names a tool result: tool call IDs are unique within a session.
type resultKey struct{ session, call string }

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
		holds: map[string]*Hold{}, results: map[resultKey]workMetadata{},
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

// workMetadata is what a tool result that starts or reopens work says of it.
type workMetadata struct {
	Label        string `json:"label"`
	Backgrounded bool   `json:"backgrounded"`
	Reopened     bool   `json:"reopened"`
}

// Observe updates the tracker from one parsed event and returns the roots of
// the holds whose work the event may have changed.
func (t *Tracker) Observe(ev *crushevent.Event) []string {
	switch ev.Type {
	case "session":
		t.tree.Learn(ev.Session.ID, ev.Session.ParentID)
		return t.observeSession(ev.Session.ID)
	case "message":
		return t.observeMessage(ev.Message, ev.Change == "created")
	case "run_complete":
		return t.observeRunComplete(ev.RunComplete.SessionID)
	}
	return nil
}

// ObserveStored updates the tracker from one stored message, as Crush's
// message list returns it, after events were lost. A stored message says
// nothing of runs in flight; SetBusy records those.
func (t *Tracker) ObserveStored(m *crushevent.Message) []string {
	return t.observeMessage(m, false)
}

// holdOfLocked returns the hold that session id's work belongs to, or nil.
func (t *Tracker) holdOfLocked(id string) *Hold {
	root := t.tree.Root(id, func(s string) bool { return t.holds[s] != nil })
	if root == "" {
		return nil
	}
	return t.holds[root]
}

// Forget drops the holds rooted at, settling them, and every record keyed by or naming, the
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
		if h := t.holds[id]; h != nil {
			h.settleLocked()
		}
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
	for k := range t.results {
		if gone[k.session] {
			delete(t.results, k)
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

// settleLocked empties a hold whose root is gone, so a prompt still waiting on
// it sees no work left rather than a report that will never come. counted
// stays, as in forgetFromHoldLocked.
func (h *Hold) settleLocked() {
	clear(h.held)
	clear(h.debts)
	clear(h.calls)
	clear(h.paid)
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

func (t *Tracker) observeMessage(m *crushevent.Message, created bool) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := t.holdOfLocked(m.SessionID)
	for i := range m.Parts {
		t.observePartLocked(h, m, &m.Parts[i])
	}
	// A compaction's summary is no run: no run_complete follows it.
	if created && m.Role == "assistant" && !m.IsSummary {
		t.busy[m.SessionID] = true
	}
	if h == nil {
		return nil
	}
	return []string{h.root}
}

// observePartLocked reads part p of message m, whose session's work belongs
// to h, when it is held. A part that did not decode is skipped.
func (t *Tracker) observePartLocked(h *Hold, m *crushevent.Message, p *crushevent.Part) {
	if p.Err != nil {
		return
	}
	switch {
	case p.ToolCall != nil:
		t.toolName[p.ToolCall.ID] = p.ToolCall.Name
		t.callMsg[p.ToolCall.ID] = m.ID
		t.callSession[p.ToolCall.ID] = m.SessionID
		if c := t.callChild[p.ToolCall.ID]; c != "" && p.ToolCall.Name == "agentic_fetch" {
			t.fetch[c] = true
		}
	case p.ToolResult != nil:
		t.observeResultLocked(h, m.SessionID, p.ToolResult.ToolCallID, p.ToolResult.Name, p.ToolResult.Metadata)
	case p.Report != nil:
		// A report from a background job (job set) is not held for, and
		// one with no matching debt, from a child of an earlier prompt,
		// pays nothing.
		if h == nil || p.Report.Job != "" || h.paid[m.ID] != "" {
			return
		}
		if d := (Debt{m.SessionID, p.Report.Label}); h.debts[d] > 0 {
			h.debts[d]--
			h.paid[m.ID] = m.SessionID
		}
	case p.Finish != nil:
		if m.Role == "assistant" && t.fetch[m.SessionID] && fetchEnds(p.Finish.Reason) {
			t.busy[m.SessionID] = false
		}
	}
}

// fetchEnds reports whether a fetch sub-session's assistant finish ends its
// run. Crush builds the fetch agent without the publisher of run_complete.
func fetchEnds(reason string) bool {
	return reason == "end_turn" || reason == "canceled" || reason == "error"
}

// metadataLocked is what the metadata of the tool result of call in session sid
// says of the work it started, read the first time the result is seen and
// remembered. Metadata that is empty or unreadable says nothing.
func (t *Tracker) metadataLocked(sid, call, metadata string) workMetadata {
	key := resultKey{sid, call}
	if meta, seen := t.results[key]; seen {
		return meta
	}
	var meta workMetadata
	if metadata != "" && json.Unmarshal([]byte(metadata), &meta) != nil {
		meta = workMetadata{}
	}
	t.results[key] = meta
	return meta
}

// observeResultLocked counts the work a tool result in session sid starts or
// reopens, for the hold h when sid is its root or one of its held children.
func (t *Tracker) observeResultLocked(h *Hold, sid, call, name, metadata string) {
	meta := t.metadataLocked(sid, call, metadata)
	if meta.Label == "" {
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
