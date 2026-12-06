package translate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// toolCallEvent is a Crush message event with one finished tool call, the shape
// a session's assistant message has when its call is made.
func toolCallEvent(session, call string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"m-%s","session_id":%q,"role":"assistant","parts":[`+
		`{"type":"tool_call","data":{"id":%q,"name":"bash","input":"{}","finished":true}}]}}}`, session, session, call)
}

func toolResultEvent(session, call string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":"created","payload":{"id":"r-%s","session_id":%q,"role":"tool","parts":[`+
		`{"type":"tool_result","data":{"tool_call_id":%q,"name":"bash","content":"ok"}}]}}}`, session, session, call)
}

func kinds(t *testing.T, tr *translate.Translator, events ...[]byte) []translate.Kind {
	t.Helper()
	var out []translate.Kind
	for _, e := range events {
		updates, err := tr.Feed(e)
		require.NoError(t, err)
		for _, u := range updates {
			out = append(out, u.Kind)
		}
	}
	return out
}

// Crush's tool call IDs are unique only within a session, so two sessions
// that use the same one each start and finish their own call.
func TestSessionsSharingAToolCallIDEachStartAndFinishIt(t *testing.T) {
	tr := translate.New()

	got := kinds(t, tr,
		toolCallEvent("s1", "call_1"), toolCallEvent("s2", "call_1"),
		toolResultEvent("s1", "call_1"), toolResultEvent("s2", "call_1"))

	assert.Equal(t, []translate.Kind{
		translate.ToolCallStarted, translate.ToolCallInput,
		translate.ToolCallStarted, translate.ToolCallInput,
		translate.ToolCallFinished, translate.ToolCallFinished,
	}, got)
}

func TestForgetThenFeedStartsTheSessionAgain(t *testing.T) {
	tr := translate.New()
	first := kinds(t, tr, toolCallEvent("s1", "call_1"), toolResultEvent("s1", "call_1"))
	assert.Empty(t, kinds(t, tr, toolCallEvent("s1", "call_1")), "the call was already seen")

	tr.Forget("s1")

	assert.Equal(t, first, kinds(t, tr, toolCallEvent("s1", "call_1"), toolResultEvent("s1", "call_1")),
		"the same events produce the same updates after Forget")
}

func TestForgetLeavesOtherSessionsAlone(t *testing.T) {
	tr := translate.New()
	kinds(t, tr, toolCallEvent("s1", "call_1"), toolCallEvent("s2", "call_1"))

	tr.Forget("s1")

	assert.Empty(t, kinds(t, tr, toolCallEvent("s2", "call_1")), "s2's call was already seen")
	assert.NotEmpty(t, kinds(t, tr, toolCallEvent("s1", "call_1")))
}

// A deleted session event clears what the editor was told of the session's
// title, usage and plan, and leaves what it saw of messages and tool calls.
func TestDeletedSessionEventClearsTitleUsageAndPlanOnly(t *testing.T) {
	tr := translate.New()
	tr.KnowTitle("s1", "a title")
	kinds(t, tr, toolCallEvent("s1", "call_1"))

	kinds(t, tr, []byte(`{"type":"session","payload":{"type":"deleted","payload":{"id":"s1"}}}`))

	assert.Empty(t, tr.Title("s1"))
	assert.Empty(t, kinds(t, tr, toolCallEvent("s1", "call_1")), "the call was already seen")
}
