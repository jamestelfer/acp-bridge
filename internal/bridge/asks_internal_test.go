package bridge

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

func TestAskIsRegisteredOncePerKindAndID(t *testing.T) {
	t.Parallel()
	s := &session{}

	assert.True(t, s.addAsk(&ask{kind: askPermission, id: "p1"}))
	assert.False(t, s.addAsk(&ask{kind: askPermission, id: "p1"}), "a re-delivery is not asked again")
	assert.True(t, s.addAsk(&ask{kind: askQuestions, id: "p1"}), "another kind with the same ID is another ask")
	assert.True(t, s.addAsk(&ask{kind: askPermission}), "a request without an ID is always asked")
	assert.True(t, s.addAsk(&ask{kind: askPermission}))
}

func TestAskCanBeAskedAgainOnceItIsDone(t *testing.T) {
	t.Parallel()
	s := &session{}
	first := &ask{kind: askPermission, id: "p1"}
	require.True(t, s.addAsk(first))

	assert.True(t, s.removeAsk(first))
	assert.False(t, s.removeAsk(first), "removing twice is harmless")

	assert.True(t, s.addAsk(&ask{kind: askPermission, id: "p1"}))
}

// A question batch Crush re-sends after the handler's outcome failed to reach
// it is a new ask. The earlier handler's late result must end its own span, and
// not the later ask's.
func TestStaleQuestionRunEndsItsOwnSpanNotTheLaterRuns(t *testing.T) {
	t.Parallel()
	tt, s, rec := newTurn(t)
	stale := &ask{kind: askQuestions, id: "batch-1", toolCallID: "call-1"}
	require.True(t, s.addAsk(stale))
	tt.startAsk(parentOf(tt, s, ""), s, stale, diag.OpQuestion)
	s.dropAsk(stale) // its outcome did not reach Crush, so Crush sends the batch again
	later := &ask{kind: askQuestions, id: "batch-1", toolCallID: "call-1"}
	require.True(t, s.addAsk(later), "the re-delivery is handled again")
	tt.startAsk(parentOf(tt, s, ""), s, later, diag.OpQuestion)
	require.NotEqual(t, stale.run, later.run)

	s.endAsk(stale, errors.New("the outcome was not delivered"), "")

	ends := endsOf(rec, "question")
	require.Len(t, ends, 1)
	assert.Equal(t, "error", ends[0].String("status"))
	assert.Equal(t, stale.span.Context().SpanID, ends[0].String("span_id"), "the stale run's own span ended")

	s.endAsk(later, nil, "")
	ends = endsOf(rec, "question")
	require.Len(t, ends, 2, "the later run's span was still open, and ends with its own result")
	assert.Equal(t, later.span.Context().SpanID, ends[1].String("span_id"))
	assert.Equal(t, "ok", ends[1].String("status"))
	tt.endTool(s, "call-1", false)
}

func TestWithdrawingQuestionsCancelsTheMatchingBatchesOnly(t *testing.T) {
	t.Parallel()
	s := &session{}
	batchCtx := func(k *ask) context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		s.addAsk(k)
		s.bindCancel(k, cancel)
		return ctx
	}
	wanted := &ask{kind: askQuestions, id: "b1", origin: "sess", toolCallID: "c1"}
	other := &ask{kind: askQuestions, id: "b2", origin: "sess", toolCallID: "c2"}
	permission := &ask{kind: askPermission, id: "p1", origin: "sess", toolCallID: "c1"}
	wantedCtx, otherCtx := batchCtx(wanted), batchCtx(other)
	s.addAsk(permission)

	s.withdrawQuestions(func(k *ask) bool { return k.toolCallID == "c1" })

	require.Error(t, wantedCtx.Err(), "the batch under the finished tool call is cancelled")
	require.NoError(t, otherCtx.Err())
	assert.True(t, s.removeAsk(permission), "a permission request is not a question batch")
	assert.False(t, s.removeAsk(wanted), "a withdrawn batch is forgotten")
	assert.True(t, s.addAsk(&ask{kind: askQuestions, id: "b1"}), "so its re-delivery is not mistaken for a pending one")
}

func TestBatchWithdrawnBeforeItsHandlerWasBoundIsCancelledAtBinding(t *testing.T) {
	t.Parallel()
	s := &session{}
	k := &ask{kind: askQuestions, id: "b1", origin: "sess"}
	require.True(t, s.addAsk(k))
	s.withdrawQuestions(func(*ask) bool { return true })
	ctx, cancel := context.WithCancel(context.Background())

	s.bindCancel(k, cancel)

	require.Error(t, ctx.Err())
}

func TestDroppingAnAskLeavesALaterRegistrationAlone(t *testing.T) {
	t.Parallel()
	s := &session{}
	stale := &ask{kind: askQuestions, id: "b1"}
	require.True(t, s.addAsk(stale))
	s.dropAsk(stale)
	later := &ask{kind: askQuestions, id: "b1"}
	require.True(t, s.addAsk(later))
	ctx, cancel := context.WithCancel(context.Background())
	s.bindCancel(later, cancel)

	s.dropAsk(stale)

	require.NoError(t, ctx.Err(), "dropping the stale run again does not cancel the later one")
	assert.False(t, s.addAsk(&ask{kind: askQuestions, id: "b1"}), "the later ask is still pending")
}

func TestTakingAskSpansLeavesTheAsksRegistered(t *testing.T) {
	t.Parallel()
	tt, s, rec := newTurn(t)
	k := &ask{kind: askQuestions, id: "b1", toolCallID: "call-1"}
	require.True(t, s.addAsk(k))
	tt.startAsk(parentOf(tt, s, ""), s, k, diag.OpQuestion)

	tt.abandonOpen(s, "turn ended")

	assert.Len(t, endsOf(rec, "question"), 1)
	assert.False(t, s.addAsk(&ask{kind: askQuestions, id: "b1"}), "the batch is still pending until Crush resolves it")
	_, found := s.askContext("b1")
	assert.False(t, found, "but its span is over, so events about it no longer attribute to it")
}
