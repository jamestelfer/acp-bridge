package turn

type completedRun struct {
	messageID string
	cancelled bool
	runError  string
}

type runState struct {
	id         string
	finishes   map[string]End
	complete   *completedRun
	grace      bool
	graceFence Fence
	ended      bool
}

// HasFinish reports whether the active prompt has recorded a turn-ending
// finish for messageID.
func (m *Machine) HasFinish(messageID string) bool {
	if m.prompt == nil {
		return false
	}
	_, ok := m.prompt.run.finishes[messageID]
	return ok
}

func (m *Machine) stepFinishRecorded(ev EventFinishRecorded) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if p.run.ended {
		return Outcome{Reason: reasonRunAlreadyEnded}
	}
	p.run.finishes[ev.MessageID] = ev.End
	if p.run.complete != nil && p.run.complete.messageID == ev.MessageID {
		if p.lostRunCancelling && p.run.complete.cancelled {
			return Outcome{}
		}
		return m.settleOwnRun(p, &ev.End)
	}
	return Outcome{}
}

func (m *Machine) stepRunCompleted(ev EventRunCompleted) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if p.run.ended {
		return Outcome{Reason: reasonRunAlreadyEnded}
	}
	if ev.RunID != p.run.id {
		return Outcome{Reason: reasonRunIDMismatch}
	}
	p.run.complete = &completedRun{
		messageID: ev.MessageID,
		cancelled: ev.Cancelled,
		runError:  ev.RunError,
	}
	if p.lostRunCancelling && ev.Cancelled {
		return Outcome{}
	}
	if ev.MessageID == "" {
		return m.settleOwnRun(p, nil)
	}
	if fin, ok := p.run.finishes[ev.MessageID]; ok {
		return m.settleOwnRun(p, &fin)
	}
	p.run.grace = true
	p.run.graceFence = p.nextFence()
	return Outcome{Effects: []Effect{EffectScheduleTimer{Kind: TimerFinishGrace, Fence: p.run.graceFence}}}
}

func (m *Machine) stepFinishGraceFired(fence Fence) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if fence.PromptGen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if p.run.ended {
		return Outcome{Reason: reasonRunAlreadyEnded}
	}
	if !p.run.grace || fence != p.run.graceFence {
		return Outcome{Reason: reasonStaleFence}
	}
	p.run.grace = false
	return m.settleOwnRun(p, nil)
}

func (m *Machine) stepStoredSettled(ev EventStoredSettled) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if p.run.ended {
		return Outcome{Reason: reasonRunAlreadyEnded}
	}
	fin, ok := p.run.finishes[ev.MessageID]
	if !ok {
		return Outcome{Reason: reasonUnknownFinish}
	}
	if p.run.complete == nil {
		p.run.complete = &completedRun{messageID: ev.MessageID}
	}
	return m.settleOwnRun(p, &fin)
}

func (m *Machine) stepLocalSettled(ev EventLocalSettled) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if ev.Gen != 0 && ev.Gen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if p.run.ended {
		return Outcome{Reason: reasonRunAlreadyEnded}
	}
	p.run.ended = true
	p.ownEnded = true
	p.end = ev.End
	return m.afterOwnRunSettled(p, ev.End, nil, false)
}

func (m *Machine) stepRootTurnEnded(ev EventRootTurnEnded) Outcome {
	m.rootEnded = true
	p := m.prompt
	if p == nil {
		return Outcome{}
	}
	if p.root == RootSteered && !p.ownEnded {
		end := ev.End
		p.steers.end = &end
	}
	p.root = RootNone
	if p.ownEnded && ev.MessageID != p.ownLast {
		p.end = ev.End
	}
	return Outcome{}
}

func (m *Machine) resumeRetainedCompletion(p *promptState) Outcome {
	if p.run.complete.messageID == "" {
		return m.settleOwnRun(p, nil)
	}
	if fin, ok := p.run.finishes[p.run.complete.messageID]; ok {
		return m.settleOwnRun(p, &fin)
	}
	p.run.grace = true
	p.run.graceFence = p.nextFence()
	return Outcome{Effects: []Effect{EffectScheduleTimer{Kind: TimerFinishGrace, Fence: p.run.graceFence}}}
}

func (m *Machine) settleOwnRun(p *promptState, fin *End) Outcome {
	p.run.ended = true
	var preEffects []Effect
	if p.run.grace {
		p.run.grace = false
		preEffects = append(preEffects, EffectCancelTimer{Kind: TimerFinishGrace, Fence: p.run.graceFence})
	}
	wasConfirming := p.lostRunConfirming
	if p.lostRunActive {
		if p.steerWait == steerWaitLostRun {
			p.steerWait = steerWaitNone
			preEffects = append(preEffects, EffectCancelTimer{Kind: TimerSteerWait, Fence: p.steerWaitFence})
		}
		p.lostRunActive = false
		p.lostRunIdleStreak = 0
		p.lostRunConfirming = false
		p.lostRunCancelling = false
		p.lostRunStored = false
		preEffects = append(preEffects, EffectCancelTimer{Kind: TimerLostRunCheck, Fence: p.lostRunFence})
	}

	end := resolveRunEnd(p.run.complete, fin)
	last := ""
	if p.run.complete != nil {
		last = p.run.complete.messageID
	}
	p.ownEnded = true
	p.end = end
	p.ownLast = last
	if p.steers.end != nil && !hasEndError(end) {
		p.end = *p.steers.end
	}
	out := m.afterOwnRunSettled(p, end, preEffects, wasConfirming)
	if wasConfirming && m.phase == PhaseHeld {
		out.Effects = append(out.Effects, EffectRebuildLostRunHold{Fence: p.nextFence()})
	}
	return out
}

func (m *Machine) afterOwnRunSettled(p *promptState, end End, preEffects []Effect, deferQuiet bool) Outcome {
	//exhaustive:enforce
	switch m.phase {
	case PhaseRunning:
		if hasEndError(end) {
			if p.steers.begun == 0 {
				out := m.commitAnswer(p, end, reasonOwnRunFailed)
				out.Effects = append(preEffects, out.Effects...)
				return out
			}
			e := end
			p.failedOwnEnd = &e
		}
		out := m.enterOrContinueHold(p, "", deferQuiet)
		out.Effects = append(preEffects, out.Effects...)
		return out
	case PhaseCancelling:
		out := m.checkCancelComplete(p, p.busyChildren)
		out.Effects = append(preEffects, out.Effects...)
		return out
	case PhaseHeld, PhaseAnswering, PhaseClosed, PhaseIdle, PhaseExternal:
		return Outcome{Effects: preEffects}
	}
	return Outcome{Effects: preEffects}
}

func resolveRunEnd(complete *completedRun, fin *End) End {
	switch {
	case fin != nil && hasEndError(*fin):
		return *fin
	case complete != nil && complete.runError != "" && !complete.cancelled:
		return End{RunError: complete.runError}
	case complete != nil && complete.cancelled:
		end := End{Reason: StopCancelled}
		if fin != nil {
			end.Provider, end.Model = fin.Provider, fin.Model
		}
		return end
	case fin != nil:
		return *fin
	}
	return End{Reason: StopEndTurn}
}
