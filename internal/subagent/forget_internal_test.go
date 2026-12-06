package subagent

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func msgEvent(session, id, role, parts string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":%q,"parts":[%s]}}}`,
		id, session, role, parts)
}

func sessionEvent(kind, id, parent string) []byte {
	return fmt.Appendf(nil, `{"type":"session","payload":{"type":%q,"payload":{"id":%q,"parent_session_id":%q}}}`, kind, id, parent)
}

// keys lists what a tracker holds, so a test can see that nothing is left.
func (t *Tracker) keys() map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return map[string]int{
		"toolName": len(t.toolName), "callMsg": len(t.callMsg), "callChild": len(t.callChild),
		"callSession": len(t.callSession), "labelChild": len(t.labelChild), "fetch": len(t.fetch),
		"busy": len(t.busy), "holds": len(t.holds), "results": len(t.results),
	}
}

// observeDispatch plays a root dispatching a child that is backgrounded and
// running, with the root held.
func observeDispatch(tr *Tracker) (root, child string, h *Hold) {
	root, call := "root", "call_1"
	child = ChildID("msg-1", call)
	h = tr.Begin(root)
	observe(tr, msgEvent(root, "msg-1", "assistant", fmt.Sprintf(`{"type":"tool_call","data":{"id":%q,"name":"agentic_fetch"}}`, call)))
	observe(tr, sessionEvent("created", child, root))
	observe(tr, msgEvent(root, "msg-2", "tool", fmt.Sprintf(
		`{"type":"tool_result","data":{"tool_call_id":%q,"name":"agentic_fetch","metadata":%q}}`, call, `{"label":"job","backgrounded":true}`)))
	observe(tr, msgEvent(child, "msg-3", "assistant", ""))
	return root, child, h
}

func TestForgetLeavesNoKeyBehindForTheSessionsAndTheirCalls(t *testing.T) {
	tr := NewTracker(NewTree())
	root, child, _ := observeDispatch(tr)
	before := tr.keys()
	assert.Positive(t, before["toolName"]+before["labelChild"]+before["fetch"]+before["busy"]+before["holds"], "the scenario recorded something")

	tr.Forget(root, child)

	for name, n := range tr.keys() {
		assert.Zero(t, n, name)
	}
}

func TestForgetKeepsWhatBelongsToOtherSessions(t *testing.T) {
	tr := NewTracker(NewTree())
	observeDispatch(tr)
	observe(tr, msgEvent("other", "msg-9", "assistant", `{"type":"tool_call","data":{"id":"call_9","name":"bash"}}`))

	tr.Forget("root", ChildID("msg-1", "call_1"))

	k := tr.keys()
	assert.Equal(t, 1, k["toolName"])
	assert.Equal(t, 1, k["callSession"])
	assert.Equal(t, 1, k["busy"], "other's assistant message started a run")
}

func runComplete(session string) []byte {
	return fmt.Appendf(nil, `{"type":"run_complete","payload":{"type":"created","payload":{"session_id":%q}}}`, session)
}

// A child forgotten under a root whose hold survives leaves nothing of its
// work in the hold, and the report it owed, which will not come, no longer
// keeps the hold waiting.
func TestForgettingAChildLetsTheSurvivingHoldSettle(t *testing.T) {
	tr := NewTracker(NewTree())
	root, child, h := observeDispatch(tr)
	observe(tr, runComplete(root)) // the root's own run is over; the child's is not
	idle, why := tr.Idle(h)
	assert.False(t, idle, "the child's work is still owed")
	assert.NotEmpty(t, why)

	tr.Forget(child)

	idle, why = tr.Idle(h)
	assert.True(t, idle, why)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	assert.Empty(t, h.held, "held")
	assert.Empty(t, h.debts, "debts")
	assert.Empty(t, h.calls, "calls")
	assert.Empty(t, h.paid, "paid")
}

// A tool result replayed after its child was forgotten, from the stream or
// from the stored messages a catch-up reads, must not owe the report again:
// the hold would wait for a report that cannot come.
func TestReplayedToolResultAfterForgetOwesNothing(t *testing.T) {
	result := `{"type":"tool_result","data":{"tool_call_id":"call_1","name":"agentic_fetch","metadata":"{\"label\":\"job\",\"backgrounded\":true}"}}`
	for name, replay := range map[string]func(*Tracker){
		"stream": func(tr *Tracker) { observe(tr, msgEvent("root", "msg-2", "tool", result)) },
		"stored": func(tr *Tracker) {
			observeStored(tr, fmt.Appendf(nil, `{"id":"msg-2","session_id":"root","role":"tool","parts":[%s]}`, result))
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := NewTracker(NewTree())
			root, child, h := observeDispatch(tr)
			observe(tr, runComplete(root))
			tr.Forget(child)
			idle, why := tr.Idle(h)
			assert.True(t, idle, why)

			replay(tr)

			idle, why = tr.Idle(h)
			assert.True(t, idle, why)
		})
	}
}

