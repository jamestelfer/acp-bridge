package translate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

func sessionEvent(kind, id string, prompt, completion int64, cost float64, title string) []byte {
	return fmt.Appendf(nil,
		`{"type":"session","payload":{"type":%q,"payload":{"id":%q,"parent_session_id":"","title":%q,"message_count":2,"prompt_tokens":%d,"completion_tokens":%d,"cost":%v,"is_busy":false}}}`,
		kind, id, title, prompt, completion, cost)
}

func TestSessionEventsReportChangedUsageOnly(t *testing.T) {
	tr := translate.New()
	feed := func(data []byte) []translate.Update {
		t.Helper()
		updates, err := feed(tr, data)
		require.NoError(t, err)
		return updates
	}

	assert.Empty(t, feed(sessionEvent("created", "s1", 0, 0, 0, "")), "a new session has no usage to report")
	assert.Equal(t, []translate.Update{{Kind: translate.UsageUpdated, SessionID: "s1", Used: 168, Cost: 0.000099}},
		feed(sessionEvent("updated", "s1", 162, 6, 0.000099, "")), "used is prompt plus completion tokens")
	assert.Equal(t, []translate.Update{{Kind: translate.SessionInfoChanged, SessionID: "s1", Title: "a new title"}},
		feed(sessionEvent("updated", "s1", 162, 6, 0.000099, "a new title")), "a title change leaves usage as it was")
	assert.Equal(t, []translate.Update{{Kind: translate.UsageUpdated, SessionID: "s1", Used: 168, Cost: 0.0002}},
		feed(sessionEvent("updated", "s1", 162, 6, 0.0002, "")), "a cost change alone is reported")
	assert.Equal(t, []translate.Update{{Kind: translate.UsageUpdated, SessionID: "s2", Used: 10}},
		feed(sessionEvent("updated", "s2", 10, 0, 0, "")), "each session keeps its own usage")
}

func TestUsageIsRememberedForLaterEvents(t *testing.T) {
	tr := translate.New()
	require.Len(t, tr.FeedSession(&crushevent.Session{ID: "s1", PromptTokens: 400, CompletionTokens: 100, Cost: 0.01}), 1)

	updates, err := feed(tr, sessionEvent("updated", "s1", 400, 100, 0.01, ""))
	require.NoError(t, err)
	assert.Empty(t, updates, "the stream does not repeat usage already reported")
}

func TestMalformedSessionEventIsAnError(t *testing.T) {
	_, err := feed(translate.New(), []byte(`{"type":"session","payload":{"type":"updated","payload":{"prompt_tokens":"many"}}}`))
	require.Error(t, err)
}
