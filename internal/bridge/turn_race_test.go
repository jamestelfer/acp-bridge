package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
)

// busyGateBackend stubs Backend.SessionBusy with explicit gates so tests can
// pause a REST busy check and inject competing events before it returns.
type busyGateBackend struct {
	Backend
	entered chan struct{}
	release chan struct{}
}

func (b *busyGateBackend) SessionBusy(context.Context, string) (bool, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return false, nil
}

// TestTurnRaceLateChildCleanup pauses a posted prompt (gen=1) after hand-off
// before stopShowing, starts gen=2 which opens a child tool call, releases
// gen=1, and asserts gen=2's child call is not claimed or failed by gen=1.
//
// Baseline characterisation (Gate 0): FAILS on current code because
// stopShowing calls s.takeOpenChildCalls() whenever p.posted is true, even
// after gen=2 replaced gen=1. Un-skipped in Gate 1.
func TestTurnRaceLateChildCleanup(t *testing.T) {
	t.Parallel()
	t.Skip("baseline defect: superseded gen=1 claims gen=2's open child calls (fixed in Gate 1)")
	a := turnAgent()
	a.workspaces = map[string]*workspace{"/w": {ready: make(chan struct{})}}
	s := &session{cwd: "/w"}

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	require.Equal(t, p1, s.handOffPrompt())

	// Pause p1 after hand-off, before stopShowing.
	beforeStop := make(chan struct{})
	done := make(chan []acp.ToolCallId, 1)
	go func() {
		<-beforeStop
		done <- a.stopShowing(s, p1)
	}()

	// gen=2 starts and opens a child tool call while p1 is paused.
	p2 := begin(t, a, s, "second", "run-2")
	s.promptPosted(p2)
	childCall := acp.ToolCallId("child-2:tc-1")
	s.openChildCall(childCall)

	// Release p1 and verify it does not claim gen=2's child call.
	close(beforeStop)
	claimed := <-done
	assert.Empty(t, claimed, "superseded gen=1 must not claim gen=2's open child tool call")
	assert.True(t, s.childCallOpen(childCall), "gen=2's child tool call must remain open")
}

// TestTurnRaceWorkDuringBusyCheck pauses restBusy for gen=1, delivers a
// subagent event that creates a new report obligation, returns the earlier idle
// reply, and asserts gen=1 does not commit an early answer.
//
// Baseline characterisation (Gate 0): FAILS on current code because
// confirmIdle commits on the stale restBusy reply without re-checking workRev
// or a.work.Idle under the coordinator lock. Un-skipped in Gate 1.
func TestTurnRaceWorkDuringBusyCheck(t *testing.T) {
	t.Parallel()
	t.Skip("baseline defect: confirmIdle commits despite new work arriving during restBusy (fixed in Gate 1)")
	tree := subagent.NewTree()
	be := &busyGateBackend{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	a := &Agent{
		log:        slog.New(slog.DiscardHandler),
		timing:     defaultTiming(),
		sessions:   map[string]*session{},
		workspaces: map[string]*workspace{"/w": {ready: make(chan struct{}), be: be}},
		tree:       tree,
		work:       subagent.NewTracker(tree),
	}
	a.timing.HoldQuiet = 5 * time.Millisecond
	a.timing.RestCheckWait = 2 * time.Second

	s := &session{cwd: "/w"}
	a.sessions["root"] = s
	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	s.recordFinish(finishOf("m1"))
	s.runCompleted(completeOf("run-1", "m1"))

	// Start awaitWork in the background; it will enter SessionBusy after HoldQuiet.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turnEnd, 1)
	go func() {
		answered <- a.awaitWork(ctx, s, p1, "root")
	}()

	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "restBusy did not enter SessionBusy")
	}

	// While restBusy is paused, deliver subagent events creating a new report obligation.
	var parser crushevent.Parser
	child := subagent.ChildID("msg-1", "call_1")
	for _, raw := range []string{
		messageEvent("root", "msg-1", "assistant", `{"type":"tool_call","data":{"id":"call_1","name":"agentic_fetch"}}`),
		sessionEvent("created", child, "root"),
		messageEvent("root", "msg-2", "tool", fmt.Sprintf(`{"type":"tool_result","data":{"tool_call_id":"call_1","name":"agentic_fetch","metadata":%q}}`, `{"label":"job","backgrounded":true}`)),
	} {
		ev, err := parser.Parse([]byte(raw))
		require.NoError(t, err)
		a.work.Observe(&ev)
	}
	idle, _ := a.work.Idle(p1.work)
	require.False(t, idle, "subagent event must create an outstanding report obligation")

	// Release the stale idle reply from SessionBusy.
	close(be.release)

	// gen=1 must NOT answer early while the report obligation is owed.
	select {
	case end := <-answered:
		assert.Fail(t, "gen=1 answered early despite new work arriving during restBusy", "end=%+v", end)
	case <-time.After(50 * time.Millisecond):
		// Still held as expected; cancel to clean up the goroutine.
		cancel()
		s.handOffPrompt()
		<-answered
	}
}
