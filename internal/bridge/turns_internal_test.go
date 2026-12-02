package bridge

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag/diagtest"
	"github.com/jamestelfer/crush-acp-bridge/internal/translate"
)

func TestPromptStartingEndsAnExternalTurnInOneStep(t *testing.T) {
	ctx, rec := diagtest.New(t)
	a := &Agent{serveCtx: ctx}
	s := &session{}
	w := &workspace{}
	a.startExternalTurn(s, "sess", w)
	external, ok := s.trace.turnContext()
	require.True(t, ok)

	pctx, prompt := diag.Start(ctx, diag.OpACPIn)
	end := a.trackTurn(pctx, s)

	turn, _ := s.trace.turnContext()
	assert.Equal(t, prompt.Context(), turn, "the prompt is the current turn")
	assert.Nil(t, s.trace.external, "the other client's turn is over")
	ends := rec.Find("span.end")
	require.Len(t, ends, 1)
	assert.Equal(t, external.SpanID, ends[0].String("span_id"))
	assert.Equal(t, "a prompt started", ends[0].String("ended_by"))
	end()
	prompt.End()
}

// An external turn that starts while a prompt starts must never be left set
// under the prompt's turn: it would never end, and would hide the prompt.
func TestExternalTurnNeverSurvivesUnderAPromptsTurn(t *testing.T) {
	ctx, _ := diagtest.NewUnchecked(t)
	for range 300 {
		a := &Agent{serveCtx: ctx}
		s := &session{}
		pctx, prompt := diag.Start(ctx, diag.OpACPIn)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); a.startExternalTurn(s, "sess", &workspace{}) }()
		go func() { defer wg.Done(); a.trackTurn(pctx, s) }()
		wg.Wait()

		s.trace.mu.Lock()
		turn, external := s.trace.turn, s.trace.external
		s.trace.mu.Unlock()
		if turn != nil && *turn == prompt.Context() {
			require.Nil(t, external, "an external turn is left under the prompt's turn")
		}
		prompt.End()
	}
}

// newTurn gives a session a turn with a tool call, so spans under it have a parent.
func newTurn(t *testing.T) (*Agent, *session, *diagtest.Capture) {
	t.Helper()
	ctx, rec := diagtest.New(t)
	a := &Agent{serveCtx: ctx}
	s := &session{}
	_, turn := diag.Start(ctx, diag.OpACPIn)
	t.Cleanup(func() { turn.End() })
	sc := turn.Context()
	s.trace.turn = &sc
	a.startTool(s, &translate.Update{ToolCallID: "call-1", ToolName: "bash"})
	return a, s, rec
}

func endsOf(rec *diagtest.Capture, op string) []diagtest.Record {
	var out []diagtest.Record
	for _, e := range rec.Find("span.end") {
		if e.String("op") == op {
			out = append(out, e)
		}
	}
	return out
}

func TestAskBeingSettledIsNotAbandonedByTheTurnEnding(t *testing.T) {
	for name, endTurn := range map[string]func(*Agent, *session){
		"the turn ends":      func(a *Agent, s *session) { a.abandonOpen(s, "turn ended") },
		"the tool call ends": func(a *Agent, s *session) { a.endTool(s, &translate.Update{ToolCallID: "call-1"}) },
	} {
		t.Run(name, func(t *testing.T) {
			a, s, rec := newTurn(t)
			_, settling := a.startAsk(s, diag.OpPermission, "perm-1", "call-1")
			settling.Store(true) // the handler has started sending Crush its decision

			endTurn(a, s)
			assert.Empty(t, endsOf(rec, "permission"), "the handler ends it, not the turn")
			a.endAsk(s, "perm-1", nil, "")

			ends := endsOf(rec, "permission")
			require.Len(t, ends, 1)
			assert.Equal(t, "ok", ends[0].String("status"))
		})
	}
	t.Run("an ask not yet being settled is abandoned as before", func(t *testing.T) {
		a, s, rec := newTurn(t)
		a.startAsk(s, diag.OpPermission, "perm-1", "call-1")

		a.abandonOpen(s, "turn ended")

		ends := endsOf(rec, "permission")
		require.Len(t, ends, 1)
		assert.Equal(t, "abandoned", ends[0].String("status"))
	})
}

func TestShutdownAbandonsAnAskThatIsBeingSettledToo(t *testing.T) {
	a, s, rec := newTurn(t)
	a.sessions = map[string]*session{"sess": s}
	_, settling := a.startAsk(s, diag.OpPermission, "perm-1", "call-1")
	settling.Store(true) // its handler is mid-call when the bridge stops

	a.abandonAllTurns("the bridge is stopping")

	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "abandoned", ends[0].String("status"))
	assert.Equal(t, "the bridge is stopping", ends[0].String("reason"))

	a.endAsk(s, "perm-1", nil, "") // the handler gets there later: nothing more is recorded
	assert.Len(t, endsOf(rec, "permission"), 1)
}

// A subagent's permission request, asked through the root session, outlives
// the root's turn: the root ends its own turn at once after a dispatch, while
// the editor may still be answering the subagent.
func TestRootTurnEndingLeavesASubagentsSpansOpen(t *testing.T) {
	a, s, rec := newTurn(t)
	child := childToolCallID("m1$$call_1", "call_9")
	a.startToolSpan(s, child, "write")
	a.startAsk(s, diag.OpPermission, "perm-9", child)

	a.endTurn(s, &translate.Update{Kind: translate.TurnEnded, StopReason: "end_turn"})

	tools := endsOf(rec, "tool_call")
	require.Len(t, tools, 1, "only the root's own tool call is abandoned")
	assert.Equal(t, "abandoned", tools[0].String("status"))
	assert.Empty(t, endsOf(rec, "permission"))

	a.endAsk(s, "perm-9", nil, "")
	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "ok", ends[0].String("status"))
	a.endTool(s, &translate.Update{ToolCallID: child})
	assert.Len(t, endsOf(rec, "tool_call"), 2, "the subagent's tool call ends with its result")
}
