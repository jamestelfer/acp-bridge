package bridge

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

func TestPromptStartingEndsAnExternalTurnInOneStep(t *testing.T) {
	t.Parallel()
	ctx, rec := diagtest.New(t)
	a := &turnTrace{serve: ctx}
	s := &session{}
	w := &workspace{}
	a.startExternalTurn(s, "sess", w)
	external, ok := s.trace.turnContext()
	require.True(t, ok)

	pctx, prompt := diag.Start(ctx, diag.OpACPIn)
	end := a.trackTurn(pctx, s)

	turn, _ := s.trace.turnContext()
	assert.Equal(t, prompt.Context(), turn, "the prompt is the current turn")
	assert.Nil(t, s.trace.crushTurn, "the other client's turn is over")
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
	t.Parallel()
	ctx, _ := diagtest.NewUnchecked(t)
	for range 300 {
		a := &turnTrace{serve: ctx}
		s := &session{}
		pctx, prompt := diag.Start(ctx, diag.OpACPIn)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); a.startExternalTurn(s, "sess", &workspace{}) }()
		go func() { defer wg.Done(); a.trackTurn(pctx, s) }()
		wg.Wait()

		s.trace.mu.Lock()
		turn, external := s.trace.turn, s.trace.crushTurn
		s.trace.mu.Unlock()
		if turn != nil && *turn == prompt.Context() {
			require.Nil(t, external, "an external turn is left under the prompt's turn")
		}
		prompt.End()
	}
}

// newTurn gives a session a turn with a tool call, so spans under it have a parent.
func newTurn(t *testing.T) (*turnTrace, *session, *diagtest.Capture) {
	t.Helper()
	ctx, rec := diagtest.New(t)
	a := &turnTrace{serve: ctx}
	s := &session{}
	_, turn := diag.Start(ctx, diag.OpACPIn)
	t.Cleanup(func() { turn.End() })
	sc := turn.Context()
	s.trace.turn = &sc
	a.startTool(s, &translate.Update{ToolCallID: "call-1", ToolName: "bash"})
	return a, s, rec
}

// openAsk registers a permission ask in s and starts its span.
func openAsk(a *turnTrace, s *session, id, toolCallID string) *ask {
	k := &ask{kind: askPermission, id: id, toolCallID: toolCallID}
	s.addAsk(k)
	a.startAsk(parentOf(a, s, toolCallID), s, k, diag.OpPermission)
	return k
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
	t.Parallel()
	for name, endTurn := range map[string]func(*turnTrace, *session){
		"the turn ends":      func(a *turnTrace, s *session) { a.abandonOpen(s, "turn ended") },
		"the tool call ends": func(a *turnTrace, s *session) { a.endTool(s, "call-1", false) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, s, rec := newTurn(t)
			k := openAsk(a, s, "perm-1", "call-1")
			k.settle() // the handler has started sending Crush its decision

			endTurn(a, s)
			assert.Empty(t, endsOf(rec, "permission"), "the handler ends it, not the turn")
			s.endAsk(k, nil, "")

			ends := endsOf(rec, "permission")
			require.Len(t, ends, 1)
			assert.Equal(t, "ok", ends[0].String("status"))
		})
	}
	t.Run("an ask not yet being settled is abandoned as before", func(t *testing.T) {
		t.Parallel()
		a, s, rec := newTurn(t)
		openAsk(a, s, "perm-1", "call-1")

		a.abandonOpen(s, "turn ended")

		ends := endsOf(rec, "permission")
		require.Len(t, ends, 1)
		assert.Equal(t, "abandoned", ends[0].String("status"))
	})
}

func TestShutdownAbandonsAnAskThatIsBeingSettledToo(t *testing.T) {
	t.Parallel()
	a, s, rec := newTurn(t)
	k := openAsk(a, s, "perm-1", "call-1")
	k.settle() // its handler is mid-call when the bridge stops

	a.abandonSession(s, "the bridge is stopping")

	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "abandoned", ends[0].String("status"))
	assert.Equal(t, "the bridge is stopping", ends[0].String("reason"))

	s.endAsk(k, nil, "") // the handler gets there later: nothing more is recorded
	assert.Len(t, endsOf(rec, "permission"), 1)
}

