package bridge

import (
	"context"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// Notes that follow a compaction's summary for an editor that cannot show
// compactions (ADR 18).
const (
	compactedNote      = "Context compacted"
	compactionFailNote = "Context compaction failed"
	compactionStopNote = "Context compaction cancelled"
)

// showCompaction shows one step of a compaction Crush runs in a session: as
// ACP compaction updates to an editor that offered session.compaction, else as
// the summary's text and a note when it ends. It never ends a turn.
func (a *Agent) showCompaction(ctx context.Context, _ *session, sid acp.SessionId, u *translate.Update) {
	if a.clientCaps().sessionCompaction {
		a.sendCompaction(ctx, sid, u)
		return
	}
	switch u.Kind {
	case translate.CompactionChunk:
		a.send(ctx, sid, agentMessage(u.Text, u.MessageID))
	case translate.CompactionEnded:
		if u.Text != "" {
			a.send(ctx, sid, agentMessage(u.Text, u.MessageID))
		}
		a.send(ctx, sid, agentMessage(compactionNote(u), u.MessageID+"-note"))
	}
}

// followCompaction shows a step of a compaction as it happens, and records
// whether one is under way.
func (a *Agent) followCompaction(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	s.noteCompaction(u.Kind != translate.CompactionEnded)
	a.showCompaction(ctx, s, sid, u)
}

func (a *Agent) sendCompaction(ctx context.Context, sid acp.SessionId, u *translate.Update) {
	id := acp.CompactionId(u.MessageID)
	switch u.Kind {
	case translate.CompactionStarted:
		a.send(ctx, sid, acp.SessionUpdate{CompactionUpdate: &acp.SessionCompactionUpdate{
			CompactionId: id, Status: acp.CompactionStatusInProgress, SessionUpdate: "compaction_update",
		}})
	case translate.CompactionChunk:
		a.send(ctx, sid, summaryChunk(id, u.Text))
	case translate.CompactionEnded:
		up := &acp.SessionCompactionUpdate{
			CompactionId: id, Status: acp.CompactionStatus(u.Compaction), SessionUpdate: "compaction_update",
			Summary: acp.PatchSet([]acp.ContentBlock{acp.TextBlock(u.Summary)}),
		}
		if u.Compaction == translate.CompactionFailed {
			up.Error = acp.PatchSet(errorText(u))
		}
		a.send(ctx, sid, acp.SessionUpdate{CompactionUpdate: up})
	}
}

func summaryChunk(id acp.CompactionId, text string) acp.SessionUpdate {
	return acp.SessionUpdate{CompactionSummaryChunk: &acp.SessionUpdateCompactionSummaryChunk{
		CompactionId: id, Content: acp.TextBlock(text), SessionUpdate: "compaction_summary_chunk",
	}}
}

// agentMessage is text of the agent message messageID, so the summary and the
// note that follows it are each a message of their own.
func agentMessage(text, messageID string) acp.SessionUpdate {
	up := acp.UpdateAgentMessageText(text)
	id := acp.MessageId(messageID)
	up.AgentMessageChunk.MessageId = &id
	return up
}

func compactionNote(u *translate.Update) string {
	switch u.Compaction {
	case translate.CompactionFailed:
		return compactionFailNote + ": " + errorText(u)
	case translate.CompactionCancelled:
		return compactionStopNote
	}
	return compactedNote
}

// errorText is Crush's account of a failed compaction as one line.
func errorText(u *translate.Update) string {
	switch {
	case u.ErrorDetail != "" && u.ErrorTitle != "":
		return u.ErrorTitle + ": " + u.ErrorDetail
	case u.ErrorDetail != "":
		return u.ErrorDetail
	case u.ErrorTitle != "":
		return u.ErrorTitle
	}
	return "unknown error"
}
