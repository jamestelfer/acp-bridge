package bridge_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// editorCaps are the two ways an editor can take a compaction (ADR 18).
var editorCaps = []struct {
	name string
	caps acp.ClientCapabilities
}{
	{"compaction updates", compactionCaps},
	{"agent text", acp.ClientCapabilities{}},
}

// summaries is the part of a trace that streams compactions: the summary
// messages' events.
func summaries(t *testing.T, tr trace) trace {
	t.Helper()
	var out trace
	for _, data := range tr {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Payload struct {
					IsSummary bool `json:"is_summary_message"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		if ev.Type == "message" && ev.Payload.Payload.IsSummary {
			out = append(out, data)
		}
	}
	return out
}

// The compact-memory trace is a Crush 1.0.0 compaction that keeps a tail and
// carries recorded session memory, then the footer Crush writes for the
// model.
func TestRecordedCompactionReachesTheEditorWithoutTheFooter(t *testing.T) {
	t.Parallel()
	for _, c := range editorCaps {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "compact-memory.sse")
			backend := newFakeCrush(tr.sessionID(t), nil)
			compacting(backend, summaries(t, tr))
			ed := &editor{}
			conn := connect(t, backend, ed)
			sid := initializeWith(t, conn, c.caps)

			resp := prompt(t, conn, sid, "/compact")

			require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
			got := received(t, ed)
			assert.NotContains(t, string(got), "compaction_info")
			assert.Contains(t, string(got), "Durable conclusions:", "the session memory is part of the summary")
			snaps.MatchJSON(t, got)
		})
	}
}

// Stored, the compact-tail trace holds two summaries after the messages each
// kept verbatim; the third compaction was undone, so Crush deleted its
// summary.
func TestLoadReplaysEachStoredCompactionOnce(t *testing.T) {
	t.Parallel()
	for _, c := range editorCaps {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "compact-tail.sse")
			id := tr.sessionID(t)
			backend := newFakeCrush(id, nil)
			backend.stored = []crush.Session{{ID: id, Title: "trace", MessageCount: 14}}
			backend.history = tr
			ed := &editor{}
			conn := connect(t, backend, ed)
			_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: c.caps})
			require.NoError(t, err)

			_, err = load(t, conn, acp.SessionId(id))

			require.NoError(t, err)
			var ended, notes int
			for _, u := range ed.snapshot() {
				assert.Nil(t, u.CompactionSummaryChunk, "a stored summary is sent whole")
				if u.CompactionUpdate != nil {
					assert.Equal(t, acp.CompactionStatusCompleted, u.CompactionUpdate.Status)
					ended++
				}
				if m := u.AgentMessageChunk; m != nil && m.MessageId != nil && strings.HasSuffix(string(*m.MessageId), "-note") {
					notes++
				}
			}
			assert.Equal(t, 2, ended+notes, "one end for each stored summary")
			got := received(t, ed)
			assert.NotContains(t, string(got), "compaction_info")
			snaps.MatchJSON(t, got)
		})
	}
}
