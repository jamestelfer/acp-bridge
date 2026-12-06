package subagent

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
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
		"busy": len(t.busy), "holds": len(t.holds),
	}
}

// observeDispatch plays a root dispatching a child that is backgrounded and
// running, with the root held.
func observeDispatch(tr *Tracker) (root, child string, h *Hold) {
	root, call := "root", "call_1"
	child = ChildID("msg-1", call)
	h = tr.Begin(root)
	tr.Observe(msgEvent(root, "msg-1", "assistant", fmt.Sprintf(`{"type":"tool_call","data":{"id":%q,"name":"agentic_fetch"}}`, call)))
	tr.Observe(sessionEvent("created", child, root))
	tr.Observe(msgEvent(root, "msg-2", "tool", fmt.Sprintf(
		`{"type":"tool_result","data":{"tool_call_id":%q,"name":"agentic_fetch","metadata":%q}}`, call, `{"label":"job","backgrounded":true}`)))
	tr.Observe(msgEvent(child, "msg-3", "assistant", ""))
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
	tr.Observe(msgEvent("other", "msg-9", "assistant", `{"type":"tool_call","data":{"id":"call_9","name":"bash"}}`))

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
	tr.Observe(runComplete(root)) // the root's own run is over; the child's is not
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
		"stream": func(tr *Tracker) { tr.Observe(msgEvent("root", "msg-2", "tool", result)) },
		"stored": func(tr *Tracker) {
			tr.ObserveStored(fmt.Appendf(nil, `{"id":"msg-2","session_id":"root","role":"tool","parts":[%s]}`, result))
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := NewTracker(NewTree())
			root, child, h := observeDispatch(tr)
			tr.Observe(runComplete(root))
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
	tr.Observe(runComplete(root))
	other := ChildID("msg-5", "call_2")
	tr.Observe(msgEvent(root, "msg-5", "assistant", `{"type":"tool_call","data":{"id":"call_2","name":"agentic_fetch"}}`))
	tr.Observe(sessionEvent("created", other, root))
	tr.Observe(msgEvent(root, "msg-6", "tool", fmt.Sprintf(
		`{"type":"tool_result","data":{"tool_call_id":"call_2","name":"agentic_fetch","metadata":%q}}`, `{"label":"second","backgrounded":true}`)))
	tr.Observe(runComplete(root))
	tr.Observe(msgEvent(other, "msg-7", "assistant", ""))
	tr.Observe(runComplete(other)) // its run is over: only the report it owes holds the hold

	tr.Forget(child)

	idle, why := tr.Idle(h)
	assert.False(t, idle, "the second child still owes its report")
	assert.Equal(t, "report owed: second", why)
	assert.Equal(t, []string{other}, tr.Held(h))
}
