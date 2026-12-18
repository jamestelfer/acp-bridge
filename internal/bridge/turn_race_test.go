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
	"github.com/jamestelfer/acp-bridge/internal/turn"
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

// TestTurnRaceLateChildCleanup pauses a posted prompt (gen=1) after hand-off,
// starts gen=2 which opens a child tool call, releases gen=1 to finish, and
// asserts gen=2's child call is not claimed or closed by gen=1.
func TestTurnRaceLateChildCleanup(t *testing.T) {
	t.Parallel()
	a := turnAgent()
	a.workspaces = map[string]*workspace{"/w": {ready: make(chan struct{})}}
	s := &session{cwd: "/w"}

	p1 := begin(t, a, s, "first", "run-1")
	s.promptPosted(p1)
	p1Call := acp.ToolCallId("child-1:tc-1")
	s.openChildCall(p1Call)

	// Hand off p1: EffectCommitAnswer claims p1's open child calls atomically.
	out := a.stepTurn(t.Context(), s, "root", turn.EventHandOff{}, stepOpts{})
	require.Equal(t, "hand_off", out.Reason)
	assert.False(t, s.childCallOpen(p1Call), "gen=1's own open child call was claimed on commit")

	// Pause p1's teardown before endHold.
	beforeFinish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		<-beforeFinish
		a.endHold(s, p1)
		close(done)
	}()

	// gen=2 starts and opens a child tool call while p1 is still returning.
	p2 := begin(t, a, s, "second", "run-2")
	s.promptPosted(p2)
	childCall := acp.ToolCallId("child-2:tc-1")
	s.openChildCall(childCall)

	// Release p1 and verify it does not claim or close gen=2's child call.
	close(beforeFinish)
	<-done
	assert.True(t, s.childCallOpen(childCall), "gen=2's child tool call must remain open")
	assert.Same(t, p2, s.currentPrompt())
}

// TestTurnRaceWorkDuringBusyCheck pauses SessionBusy for gen=1, delivers a
// subagent event that creates a new report obligation, returns the earlier idle
// reply, and asserts gen=1 does not commit an early answer.
func TestTurnRaceWorkDuringBusyCheck(t *testing.T) {
	t.Parallel()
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
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))

	// Start drivePrompt in the background; it will enter SessionBusy after HoldQuiet.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answered := make(chan turn.End, 1)
	go func() {
		answered <- a.drivePrompt(ctx, s, p1, "root")
	}()

	select {
	case <-be.entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "busy check did not enter SessionBusy")
	}

	// While SessionBusy is paused, deliver subagent events creating a new report obligation.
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
		assert.Fail(t, "gen=1 answered early despite new work arriving during SessionBusy", "end=%+v", end)
	case <-time.After(50 * time.Millisecond):
		// Still held as expected; hand off to clean up the goroutine.
		a.stepTurn(t.Context(), s, "root", turn.EventHandOff{}, stepOpts{})
		<-answered
	}
}
