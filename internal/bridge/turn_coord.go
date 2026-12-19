package bridge

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// turnConfig builds the pure policy thresholds for a session's turn.Machine
// from the Agent's timing settings.
func (a *Agent) turnConfig() turn.Config {
	quietChecks := 1
	if a.timing.LostRunCheck > 0 && a.timing.LostRunQuiet > 0 {
		quietChecks = max(1, int((a.timing.LostRunQuiet+a.timing.LostRunCheck-1)/a.timing.LostRunCheck))
	}
	return turn.Config{
		HoldLimitEnabled:   a.timing.HoldLimit > 0,
		MaxUncheckedSteer:  maxUncheckedSteer,
		LostRunQuietChecks: quietChecks,
	}
}

func (s *session) machineLocked(cfg turn.Config) *turn.Machine {
	if s.turn == nil {
		s.turn = turn.NewMachine(cfg)
	}
	return s.turn
}

func toTurnStopReason(r acp.StopReason) turn.StopReason {
	switch r {
	case acp.StopReasonEndTurn:
		return turn.StopEndTurn
	case acp.StopReasonMaxTokens:
		return turn.StopMaxTokens
	case acp.StopReasonMaxTurnRequests:
		return turn.StopMaxTurnRequests
	case acp.StopReasonRefusal:
		return turn.StopRefusal
	case acp.StopReasonCancelled:
		return turn.StopCancelled
	default:
		return turn.StopReason(r)
	}
}

func fromTurnStopReason(r turn.StopReason) acp.StopReason {
	//exhaustive:enforce
	switch r {
	case turn.StopEndTurn:
		return acp.StopReasonEndTurn
	case turn.StopMaxTokens:
		return acp.StopReasonMaxTokens
	case turn.StopMaxTurnRequests:
		return acp.StopReasonMaxTurnRequests
	case turn.StopRefusal:
		return acp.StopReasonRefusal
	case turn.StopCancelled:
		return acp.StopReasonCancelled
	}
	return acp.StopReason(r)
}

func toTurnEnd(e turnEnd) turn.End {
	return turn.End{
		Reason:   toTurnStopReason(e.reason),
		Err:      e.err,
		Provider: e.provider,
		Model:    e.model,
	}
}

func fromTurnEnd(e turn.End) turnEnd {
	out := turnEnd{
		reason:   fromTurnStopReason(e.Reason),
		err:      e.Err,
		provider: e.Provider,
		model:    e.Model,
	}
	switch {
	case out.err != nil:
		switch {
		case errors.Is(out.err, turn.ErrClosed):
			out.err = errClosing
		case errors.Is(out.err, turn.ErrDeleting):
			out.err = errDeleting
		case errors.Is(out.err, turn.ErrRunLost):
			out.err = errRunLost
		}
	case e.RunError != "":
		out.err = turnFailure("", "", e.RunError)
	}
	if out.reason == "" && out.err == nil {
		out.reason = acp.StopReasonEndTurn
	}
	return out
}

func toToolCallIDs(ids []string) []acp.ToolCallId {
	if len(ids) == 0 {
		return nil
	}
	out := make([]acp.ToolCallId, len(ids))
	for i, id := range ids {
		out[i] = acp.ToolCallId(id)
	}
	return out
}

func (a *Agent) workSnapshot(s *session, sid string, p *prompt) (idle bool, waitingOn string, rootBusy bool, activeLookups int, busyChildren []string) {
	if a.work == nil {
		idle = true
	} else {
		if p != nil && p.work != nil {
			idle, waitingOn = a.work.Idle(p.work)
			busyChildren = a.work.BusyChildren(p.work)
		} else {
			idle = true
		}
		if sid != "" {
			rootBusy = a.work.Busy(sid)
		}
	}
	activeLookups = a.activeLookups(s.cwd)
	if idle && activeLookups > 0 {
		waitingOn = "events of a session whose parents are being read"
	}
	return idle, waitingOn, rootBusy, activeLookups, busyChildren
}

type stepOpts struct {
	holdingTrMu    bool
	refreshWork    bool
	expectedPrompt *prompt
}

