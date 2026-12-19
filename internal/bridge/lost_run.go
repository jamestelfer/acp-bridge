package bridge

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// errRunLost ends a prompt whose run ended while the event stream was down and
// left no finish, or whose session stayed idle past the limit while a hook ran.
// Crush does not say how such a run ended.
var errRunLost = internalError("crush is no longer running this prompt, and how it ended was lost while the connection to crush was down: " +
	"it may have been cancelled from another client, it may have failed, or a hook may have run for more than 2 minutes. " +
	"Check the session for any work it did, then send the prompt again.")

// lostRunDiag tracks diagnostic logging and span attributes for lost-run
// recovery on a prompt. Guarded by session.mu.
type lostRunDiag struct {
	promptCtx      context.Context
	started        bool
	inConfirm      bool
	idle           int
	idleSince      time.Time
	outcome        string
	messagesFailed bool
	cancelFailed   bool
}

func (a *Agent) recordLostRunOutcomeLocked(ctx context.Context, p *prompt, outcome string) {
	if p == nil || !p.lost.started || p.lost.outcome != "" {
		return
	}
	p.lost.outcome = outcome
	if a.tap != nil {
		if p.lost.promptCtx != nil {
			ctx = p.lost.promptCtx
		}
		if ctx != nil {
			a.tap.addEndAttrs(ctx, slog.String("lost_run_outcome", outcome))
		}
	}
}

func (a *Agent) resetLostRunIdleLocked(ctx context.Context, p *prompt, reason string) {
	if p == nil || p.lost.idle == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.log.InfoContext(ctx, "session active again; lost run check reset",
		"idle_for", time.Since(p.lost.idleSince), "reason", reason)
	p.lost.idle = 0
}

// observeLostRunLocked updates lost-run diagnostic logs and span attributes
// for a single Machine.Step under s.mu.
func (a *Agent) observeLostRunLocked(ctx context.Context, p *prompt, prevPhase phase, ev turn.Event, out turn.Outcome, commit *turn.EffectCommitAnswer) {
	if p == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.observeLostRunEventLocked(ctx, p, prevPhase, ev, out)
	a.observeLostRunEndLocked(ctx, p, prevPhase, out, commit)
}

func (a *Agent) observeLostRunEventLocked(ctx context.Context, p *prompt, prevPhase phase, ev turn.Event, out turn.Outcome) {
	switch e := ev.(type) {
	case turn.EventStreamResumed:
		a.observeLostRunResumedLocked(ctx, p, out.Effects)
	case turn.EventLostRunCheckResult:
		a.observeLostRunCheckLocked(ctx, p, e, out.Reason)
	case turn.EventWorkChanged:
		if prevPhase == phaseRunning && e.Relevant && p.lost.started {
			a.resetLostRunIdleLocked(ctx, p, "session event")
		}
	case turn.EventUserMessage:
		if prevPhase == phaseRunning && (e.Prompted || e.Report) && p.lost.started {
			a.resetLostRunIdleLocked(ctx, p, "session event")
		}
	case turn.EventLostRunConfirmResult:
		if e.Settled {
			p.lost.idle = 0
		}
	default:
	}
}

func (a *Agent) observeLostRunResumedLocked(ctx context.Context, p *prompt, effects []turn.Effect) {
	scheduled := false
	for _, eff := range effects {
		if st, ok := eff.(turn.EffectScheduleTimer); ok && st.Kind == turn.TimerLostRunCheck {
			scheduled = true
			break
		}
	}
	if !scheduled {
		return
	}
	if !p.lost.started {
		p.lost.started = true
		a.log.InfoContext(ctx, "lost run check started", "limit", a.timing.LostRunQuiet)
		return
	}
	if p.lost.idle > 0 {
		a.resetLostRunIdleLocked(ctx, p, "another gap")
	}
}

