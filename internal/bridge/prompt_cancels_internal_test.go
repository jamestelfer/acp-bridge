package bridge

import (
	"context"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func registerPrompt(c *promptCancels, key, sid string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	return ctx, c.register(key, sid, cancel)
}

func assertEmpty(t *testing.T, c *promptCancels) {
	t.Helper()
	assert.Empty(t, c.prompts)
	assert.Empty(t, c.bySess)
	assert.Empty(t, c.cancels)
}

func TestCancelThatRunsBeforeItsPromptRegistersStillCancelsIt(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.cancel("c1", "s1") // the cancel's handler runs before the prompt's

	ctx, done := registerPrompt(&c, "p1", "s1")
	require.Error(t, ctx.Err(), "a prompt sent before the cancel is cancelled")
	done()
	assertEmpty(t, &c)
}

func TestPromptSentAfterACancelIsNotCancelled(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	c.cancel("c1", "s1")

	ctx, done := registerPrompt(&c, "p1", "s1")
	defer done()
	require.NoError(t, ctx.Err())
}

func TestCancelCancelsTheActivePrompt(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	ctx, done := registerPrompt(&c, "p1", "s1")
	defer done()
	require.NoError(t, ctx.Err())

	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.cancel("c1", "s1")
	require.Error(t, ctx.Err())
}

func TestCancelOfOneSessionLeavesAnotherRunning(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	c.arrived(acp.AgentMethodSessionPrompt, "s2", "p2")
	one, doneOne := registerPrompt(&c, "p1", "s1")
	defer doneOne()
	two, doneTwo := registerPrompt(&c, "p2", "s2")
	defer doneTwo()

	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.cancel("c1", "s1")
	require.Error(t, one.Err())
	require.NoError(t, two.Err())
}

func TestANewerPromptCancelsTheOneItReplaces(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	older, doneOlder := registerPrompt(&c, "p1", "s1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p2")
	newer, doneNewer := registerPrompt(&c, "p2", "s1")
	defer doneNewer()
	require.Error(t, older.Err())
	require.NoError(t, newer.Err())

	doneOlder() // the older prompt returning leaves the newer one cancellable
	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.cancel("c1", "s1")
	require.Error(t, newer.Err())
}

func TestAnOlderPromptRegisteringLateDoesNotReplaceANewerOne(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p2")
	newer, doneNewer := registerPrompt(&c, "p2", "s1")
	defer doneNewer()
	older, doneOlder := registerPrompt(&c, "p1", "s1")
	defer doneOlder()

	require.Error(t, older.Err())
	require.NoError(t, newer.Err())
}

func TestAFinishedPromptLeavesTheNextOneCancellable(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	_, doneFirst := registerPrompt(&c, "p1", "s1")
	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.cancel("c1", "s1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p2")
	second, doneSecond := registerPrompt(&c, "p2", "s1")
	defer doneSecond()
	doneFirst() // the cancelled prompt returns after the next one registered

	c.arrived(acp.AgentMethodSessionCancel, "s1", "c2")
	c.cancel("c2", "s1")
	require.Error(t, second.Err())
}

func TestAPromptAnsweredWithoutItsHandlerIsRetired(t *testing.T) {
	t.Parallel()
	var c promptCancels
	// The library answers p1 after $/cancel_request; its handler never runs.
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	c.retire("p1")
	c.arrived(acp.AgentMethodSessionCancel, "s1", "c1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1", "p2")
	c.cancel("c1", "s1")

	ctx, done := registerPrompt(&c, "p2", "s1")
	require.NoError(t, ctx.Err(), "a prompt sent after the cancel runs")
	done()
	c.retire("p2") // its response is written after it returns
	assertEmpty(t, &c)
}

func TestAMalformedPromptDoesNotCancelTheRunningOne(t *testing.T) {
	t.Parallel()
	a := &Agent{}
	a.promptCancels.arrived(acp.AgentMethodSessionPrompt, "s1", "p1")
	running, done := registerPrompt(&a.promptCancels, "p1", "s1")
	defer done()

	_, reqErr := a.handleACP(t.Context(), acp.AgentMethodSessionPrompt, acp.ExtRequest(`{"sessionId":"s1","prompt":42}`))

	require.NotNil(t, reqErr)
	require.NoError(t, running.Err())
}

func TestTapReadsTheSessionWhateverTheConfigIDIs(t *testing.T) {
	t.Parallel()
	p := paramsOf([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"configId":7,"sessionId":"s1"}}`))
	assert.Equal(t, "s1", p.SessionID)
}

func TestTapReadsTheSessionWhateverTheTraceMetadataIs(t *testing.T) {
	t.Parallel()
	for _, meta := range []string{`{"traceparent":7}`, `7`, `null`} {
		p := paramsOf([]byte(`{"jsonrpc":"2.0","method":"session/set_mode","params":{"_meta":` + meta + `,"sessionId":"s1"}}`))
		assert.Equal(t, "s1", p.SessionID, meta)
		assert.Empty(t, p.traceparent(), meta)
	}
}

func TestTapRecordsNoKeyForAMessageItCannotStamp(t *testing.T) {
	t.Parallel()
	tap := newACPTap(t.Context(), func(string, string) []diag.SpanContext { return nil })
	var keys []string
	tap.arrived = func(_ string, _ rpcParams, key string) { keys = append(keys, key) }

	tap.inbound([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1","_meta":7}}` + "\n"))
	tap.inbound([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s1"}}` + "\n"))

	require.Len(t, keys, 2)
	assert.Empty(t, keys[0], "the handler cannot read a key back from an unstamped message")
	assert.NotEmpty(t, keys[1])
}

func TestAnUnstampedCancelLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionCancel, "s1", "")
	c.cancel("", "s1")
	assertEmpty(t, &c)
}