// stepTurn serializes one Event into s.turn under the repository lock order
// (w.trMu -> s.mu), executes synchronous commit effects (failChildCalls) while
// still holding w.trMu, and queues runner effects onto the active prompt only
// after final child updates have been reserved on the sender FIFO.
func (a *Agent) stepTurn(ctx context.Context, s *session, sid string, ev turn.Event, opts stepOpts) turn.Outcome {
	if !opts.holdingTrMu {
		if w := a.dir(s.cwd); w != nil {
			w.trMu.Lock()
			defer w.trMu.Unlock()
		}
	}

	ev = a.refreshTurnSnapshot(s, sid, ev, opts.refreshWork)
	cfg := a.turnConfig()

	s.mu.Lock()
	out, p, activePrompt, commit, runnerEffects, enteredHold, logRec := a.stepTurnLocked(ctx, s, cfg, ev, opts)
	s.mu.Unlock()

	a.logTurnStep(ctx, ev, out, commit, logRec)
	a.afterStepTurn(ctx, s, sid, p, ev, out.Reason, commit)
	if enteredHold && activePrompt != nil {
		runnerEffects = a.seedHoldWork(s, sid, cfg, activePrompt, runnerEffects)
	}
	if activePrompt != nil && len(runnerEffects) > 0 {
		s.mu.Lock()
		if s.prompt == activePrompt {
			activePrompt.enqueueLocked(runnerEffects...)
		}
		s.mu.Unlock()
	}

	return out
}

func (a *Agent) refreshTurnSnapshot(s *session, sid string, ev turn.Event, refreshWork bool) turn.Event {
	switch e := ev.(type) {
	case turn.EventBusyCheckResult:
		idle, waitingOn, rootBusy, activeLookups, _ := a.workSnapshot(s, sid, s.currentPrompt())
		e.Idle = idle
		e.WaitingOn = waitingOn
		e.RootBusy = rootBusy
		e.ActiveLookups = activeLookups
		return e
	case turn.EventWorkChanged:
		if !refreshWork {
			return ev
		}
		idle, waitingOn, rootBusy, activeLookups, busyChildren := a.workSnapshot(s, sid, s.currentPrompt())
		e.Idle = idle
		e.WaitingOn = waitingOn
		e.RootBusy = rootBusy
		e.ActiveLookups = activeLookups
		e.BusyChildren = busyChildren
		return e
	case turn.EventCancel:
		_, _, rootBusy, _, busyChildren := a.workSnapshot(s, sid, s.currentPrompt())
		e.RootBusy = rootBusy
		e.BusyChildren = busyChildren
		return e
	case turn.EventDisconnect:
		_, _, rootBusy, _, busyChildren := a.workSnapshot(s, sid, s.currentPrompt())
		e.RootBusy = rootBusy
		e.BusyChildren = busyChildren
		return e
	case turn.EventRootCancelDone:
		_, _, rootBusy, _, busyChildren := a.workSnapshot(s, sid, s.currentPrompt())
		e.RootBusy = rootBusy
		e.BusyChildren = busyChildren
		return e
	default:
		return ev
	}
}

type turnStepLog struct {
	from    turn.Phase
	to      turn.Phase
	gen     uint64
	workRev uint64
}

func (a *Agent) stepTurnLocked(ctx context.Context, s *session, cfg turn.Config, ev turn.Event, opts stepOpts) (turn.Outcome, *prompt, *prompt, *turn.EffectCommitAnswer, []turn.Effect, bool, turnStepLog) {
	m := s.machineLocked(cfg)
	prevPhase := m.Phase()
	if opts.expectedPrompt != nil && s.prompt != opts.expectedPrompt {
		snap := m.Snapshot()
		return turn.Outcome{Reason: "stale_prompt_gen"}, s.prompt, nil, nil, nil, false, turnStepLog{
			from: prevPhase, to: prevPhase, gen: snap.Gen, workRev: snap.WorkRev,
		}
	}
	p := s.prompt
	out := m.Step(ev)
	s.forgetSteerTimestampsLocked(out.Effects)
	commit, runnerEffects := partitionEffects(out.Effects)
	enteredHold := out.Transition != nil && out.Transition.To == turn.PhaseHeld
	activePrompt := s.prompt
	snap := m.Snapshot()
	a.observeLostRunLocked(ctx, p, prevPhase, ev, out, commit)
	return out, p, activePrompt, commit, runnerEffects, enteredHold, turnStepLog{
		from: prevPhase, to: snap.Phase, gen: snap.Gen, workRev: snap.WorkRev,
	}
}

