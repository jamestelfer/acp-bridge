package translate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

func summaryEvent(change, parts string) []byte {
	return []byte(`{"type":"message","payload":{"type":"` + change + `","payload":` + summaryMessage(parts) + `}}`)
}

func summaryMessage(parts string) string {
	return `{"id":"sum-1","session_id":"s1","role":"assistant","is_summary_message":true,"parts":[` + parts + `]}`
}

const (
	endPart   = `{"type":"finish","data":{"reason":"end_turn"}}`
	errorPart = `{"type":"finish","data":{"reason":"error","message":"Summarization Error","details":"boom"}}`
)

func text(s string) string { return `{"type":"text","data":{"text":"` + s + `"}}` }

func TestSummaryStreamsAsACompactionAndNeverEndsATurn(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got := feedAll(t, tr,
		summaryEvent("created", ``),
		summaryEvent("updated", `{"type":"reasoning","data":{"thinking":"hmm"}},`+text("## Current")),
		summaryEvent("updated", text("## Current State")),
		summaryEvent("updated", text("## Current State\\nDone")+`,`+endPart),
		summaryEvent("updated", text("## Current State\\nDone")+`,`+endPart),
	)

	assert.Equal(t, []translate.Update{
		{Kind: translate.CompactionStarted, SessionID: "s1", MessageID: "sum-1"},
		{Kind: translate.CompactionChunk, SessionID: "s1", MessageID: "sum-1", Text: "## Current"},
		{Kind: translate.CompactionChunk, SessionID: "s1", MessageID: "sum-1", Text: " State"},
		{
			Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Text: "\nDone",
			Summary: "## Current State\nDone", Compaction: translate.CompactionCompleted,
		},
	}, got)
}

func TestSummaryThatFailsCarriesCrushsError(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got := feedAll(t, tr, summaryEvent("created", ``), summaryEvent("updated", errorPart))

	require.Len(t, got, 2)
	assert.Equal(t, translate.CompactionFailed, got[1].Compaction)
	assert.Equal(t, "Summarization Error", got[1].ErrorTitle)
	assert.Equal(t, "boom", got[1].ErrorDetail)
}

func TestSummaryDeletedBeforeItsFinishIsCancelled(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got := feedAll(t, tr,
		summaryEvent("created", ``),
		summaryEvent("updated", text("partial")),
		summaryEvent("deleted", text("partial")),
		summaryEvent("deleted", text("partial")),
	)

	require.Len(t, got, 3)
	assert.Equal(t, translate.Update{
		Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1",
		Compaction: translate.CompactionCancelled, Summary: "partial",
	}, got[2])
}

func TestSummaryDeletedUnseenIsIgnored(t *testing.T) {
	t.Parallel()

	assert.Empty(t, feedAll(t, translate.New(), summaryEvent("deleted", ``)))
}

func TestStoredSummaryIsOneFinishedCompaction(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got, err := feedMessage(tr, []byte(summaryMessage(text("all of it")+`,`+endPart)))

	require.NoError(t, err)
	assert.Equal(t, []translate.Update{{
		Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Text: "all of it",
		Summary: "all of it", Compaction: translate.CompactionCompleted,
	}}, got)
}

func TestStoredSummaryStillWritingStartsACompaction(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got, err := feedMessage(tr, []byte(summaryMessage(text("so far"))))

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, translate.CompactionStarted, got[0].Kind)
	assert.Equal(t, translate.CompactionChunk, got[1].Kind)
}

func TestSkillsAndMCPEventsChangeTheCommands(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got := feedAll(t, tr,
		[]byte(`{"type":"skills_event","payload":{"type":"updated","payload":{"states":[]}}}`),
		[]byte(`{"type":"mcp_event","payload":{"type":"updated","payload":{"type":"prompts_list_changed","name":"gh"}}}`),
	)

	assert.Equal(t, []translate.Update{{Kind: translate.CommandsChanged}, {Kind: translate.CommandsChanged}}, got)
}

func TestOpenCompactionIsCancelledOnceItsSummaryIsGone(t *testing.T) {
	t.Parallel()
	tr := translate.New()
	feedAll(t, tr, summaryEvent("created", ``))

	require.Equal(t, []string{"sum-1"}, tr.OpenCompactions("s1"))
	got := tr.CancelCompaction("s1", "sum-1")

	assert.Equal(t, []translate.Update{{
		Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Compaction: translate.CompactionCancelled,
	}}, got)
	assert.Empty(t, tr.OpenCompactions("s1"))
	assert.Empty(t, tr.CancelCompaction("s1", "sum-1"))
}

func TestStoredFinishEndsAnOpenCompaction(t *testing.T) {
	t.Parallel()
	tr := translate.New()
	feedAll(t, tr, summaryEvent("created", ``), summaryEvent("updated", text("half")))

	got, err := feedMessage(tr, []byte(summaryMessage(text("half and done")+`,`+endPart)))

	require.NoError(t, err)
	assert.Equal(t, []translate.Update{{
		Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Text: " and done",
		Summary: "half and done", Compaction: translate.CompactionCompleted,
	}}, got)
}