func TestDropSessionAbandonsTheSessionsOpenSpans(t *testing.T) {
	t.Parallel()
	tt, s, rec := newTurn(t)
	openAsk(tt, s, "perm-1", "call-1")
	tree := subagent.NewTree()
	a := &Agent{tree: tree, work: subagent.NewTracker(tree), spans: *tt}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.reg.sessions["root"] = s

	a.dropSession("root", "the bridge is stopping")

	for _, op := range []string{"tool_call", "permission"} {
		ends := endsOf(rec, op)
		require.Len(t, ends, 1, op)
		assert.Equal(t, "abandoned", ends[0].String("status"), op)
		assert.Equal(t, "the bridge is stopping", ends[0].String("reason"), op)
	}
}

// A subagent's permission request, asked through the root session, outlives
// the root's turn: the root ends its own turn at once after a dispatch, while
// the editor may still be answering the subagent.
func TestRootTurnEndingLeavesASubagentsSpansOpen(t *testing.T) {
	t.Parallel()
	a, s, rec := newTurn(t)
	child := childToolCallID("m1$$call_1", "call_9")
	a.startToolSpan(s, child, "write")
	k := openAsk(a, s, "perm-9", child)

	a.endTurn(s, &translate.Update{Kind: translate.TurnEnded, StopReason: "end_turn"}, false)

	tools := endsOf(rec, "tool_call")
	require.Len(t, tools, 1, "only the root's own tool call is abandoned")
	assert.Equal(t, "abandoned", tools[0].String("status"))
	assert.Empty(t, endsOf(rec, "permission"))

	s.endAsk(k, nil, "")
	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "ok", ends[0].String("status"))
	a.endTool(s, child, false)
	assert.Len(t, endsOf(rec, "tool_call"), 2, "the subagent's tool call ends with its result")
}

// The tool call finished before the editor answered: that ask has no outcome
// left to report, so its span is abandoned. An ask already being settled is
// left to its handler, and so is an ask under another tool call.
func TestToolCallFinishingAbandonsItsUnsettledAsksOnly(t *testing.T) {
	t.Parallel()
	a, s, rec := newTurn(t)
	unsettled := openAsk(a, s, "perm-1", "call-1")
	settled := openAsk(a, s, "perm-2", "call-1")
	settled.settle()
	elsewhere := openAsk(a, s, "perm-3", "call-2")

	a.endTool(s, "call-1", false)

	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "abandoned", ends[0].String("status"))
	assert.Equal(t, "the tool call finished first", ends[0].String("reason"))
	assert.Equal(t, unsettled.span.Context().SpanID, ends[0].String("span_id"))

	s.endAsk(settled, nil, "")
	s.endAsk(elsewhere, nil, "")
	s.endAsk(unsettled, nil, "") // its handler gets there later: nothing more is recorded
	ends = endsOf(rec, "permission")
	require.Len(t, ends, 3)
	assert.Equal(t, "ok", ends[1].String("status"))
	assert.Equal(t, "ok", ends[2].String("status"))
}

// parentOf is the context an ask under toolCallID starts from.
func parentOf(a *turnTrace, s *session, toolCallID string) context.Context {
	ctx, _ := a.ctxFor(s, "", toolCallID)
	return ctx
}

// A request whose handler learned the editor is gone ends its span abandoned,
// with that as the reason.
func TestRequestWithdrawnByItsOwnHandlerRecordsTheDisconnect(t *testing.T) {
	t.Parallel()
	a, s, rec := newTurn(t)
	k := openAsk(a, s, "perm-1", "call-1")

	s.withdrawSelf(k, causeDisconnected)
	s.endAsk(k, nil, s.withdrawalCause(k))
	a.abandonOpen(s, "test over") // the turn's tool call

	ends := endsOf(rec, "permission")
	require.Len(t, ends, 1)
	assert.Equal(t, "abandoned", ends[0].String("status"))
	assert.Equal(t, "the editor disconnected", ends[0].String("reason"))
}
