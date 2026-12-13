package translate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// A replay ahead of the stream leaves each change of the turn's state to the
// event that brings it, which reports it once and shows none of it again.
func TestWhatAReplayShowedIsStillOwedToTheTurn(t *testing.T) {
	t.Parallel()
	message := func(id, role, parts string) []byte {
		return []byte(`{"type":"message","payload":{"type":"updated","payload":{"id":"` + id + `","session_id":"s1","role":"` + role + `","parts":[` + parts + `]}}}`)
	}
	const call = `{"type":"tool_call","data":{"id":"c1","name":"bash","input":"{}","finished":true}}`
	events := [][]byte{
		message("a1", "assistant", text("hi")+`,`+call),
		message("r1", "tool", `{"type":"tool_result","data":{"tool_call_id":"c1","name":"bash","content":"ok"}}`),
		summaryEvent("updated", text("short")),
		summaryEvent("updated", text("short")+`,`+endPart),
		message("a2", "assistant", text("bye")+`,`+errorPart),
	}
	tr := translate.New()
	feedAll(t, tr, summaryEvent("created", ``)) // the stream showed the compaction start
	// Two loads, before the stream has caught up.
	for range 2 {
		for _, data := range events {
			var parser crushevent.Parser
			ev, err := parser.Parse(data)
			require.NoError(t, err)
			require.NoError(t, tr.Replay(&ev))
		}
	}
	assert.Equal(t, []string{"sum-1"}, tr.OpenCompactions("s1"), "a catch-up has to end it")

	assert.Equal(t, []translate.Update{
		{Kind: translate.ToolCallStarted, SessionID: "s1", ToolCallID: "c1", ToolName: "bash", Replayed: true},
		{Kind: translate.ToolCallFinished, SessionID: "s1", ToolCallID: "c1", ToolName: "bash", Output: "ok", Replayed: true},
		{Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Replayed: true},
		{
			Kind: translate.TurnEnded, SessionID: "s1", MessageID: "a2", StopReason: "error",
			ErrorTitle: "Summarization Error", ErrorDetail: "boom", Replayed: true,
		},
	}, feedAll(t, tr, events...))
	assert.Empty(t, feedAll(t, tr, events...))
	assert.Empty(t, tr.OpenCompactions("s1"))
}

// A compaction that ended before the stream showed it has nothing to end, and
// reporting its end would hide that another runs.
func TestAReplayedCompactionTheStreamNeverShowedIsNotOwed(t *testing.T) {
	t.Parallel()
	var parser crushevent.Parser
	ev, err := parser.Parse(summaryEvent("updated", text("short")+`,`+endPart))
	require.NoError(t, err)
	tr := translate.New()

	require.NoError(t, tr.Replay(&ev))

	assert.Empty(t, tr.OpenCompactions("s1"))
}

// The turn learns that Crush compacts, from the first event after a replay showed
// it, and that it stopped, when the summary is gone after a stream gap.
func TestACompactionThatAReplayShowedStillStartsAndStops(t *testing.T) {
	t.Parallel()
	tr := translate.New()
	replay := func(parts string) {
		var parser crushevent.Parser
		ev, err := parser.Parse(summaryEvent("updated", parts))
		require.NoError(t, err)
		require.NoError(t, tr.Replay(&ev))
	}
	replay(text("sho"))

	assert.Equal(t, []translate.Update{
		{Kind: translate.CompactionStarted, SessionID: "s1", MessageID: "sum-1", Replayed: true},
	}, feedAll(t, tr, summaryEvent("created", ``)))

	replay(text("short") + `,` + endPart)
	assert.Equal(t, []translate.Update{
		{Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Replayed: true},
	}, tr.CancelCompaction("s1", "sum-1"))
}
