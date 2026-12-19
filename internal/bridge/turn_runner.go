package bridge

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// turnCoordinator is the narrow boundary through which drivePrompt feeds
// events into the turn state machine and drains effects queued by external
// goroutines.
type turnCoordinator interface {
	Step(ev turn.Event) turn.Outcome
	DrainEffects() []turn.Effect
	Notify() <-chan struct{}
	WorkSnapshot() (idle bool, waitingOn string, rootBusy bool, activeLookups int, busyChildren []string)
}

// lostConfirmOutcome is the read-only observation result of ConfirmLost.
type lostConfirmOutcome struct {
	confirmed bool
	settled   bool
	stored    bool
	deleted   bool
}

// turnBackend is the narrow Crush I/O boundary used by drivePrompt's async
// effect workers and disconnect cancellation.
type turnBackend interface {
	SessionBusy(ctx context.Context, sessionID string) (bool, error)
	Cancel(ctx context.Context, sessionID string) error
	BusySessions() []string
	ConfirmLost(ctx context.Context) lostConfirmOutcome
	CancelLostRun(ctx context.Context, fence turn.Fence, stored bool) bool
	RebuildLostRunHold(ctx context.Context)
	CancelTimeout(fallback time.Duration) time.Duration
	FinishCancel(err error)
	OnRootCancelled()
	OnSessionDeleted()
}

// turnFlusher flushes queued editor updates outside coordinator locks before a
// prompt returns its answer.
type turnFlusher interface {
	Flush(ctx context.Context)
}

// drivePrompt executes turn.Effect values produced by coord, runs timers and
// async backend calls, and feeds resulting turn.Event values back into
// coord.Step until EffectFlushAndAnswer returns the prompt's final End.
func drivePrompt(
	ctx context.Context,
	log *slog.Logger,
	sid string,
	gen uint64,
	connDone <-chan struct{},
	timing timing,
	coord turnCoordinator,
	be turnBackend,
	flusher turnFlusher,
) turn.End {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	workerCtx, cancelWorkers := context.WithCancel(context.WithoutCancel(ctx))
	r := &turnRunner{
		ctx:           ctx,
		workerCtx:     workerCtx,
		cancelWorkers: cancelWorkers,
		log:           log,
		sid:           sid,
		gen:           gen,
		connDone:      connDone,
		timing:        timing,
		coord:         coord,
		be:            be,
		flusher:       flusher,
		results:       make(chan turn.Event),
	}
	return r.run()
}

type turnRunner struct {
	ctx           context.Context
	workerCtx     context.Context
	cancelWorkers context.CancelFunc
	log           *slog.Logger
	sid           string
	gen           uint64
	connDone      <-chan struct{}
	timing        timing
	coord         turnCoordinator
	be            turnBackend
	flusher       turnFlusher
	results       chan turn.Event

	finishGrace       turnTimer
	holdQuiet         turnTimer
	holdLimit         turnTimer
	cancelGrace       turnTimer
	steerWait         turnTimer
	lostRunCheck      turnTimer
	lostRunBusyFailed atomic.Bool
	cancelStarted     bool
}

type turnTimer struct {
	timer  *time.Timer
	fence  turn.Fence
	active bool
}

func (t *turnTimer) ch() <-chan time.Time {
	if !t.active || t.timer == nil {
		return nil
	}
	return t.timer.C
}

func (t *turnTimer) start(d time.Duration, fence turn.Fence) {
	t.fence = fence
	t.active = true
	if t.timer == nil {
		t.timer = time.NewTimer(d)
		return
	}
	t.timer.Reset(d)
}

func (t *turnTimer) stop() {
	t.active = false
	if t.timer != nil {
		t.timer.Stop()
	}
}

func (t *turnTimer) stopFence(fence turn.Fence) {
	if fence != (turn.Fence{}) && t.fence != fence {
		return
	}
	t.stop()
}

func (t *turnTimer) fired() turn.Fence {
	t.active = false
	return t.fence
}

