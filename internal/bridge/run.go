package bridge

import (
	"context"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// recordFinish notes how an assistant message's finish ended its turn. When it
// is the finish the run's run_complete was waiting for, the prompt settles.
// The caller holds the directory's trMu.
func (a *Agent) recordFinish(ctx context.Context, s *session, sid string, u *translate.Update) {
	a.stepTurn(ctx, s, sid, turn.EventFinishRecorded{
		MessageID: u.MessageID,
		End:       toTurnEnd(turnEndOf(u)),
	}, stepOpts{holdingTrMu: true})
}

// runCompleted settles the prompt whose run a run_complete reports. Another
// run's run_complete, or one that carries no run ID, is ignored.
// The caller holds the directory's trMu.
func (a *Agent) runCompleted(ctx context.Context, s *session, sid string, u *translate.Update) {
	a.stepTurn(ctx, s, sid, turn.EventRunCompleted{
		RunID:     u.RunID,
		MessageID: u.MessageID,
		Cancelled: u.Cancelled,
		RunError:  u.RunError,
	}, stepOpts{holdingTrMu: true})
}

// settleStored settles the prompt's run with a finish read from Crush's stored
// messages, which never hold a run_complete. The resubscribe catch-up uses it
// for a run that ended while the event stream was down.
func (a *Agent) settleStored(ctx context.Context, s *session, sid, messageID string, holdingTrMu bool) bool {
	p := s.currentPrompt()
	if p == nil || p.ownRunEnded() {
		return false
	}
	a.stepTurn(ctx, s, sid, turn.EventStoredSettled{MessageID: messageID}, stepOpts{holdingTrMu: holdingTrMu})
	return p.ownRunEnded()
}

// settleLocal ends p's turn when the bridge ran it with a call of its own, such
// as a compaction, rather than a Crush run: no run_complete ends it.
func (a *Agent) settleLocal(ctx context.Context, s *session, sid string, p *prompt, end turnEnd) {
	a.stepTurn(ctx, s, sid, turn.EventLocalSettled{
		Gen: p.gen,
		End: toTurnEnd(end),
	}, stepOpts{})
}

// msgRef is the identity of a stored message.
type msgRef struct{ id, role string }

// storedMessages reads the identity of each stored message.
func storedMessages(messages []*crushevent.Message) []msgRef {
	out := make([]msgRef, len(messages))
	for i, m := range messages {
		out[i] = msgRef{m.ID, m.Role}
	}
	return out
}

// settleStoredTurn ends the prompt's run with a finish in turn, as catchUpTurn
// does, in a session that runs nothing. Crush stores tool results and a
// compaction's summary after the message that finished a run, so here they do
// not hide its finish. While the session is busy they do: Crush can still carry
// the run on after a compaction.
func (a *Agent) settleStoredTurn(ctx context.Context, s *session, sid string, turnMsgs []*crushevent.Message) bool {
	replies := make([]*crushevent.Message, 0, len(turnMsgs))
	for _, m := range turnMsgs {
		if m.Role != "tool" && !m.IsSummary {
			replies = append(replies, m)
		}
	}
	stored := storedMessages(replies)
	for i := range stored {
		if s.endsRun(stored, i) {
			return a.settleStored(ctx, s, sid, stored[i].id, false)
		}
	}
	return false
}

// endsRun reports whether message i of turnMsgs, the stored messages from the
// prompt's own user message on, ends the prompt's run: an assistant message
// whose finish ended a turn and that is followed by nothing or by the user
// message of the next run. A finish in the middle of a run is followed by the
// run's next step instead.
func (s *session) endsRun(turnMsgs []msgRef, i int) bool {
	if i == 0 || turnMsgs[i].role != "assistant" || (i+1 < len(turnMsgs) && turnMsgs[i+1].role != "user") {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil || s.prompt == nil {
		return false
	}
	return s.turn.HasFinish(turnMsgs[i].id)
}
