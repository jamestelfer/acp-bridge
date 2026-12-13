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
)

// A steer is a message the editor adds to the turn that is running, without
// cancelling it (ADR 24). The bridge sends it to Crush with no run ID, and Crush
// folds it into the turn at the turn's next step. Crush says only that it took
// the message, so the bridge accounts for where it went:
//
//   - a steer is sent only while a turn the editor's prompt owns is running
//     (turnStatus.steerable), checked under the lock that records it;
//   - the prompt is not answered while a steer is on its way to Crush. Once Crush
//     has taken it, Crush reports the session busy until the message has been
//     read, or has had a run of its own because the turn had no step left. The
//     prompt waits for that run (confirmIdle, awaitSteers);
//   - before the prompt ends for any other reason it takes no more steers, and
//     those on their way are waited for (closeSteers), so none starts a run after
//     a cancel.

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
	if _, _, ok := a.matchCommand(ctx, s.cwd, p.Text); ok {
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
	m, ok := s.beginSteer(st.prompt, p.Text, a.work.Busy(sid))
	if !ok {
		return a.notSteered(ctx, "the turn ended first")
	}
	// The editor cannot take the message back once it is on its way, so the call
	// outlives the request.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.SteerWait)
	defer cancel()
	cause := backend.Steer(pctx, sid, p)
	unknown := cause != nil && crush.Unanswered(cause)
	s.steerSent(st.prompt, m, cause == nil || unknown)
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

// rootTurn is whose turn the session itself runs, as the stream shows it. A
// prompt records it from when it begins.
type rootTurn uint8

const (
	rootNone    rootTurn = iota // none that has shown itself: the last one ended, or none began
	rootOwn                     // the run of the prompt itself
	rootReport                  // a turn that a subagent's or a background job's report started
	rootSteered                 // a turn that a steer started, as the one it was sent to had no step left
	// rootOther is a turn of another client, one that ran before the prompt began,
	// or one the bridge cannot place. It includes a turn another client added a
	// message to: a turn that stopped on a tool call sends no end, so the message
	// may also have started the next one.
	rootOther
)

func (r rootTurn) String() string {
	switch r {
	case rootNone:
		return "none"
	case rootOwn:
		return "own"
	case rootReport:
		return "report"
	case rootSteered:
		return "steered"
	case rootOther:
		return "other"
	}
	return "unknown"
}

// takesSteers reports whether a steer may join the turn.
func (r rootTurn) takesSteers() bool {
	return r == rootOwn || r == rootReport || r == rootSteered
}

// steerMessage is a steer that Crush has, or may have, and has not read yet.
type steerMessage struct {
	prompt *prompt // the one whose turn it was sent into
	text   string
	sent   time.Time
}

// promptSteers is a prompt's account of its steers. session.mu guards it.
type promptSteers struct {
	closed  bool   // the prompt takes no more steers
	settled bool   // Crush said it was idle after it had answered every steer
	dropped bool   // Crush took a cancel, which drops the steers it has queued
	begun   uint64 // steers sent, or being sent, to Crush
	posting int    // of those, the ones Crush has not answered
	// unchecked counts the busy checks in a row that failed with a steer waiting.
	unchecked int
	idle      chan struct{} // closed when posting is back to zero; made by the first
	// end is how the last turn a steer started ended, when that was before the
	// prompt's own run_complete: Crush sends that one after such a turn.
	end *turnEnd
}

// beginSteer records that a steer of text is on its way to Crush, and reports
// whether target, the session's prompt when the steer was checked, still takes
// one. rootBusy is whether the stream shows a run in the session.
func (s *session) beginSteer(target *prompt, text string, rootBusy bool) (*steerMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.statusLocked()
	st.RootBusy = rootBusy
	if st.prompt != target || !st.steerable() {
		return nil, false
	}
	p, m := target, &steerMessage{prompt: target, text: text, sent: time.Now()}
	if p.steers.posting == 0 {
		p.steers.idle = make(chan struct{})
	}
	p.steers.posting++
	p.steers.begun++
	s.unread = append(s.unread, m)
	return m, true
}

// steerSent records that the call that sent m to Crush returned. taken is false
// when Crush refused the message.
func (s *session) steerSent(p *prompt, m *steerMessage, taken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !taken {
		s.unread = slices.DeleteFunc(s.unread, func(u *steerMessage) bool { return u == m })
	}
	p.steers.posting--
	if p.steers.posting == 0 {
		close(p.steers.idle)
	}
	p.poke()
}

// maySteerRun reports whether a steer of p may have a run of its own, or may yet
// start one: Crush has taken one that the stream has not shown, or the session
// runs a turn that one started.
func (s *session) maySteerRun(p *prompt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasUnreadLocked(p) || p.root == rootSteered
}

func (s *session) hasUnreadLocked(p *prompt) bool {
	return slices.ContainsFunc(s.unread, func(m *steerMessage) bool { return m.prompt == p })
}

// steersOverLocked reports whether Crush has no unread steer once p has finished:
// it was idle after a run that did not fail, or it took a cancel. A failed run, or
// a prompt that ended while a run went on, may leave one queued.
func (s *session) steersOverLocked(p *prompt) bool {
	return p.steers.settled && p.end.err == nil || p.steers.dropped
}

// steersDropped records that Crush took a cancel, sent when p was the session's
// prompt (nil for none) and gen its number of prompts begun. Crush then has none of
// the steers sent before. The message of one it had read may still be on the
// stream, so p forgets them only when it finishes.
func (s *session) steersDropped(p *prompt, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p != nil && s.prompt == p {
		p.steers.dropped = true
		return
	}
	s.forgetSteersLocked(gen)
}

// forgetSteersLocked forgets the unread steers sent into the prompts up to number
// gen. A message with the text of one is then another client's, or the editor's
// next prompt.
func (s *session) forgetSteersLocked(gen uint64) {
	s.unread = slices.DeleteFunc(s.unread, func(m *steerMessage) bool { return m.prompt.gen <= gen })
}

// maxUncheckedSteer is how many busy checks in a row may fail before a prompt
// with a steer that the stream has not shown stops waiting for an answer.
const maxUncheckedSteer = 5

// steerChecked records that Crush answered a busy check of p's session.
func (s *session) steerChecked(p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.steers.unchecked = 0
}

// recheckSteer reports whether a busy check of p's session that failed has to be
// made again: the stream does not show the run a steer may have started.
func (s *session) recheckSteer(p *prompt, failed bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !failed || !s.hasUnreadLocked(p) {
		p.steers.unchecked = 0
		return false
	}
	p.steers.unchecked++
	return p.steers.unchecked < maxUncheckedSteer
}

// steersSent is how many steers p has had, for closeSteersAt, and whether Crush
// has answered them all.
func (s *session) steersSent(p *prompt) (begun uint64, answered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.steers.begun, p.steers.posting == 0
}

// closeSteersAt has p take no more steers, unless one was sent since begun of
// them were. It reports whether it did. When Crush had answered every steer by
// then, and has reported the session idle since (idle), it has run them all.
func (s *session) closeSteersAt(p *prompt, begun uint64, idle bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.steers.begun != begun {
		return false
	}
	p.steers.closed, p.steers.settled = true, idle
	return true
}

// stopSteers has p take no more steers, and returns a channel that is closed
// once Crush has answered those on their way.
func (s *session) stopSteers(p *prompt) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.steers.closed = true
	if p.steers.posting == 0 {
		none := make(chan struct{})
		close(none)
		return none
	}
	return p.steers.idle
}

