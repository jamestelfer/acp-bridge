package bridge

import (
	"context"
	"time"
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
// left no finish. Crush does not say how such a run ended.
var errRunLost = internalError("crush is no longer running this prompt, and how it ended was lost while the connection to crush was down: " +
	"it may have been cancelled from another client, or it may have failed. " +
	"Check the session for any work it did, then send the prompt again.")

// awaitRun waits for the prompt's own run to end, then for the work it started
// (awaitWork), and returns how the prompt ends.
func (a *Agent) awaitRun(ctx context.Context, s *session, p *prompt, sid string) turnEnd {
	ticker := time.NewTicker(a.timing.LostRunCheck)
	ticker.Stop() // until the stream drops and resumes
	defer ticker.Stop()
	idle := 0 // checks in a row that found the session idle
	for {
		select {
		case end := <-p.ended:
			if end.err != nil {
				return a.awaitSteers(ctx, s, p, sid, end)
			}
			return a.awaitWork(ctx, s, p, sid)
		case <-p.handOff:
			return p.soFar()
		case <-ctx.Done():
			return a.interrupted(ctx, s, p, sid)
		case <-p.resumed:
			if !p.local {
				ticker.Reset(a.timing.LostRunCheck)
			}
			idle = 0
		case <-ticker.C:
			if !a.looksIdle(ctx, s, p, sid) {
				idle = 0
				continue
			}
			idle++
			if time.Duration(idle)*a.timing.LostRunCheck < a.timing.LostRunQuiet {
				continue
			}
			if a.confirmLost(ctx, s, p, sid) {
				return turnEnd{err: errRunLost}
			}
			idle = 0 // a run that showed may end at once, with the prompt next in line
		}
	}
}

// looksIdle reports whether Crush has nothing running or accepted in the
// session, and no event of the session came since the last check. A state Crush
// did not give is not idle.
func (a *Agent) looksIdle(ctx context.Context, s *session, p *prompt, sid string) bool {
	backend := a.backend(s.cwd)
	if backend == nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	busy, err := backend.SessionBusy(rctx, sid)
	if err != nil {
		if ctx.Err() == nil {
			a.log.WarnContext(ctx, "lost run not checked: crush did not say whether the session is busy", "error", err)
		}
		return false
	}
	select {
	case <-p.changed:
		return false
	default:
		return !busy
	}
}

// confirmLost makes sure, before the prompt fails, that its run has ended and
// that Crush did not store how. It reads the stored messages again, and reports
// false when they end the run. It then cancels the session, so that a prompt
// Crush still has queued does not run once the editor was told it failed; in an
// idle session with nothing queued the cancel does nothing. Crush keeps a queue
// for each main agent and cancels only the current one's, so a prompt queued
// before a change of mode escapes it. confirmLost reports false when it could
// not make sure, and the checks start again.
func (a *Agent) confirmLost(ctx context.Context, s *session, p *prompt, sid string) bool {
	backend, w := a.backend(s.cwd), a.dir(s.cwd)
	st := s.status()
	if backend == nil || w == nil || st.prompt != p {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	turn, err := a.catchUpOwn(rctx, backend, w, s, sid, st)
	if err != nil {
		if ctx.Err() == nil {
			a.log.WarnContext(ctx, "lost run not confirmed: its stored messages could not be read", "error", err)
		}
		return false
	}
	// A run may have started meanwhile, and the cancel would stop it.
	if !p.ownRunEnded() && !a.looksIdle(ctx, s, p, sid) {
		return false
	}
	if p.ownRunEnded() || s.settleStoredTurn(turn) {
		// The resubscribe may not have rebuilt what the prompt waits for. No
		// check follows this one, so an unreadable state must not leave the
		// session's lost run in flight; awaitWork asks Crush again.
		hctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
		defer cancel()
		a.work.SetBusy(sid, false)
		a.rebuildHold(hctx, backend, w, p)
		return false
	}
	a.closeSteers(ctx, s, p) // none starts a run after the cancel
	cctx, cancel := context.WithTimeout(ctx, a.timing.RestCheckWait)
	defer cancel()
	if err := backend.Cancel(cctx, sid); err != nil {
		if ctx.Err() == nil {
			a.log.WarnContext(ctx, "lost run not cancelled; checking again", "error", err)
			s.reopenSteers(ctx, p) // the run may show itself after all
		}
		return false
	}
	s.steersDropped(p, p.gen)
	a.log.WarnContext(ctx, "run ended while the event stream was down and left no finish", "prompt_stored", len(turn) > 0)
	return true
}
