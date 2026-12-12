package translate_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// footer is the footer Crush 1.0.0 appends to a summary, as compaction.Info
// renders it, JSON-escaped for a text part.
const footer = `\n\n<compaction_info replaced_messages=\"4\" replaced_tokens=\"349\" kept_messages=\"2\" kept_tokens=\"167\">\n` +
	`This checkpoint replaces 4 earlier messages (~349 tokens).\n` +
	`The 2 most recent messages (~167 tokens) were not summarized and follow verbatim.\n</compaction_info>`

func TestSummaryFooterNeverReachesTheEditor(t *testing.T) {
	t.Parallel()
	tr := translate.New()

	got := feedAll(t, tr,
		summaryEvent("created", ``),
		summaryEvent("updated", text("## Current State")),
		summaryEvent("updated", text("## Current State\\nDone"+footer)+`,`+endPart),
	)

	require.Len(t, got, 3)
	assert.Equal(t, translate.Update{
		Kind: translate.CompactionEnded, SessionID: "s1", MessageID: "sum-1", Text: "\nDone",
		Summary: "## Current State\nDone", Compaction: translate.CompactionCompleted,
	}, got[2])
}

func TestStoredSummaryFooterNeverReachesTheEditor(t *testing.T) {
	t.Parallel()

	got, err := feedMessage(translate.New(), []byte(summaryMessage(text("all of it"+footer)+`,`+endPart)))

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "all of it", got[0].Summary)
	assert.Equal(t, "all of it", got[0].Text)
}

func TestSummaryFooterKeepsTheMemoryBeforeIt(t *testing.T) {
	t.Parallel()

	memory := `\n\nDurable conclusions:\n- [e-1] Plain HTML.`
	got, err := feedMessage(translate.New(), []byte(summaryMessage(text("all of it"+memory+footer)+`,`+endPart)))

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "all of it\n\nDurable conclusions:\n- [e-1] Plain HTML.", got[0].Summary)
}

// A summary that does not end in a whole footer is the model's text: Crush
// 0.105.0 writes none, and a summary may quote the tag.
func TestSummaryWithoutAFooterPassesUnchanged(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"no footer":        `## Current State\n\nDone\n`,
		"unclosed tag":     `Done\n\n<compaction_info replaced_messages=\"4\">\nThis checkpoint`,
		"text after it":    `Done <compaction_info x=\"1\">y</compaction_info> and more`,
		"closing tag only": `Done </compaction_info>`,
		"quoted inline":    `Crush writes <compaction_info x=\"1\">y</compaction_info>`,
		"quoted apart":     `Done\n\n<compaction_info>\n…\n</compaction_info>`,
		"tags far apart":   `Reads <compaction_info tags.\n\n## Next\n\nTest </compaction_info>`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := feedMessage(translate.New(), []byte(summaryMessage(text(body)+`,`+endPart)))

			require.NoError(t, err)
			require.Len(t, got, 1)
			var want string
			require.NoError(t, json.Unmarshal([]byte(`"`+body+`"`), &want))
			assert.Equal(t, want, got[0].Summary)
		})
	}
}

func TestSummaryQuotingTheTagLosesOnlyTheFooter(t *testing.T) {
	t.Parallel()

	quoted := `Crush writes <compaction_info> after a summary.`
	got, err := feedMessage(translate.New(), []byte(summaryMessage(text(quoted+footer)+`,`+endPart)))

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, quoted, got[0].Summary)
}

// compactionTraces are Crush 1.0.0 compactions that keep a tail verbatim:
// compact-tail compacts three times and undoes the last, and compact-memory
// compacts with "option compaction observe-memory true".
var compactionTraces = []string{"compact-tail.sse", "compact-memory.sse"}

func TestRecordedCompactionsHideTheFooter(t *testing.T) {
	for _, name := range compactionTraces {
		t.Run(name, func(t *testing.T) {
			tr := translate.New()
			var compactions []updateView
			for _, data := range replay(t, name) {
				updates, err := feed(tr, data)
				require.NoError(t, err)
				for _, u := range updates {
					assert.NotContains(t, u.Text, "compaction_info")
					assert.NotContains(t, u.Summary, "compaction_info")
					if isCompaction(u.Kind) {
						compactions = append(compactions, compactionView(u))
					}
				}
			}
			snaps.MatchJSON(t, marshal(t, compactions))
		})
	}
}

func TestRecordedMemoryReachesTheEditor(t *testing.T) {
	var summary string
	tr := translate.New()
	for _, data := range replay(t, "compact-memory.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.CompactionEnded {
				summary = u.Summary
			}
		}
	}

	assert.Contains(t, summary, "\n\nDurable conclusions:\n- [e-")
	lines := strings.Split(summary, "\n")
	assert.True(t, strings.HasPrefix(lines[len(lines)-1], "- [e-"), "a memory entry ends the summary")
}

// Stored, compact-tail holds two summaries: the third was undone, and Crush
// deleted it.
func TestStoredCompactionsReplayOnceEach(t *testing.T) {
	tr := translate.New()
	var compactions []updateView
	for _, raw := range storedMessages(t, "compact-tail.sse") {
		updates, err := feedMessage(tr, raw)
		require.NoError(t, err)
		for _, u := range updates {
			assert.NotContains(t, u.Summary, "compaction_info")
			if isCompaction(u.Kind) {
				compactions = append(compactions, compactionView(u))
			}
		}
	}

	require.Len(t, compactions, 2)
	for _, c := range compactions {
		assert.Equal(t, "compaction_ended", c.Kind)
		assert.Equal(t, "completed", c.Compaction)
	}
	assert.Equal(t, 2, tr.CompactionsEnded(compactions[0].SessionID))
	snaps.MatchJSON(t, marshal(t, compactions))
}

func TestUndoingACompactionSendsNothing(t *testing.T) {
	t.Parallel()
	tr := translate.New()
	feedAll(t, tr, summaryEvent("created", ``), summaryEvent("updated", text("done"+footer)+`,`+endPart))

	got := feedAll(t, tr, summaryEvent("deleted", text("done"+footer)+`,`+endPart))

	assert.Empty(t, got, "ACP has no update that withdraws a compaction")
}

func isCompaction(k translate.Kind) bool {
	return k == translate.CompactionStarted || k == translate.CompactionChunk || k == translate.CompactionEnded
}

func compactionView(u translate.Update) updateView {
	return updateView{
		Kind: u.Kind.String(), SessionID: u.SessionID, MessageID: u.MessageID, Text: u.Text,
		Compaction: string(u.Compaction), Summary: u.Summary,
	}
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	require.NoError(t, err)
	return out
}

// storedMessages is what Crush stores of a trace's messages: the last
// snapshot of each, in the order they first appeared, without those deleted.
func storedMessages(t *testing.T, name string) [][]byte {
	t.Helper()
	var order []string
	last := map[string]jsontext.Value{}
	for _, data := range replay(t, name) {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string         `json:"type"`
				Payload jsontext.Value `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		if ev.Type != "message" {
			continue
		}
		var msg struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(ev.Payload.Payload, &msg))
		if _, seen := last[msg.ID]; !seen {
			order = append(order, msg.ID)
		}
		last[msg.ID] = ev.Payload.Payload
		if ev.Payload.Type == "deleted" {
			last[msg.ID] = nil
		}
	}
	var out [][]byte
	for _, id := range order {
		if last[id] != nil {
			out = append(out, []byte(last[id]))
		}
	}
	return out
}