func (a *Agent) logTurnStep(ctx context.Context, ev turn.Event, out turn.Outcome, commit *turn.EffectCommitAnswer, rec turnStepLog) {
	if a.log == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	level := slog.LevelDebug
	if out.Transition != nil || out.Reason != "" || commit != nil {
		level = slog.LevelInfo
	}
	if !a.log.Enabled(ctx, level) {
		return
	}
	attrs := make([]slog.Attr, 0, 11)
	attrs = append(attrs,
		slog.String("event", ev.Name()),
		slog.String("from", rec.from.String()),
		slog.String("to", rec.to.String()),
		slog.Uint64("gen", rec.gen),
		slog.Uint64("work_rev", rec.workRev),
	)
	if out.Transition != nil && out.Transition.Cause != "" {
		attrs = append(attrs, slog.String("cause", out.Transition.Cause))
	}
	if out.Reason != "" {
		attrs = append(attrs, slog.String("reason", out.Reason))
	}
	if len(out.Effects) > 0 {
		names := make([]string, len(out.Effects))
		for i, eff := range out.Effects {
			names[i] = eff.Name()
		}
		attrs = append(attrs, slog.Any("effects", names))
	}
	if level == slog.LevelDebug {
		if fence, ok := eventFence(ev); ok {
			attrs = append(attrs,
				slog.Uint64("fence_gen", fence.PromptGen),
				slog.Uint64("fence_rev", fence.WorkRev),
				slog.Uint64("fence_attempt", fence.Attempt),
			)
		}
	}
	a.log.LogAttrs(ctx, level, "turn step", attrs...)
}

func eventFence(ev turn.Event) (turn.Fence, bool) {
	switch e := ev.(type) {
	case turn.EventTimerFired:
		return e.Fence, true
	case turn.EventBusyCheckResult:
		return e.Fence, true
	case turn.EventLostRunCheckResult:
		return e.Fence, true
	case turn.EventLostRunConfirmResult:
		return e.Fence, true
	case turn.EventLostRunCancelResult:
		return e.Fence, true
	case turn.EventRootCancelDone:
		return e.Fence, true
	default:
		return turn.Fence{}, false
	}
}

// stepLocked is the single coordinator helper for session methods that already
// hold s.mu and feed non-committing events into s.turn. It always cleans up
// forgotten steer timestamps and enqueues any runner effects onto s.prompt so
// no effect emitted by internal/turn can be silently dropped.
func (s *session) stepLocked(cfg turn.Config, ev turn.Event) turn.Outcome {
	out := s.machineLocked(cfg).Step(ev)
	s.forgetSteerTimestampsLocked(out.Effects)
	_, runnerEffects := partitionEffects(out.Effects)
	if s.prompt != nil && len(runnerEffects) > 0 {
		s.prompt.enqueueLocked(runnerEffects...)
	}
	return out
}

func (s *session) forgetSteerTimestampsLocked(effects []turn.Effect) {
	for _, eff := range effects {
		if forgot, ok := eff.(turn.EffectForgetSteers); ok {
			for _, id := range forgot.SteerIDs {
				delete(s.steerSentAt, id)
			}
		}
	}
}

func partitionEffects(effects []turn.Effect) (*turn.EffectCommitAnswer, []turn.Effect) {
	var commit *turn.EffectCommitAnswer
	runnerEffects := make([]turn.Effect, 0, len(effects))
	for _, eff := range effects {
		switch e := eff.(type) {
		case turn.EffectCommitAnswer:
			c := e
			commit = &c
		case turn.EffectSteerDecision, turn.EffectUserMessageMatched, turn.EffectBeginRejected, turn.EffectForgetSteers:
		default:
			runnerEffects = append(runnerEffects, eff)
		}
	}
	return commit, runnerEffects
}

func (a *Agent) seedHoldWork(s *session, sid string, cfg turn.Config, activePrompt *prompt, runnerEffects []turn.Effect) []turn.Effect {
	idle, waitingOn, rootBusy, activeLookups, busyChildren := a.workSnapshot(s, sid, activePrompt)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompt != activePrompt {
		return runnerEffects
	}
	holdOut := s.machineLocked(cfg).Step(turn.EventWorkChanged{
		Idle:          idle,
		WaitingOn:     waitingOn,
		RootBusy:      rootBusy,
		ActiveLookups: activeLookups,
		BusyChildren:  busyChildren,
		Relevant:      false,
	})
	_, extra := partitionEffects(holdOut.Effects)
	if len(extra) == 0 {
		return runnerEffects
	}
	return append(runnerEffects, extra...)
}

func (a *Agent) afterStepTurn(ctx context.Context, s *session, sid string, p *prompt, ev turn.Event, reason string, commit *turn.EffectCommitAnswer) {
	if res, ok := ev.(turn.EventBusyCheckResult); ok && res.BusyID != "" && reason == "busy_in_crush" {
		if ctx == nil {
			ctx = context.Background()
		}
		a.log.DebugContext(ctx, "held work still busy in crush", "busy_session_id", res.BusyID)
	}
	if commit != nil {
		a.failChildCalls(s, acp.SessionId(sid), toToolCallIDs(commit.ClaimedChildCalls))
		a.logCommit(ctx, p, commit)
	}
}

