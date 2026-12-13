package bridge

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// A run's run_complete is sent once and never stored, so one sent while the
// event stream was down is lost. The catch-up ends the prompt when the finish the
// run stored is its last message. Other runs would leave their prompt waiting: a
// run dropped from Crush's queue or failed before it answered stores no finish,
// and one that ended on a tool call stores the tool's result after it. So after
// a gap the bridge asks Crush, until the prompt ends, whether the session is busy.
//
// Crush reports a session busy from when it accepts a prompt until the run ends,
// and it queues a prompt only behind a run that is busy. But it also reports the
// session idle while it runs the hooks between two turns, with the next prompt
// still queued. So only a session idle for LostRunQuiet has lost the run.
// prompts/list, which shows the queue, is not a call the bridge depends on.
// A run that failed does not start the next queued prompt, which stays in the
// queue of an idle session. That prompt is taken for lost too, and cancelled.

// errRunLost ends a prompt whose run ended while the event stream was down and
// left no finish, or whose session stayed idle past the limit while a hook ran.
// Crush does not say how such a run ended.
var errRunLost = internalError("crush is no longer running this prompt, and how it ended was lost while the connection to crush was down: " +
	"it may have been cancelled from another client, it may have failed, or a hook may have run for more than 2 minutes. " +
	"Check the session for any work it did, then send the prompt again.")

type lostRunState struct {
	started        bool
	idle           int
	idleSince      time.Time
	outcome        string
	busyFailed     bool
	messagesFailed bool
	cancelFailed   bool
}

type idleCheck struct {
	idle    bool
	deleted bool
	reason  string
}

type confirmOutcome uint8

const (
	confirmRetry confirmOutcome = iota
	confirmSettled
	confirmLost
)

type confirmResult struct {
	outcome confirmOutcome
	reason  string
}

func (a *Agent) recordLostRunOutcome(ctx context.Context, state *lostRunState, outcome string) {
	if !state.started || state.outcome != "" {
		return
	}
	state.outcome = outcome
	if a.tap != nil {
		a.tap.addEndAttrs(ctx, slog.String("lost_run_outcome", outcome))
	}
}

func (a *Agent) resetLostRunIdle(ctx context.Context, state *lostRunState, reason string) {
	a.log.InfoContext(ctx, "session active again; lost run check reset",
		"idle_for", time.Since(state.idleSince), "reason", reason)
	state.idle = 0
}

// awaitRun waits for the prompt's own run to end, then for the work it started
// (awaitWork), and returns how the prompt ends.
func (a *Agent) awaitRun(ctx context.Context, s *session, p *prompt, sid string) turnEnd {
	ticker := time.NewTicker(a.timing.LostRunCheck)
	ticker.Stop() // until the stream drops and resumes
	defer ticker.Stop()
	var state lostRunState
	for {
		select {
		case end := <-p.ended:
			outcome := "ended"
			switch {
			case errors.Is(end.err, errDeleted):
				outcome = "deleted"
			case end.err != nil && !p.ownRunEnded():
				outcome = "disconnected"
			}
			a.recordLostRunOutcome(ctx, &state, outcome)
			if end.err != nil {
				return a.awaitSteers(ctx, s, p, sid, end)
			}
			return a.awaitWork(ctx, s, p, sid)
		case <-p.handOff:
			a.recordLostRunOutcome(ctx, &state, "handed_off")
			return p.soFar()
		case <-ctx.Done():
			a.recordLostRunOutcome(ctx, &state, "cancelled")
			return a.interrupted(ctx, s, p, sid)
		case <-p.resumed:
			a.handleStreamResumed(ctx, p, ticker, &state)
		case <-ticker.C:
			if end, lost := a.checkLostRunTick(ctx, s, p, sid, &state); lost {
				return end
			}
		}
	}
}

func (a *Agent) handleStreamResumed(ctx context.Context, p *prompt, ticker *time.Ticker, state *lostRunState) {
	if p.local || p.ownRunEnded() {
		return
	}
	ticker.Reset(a.timing.LostRunCheck)
	if !state.started {
		state.started = true
		a.log.InfoContext(ctx, "lost run check started", "limit", a.timing.LostRunQuiet)
		return
	}
	if state.idle > 0 {
		a.resetLostRunIdle(ctx, state, "another gap")
	}
}

func (a *Agent) checkLostRunTick(ctx context.Context, s *session, p *prompt, sid string, state *lostRunState) (turnEnd, bool) {
	check := a.checkIdle(ctx, s, p, sid, state)
	if check.deleted {
		return turnEnd{}, false
	}
	if !check.idle {
		if state.idle > 0 {
			a.resetLostRunIdle(ctx, state, check.reason)
		}
		return turnEnd{}, false
	}
	if state.idle == 0 {
		state.idleSince = time.Now()
		a.log.InfoContext(ctx, "crush reports session idle; prompt will fail at limit", "limit", a.timing.LostRunQuiet)
	}
	state.idle++
	if time.Duration(state.idle)*a.timing.LostRunCheck < a.timing.LostRunQuiet {
		return turnEnd{}, false
	}
	res := a.confirmLost(ctx, s, p, sid, state)
	switch res.outcome {
	case confirmLost:
		return turnEnd{err: errRunLost}, true
	case confirmSettled:
		state.idle = 0
	case confirmRetry:
		// a run that showed may end at once, with the prompt next in line
		if res.reason != "" {
			a.resetLostRunIdle(ctx, state, res.reason)
		} else {
			state.idle = 0
		}
	}
	return turnEnd{}, false
}