func (a *Agent) observeLostRunCheckLocked(ctx context.Context, p *prompt, e turn.EventLostRunCheckResult, reason string) {
	if e.Deleted {
		a.recordLostRunOutcomeLocked(ctx, p, "deleted")
		p.lost.idle = 0
		return
	}
	if reason == "lost_run_busy_or_failed" {
		resetReason := "session event"
		switch {
		case e.Failed:
			resetReason = "failed check"
		case e.Busy:
			resetReason = "crush busy"
		}
		a.resetLostRunIdleLocked(ctx, p, resetReason)
		return
	}
	if reason == "" {
		if p.lost.idle == 0 {
			p.lost.idleSince = time.Now()
			a.log.InfoContext(ctx, "crush reports session idle; prompt will fail at limit", "limit", a.timing.LostRunQuiet)
		}
		p.lost.idle++
	}
}

func (a *Agent) observeLostRunEndLocked(ctx context.Context, p *prompt, prevPhase phase, out turn.Outcome, commit *turn.EffectCommitAnswer) {
	if out.Transition != nil && out.Transition.To == phaseHeld && prevPhase == phaseRunning {
		if p.lost.inConfirm {
			a.recordLostRunOutcomeLocked(ctx, p, "stored")
		} else {
			a.recordLostRunOutcomeLocked(ctx, p, "ended")
		}
	}
	if commit != nil {
		a.recordLostRunOutcomeLocked(ctx, p, lostRunCommitOutcome(p.lost.inConfirm, commit))
	}
}

func lostRunCommitOutcome(inConfirm bool, commit *turn.EffectCommitAnswer) string {
	switch {
	case errors.Is(commit.End.Err, errDeleted):
		return "deleted"
	case inConfirm && commit.Reason == "own_run_failed":
		return "stored"
	case commit.Reason == "hand_off":
		return "handed_off"
	case commit.Reason == "cancel_confirmed" || commit.Reason == "cancel_grace" || commit.Reason == "disconnect":
		return "cancelled"
	case commit.Reason == "stream_ended" || commit.Reason == "stream_ended_await_steers":
		return "disconnected"
	case commit.Reason == "lost_run_confirmed":
		return "gave_up"
	default:
		return "ended"
	}
}

// confirmLost performs the read-only observation phase of lost-run recovery:
// it reads stored messages again, settles the prompt when they end the run,
// and rechecks Crush's busy state. Cancellation is NOT issued here; internal/turn
// validates the live WorkRev and generation before emitting EffectCancelLostRun.
func (a *Agent) confirmLost(ctx context.Context, s *session, p *prompt, sid string) lostConfirmOutcome {
	backend, w := a.backend(s.cwd), a.dir(s.cwd)
	st := s.status()
	if st.prompt != p {
		return lostConfirmOutcome{}
	}
	if backend == nil || w == nil {
		a.resetLostRunIdle(ctx, s, p, "failed check")
		return lostConfirmOutcome{}
	}
	s.mu.Lock()
	p.lost.inConfirm = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		p.lost.inConfirm = false
		s.mu.Unlock()
	}()
	turnMsgs, ok := a.confirmLostCatchUp(ctx, backend, w, s, p, sid, st)
	if !ok {
		return lostConfirmOutcome{}
	}
	current, ended := p.ownRunState()
	if !current {
		return lostConfirmOutcome{}
	}
	if !ended {
		stillIdle, deleted := a.confirmLostStillIdle(ctx, backend, w, s, p, sid)
		if deleted {
			return lostConfirmOutcome{deleted: true}
		}
		if !stillIdle {
			return lostConfirmOutcome{}
		}
	}
	current, ended = p.ownRunState()
	if !current {
		return lostConfirmOutcome{}
	}
	if ended || a.settleStoredTurn(ctx, s, sid, turnMsgs) {
		return lostConfirmOutcome{settled: true}
	}
	return lostConfirmOutcome{confirmed: true, stored: len(turnMsgs) > 0}
}