func (r *turnRunner) run() turn.End {
	defer func() {
		r.stopAllTimers()
		r.cancelWorkers()
		if !r.cancelStarted && r.be != nil {
			r.be.FinishCancel(nil)
		}
	}()

	if end, done := r.drain(); done {
		return end
	}
	ctxDone := r.ctx.Done()
	connDone := r.connDone
	for {
		ev, isNotify := r.nextEvent(ctxDone, connDone)
		if isNotify {
			if end, done := r.drain(); done {
				return end
			}
			continue
		}
		switch ev.(type) {
		case turn.EventContextCancelled:
			ctxDone = nil
		case turn.EventDisconnect:
			connDone = nil
		default:
		}
		if end, done := r.step(ev); done {
			return end
		}
	}
}

func (r *turnRunner) nextEvent(ctxDone, connDone <-chan struct{}) (turn.Event, bool) {
	select {
	case <-ctxDone:
		return turn.EventContextCancelled{Gen: r.gen}, false
	case <-connDone:
		_, _, rootBusy, _, busyChildren := r.coord.WorkSnapshot()
		return turn.EventDisconnect{Gen: r.gen, RootBusy: rootBusy, BusyChildren: busyChildren}, false
	case <-r.coord.Notify():
		return nil, true
	case <-r.finishGrace.ch():
		return turn.EventTimerFired{Kind: turn.TimerFinishGrace, Fence: r.finishGrace.fired()}, false
	case <-r.holdQuiet.ch():
		return turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: r.holdQuiet.fired()}, false
	case <-r.holdLimit.ch():
		return turn.EventTimerFired{Kind: turn.TimerHoldLimit, Fence: r.holdLimit.fired()}, false
	case <-r.cancelGrace.ch():
		return turn.EventTimerFired{Kind: turn.TimerCancelGrace, Fence: r.cancelGrace.fired()}, false
	case <-r.steerWait.ch():
		return turn.EventTimerFired{Kind: turn.TimerSteerWait, Fence: r.steerWait.fired()}, false
	case <-r.lostRunCheck.ch():
		return turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: r.lostRunCheck.fired()}, false
	case ev := <-r.results:
		return r.enrichResult(ev), false
	}
}

func (r *turnRunner) enrichResult(ev turn.Event) turn.Event {
	res, ok := ev.(turn.EventBusyCheckResult)
	if !ok {
		return ev
	}
	idle, waitingOn, rootBusy, activeLookups, _ := r.coord.WorkSnapshot()
	res.Idle = idle
	res.WaitingOn = waitingOn
	res.RootBusy = rootBusy
	res.ActiveLookups = activeLookups
	return res
}

func (r *turnRunner) drain() (turn.End, bool) {
	return r.execAll(r.coord.DrainEffects())
}

func (r *turnRunner) step(ev turn.Event) (turn.End, bool) {
	out := r.coord.Step(ev)
	if out.Reason == "stale_prompt_gen" {
		if end, done := r.drain(); done {
			return end, true
		}
		r.stopAllTimers()
		if r.flusher != nil {
			r.flusher.Flush(context.WithoutCancel(r.ctx))
		}
		return turn.End{Reason: turn.StopCancelled}, true
	}
	if end, done := r.drain(); done {
		return end, true
	}
	return r.execAll(out.Effects)
}

func (r *turnRunner) execAll(effects []turn.Effect) (turn.End, bool) {
	for _, eff := range effects {
		if end, done := r.exec(eff); done {
			return end, true
		}
	}
	return turn.End{}, false
}

func (r *turnRunner) exec(eff turn.Effect) (turn.End, bool) {
	switch e := eff.(type) {
	case turn.EffectScheduleTimer:
		r.scheduleTimer(e.Kind, e.Fence)
	case turn.EffectCancelTimer:
		r.cancelTimer(e.Kind, e.Fence)
	case turn.EffectRunBusyCheck:
		r.startBusyCheck(e.Fence)
	case turn.EffectCheckLostRun:
		r.startLostRunCheck(e.Fence)
	case turn.EffectConfirmLostRun:
		r.startConfirmLostRun(e.Fence)
	case turn.EffectCancelLostRun:
		r.startCancelLostRun(e.Fence, e.Stored)
	case turn.EffectRebuildLostRunHold:
		r.startRebuildLostRunHold()
	case turn.EffectCancelCrush:
		r.cancelCrush(e)
	case turn.EffectCancelChildren:
		r.cancelChildren(e.ChildTargets)
	case turn.EffectFlushAndAnswer:
		r.stopAllTimers()
		if r.flusher != nil {
			r.flusher.Flush(context.WithoutCancel(r.ctx))
		}
		return e.End, true
	case turn.EffectWaitSteersSent,
		turn.EffectCommitAnswer,
		turn.EffectSteerDecision,
		turn.EffectUserMessageMatched,
		turn.EffectBeginRejected,
		turn.EffectForgetSteers:
		// Handled synchronously by the coordinator or driven by external
		// events and scheduled timers.
	}
	return turn.End{}, false
}