func TestForgettingAChildKeepsTheHoldsOtherWork(t *testing.T) {
	tr := NewTracker(NewTree())
	root, child, h := observeDispatch(tr)
	observe(tr, runComplete(root))
	other := ChildID("msg-5", "call_2")
	observe(tr, msgEvent(root, "msg-5", "assistant", `{"type":"tool_call","data":{"id":"call_2","name":"agentic_fetch"}}`))
	observe(tr, sessionEvent("created", other, root))
	observe(tr, msgEvent(root, "msg-6", "tool", fmt.Sprintf(
		`{"type":"tool_result","data":{"tool_call_id":"call_2","name":"agentic_fetch","metadata":%q}}`, `{"label":"second","backgrounded":true}`)))
	observe(tr, runComplete(root))
	observe(tr, msgEvent(other, "msg-7", "assistant", ""))
	observe(tr, runComplete(other)) // its run is over: only the report it owes holds the hold

	tr.Forget(child)

	idle, why := tr.Idle(h)
	assert.False(t, idle, "the second child still owes its report")
	assert.Equal(t, "report owed: second", why)
	assert.Equal(t, []string{other}, tr.Held(h))
}

// A part of the wrong shape is skipped, and the rest of the message is still
// read: before, the tracker dropped the whole message.
func TestObserveKeepsTheOtherPartsOfAMessageWithAMalformedOne(t *testing.T) {
	tr := NewTracker(NewTree())

	observe(tr, msgEvent("s1", "m1", "assistant",
		`{"type":"tool_result","data":{"tool_call_id":{"x":1}}},`+
			`{"type":"tool_call","data":{"id":"call_1","name":"bash"}}`))

	tr.mu.Lock()
	defer tr.mu.Unlock()
	assert.Equal(t, "bash", tr.toolName["call_1"])
	assert.True(t, tr.busy["s1"], "the assistant message still starts a run")
}

// A tool result's metadata is read once: later snapshots of the same message
// repeat the result, and what the first reading learned stands.
func TestToolResultMetadataIsReadOnceNotWithEverySnapshot(t *testing.T) {
	tr := NewTracker(NewTree())
	h := tr.Begin("root")
	call := "call_1"
	observe(tr, msgEvent("root", "msg-1", "assistant", fmt.Sprintf(`{"type":"tool_call","data":{"id":%q,"name":"agentic_fetch"}}`, call)))
	observe(tr, sessionEvent("created", ChildID("msg-1", call), "root"))
	result := func(metadata string) []byte {
		return msgEvent("root", "msg-2", "tool", fmt.Sprintf(
			`{"type":"tool_result","data":{"tool_call_id":%q,"name":"agentic_fetch","metadata":%q}}`, call, metadata))
	}

	observe(tr, result(`{"label":"job","backgrounded":true}`))
	observe(tr, runComplete("root"))
	idle, why := tr.Idle(h)
	assert.False(t, idle, "the report owed from the first reading")
	assert.Equal(t, "report owed: job", why)

	observe(tr, result(`not json at all`)) // a later snapshot that would not read
	observe(tr, result(`{"label":"other","backgrounded":true}`))

	_, why = tr.Idle(h)
	assert.Equal(t, "report owed: job", why, "the first reading stands: one debt, under the first label")
	tr.mu.Lock()
	defer tr.mu.Unlock()
	assert.Len(t, tr.results, 1)
}

// A root that is forgotten while it owes a report settles its hold: a prompt
// still waiting on the hold must not wait for a report that cannot come.
func TestForgettingAHeldRootSettlesItsHold(t *testing.T) {
	tr := NewTracker(NewTree())
	root, child, h := observeDispatch(tr)
	observe(tr, runComplete(root))
	idle, _ := tr.Idle(h)
	require.False(t, idle, "the child's report is owed")

	tr.Forget(root, child)

	idle, why := tr.Idle(h)
	assert.True(t, idle, why)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	assert.Empty(t, h.held, "held")
	assert.Empty(t, h.debts, "debts")
	assert.Empty(t, h.calls, "calls")
}

func TestForgettingOnlyTheRootSettlesItsHoldToo(t *testing.T) {
	tr := NewTracker(NewTree())
	root, _, h := observeDispatch(tr)
	observe(tr, runComplete(root))

	tr.Forget(root)

	idle, why := tr.Idle(h)
	assert.True(t, idle, why)
}