func (a *Agent) logCommit(ctx context.Context, p *prompt, commit *turn.EffectCommitAnswer) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch commit.Reason {
	case "cancel_grace":
		a.log.WarnContext(ctx, "crush did not confirm the cancelled turn")
	case "hold_limit":
		waitingOn := ""
		if p != nil && p.work != nil && a.work != nil {
			_, waitingOn = a.work.Idle(p.work)
			if waitingOn == "" && a.hasParked(p.s.cwd) {
				waitingOn = "events of a session whose parents are being read"
			}
		}
		a.log.WarnContext(ctx, "held prompt reached its limit; later work reaches the editor out of turn",
			"limit", a.timing.HoldLimit, "waiting_on", waitingOn)
	case "hold_settled":
		held := 0
		if p != nil && p.work != nil && a.work != nil {
			held = len(a.work.Held(p.work))
		}
		a.log.InfoContext(ctx, "held prompt settled", "held_children", held)
	}
}

// drivePrompt runs the turn effect runner for p until EffectFlushAndAnswer
// settles the prompt.
func (a *Agent) drivePrompt(ctx context.Context, s *session, p *prompt, sid string) turn.End {
	s.mu.Lock()
	p.lost.promptCtx = ctx
	s.mu.Unlock()
	var connDone <-chan struct{}
	if a.editor.conn != nil {
		connDone = a.editor.conn.Done()
	}
	coord := &promptCoord{a: a, ctx: ctx, s: s, p: p, sid: sid}
	be := &promptBackend{a: a, s: s, p: p, sid: sid}
	flusher := &promptFlusher{a: a, cwd: s.cwd}
	return drivePrompt(ctx, a.log, sid, p.gen, connDone, a.timing, coord, be, flusher)
}

type promptCoord struct {
	a   *Agent
	ctx context.Context
	s   *session
	p   *prompt
	sid string
}

func (c *promptCoord) Step(ev turn.Event) turn.Outcome {
	out := c.a.stepTurn(c.ctx, c.s, c.sid, ev, stepOpts{
		expectedPrompt: c.p,
	})
	out.Effects = nil
	return out
}

func (c *promptCoord) DrainEffects() []turn.Effect {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if len(c.p.pending) == 0 {
		return nil
	}
	out := c.p.pending
	c.p.pending = nil
	return out
}

func (c *promptCoord) Notify() <-chan struct{} {
	return c.p.notify
}

func (c *promptCoord) WorkSnapshot() (idle bool, waitingOn string, rootBusy bool, activeLookups int, busyChildren []string) {
	return c.a.workSnapshot(c.s, c.sid, c.p)
}

type promptBackend struct {
	a   *Agent
	s   *session
	p   *prompt
	sid string
}

func (b *promptBackend) SessionBusy(ctx context.Context, sessionID string) (bool, error) {
	be := b.a.backend(b.s.cwd)
	if be == nil {
		return false, errors.New("no backend for session")
	}
	return be.SessionBusy(ctx, sessionID)
}

func (b *promptBackend) Cancel(ctx context.Context, sessionID string) error {
	be := b.a.backend(b.s.cwd)
	if be == nil {
		return nil
	}
	return be.Cancel(ctx, sessionID)
}

func (b *promptBackend) BusySessions() []string {
	if b.a.work == nil || b.p.work == nil {
		return nil
	}
	return b.a.work.Sessions(b.p.work)
}

func (b *promptBackend) ConfirmLost(ctx context.Context) lostConfirmOutcome {
	return b.a.confirmLost(ctx, b.s, b.p, b.sid)
}

func (b *promptBackend) CancelLostRun(ctx context.Context, fence turn.Fence, stored bool) bool {
	return b.a.cancelConfirmedLostRun(ctx, b.s, b.p, b.sid, fence, stored)
}

func (b *promptBackend) RebuildLostRunHold(ctx context.Context) {
	b.a.finishLostRunFromStored(ctx, b.s, b.p, b.sid)
}

func (b *promptBackend) CancelTimeout(fallback time.Duration) time.Duration {
	return b.p.cancelTimeout(fallback)
}

func (b *promptBackend) FinishCancel(err error) {
	b.p.finishCancel(err)
}

func (b *promptBackend) OnRootCancelled() {
	b.s.steersDropped(b.p.gen)
}

func (b *promptBackend) OnSessionDeleted() {
	b.a.sessionDeleted(b.a.dir(b.s.cwd), b.sid)
}

type promptFlusher struct {
	a   *Agent
	cwd string
}

func (f *promptFlusher) Flush(ctx context.Context) {
	if f.a.editor.conn == nil {
		return
	}
	f.a.flush(ctx, f.cwd)
}