func (r *turnRunner) timerSlot(kind turn.TimerKind) *turnTimer {
	//exhaustive:enforce
	switch kind {
	case turn.TimerFinishGrace:
		return &r.finishGrace
	case turn.TimerHoldQuiet:
		return &r.holdQuiet
	case turn.TimerHoldLimit:
		return &r.holdLimit
	case turn.TimerCancelGrace:
		return &r.cancelGrace
	case turn.TimerSteerWait:
		return &r.steerWait
	case turn.TimerLostRunCheck:
		return &r.lostRunCheck
	}
	return nil
}

func (r *turnRunner) timerDuration(kind turn.TimerKind) time.Duration {
	//exhaustive:enforce
	switch kind {
	case turn.TimerFinishGrace:
		return r.timing.FinishGrace
	case turn.TimerHoldQuiet:
		return r.timing.HoldQuiet
	case turn.TimerHoldLimit:
		return r.timing.HoldLimit
	case turn.TimerCancelGrace:
		return r.timing.CancelGrace
	case turn.TimerSteerWait:
		return r.timing.SteerWait
	case turn.TimerLostRunCheck:
		return r.timing.LostRunCheck
	}
	return 0
}

func (r *turnRunner) scheduleTimer(kind turn.TimerKind, fence turn.Fence) {
	if slot := r.timerSlot(kind); slot != nil {
		slot.start(r.timerDuration(kind), fence)
	}
}

func (r *turnRunner) cancelTimer(kind turn.TimerKind, fence turn.Fence) {
	if slot := r.timerSlot(kind); slot != nil {
		slot.stopFence(fence)
	}
}

func (r *turnRunner) stopAllTimers() {
	r.finishGrace.stop()
	r.holdQuiet.stop()
	r.holdLimit.stop()
	r.cancelGrace.stop()
	r.steerWait.stop()
	r.lostRunCheck.stop()
}

func (r *turnRunner) sendResult(ev turn.Event) {
	select {
	case r.results <- ev:
	case <-r.workerCtx.Done():
	}
}

func (r *turnRunner) startBusyCheck(fence turn.Fence) {
	if r.be == nil {
		go r.sendResult(turn.EventBusyCheckResult{Fence: fence, Failed: true})
		return
	}
	sessions := slices.Clone(r.be.BusySessions())
	go func() {
		rctx, cancel := context.WithTimeout(r.workerCtx, r.timing.RestCheckWait)
		defer cancel()
		var busyID string
		var failed bool
		for _, id := range sessions {
			if r.workerCtx.Err() != nil {
				return
			}
			busy, err := r.be.SessionBusy(rctx, id)
			if err != nil {
				if r.workerCtx.Err() != nil {
					return
				}
				r.log.WarnContext(rctx, "held session's state not read from crush", "busy_session_id", id, "error", err)
				failed = true
				continue
			}
			if busy {
				busyID = id
				failed = false
				break
			}
		}
		r.sendResult(turn.EventBusyCheckResult{
			Fence:  fence,
			BusyID: busyID,
			Failed: failed,
		})
	}()
}

func (r *turnRunner) startLostRunCheck(fence turn.Fence) {
	if r.be == nil {
		go r.sendResult(turn.EventLostRunCheckResult{Fence: fence, Failed: true})
		return
	}
	go func() {
		rctx, cancel := context.WithTimeout(r.workerCtx, r.timing.RestCheckWait)
		defer cancel()
		busy, err := r.be.SessionBusy(rctx, r.sid)
		if errors.Is(err, crush.ErrNoSession) {
			r.be.OnSessionDeleted()
			r.sendResult(turn.EventLostRunCheckResult{Fence: fence, Deleted: true})
			return
		}
		if err != nil {
			if !r.lostRunBusyFailed.Swap(true) && r.workerCtx.Err() == nil && r.ctx.Err() == nil {
				r.log.WarnContext(rctx, "lost run not checked: crush did not say whether the session is busy", "error", err)
			}
			r.sendResult(turn.EventLostRunCheckResult{Fence: fence, Failed: true})
			return
		}
		r.lostRunBusyFailed.Store(false)
		r.sendResult(turn.EventLostRunCheckResult{Fence: fence, Busy: busy})
	}()
}

