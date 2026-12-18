package bridge

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// A steer is a message the editor adds to the turn that is running, without
// cancelling it (ADR 24). Policy lives in internal/turn/steer.go.

const agentMethodSessionSteering = "_session/steering"

// steeringMeta advertises steering in the initialize response.
func steeringMeta() acp.Meta {
	return acp.Meta{"steering": []byte(`{"supported":true}`)}
}

// The outcomes of a steer.
const (
	// steerInjected: Crush has the message, and reads it in the running turn or
	// straight after it.
	steerInjected = "injected"
	// steerPromptRequired: nothing was sent, and the message stays with the editor.
	steerPromptRequired = "promptRequired"
)

// steerResponse is the result of _session/steering.
type steerResponse struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

var promptRequired = steerResponse{Outcome: steerPromptRequired, Reason: "noRunningTurn"}

// maxUncheckedSteer is how many busy checks in a row may fail before a prompt
// with a steer that the stream has not shown stops waiting for an answer.
const maxUncheckedSteer = 5

// steer handles _session/steering. The steers of a session go to Crush one at a
// time, in the order the editor sent them.
func (a *Agent) steer(ctx context.Context, req acp.PromptRequest) (steerResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	finish, err := a.steerTurns.take(ctx, spanKey(ctx), string(req.SessionId))
	if errors.Is(err, errTurnLapsed) {
		return a.notSteered(ctx, "it was not started in time, and later ones may have gone ahead")
	}
	if err != nil {
		return steerResponse{}, err
	}
	defer finish()
	resp, err := a.steerInTurn(ctx, req)
	if err != nil {
		return steerResponse{}, err
	}
	a.tap.addEndAttrs(ctx, slog.String("steer_outcome", resp.Outcome))
	return resp, nil
}

// steerInTurn sends the message of req into the session's running turn, when it
// has one that can take it. The caller holds the session's turn in steerTurns.
func (a *Agent) steerInTurn(ctx context.Context, req acp.PromptRequest) (steerResponse, error) {
	if err := checkIdleBehavior(req.Meta); err != nil {
		return steerResponse{}, acp.NewInvalidParams(map[string]string{"error": err.Error()})
	}
	p, err := crushPrompt(req.Prompt)
	if err != nil {
		return steerResponse{}, a.refuseContent(ctx, req.SessionId, err)
	}
	s, err := a.lookup(req.SessionId)
	if err != nil {
		return steerResponse{}, err
	}
	sid := string(req.SessionId)
	st := a.status(sid, s)
	if !st.steerable() {
		return a.notSteered(ctx, "no running turn can take it", "phase", st.Phase.String(), "asks", len(st.Asks), "root_turn", st.Root.String())
	}
	if _, _, ok := a.config.matchCommand(ctx, s.cwd, p.Text); ok {
		// The model would read the command's name as text.
		return a.notSteered(ctx, "it is a command, which needs a prompt")
	}
	backend := a.backend(s.cwd)
	if err := a.checkCapabilities(ctx, backend, sid, p); err != nil {
		return steerResponse{}, a.refuseContent(ctx, req.SessionId, err)
	}
	if err := ctx.Err(); err != nil {
		return steerResponse{}, err
	}
	steerID, ok := s.beginSteer(st.prompt, p.Text, a.work.Busy(sid))
	if !ok {
		return a.notSteered(ctx, "the turn ended first")
	}
	// The editor cannot take the message back once it is on its way, so the call
	// outlives the request.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.SteerWait)
	defer cancel()
	cause := backend.Steer(pctx, sid, p)
	unknown := cause != nil && crush.Unanswered(cause)
	a.steerSent(ctx, s, sid, st.prompt, steerID, cause == nil || unknown)
	switch {
	case unknown:
		a.log.ErrorContext(ctx, "crush did not answer a steered message", "error", cause)
		return steerResponse{}, internalError("crush did not confirm the message, which may still reach the running turn: " + cause.Error())
	case cause != nil:
		err := a.explainRefusal(ctx, backend, cause)
		a.log.ErrorContext(ctx, "steered message rejected by crush", "error", err, "cause", cause)
		return steerResponse{}, err
	}
	a.log.InfoContext(ctx, "message steered into the running turn")
	return steerResponse{Outcome: steerInjected}, nil
}