// reopenSteers has p take steers again, after closeSteers for an end that did not
// come about. ctx is the prompt's: session/cancel ends it before it stops the
// steers, so the check under the lock leaves them stopped.
func (s *session) reopenSteers(ctx context.Context, p *prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil {
		p.steers.closed = false
	}
}

// closeSteers has p take no more steers and waits, boundedly, for Crush to
// answer those on their way.
func (a *Agent) closeSteers(ctx context.Context, s *session, p *prompt) {
	a.awaitSteersSent(ctx, s.stopSteers(p))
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

// awaitSteers returns how a prompt whose own run failed with end ends. A steer
// that reached Crush after the run failed has a run of its own, so the prompt
// waits for that as it does for other work. A steer that reached Crush before
// stays in Crush's queue, in a session that is not busy, until the next prompt.
func (a *Agent) awaitSteers(ctx context.Context, s *session, p *prompt, sid string, end turnEnd) turnEnd {
	// The stream may show the steer's run before it shows that the prompt's failed,
	// so any steer is reason to ask Crush.
	if begun, _ := s.steersSent(p); begun == 0 || !p.ownRunEnded() {
		return end
	}
	if last := a.awaitWork(ctx, s, p, sid); last.err == nil && ctx.Err() != nil {
		return last // cancelled
	}
	return end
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
	if steer := s.noteUserMessage(m); steer != nil {
		a.log.InfoContext(ctx, "steered message read by the model", "session_id", m.SessionID, "message_id", m.ID,
			"waited", time.Since(steer.sent))
	}
}

// noteUserMessage is Agent.noteUserMessage for s. It returns the steer that m
// is, or nil.
func (s *session) noteUserMessage(m *crushevent.Message) *steerMessage {
	text, prompted, hidden, report := readUserMessage(m)
	if !prompted && !report {
		return nil // a command the user ran in the Crush TUI, which starts no turn
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended, s.lastUser = false, m.ID
	p := s.prompt
	if s.steered[m.ID] || p != nil && p.userMessages[m.ID] {
		return nil
	}
	if prompted && !hidden {
		if steer := s.takeSteerLocked(text, m.ID); steer != nil {
			return steer
		}
	}
	if p != nil {
		p.root = s.rootAfterLocked(p, m.ID, text, hidden, report)
	}
	return nil
}

// rootAfterLocked is whose turn the session runs once user message messageID,
// which no steer became, has come while p is the prompt.
func (s *session) rootAfterLocked(p *prompt, messageID, text string, hidden, report bool) rootTurn {
	if p.userMessages == nil {
		p.userMessages = map[string]bool{}
	}
	p.userMessages[messageID] = true
	switch {
	case report:
		return p.root.or(rootReport)
	case hidden:
		return rootOther
	case s.takeSentLocked(text, messageID), p.echo != "" && text == continuation(p.sent):
		// Crush never folds a prompt with a run ID into another turn, so a match
		// during another client's turn is that client's message.
		if p.root != rootOther {
			return rootOwn
		}
	}
	return rootOther
}

// takeSteerLocked returns the oldest unread steer with text text, as user message
// messageID is taken to be it, or nil. A steer's message carries nothing else to
// know it by. It is looked for before the prompt's own message, as a steer sent
// into a turn ahead of the prompt's run is read first. One that an earlier prompt
// left is read after it instead, unless the prompt waits behind another turn.
func (s *session) takeSteerLocked(text, messageID string) *steerMessage {
	i := slices.IndexFunc(s.unread, func(m *steerMessage) bool { return m.text == text })
	if i < 0 {
		return nil
	}
	steer := s.unread[i]
	if p := s.prompt; p != nil && steer.prompt != p && !p.local && !p.queued && p.echo == "" && p.text == text {
		return nil
	}
	s.unread = slices.Delete(s.unread, i, i+1)
	if s.steered == nil {
		s.steered = map[string]bool{}
	}
	s.steered[messageID] = true
	if p := s.prompt; p != nil {
		started := rootSteered
		if steer.prompt != p {
			started = rootReport // left from an earlier prompt, like its subagents' reports
		}
		p.root = p.root.or(started)
	}
	return steer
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

// or is the turn that runs once a message that would start turn started has
// joined r, or has started a turn because none ran.
func (r rootTurn) or(started rootTurn) rootTurn {
	if r == rootNone {
		return started
	}
	return r
}

// continuation is the user message with which Crush carries on a run that an
// automatic compaction cut short (modelPrompt in Crush's internal/agent/agent.go).
func continuation(prompt string) string {
	return "The previous session was interrupted because it got too long, the initial user request was: `" + prompt + "`"
}

// noteCompaction records that Crush started or ended a compaction. A steer sent
// during one would run before the turn it was meant for carries on.
func (s *session) noteCompaction(running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt != nil {
		s.prompt.compacting = running
	}
}

// noteTurnEnd records that the turn the session ran ended.
func (s *session) noteTurnEnd(end turnEnd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	p := s.prompt
	if p == nil {
		return
	}
	if p.root == rootSteered && !p.ownEnded {
		p.steers.end = &end
	}
	p.root = rootNone
}

// missedTurnEnd records that the turn that ran when p began ended while the event
// stream was down, as Crush has stored turn, the next one, since. A turn whose
// first message was read before is the one that ran, and still may.
func (s *session) missedTurnEnd(p *prompt, turn []*crushevent.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.root == rootOther && len(turn) > 0 && turn[0].ID != s.lastUser {
		p.root = rootNone
	}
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
