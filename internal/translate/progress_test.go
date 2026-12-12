package translate_test

import (
	"fmt"
	"testing"

	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

func progressEvent(session, call, output string) []byte {
	return fmt.Appendf(nil, `{"type":"tool_progress","payload":{"type":"updated","payload":`+
		`{"session_id":%q,"tool_call_id":%q,"shell_id":"001","output":%q}}}`, session, call, output)
}

func toolEvent(session, part string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":"updated","payload":`+
		`{"id":"m1","session_id":%q,"role":"assistant","parts":[%s]}}}`, session, part)
}

func TestProgressIsReportedOnlyWhileItsCallRuns(t *testing.T) {
	const (
		call   = `{"type":"tool_call","data":{"id":"c1","name":"bash","input":"{}","finished":true}}`
		result = `{"type":"tool_result","data":{"tool_call_id":"c1","name":"bash","content":"1\n2"}}`
	)
	tr := translate.New()
	read := func(data []byte) []translate.Update {
		t.Helper()
		updates, err := feed(tr, data)
		require.NoError(t, err)
		return updates
	}

	assert.Empty(t, read(progressEvent("s1", "c1", "1")), "the call has not been seen")
	read(toolEvent("s1", call))
	assert.Equal(t, []translate.Update{{Kind: translate.ToolCallProgress, SessionID: "s1", ToolCallID: "c1", Output: "1"}},
		read(progressEvent("s1", "c1", "1")))
	assert.Empty(t, read(progressEvent("s2", "c1", "1")), "another session's call of the same ID")
	assert.Empty(t, read(progressEvent("s1", "c1", "")), "no output")
	read(toolEvent("s1", result))
	assert.Empty(t, read(progressEvent("s1", "c1", "1\n2")), "the result replaced it")
}

// Recorded from Crush v0.105.0: a foreground command that prints as it runs.
func TestUpdateStreamForProgressingCommand(t *testing.T) {
	snaps.MatchJSON(t, streamOf(t, "bash-progress.sse"))
}