// notSteered answers a steer that the editor has to send as a prompt.
func (a *Agent) notSteered(ctx context.Context, why string, attrs ...any) (steerResponse, error) {
	a.log.InfoContext(ctx, "message not steered", append([]any{"why", why}, attrs...)...)
	return promptRequired, nil
}

// checkIdleBehavior fails when a steer asks for anything but promptRequired when
// no turn is running. Without the setting, that is still what it gets.
func checkIdleBehavior(meta acp.Meta) error {
	raw, ok := meta["steering"]
	if !ok {
		return nil
	}
	var steering struct {
		IdleBehavior jsontext.Value `json:"idleBehavior"`
	}
	if err := json.Unmarshal(raw, &steering); err != nil { // null is accepted, as _meta itself may be null
		return errors.New("_meta.steering must be an object")
	}
	var behavior string
	if len(steering.IdleBehavior) > 0 &&
		(json.Unmarshal(steering.IdleBehavior, &behavior) != nil || behavior != steerPromptRequired) {
		return fmt.Errorf("_meta.steering.idleBehavior must be %q", steerPromptRequired)
	}
	return nil
}

// rootTurn is whose turn the session itself runs, as the stream shows it.
type rootTurn = turn.RootTurn

const (
	rootNone    = turn.RootNone
	rootOwn     = turn.RootOwn
	rootReport  = turn.RootReport
	rootSteered = turn.RootSteered
	rootOther   = turn.RootOther
)

// beginSteer records that a steer of text is on its way to Crush, and reports
// whether target, the session's prompt when the steer was checked, still takes
// one. rootBusy is whether the stream shows a run in the session.
func (s *session) beginSteer(target *prompt, text string, rootBusy bool) (uint64, bool) {
	if target == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.machineLocked(turn.Config{})
	steerID := s.steerSeq + 1
	ev := turn.EventSteerBegin{
		TargetGen: target.gen,
		SteerID:   steerID,
		Text:      text,
		RootBusy:  rootBusy,
		HasAsks:   len(s.asks) > 0,
	}
	out := m.Step(ev)
	admitted := false
	var runnerEffects []turn.Effect
	for _, eff := range out.Effects {
		switch e := eff.(type) {
		case turn.EffectSteerDecision:
			admitted = e.Admitted
		case turn.EffectCommitAnswer, turn.EffectUserMessageMatched, turn.EffectBeginRejected:
		default:
			runnerEffects = append(runnerEffects, eff)
		}
	}
	if !admitted {
		return 0, false
	}
	s.steerSeq = steerID
	if s.steerSentAt == nil {
		s.steerSentAt = map[uint64]time.Time{}
	}
	s.steerSentAt[steerID] = time.Now()
	s.trackSteerPostingLocked(ev, out.Effects)
	if s.prompt != nil && len(runnerEffects) > 0 {
		s.prompt.enqueueLocked(runnerEffects...)
	}
	return steerID, true
}

// steerSent records that the call that sent steerID to Crush returned. taken is
// false when Crush refused the message.
func (a *Agent) steerSent(ctx context.Context, s *session, sid string, p *prompt, steerID uint64, taken bool) {
	if !taken {
		s.mu.Lock()
		delete(s.steerSentAt, steerID)
		s.mu.Unlock()
	}
	a.stepTurn(ctx, s, sid, turn.EventSteerSent{
		Gen:     p.gen,
		SteerID: steerID,
		Taken:   taken,
	}, stepOpts{})
}

// steersDropped records that Crush took a cancel, sent when gen was the
// session's number of prompts begun. Crush then has none of the steers sent
// before.
func (s *session) steersDropped(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.machineLocked(turn.Config{}).Step(turn.EventSteerDropped{Gen: gen})
	s.forgetSteerTimestampsLocked(out.Effects)
}

