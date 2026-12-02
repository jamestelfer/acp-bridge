package bridge

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/crush-acp-bridge/internal/translate"
)

// finishGrace bounds how long a prompt waits, after its run's run_complete,
// for the finish of the message the run_complete names. Crush flushes a run's
// messages before it publishes run_complete, but its event fan-in does not
// keep the two in order, so the final message update can arrive just after.
const finishGrace = time.Second

// promptRun is the Crush run a waiting prompt started, identified by the run
// ID the bridge sent with the prompt. The prompt ends on the run_complete
// that carries that ID, not on the first finish in the session: a prompt
// queued behind another turn, such as a subagent's report turn, sees that
// turn's finish first.
type promptRun struct {
	id string
	// finishes holds how each assistant message's finish ended its turn, by
	// message ID, for the finishes seen while the prompt waits.
	finishes map[string]turnEnd
	// complete is the run's run_complete while the finish of the message it
	// names has not arrived; timer then ends the run after finishGrace.
	complete *translate.Update
	timer    *time.Timer
	ended    bool
}

// beginRun starts tracking the run a prompt is about to start.
func (s *session) beginRun(id string) *promptRun {
	r := &promptRun{id: id, finishes: map[string]turnEnd{}}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.run = r
	return r
}

// finishRun stops tracking r once its prompt has returned.
func (s *session) finishRun(r *promptRun) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if r.timer != nil {
		r.timer.Stop()
	}
	r.ended = true
	if s.run == r {
		s.run = nil
	}
}

// recordFinish notes how an assistant message's finish ended its turn. When it
// is the finish the run's run_complete was waiting for, the prompt ends.
func (s *session) recordFinish(u *translate.Update) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.run
	if r == nil || r.ended {
		return
	}
	end := turnEndOf(u)
	r.finishes[u.MessageID] = end
	if r.complete != nil && r.complete.MessageID == u.MessageID {
		s.settleLocked(r, &end)
	}
}

// runCompleted ends the prompt whose run a run_complete reports. Another
// run's run_complete, or one that carries no run ID, is ignored.
func (s *session) runCompleted(u *translate.Update) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.run
	if r == nil || r.ended || u.RunID != r.id {
		return
	}
	r.complete = u
	if u.MessageID == "" {
		// The run produced no message: it was dropped from the queue or
		// failed before it started.
		s.settleLocked(r, nil)
		return
	}
	if end, ok := r.finishes[u.MessageID]; ok {
		s.settleLocked(r, &end)
		return
	}
	r.timer = time.AfterFunc(finishGrace, func() {
		s.runMu.Lock()
		defer s.runMu.Unlock()
		if !r.ended {
			s.settleLocked(r, nil)
		}
	})
}

// settleStored ends the prompt's run with a finish read from Crush's stored
// messages, which never hold a run_complete. The resubscribe catch-up uses it
// for a run that ended while the event stream was down.
func (s *session) settleStored(messageID string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.run
	if r == nil || r.ended {
		return false
	}
	end, ok := r.finishes[messageID]
	if !ok {
		return false
	}
	if r.complete == nil {
		r.complete = &translate.Update{Kind: translate.RunCompleted, MessageID: messageID}
	}
	s.settleLocked(r, &end)
	return true
}

// settleLocked ends r's prompt, with runMu held. fin is the finish of the
// run's last message, when it is known.
func (s *session) settleLocked(r *promptRun, fin *turnEnd) {
	r.ended = true
	if r.timer != nil {
		r.timer.Stop()
	}
	end := runEnd(r.complete, fin)
	last := ""
	if r.complete != nil {
		last = r.complete.MessageID
	}
	s.noteOwnEnd(end, last)
	s.end(end)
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
func storedMessages(raw []jsontext.Value) []msgRef {
	out := make([]msgRef, len(raw))
	for i, r := range raw {
		var m struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		}
		_ = json.Unmarshal(r, &m) // an undecodable message ends no run
		out[i] = msgRef{m.ID, m.Role}
	}
	return out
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
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.run == nil {
		return false
	}
	_, ok := s.run.finishes[turn[i].id]
	return ok
}