// checkIdle reports whether Crush has nothing running or accepted in the
// session, and no event of the session came since the last check. A state Crush
// did not give is not idle.
func (a *Agent) checkIdle(ctx context.Context, s *session, p *prompt, sid string, state *lostRunState) idleCheck {
	backend := a.backend(s.cwd)
	if backend == nil {
		return idleCheck{reason: "failed check"}
	}
	rctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	busy, err := backend.SessionBusy(rctx, sid)
	if errors.Is(err, crush.ErrNoSession) {
		a.sessionDeleted(a.dir(s.cwd), sid) // which ends the prompt
		return idleCheck{deleted: true}
	}
	if err != nil {
		if !state.busyFailed && ctx.Err() == nil {
			state.busyFailed = true
			a.log.WarnContext(ctx, "lost run not checked: crush did not say whether the session is busy", "error", err)
		}
		return idleCheck{reason: "failed check"}
	}
	state.busyFailed = false
	changed := false
	select {
	case <-p.changed:
		changed = true
	default:
	}
	if busy {
		return idleCheck{reason: "crush busy"}
	}
	if changed {
		return idleCheck{reason: "session event"}
	}
	return idleCheck{idle: true}
}

// confirmLost makes sure, before the prompt fails, that its run has ended and
// that Crush did not store how. It reads the stored messages again, and settles
// the prompt when they end the run. It then cancels the session, so that a prompt
// Crush still has queued does not run once the editor was told it failed; in an
// idle session with nothing queued the cancel does nothing. Crush keeps a queue
// for each main agent and cancels only the current one's, so a prompt queued
// before a change of mode escapes it. confirmLost returns confirmRetry when it
// could not make sure, and the checks start again.
func (a *Agent) confirmLost(ctx context.Context, s *session, p *prompt, sid string, state *lostRunState) confirmResult {
	backend, w := a.backend(s.cwd), a.dir(s.cwd)
	st := s.status()
	if st.prompt != p {
		return confirmResult{outcome: confirmRetry}
	}
	if backend == nil || w == nil {
		return confirmResult{outcome: confirmRetry, reason: "failed check"}
	}
	rctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	turn, err := a.catchUpOwn(rctx, backend, w, s, sid, st)
	if err != nil {
		if !state.messagesFailed && ctx.Err() == nil {
			state.messagesFailed = true
			a.log.WarnContext(ctx, "lost run not confirmed: its stored messages could not be read", "error", err)
		}
		return confirmResult{outcome: confirmRetry, reason: "failed check"}
	}
	state.messagesFailed = false
	// A run may have started meanwhile, and the cancel would stop it.
	if !p.ownRunEnded() {
		if check := a.checkIdle(ctx, s, p, sid, state); !check.idle {
			return confirmResult{outcome: confirmRetry, reason: check.reason}
		}
	}
	if p.ownRunEnded() || s.settleStoredTurn(turn) {
		// The resubscribe may not have rebuilt what the prompt waits for. No
		// check follows this one, so an unreadable state must not leave the
		// session's lost run in flight; awaitWork asks Crush again.
		a.log.InfoContext(ctx, "prompt ended from stored result", "idle_for", time.Since(state.idleSince))
		a.recordLostRunOutcome(ctx, state, "stored")
		hctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
		defer cancel()
		a.work.SetBusy(sid, false)
		a.rebuildHold(hctx, backend, w, p)
		return confirmResult{outcome: confirmSettled}
	}
	a.closeSteers(ctx, s, p) // none starts a run after the cancel
	cctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	if err := backend.Cancel(cctx, sid); err != nil {
		if ctx.Err() == nil {
			if !state.cancelFailed {
				state.cancelFailed = true
				a.log.WarnContext(ctx, "lost run not cancelled; checking again", "error", err)
			}
			s.reopenSteers(ctx, p) // the run may show itself after all
		}
		return confirmResult{outcome: confirmRetry, reason: "failed check"}
	}
	state.cancelFailed = false
	s.steersDropped(p, p.gen)
	a.log.WarnContext(ctx, "lost run check gave up; session cancelled (run may be lost or a hook ran longer than the limit)",
		"idle_for", time.Since(state.idleSince), "limit", a.timing.LostRunQuiet,
		"prompt_stored", len(turn) > 0)
	a.recordLostRunOutcome(ctx, state, "gave_up")
	return confirmResult{outcome: confirmLost}
}