// steerIdleChan returns a channel closed when all in-flight steer POSTs for s
// have returned.
func (s *session) steerIdleChan() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steerPosting == 0 || s.steerIdle == nil {
		none := make(chan struct{})
		close(none)
		return none
	}
	return s.steerIdle
}

func (a *Agent) awaitSteersSent(ctx context.Context, sent <-chan struct{}) {
	wait := time.NewTimer(a.timing.SteerWait)
	defer wait.Stop()
	select {
	case <-sent:
	case <-wait.C:
		a.log.WarnContext(ctx, "a steered message is still on its way to crush", "waited", a.timing.SteerWait)
	}
}

// noteUserMessage records what a user message says of the turn that the session
// runs. Crush stores the message that starts a turn before the turn's first
// reply, and one it folds into a turn between two steps. The caller holds the
// directory's trMu.
func (a *Agent) noteUserMessage(ctx context.Context, m *crushevent.Message) {
	if m.Role != "user" || m.IsSummary {
		return
	}
	s := a.reportableSession(m.SessionID)
	if s == nil {
		return
	}
	text, prompted, hidden, report := readUserMessage(m)
	if !prompted && !report {
		return
	}
	out := a.stepTurn(ctx, s, m.SessionID, turn.EventUserMessage{
		MessageID: m.ID,
		Text:      text,
		Prompted:  prompted,
		Hidden:    hidden,
		Report:    report,
	}, stepOpts{holdingTrMu: true})
	for _, eff := range out.Effects {
		if matched, ok := eff.(turn.EffectUserMessageMatched); ok && matched.MatchedSteerID != 0 {
			s.mu.Lock()
			if s.steeredIDs == nil {
				s.steeredIDs = map[string]bool{}
			}
			s.steeredIDs[m.ID] = true
			sentAt := s.steerSentAt[matched.MatchedSteerID]
			delete(s.steerSentAt, matched.MatchedSteerID)
			s.mu.Unlock()
			a.log.InfoContext(ctx, "steered message read by the model", "session_id", m.SessionID, "message_id", m.ID,
				"waited", time.Since(sentAt))
		}
	}
}

// readUserMessage returns the text of m, and whether it has any part that is
// text, is hidden, or is a report.
func readUserMessage(m *crushevent.Message) (text string, prompted, hidden, report bool) {
	var b strings.Builder
	for i := range m.Parts {
		switch part := &m.Parts[i]; {
		case part.Text != nil:
			prompted = true
			b.WriteString(part.Text.Text)
			hidden = hidden || part.Text.Hidden
		case part.Report != nil:
			report = true
		}
	}
	return b.String(), prompted, hidden, report
}

// noteCompaction records that Crush started or ended a compaction. A steer sent
// during one would run before the turn it was meant for carries on.
func (s *session) noteCompaction(running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machineLocked(turn.Config{}).Step(turn.EventCompactionChanged{Running: running})
}

// noteRootTurnEnded records that the turn the session ran ended.
// The caller holds the directory's trMu.
func (a *Agent) noteRootTurnEnded(ctx context.Context, s *session, sid, messageID string, end turnEnd) {
	a.stepTurn(ctx, s, sid, turn.EventRootTurnEnded{
		MessageID: messageID,
		End:       toTurnEnd(end),
	}, stepOpts{holdingTrMu: true})
}

// missedTurnEnd records that the turn that ran when the prompt began ended
// while the event stream was down, as Crush has stored turnMsgs, the next one,
// since.
func (s *session) missedTurnEnd(turnMsgs []*crushevent.Message) {
	if len(turnMsgs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machineLocked(turn.Config{}).Step(turn.EventMissedTurnEnd{FirstMessageID: turnMsgs[0].ID})
}

// endsTurn reports whether the last reply in messages, as Crush stored them, ended
// its turn. One that stopped on a tool call may not have.
func endsTurn(messages []*crushevent.Message) bool {
	for _, m := range slices.Backward(messages) {
		if m.Role == "tool" || m.IsSummary {
			continue
		}
		return m.Role == "assistant" && slices.ContainsFunc(m.Parts, func(part crushevent.Part) bool {
			return part.Finish != nil && translate.EndsTurn(part.Finish.Reason)
		})
	}
	return false
}
