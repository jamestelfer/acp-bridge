package bridge

import (
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// promptRun is the Crush run a waiting prompt started, identified by the run
// ID the bridge sent with the prompt. The prompt ends on the run_complete
// that carries that ID, not on the first finish in the session: a prompt
// queued behind another turn, such as a subagent's report turn, sees that
// turn's finish first.
type promptRun struct {
	id string
	// grace is how long the prompt waits, after run_complete, for the finish
	// of the message it names.
	grace time.Duration
	// finishes holds how each assistant message's finish ended its turn, by
	// message ID, for the finishes seen while the prompt waits.
	finishes map[string]turnEnd
	// complete is the run's run_complete while the finish of the message it
	// names has not arrived; timer then ends the run after grace.
	complete *translate.Update
	timer    *time.Timer
	ended    bool
}

// recordFinish notes how an assistant message's finish ended its turn. When it
// is the finish the run's run_complete was waiting for, the prompt ends.
func (s *session) recordFinish(u *translate.Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p == nil || p.run.ended {
		return
	}
	end := turnEndOf(u)
	p.run.finishes[u.MessageID] = end
	if p.run.complete != nil && p.run.complete.MessageID == u.MessageID {
		s.settleLocked(p, &end)
	}
}

// runCompleted ends the prompt whose run a run_complete reports. Another
// run's run_complete, or one that carries no run ID, is ignored.
func (s *session) runCompleted(u *translate.Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p == nil || p.run.ended || u.RunID != p.run.id {
		return
	}
	p.run.complete = u
	if u.MessageID == "" {
		// The run produced no message: it was dropped from the queue or
		// failed before it started.
		s.settleLocked(p, nil)
		return
	}
	if end, ok := p.run.finishes[u.MessageID]; ok {
		s.settleLocked(p, &end)
		return
	}
	p.run.timer = time.AfterFunc(p.run.grace, func() { //nolint:forbidigo // legacy FinishGrace timer; removed in Gate 1
		s.mu.Lock()
		defer s.mu.Unlock()
		if !p.run.ended {
			s.settleLocked(p, nil)
		}
	})
}

// settleStored ends the prompt's run with a finish read from Crush's stored
// messages, which never hold a run_complete. The resubscribe catch-up uses it
// for a run that ended while the event stream was down.
func (s *session) settleStored(messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prompt
	if p == nil || p.run.ended {
		return false
	}
	end, ok := p.run.finishes[messageID]
	if !ok {
		return false
	}
	if p.run.complete == nil {
		p.run.complete = &translate.Update{Kind: translate.RunCompleted, MessageID: messageID}
	}
	s.settleLocked(p, &end)
	return true
}

// settleLocked ends p's run and tells its prompt, with s.mu held. fin is the
// finish of the run's last message, when it is known.
func (s *session) settleLocked(p *prompt, fin *turnEnd) {
	p.run.ended = true
	if p.run.timer != nil {
		p.run.timer.Stop()
	}
	end := runEnd(p.run.complete, fin)
	last := ""
	if p.run.complete != nil {
		last = p.run.complete.MessageID
	}
	p.ownEnded, p.end, p.ownLast = true, end, last
	if p.steers.end != nil && end.err == nil {
		p.end = *p.steers.end // a steer's turn came after the run's
	}
	p.poke()
	s.holdLocked(p, end)
	sendEnd(p, end)
}

// settleLocal ends p's turn when the bridge ran it with a call of its own, such
// as a compaction, rather than a Crush run: no run_complete ends it.
func (s *session) settleLocal(p *prompt, end turnEnd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.run.ended {
		return
	}
	p.run.ended = true
	p.ownEnded, p.end = true, end
	p.poke()
	s.holdLocked(p, end)
	sendEnd(p, end)
}

// runEnd is how a run ended: the finish of its last message, unless its
// run_complete says it failed or was cancelled. ACP has no error stop reason,
// so a failed run ends the prompt with an error.
func runEnd(complete *translate.Update, fin *turnEnd) turnEnd {
	switch {
	case fin != nil && fin.err != nil:
		return *fin
	case complete != nil && complete.RunError != "" && !complete.Cancelled:
		return turnEnd{err: turnFailure("", "", complete.RunError)}
	case complete != nil && complete.Cancelled:
		end := turnEnd{reason: acp.StopReasonCancelled}
		if fin != nil {
			end.provider, end.model = fin.provider, fin.model
		}
		return end
	case fin != nil:
		return *fin
	}
	return turnEnd{reason: acp.StopReasonEndTurn}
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
func (s *session) settleStoredTurn(turn []*crushevent.Message) bool {
	replies := make([]*crushevent.Message, 0, len(turn))
	for _, m := range turn {
		if m.Role != "tool" && !m.IsSummary {
			replies = append(replies, m)
		}
	}
	stored := storedMessages(replies)
	for i := range stored {
		if s.endsRun(stored, i) {
			return s.settleStored(stored[i].id)
		}
	}
	return false
}

// endsRun reports whether message i of turn, the stored messages from the
// prompt's own user message on, ends the prompt's run: an assistant message
// whose finish ended a turn and that is followed by nothing or by the user
// message of the next run. A finish in the middle of a run is followed by the
// run's next step instead.
func (s *session) endsRun(turn []msgRef, i int) bool {
	if i == 0 || turn[i].role != "assistant" || (i+1 < len(turn) && turn[i+1].role != "user") {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt == nil {
		return false
	}
	_, ok := s.prompt.run.finishes[turn[i].id]
	return ok
}