func (r *turnRunner) startConfirmLostRun(fence turn.Fence) {
	if r.be == nil {
		go r.sendResult(turn.EventLostRunConfirmResult{Fence: fence})
		return
	}
	go func() {
		res := r.be.ConfirmLost(r.workerCtx)
		r.sendResult(turn.EventLostRunConfirmResult{
			Fence:     fence,
			Confirmed: res.confirmed,
			Settled:   res.settled,
			Stored:    res.stored,
			Deleted:   res.deleted,
		})
	}()
}

func (r *turnRunner) startCancelLostRun(fence turn.Fence, stored bool) {
	if r.be == nil {
		go r.sendResult(turn.EventLostRunCancelResult{Fence: fence})
		return
	}
	go func() {
		cancelled := r.be.CancelLostRun(r.workerCtx, fence, stored)
		r.sendResult(turn.EventLostRunCancelResult{
			Fence:     fence,
			Cancelled: cancelled,
		})
	}()
}

func (r *turnRunner) startRebuildLostRunHold() {
	if r.be == nil {
		idle, waitingOn, rootBusy, activeLookups, busyChildren := r.coord.WorkSnapshot()
		go r.sendResult(turn.EventWorkChanged{
			Idle:          idle,
			WaitingOn:     waitingOn,
			RootBusy:      rootBusy,
			ActiveLookups: activeLookups,
			BusyChildren:  busyChildren,
			Relevant:      true,
		})
		return
	}
	go r.be.RebuildLostRunHold(r.workerCtx)
}

func (r *turnRunner) cancelCrush(eff turn.EffectCancelCrush) {
	if r.be == nil {
		return
	}
	if eff.Disconnect {
		targets := make([]string, 0, 1+len(eff.ChildTargets))
		if eff.CancelRoot {
			targets = append(targets, r.sid)
		}
		targets = append(targets, eff.ChildTargets...)
		if len(targets) == 0 {
			return
		}
		cctx, cancel := context.WithTimeout(r.workerCtx, r.timing.CleanupWait)
		defer cancel()
		for _, id := range targets {
			r.log.InfoContext(cctx, "cancelling a run after the editor disconnected", "session_id", id)
			if err := r.be.Cancel(cctx, id); err != nil {
				r.log.WarnContext(cctx, "run not cancelled after the editor disconnected", "session_id", id, "error", err)
			}
		}
		return
	}
	r.cancelStarted = true
	timeout := r.be.CancelTimeout(r.timing.RestCheckWait)
	go func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), timeout)
		defer cancel()
		var rootErr error
		defer func() { r.be.FinishCancel(rootErr) }()
		if eff.CancelRoot {
			rootErr = r.be.Cancel(cctx, r.sid)
			if rootErr == nil {
				r.be.OnRootCancelled()
			} else if r.workerCtx.Err() == nil {
				r.log.WarnContext(cctx, "crush session not cancelled", "session_id", r.sid, "error", rootErr)
			}
		}
		r.sendResult(turn.EventRootCancelDone{Fence: eff.Fence})
		for _, child := range eff.ChildTargets {
			r.log.InfoContext(cctx, "cancelling held subagent", "child_session_id", child)
			if err := r.be.Cancel(cctx, child); err != nil {
				r.log.WarnContext(cctx, "held subagent not cancelled", "child_session_id", child, "error", err)
			}
		}
	}()
}

func (r *turnRunner) cancelChildren(targets []string) {
	if r.be == nil || len(targets) == 0 {
		return
	}
	kids := slices.Clone(targets)
	go func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), r.timing.RestCheckWait)
		defer cancel()
		for _, child := range kids {
			r.log.InfoContext(cctx, "cancelling held subagent", "child_session_id", child)
			if err := r.be.Cancel(cctx, child); err != nil {
				r.log.WarnContext(cctx, "held subagent not cancelled", "child_session_id", child, "error", err)
			}
		}
	}()
}
