package subagent_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/crush-acp-bridge/internal/subagent"
)

// The events below are cut down from Crush v0.103.0's, with only the fields
// the tracker reads.

func messageEvent(kind, sessionID, id, role, parts string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":%q,"payload":{"id":%q,"session_id":%q,"role":%q,"parts":[%s]}}}`,
		kind, id, sessionID, role, parts)
}

func storedMessage(sessionID, id, role, parts string) []byte {
	return fmt.Appendf(nil, `{"id":%q,"session_id":%q,"role":%q,"parts":[%s]}`, id, sessionID, role, parts)
}

func toolCall(id, name string) string {
	return fmt.Sprintf(`{"type":"tool_call","data":{"id":%q,"name":%q}}`, id, name)
}

func toolResult(call, name, metadata string) string {
	return fmt.Sprintf(`{"type":"tool_result","data":{"tool_call_id":%q,"name":%q,"metadata":%q}}`, call, name, metadata)
}

func report(label, job string) string {
	return fmt.Sprintf(`{"type":"sub_agent_report","data":{"label":%q,"job":%q}}`, label, job)
}

func sessionEvent(id, parent string) []byte {
	return fmt.Appendf(nil, `{"type":"session","payload":{"type":"created","payload":{"id":%q,"parent_session_id":%q}}}`, id, parent)
}

func runComplete(sessionID string) []byte {
	return fmt.Appendf(nil, `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":%q}}}`, sessionID)
}

// newHeld starts a hold on root, with the tree knowing root.
func newHeld(root string) (*subagent.Tracker, *subagent.Hold) {
	tree := subagent.NewTree()
	tree.Learn(root, "")
	tr := subagent.NewTracker(tree)
	return tr, tr.Begin(root)
}

// dispatch feeds the events of an agent_dispatch in root that starts child
// m1$$c1 labelled notes, and returns the child's ID.
func dispatch(tr *subagent.Tracker, root string) string {
	child := subagent.ChildID("m1", "c1")
	tr.Observe(messageEvent("created", root, "m1", "assistant", toolCall("c1", "agent_dispatch")))
	tr.Observe(sessionEvent(child, root))
	tr.Observe(messageEvent("created", root, "t1", "tool", toolResult("c1", "agent_dispatch", `{"label":"notes"}`)))
	tr.Observe(runComplete(root))
	return child
}

func TestDispatchHoldsTheChildUntilItReports(t *testing.T) {
	tr, h := newHeld("root")
	child := dispatch(tr, "root")

	assert.Equal(t, []string{child}, tr.Held(h))
	tr.Observe(messageEvent("created", child, "c-a", "assistant", ""))
	idle, why := tr.Idle(h)
	assert.False(t, idle)
	assert.Contains(t, why, "held child run in flight")
	assert.Equal(t, []string{child}, tr.BusyChildren(h))

	tr.Observe(runComplete(child))
	idle, why = tr.Idle(h)
	assert.False(t, idle, "the child's report is still owed")
	assert.Equal(t, "report owed: notes", why)

	roots := tr.Observe(messageEvent("created", "root", "r1", "user", report("notes", "")))
	assert.Equal(t, []string{"root"}, roots)
	idle, _ = tr.Idle(h)
	assert.True(t, idle)
}

// A background job's report (job set) and a report from a child of an
// earlier prompt pay nothing; a report seen live and again in the stored
// messages pays once.
func TestOnlyAMatchingSubagentReportPaysADebt(t *testing.T) {
	tr, h := newHeld("root")
	dispatch(tr, "root")

	tr.Observe(messageEvent("created", "root", "r0", "user", report("notes", "001")))
	tr.Observe(messageEvent("created", "root", "r1", "user", report("earlier-child", "")))
	idle, why := tr.Idle(h)
	assert.False(t, idle)
	assert.Equal(t, "report owed: notes", why)

	tr.Observe(messageEvent("created", "root", "r2", "user", report("notes", "")))
	tr.ObserveStored(storedMessage("root", "r2", "user", report("notes", "")))
	idle, _ = tr.Idle(h)
	assert.True(t, idle)
}

