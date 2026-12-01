package bridge

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag/diagtest"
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
