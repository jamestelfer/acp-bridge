package translate

import (
	"strings"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
)

// summary reads a message Crush writes as it compacts a session. Its text is
// the summary; its finish ends the compaction, and its deletion cancels it. A
// stored summary that has finished is one CompactionEnded carrying the whole
// summary. A summary never ends a turn.
func (t *Translator) summary(change string, msg *crushevent.Message) []Update {
	st := t.state(msg.SessionID)
	done, seen := st.summaries[msg.ID]
	text, finish := summaryParts(msg)
	var out []Update
	if done {
		if finish != nil {
			out = st.endOwedCompaction(out, msg.ID)
		}
		return withSession(out, msg.SessionID)
	}
	if change == "deleted" {
		if !seen {
			return nil
		}
		st.summaries[msg.ID] = true
		out = append(out, Update{Kind: CompactionEnded, MessageID: msg.ID, Compaction: CompactionCancelled, Summary: text})
		return withSession(out, msg.SessionID)
	}
	if !seen && (finish == nil || change != storedChange) {
		st.summaries[msg.ID] = false
		out = append(out, Update{Kind: CompactionStarted, MessageID: msg.ID})
	} else if st.takeOwed(CompactionStarted, msg.ID) {
		out = append(out, Update{Kind: CompactionStarted, MessageID: msg.ID, Replayed: true})
	}
	if finish == nil {
		out = delta(out, CompactionChunk, msg.ID, text, st.sentText)
		return withSession(out, msg.SessionID)
	}
	st.summaries[msg.ID] = true
	rest := ""
	if n := st.sentText[msg.ID]; n < len(text) {
		rest = text[n:]
	}
	st.sentText[msg.ID] = len(text)
	u := Update{Kind: CompactionEnded, MessageID: msg.ID, Text: rest, Summary: text, Compaction: compactionStatus(finish)}
	u.ErrorTitle, u.ErrorDetail = errorAccount(finish)
	return withSession(append(out, u), msg.SessionID)
}

// summaryParts is a summary message's text, without Crush's footer, and its
// finish, nil until it has one. Reasoning is not part of the summary.
func summaryParts(msg *crushevent.Message) (string, *crushevent.Finish) {
	var text strings.Builder
	var finish *crushevent.Finish
	for i := range msg.Parts {
		p := &msg.Parts[i]
		if p.Err != nil {
			continue
		}
		switch p.Type {
		case "text":
			text.WriteString(p.Text.Text)
		case "finish":
			finish = p.Finish
		}
	}
	return summaryBody(text.String()), finish
}

// What surrounds the footer Crush 1.0.0 appends to a summary once the model
// has written it: a blank line and a tag whose first attribute never changes
// (compaction.Info.Render in Crush), then the closing tag.
const (
	footerStart = "\n\n<compaction_info replaced_messages=\""
	footerEnd   = "</compaction_info>"
)

// summaryBody is a summary without its footer: the counts and lines Crush
// writes for the model, such as where the replaced messages' transcript is.
// The session memory Crush records sits before the footer and stays. Crush
// appends the footer last, so a summary keeps its text unless it ends in a
// whole footer: one from Crush 0.105.0 has none, and one that mentions the tag
// keeps the mention.
func summaryBody(text string) string {
	trimmed := strings.TrimRight(text, whitespace)
	if !strings.HasSuffix(trimmed, footerEnd) {
		return text
	}
	body, _, found := strings.CutLast(trimmed, footerStart)
	if !found {
		return text
	}
	return strings.TrimRight(body, whitespace)
}

const whitespace = " \t\r\n"

func compactionStatus(f *crushevent.Finish) CompactionStatus {
	switch f.Reason {
	case "error":
		return CompactionFailed
	case "canceled":
		return CompactionCancelled
	}
	return CompactionCompleted
}

func withSession(out []Update, sessionID string) []Update {
	for i := range out {
		out[i].SessionID = sessionID
	}
	return out
}

// CompactionsEnded is how many of the session's compactions the translator
// has seen end.
func (t *Translator) CompactionsEnded(sessionID string) int {
	st, ok := t.sessions[sessionID]
	if !ok {
		return 0
	}
	n := 0
	for _, done := range st.summaries {
		if done {
			n++
		}
	}
	return n
}

// OpenCompactions returns the IDs of the session's compactions that have
// started and not ended, as the stream has shown them: one that the stream showed
// start, and only a replay showed end, is open.
func (t *Translator) OpenCompactions(sessionID string) []string {
	st, ok := t.sessions[sessionID]
	if !ok {
		return nil
	}
	var open []string
	for id, done := range st.summaries {
		if !done || st.owed[owedUpdate{CompactionEnded, id}] {
			open = append(open, id)
		}
	}
	return open
}

// CancelCompaction ends an open compaction as cancelled: Crush deleted its
// summary while the bridge could not see it.
func (t *Translator) CancelCompaction(sessionID, messageID string) []Update {
	st, ok := t.sessions[sessionID]
	if !ok {
		return nil
	}
	switch done, seen := st.summaries[messageID]; {
	case !seen:
		return nil
	case done:
		return withSession(st.endOwedCompaction(nil, messageID), sessionID)
	}
	st.summaries[messageID] = true
	return []Update{{Kind: CompactionEnded, SessionID: sessionID, MessageID: messageID, Compaction: CompactionCancelled}}
}
