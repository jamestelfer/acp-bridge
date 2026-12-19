package bridge

import (
	"context"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// A prompt is held until the work it started has finished (ADR 15).
// Policy lives in internal/turn and timers/I/O run in drivePrompt
// (turn_runner.go).

// beginHold starts holding the prompt about to be sent in s, before Crush
// sees it, so the work its run starts is counted.
func (a *Agent) beginHold(s *session, root, text, runID string) (*prompt, error) {
	p := a.newPrompt(s, root, text, a.work.Begin(root), runID)
	if err := s.beginPrompt(p, a.turnConfig(), a.work.Busy(root)); err != nil {
		a.work.End(p.work)
		return nil, err
	}
	return p, nil
}

// endHold stops holding p once its Prompt call has returned. The work it
// started carries on; what it does from here reaches the editor out of turn.
// It does nothing to the session if a later prompt has taken it over.
func (a *Agent) endHold(s *session, p *prompt) {
	a.work.End(p.work)
	s.finishPrompt(p)
	s.closeDone(p)
}

// pokeHolds wakes the held prompts of the roots whose work an event changed.
// The caller holds the directory's trMu.
func (a *Agent) pokeHolds(ctx context.Context, roots []string) {
	for _, root := range roots {
		s := a.rootSession(root)
		if s == nil {
			continue
		}
		p := s.currentPrompt()
		if p == nil {
			continue
		}
		idle, waitingOn, rootBusy, activeLookups, busyChildren := a.workSnapshot(s, root, p)
		a.stepTurn(ctx, s, root, turn.EventWorkChanged{
			Idle:          idle,
			WaitingOn:     waitingOn,
			RootBusy:      rootBusy,
			ActiveLookups: activeLookups,
			BusyChildren:  busyChildren,
			Relevant:      true,
		}, stepOpts{holdingTrMu: true})
	}
}

// handOff answers the prompt held in s, if there is one, so that a new prompt
// can run: the held prompt answers with its stop reason so far, and the work
// it started carries on without it (claude-agent-acp's hand-off). It waits,
// boundedly, for that prompt to return.
func (a *Agent) handOff(ctx context.Context, s *session) {
	p := s.currentPrompt()
	if p == nil {
		return
	}
	out := a.stepTurn(ctx, s, p.sid, turn.EventHandOff{Gen: p.gen}, stepOpts{expectedPrompt: p})
	if out.Reason == "hand_off" {
		a.log.InfoContext(ctx, "held prompt handed off to a new prompt")
	}
	select {
	case <-p.done:
	case <-time.After(a.timing.HandOffWait):
		a.log.WarnContext(ctx, "held prompt did not answer before the new prompt")
	}
}