func (a *Agent) confirmLostCatchUp(ctx context.Context, backend Backend, w *workspace, s *session, p *prompt, sid string, st turnStatus) ([]*crushevent.Message, bool) {
	rctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	turnMsgs, err := a.catchUpOwn(rctx, backend, w, s, sid, st)
	if err != nil {
		s.mu.Lock()
		firstFail := !p.lost.messagesFailed && ctx.Err() == nil
		if firstFail {
			p.lost.messagesFailed = true
		}
		a.resetLostRunIdleLocked(ctx, p, "failed check")
		s.mu.Unlock()
		if firstFail {
			a.log.WarnContext(ctx, "lost run not confirmed: its stored messages could not be read", "error", err)
		}
		return nil, false
	}
	s.mu.Lock()
	p.lost.messagesFailed = false
	s.mu.Unlock()
	return turnMsgs, true
}

func (a *Agent) confirmLostStillIdle(ctx context.Context, backend Backend, w *workspace, s *session, p *prompt, sid string) (idle bool, deleted bool) {
	bctx, bcancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	busy, berr := backend.SessionBusy(bctx, sid)
	bcancel()
	switch {
	case errors.Is(berr, crush.ErrNoSession):
		a.sessionDeleted(w, sid)
		return false, true
	case berr != nil:
		a.resetLostRunIdle(ctx, s, p, "failed check")
		return false, false
	case busy:
		a.resetLostRunIdle(ctx, s, p, "crush busy")
		return false, false
	default:
		return true, false
	}
}

func (a *Agent) finishLostRunFromStored(ctx context.Context, s *session, p *prompt, sid string) {
	backend, w := a.backend(s.cwd), a.dir(s.cwd)
	if backend == nil || w == nil || s.currentPrompt() != p {
		return
	}
	s.mu.Lock()
	idleFor := time.Since(p.lost.idleSince)
	a.recordLostRunOutcomeLocked(ctx, p, "stored")
	s.mu.Unlock()
	a.log.InfoContext(ctx, "prompt ended from stored result", "idle_for", idleFor)
	hctx, hcancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer hcancel()
	a.work.SetBusy(sid, false)
	a.streams.rebuildHold(hctx, backend, w, p)
}

func (a *Agent) cancelConfirmedLostRun(ctx context.Context, s *session, p *prompt, sid string, fence turn.Fence, stored bool) bool {
	backend := a.backend(s.cwd)
	if backend == nil {
		return false
	}
	s.mu.Lock()
	allowed := s.prompt == p && s.turn != nil && s.turn.AllowLostRunCancel(fence)
	s.mu.Unlock()
	if !allowed {
		return false
	}
	cctx, ccancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer ccancel()
	if err := backend.Cancel(cctx, sid); err != nil {
		s.mu.Lock()
		firstFail := !p.lost.cancelFailed && ctx.Err() == nil
		if firstFail {
			p.lost.cancelFailed = true
		}
		a.resetLostRunIdleLocked(ctx, p, "failed check")
		s.mu.Unlock()
		if firstFail {
			a.log.WarnContext(ctx, "lost run not cancelled; checking again", "error", err)
		}
		return false
	}
	s.mu.Lock()
	p.lost.cancelFailed = false
	idleFor := time.Since(p.lost.idleSince)
	a.recordLostRunOutcomeLocked(ctx, p, "gave_up")
	s.mu.Unlock()
	a.log.WarnContext(ctx, "lost run check gave up; session cancelled (run may be lost or a hook ran longer than the limit)",
		"idle_for", idleFor, "limit", a.timing.LostRunQuiet, "prompt_stored", stored)
	return true
}

func (a *Agent) resetLostRunIdle(ctx context.Context, s *session, p *prompt, reason string) {
	s.mu.Lock()
	a.resetLostRunIdleLocked(ctx, p, reason)
	s.mu.Unlock()
}
