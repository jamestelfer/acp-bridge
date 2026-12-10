package bridge

import (
	"context"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func registerPrompt(c *promptCancels, sid string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	return ctx, c.register(sid, cancel)
}

func TestCancelThatRunsBeforeItsPromptRegistersStillCancelsIt(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1") // the cancel's handler runs before the prompt's

	ctx, done := registerPrompt(&c, "s1")
	defer done()

	require.Error(t, ctx.Err(), "a prompt sent before the cancel is cancelled")
}

func TestPromptSentAfterACancelIsNotCancelled(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1")

	ctx, done := registerPrompt(&c, "s1")
	defer done()

	require.NoError(t, ctx.Err())
}

func TestCancelCancelsTheActivePrompt(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	ctx, done := registerPrompt(&c, "s1")
	defer done()
	require.NoError(t, ctx.Err())

	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1")

	require.Error(t, ctx.Err())
}

func TestCancelOfOneSessionLeavesAnotherRunning(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	c.arrived(acp.AgentMethodSessionPrompt, "s2")
	one, doneOne := registerPrompt(&c, "s1")
	defer doneOne()
	two, doneTwo := registerPrompt(&c, "s2")
	defer doneTwo()

	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1")

	require.Error(t, one.Err())
	require.NoError(t, two.Err())
}

func TestANewerPromptCancelsTheOneItReplaces(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	older, doneOlder := registerPrompt(&c, "s1")
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	newer, doneNewer := registerPrompt(&c, "s1")
	defer doneNewer()

	require.Error(t, older.Err())
	require.NoError(t, newer.Err())

	doneOlder() // the older prompt returning leaves the newer one cancellable
	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1")
	require.Error(t, newer.Err())
}

func TestFinishedPromptsLeaveNoState(t *testing.T) {
	t.Parallel()
	var c promptCancels
	c.arrived(acp.AgentMethodSessionPrompt, "s1")
	_, done := registerPrompt(&c, "s1")
	c.arrived(acp.AgentMethodSessionCancel, "s1")
	c.cancel("s1")
	done()
	c.arrived(acp.AgentMethodSessionCancel, "s2") // a cancel with nothing to cancel
	c.cancel("s2")

	assert.Empty(t, c.sessions)
}