// agent_send to a finished child reopens it ("reopened": true) for a run that
// reports again; one folded into a running run adds nothing.
func TestAgentSendThatReopensAChildOwesAnotherReport(t *testing.T) {
	tr, first := newHeld("root")
	child := dispatch(tr, "root")
	tr.Observe(runComplete(child))
	tr.Observe(messageEvent("created", "root", "r1", "user", report("notes", "")))
	tr.End(first)

	h := tr.Begin("root")
	tr.Observe(messageEvent("created", "root", "m2", "assistant", toolCall("c2", "agent_send")+","+toolCall("c3", "agent_send")))
	tr.Observe(messageEvent("created", "root", "t2", "tool", toolResult("c2", "agent_send", `{"label":"notes"}`)))
	tr.Observe(runComplete("root"))
	idle, _ := tr.Idle(h)
	assert.True(t, idle, "a follow-up folded into a run adds nothing")

	tr.Observe(messageEvent("created", "root", "t3", "tool", toolResult("c3", "agent_send", `{"label":"notes","reopened":true}`)))
	assert.Equal(t, []string{child}, tr.Held(h), "the reopened child is held for this prompt")
	idle, why := tr.Idle(h)
	assert.False(t, idle)
	assert.Equal(t, "report owed: notes", why)
}

// A backgrounded agentic_fetch publishes no run_complete: its run ends at its
// assistant finish.
func TestBackgroundedFetchEndsAtItsFinish(t *testing.T) {
	tr, h := newHeld("root")
	child := subagent.ChildID("m1", "f1")
	tr.Observe(messageEvent("created", "root", "m1", "assistant", toolCall("f1", "agentic_fetch")))
	tr.Observe(sessionEvent(child, "root"))
	tr.Observe(messageEvent("created", child, "fa", "assistant", ""))
	tr.Observe(messageEvent("created", "root", "t1", "tool",
		toolResult("f1", "agentic_fetch", `{"label":"search","backgrounded":true}`)))
	assert.Equal(t, []string{child}, tr.BusyChildren(h))

	tr.Observe(messageEvent("updated", child, "fa", "assistant", `{"type":"finish","data":{"reason":"end_turn"}}`))
	assert.Empty(t, tr.BusyChildren(h))
}

// After the stream drops, the stored messages carry no session events: the
// child's ID comes from the message that made the call, and its parent from
// the calling session (ADR 15, "Lost stream").
func TestStoredMessagesRebuildAChildDispatchedInTheGap(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("root", "")
	tr := subagent.NewTracker(tree)
	h := tr.Begin("root")

	tr.ObserveStored(storedMessage("root", "m1", "assistant", toolCall("c1", "agent_dispatch")))
	tr.ObserveStored(storedMessage("root", "t1", "tool", toolResult("c1", "agent_dispatch", `{"label":"notes"}`)))

	child := subagent.ChildID("m1", "c1")
	assert.Equal(t, []string{child}, tr.Held(h))
	assert.Equal(t, "root", tree.Root(child, func(id string) bool { return id == "root" }))
	assert.False(t, tr.Busy(child), "stored messages say nothing of runs in flight")
	tr.SetBusy(child, true)
	assert.Equal(t, []string{"root", child}, tr.Sessions(h))
	assert.Equal(t, []string{child}, tr.BusyChildren(h))
}

// A message created in the root is a run in flight until the root's
// run_complete; a later update of the same message does not start another.
func TestRootRunIsInFlightUntilItsRunComplete(t *testing.T) {
	tr, h := newHeld("root")
	tr.Observe(messageEvent("created", "root", "a1", "assistant", ""))
	idle, why := tr.Idle(h)
	assert.False(t, idle)
	assert.Equal(t, "root run in flight", why)

	tr.Observe(runComplete("root"))
	tr.Observe(messageEvent("updated", "root", "a1", "assistant", `{"type":"finish","data":{"reason":"end_turn"}}`))
	idle, _ = tr.Idle(h)
	assert.True(t, idle)
}
