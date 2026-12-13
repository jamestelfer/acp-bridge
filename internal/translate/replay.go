package translate

import "github.com/jamestelfer/acp-bridge/internal/crushevent"

// owedUpdate names an update that changes a turn's state: the tool call or
// message id of its kind.
type owedUpdate struct {
	kind Kind
	id   string
}

// Replay records that the editor has been shown ev, a message, while the session
// runs a turn. The stream may not have brought that yet, and a replay changes
// nothing in the turn. So what ev adds to the conversation is not reported again,
// but what the turn's state needs still is, once, marked Replayed, when Feed or
// FeedMessage brings it.
func (t *Translator) Replay(ev *crushevent.Event) error {
	st := t.state(ev.Message.SessionID)
	owed := st.owed
	started := owedUpdate{CompactionStarted, ev.Message.ID}
	_, compacts := st.summaries[ev.Message.ID]
	compacts = compacts && !owed[started] // the stream showed this compaction start
	// A second replay brings nothing that is owed.
	st.owed = nil
	updates, err := t.Feed(ev)
	st.owed = owed
	for i := range updates {
		switch u := &updates[i]; u.Kind {
		case ToolCallStarted, ToolCallFinished:
			owed[owedUpdate{u.Kind, u.ToolCallID}] = true
		case TurnEnded, CompactionStarted:
			owed[owedUpdate{u.Kind, u.MessageID}] = true
		case CompactionEnded:
			delete(owed, started)
			if compacts {
				owed[owedUpdate{u.Kind, u.MessageID}] = true
			}
		}
	}
	return err
}

// takeOwed reports whether the update is owed, which it then no longer is.
func (st *sessionState) takeOwed(kind Kind, id string) bool {
	key := owedUpdate{kind, id}
	owed := st.owed[key]
	delete(st.owed, key)
	return owed
}

// endOwedCompaction appends the end of a compaction when that is owed.
func (st *sessionState) endOwedCompaction(out []Update, messageID string) []Update {
	if !st.takeOwed(CompactionEnded, messageID) {
		return out
	}
	return append(out, Update{Kind: CompactionEnded, MessageID: messageID, Replayed: true})
}
