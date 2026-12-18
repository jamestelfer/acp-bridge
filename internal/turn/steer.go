package turn

import "slices"

type unreadSteer struct {
	gen     uint64
	steerID uint64
	text    string
}

type steerState struct {
	closed    bool
	settled   bool
	dropped   bool
	begun     uint64
	posting   int
	unchecked int
	end       *End
}

// Steerable reports whether a steer may join the turn currently running in the
// session.
func (m *Machine) Steerable(rootBusy, hasAsks bool) bool {
	if hasAsks || m.stale || !rootBusy || m.prompt == nil {
		return false
	}
	p := m.prompt
	if p.local || p.compacting || p.steers.closed || p.lostRunConfirming || p.lostRunCancelling || !p.root.TakesSteers() {
		return false
	}
	//exhaustive:enforce
	switch m.phase {
	case PhaseRunning:
		return p.posted
	case PhaseHeld:
		return true
	case PhaseIdle, PhaseExternal, PhaseCancelling, PhaseAnswering, PhaseClosed:
		return false
	}
	return false
}

func (m *Machine) stepSteer(ev Event) (Outcome, bool) {
	switch e := ev.(type) {
	case EventSteerBegin:
		return m.stepSteerBegin(e), true
	case EventSteerSent:
		return m.stepSteerSent(e), true
	case EventSteerDropped:
		return m.stepSteerDropped(e), true
	case EventUserMessage:
		return m.stepUserMessage(e), true
	case EventCompactionChanged:
		return m.stepCompactionChanged(e), true
	case EventMissedTurnEnd:
		return m.stepMissedTurnEnd(e), true
	default:
		return Outcome{}, false
	}
}

func (m *Machine) stepSteerBegin(ev EventSteerBegin) Outcome {
	if m.prompt == nil {
		return Outcome{
			Effects: []Effect{EffectSteerDecision{SteerID: ev.SteerID, Admitted: false, Reason: reasonNoPrompt}},
			Reason:  reasonNoPrompt,
		}
	}
	p := m.prompt
	if ev.TargetGen != p.gen {
		return Outcome{
			Effects: []Effect{EffectSteerDecision{SteerID: ev.SteerID, Admitted: false, Reason: reasonWrongTargetGen}},
			Reason:  reasonWrongTargetGen,
		}
	}
	if !m.Steerable(ev.RootBusy, ev.HasAsks) {
		return Outcome{
			Effects: []Effect{EffectSteerDecision{SteerID: ev.SteerID, Admitted: false, Reason: reasonNotSteerable}},
			Reason:  reasonNotSteerable,
		}
	}
	p.steers.posting++
	p.steers.begun++
	m.unread = append(m.unread, unreadSteer{gen: p.gen, steerID: ev.SteerID, text: ev.Text})
	p.workRev++
	p.busyCheck = nil

	effects := []Effect{EffectSteerDecision{SteerID: ev.SteerID, Admitted: true}}
	if p.quietRunning {
		p.quietRunning = false
		effects = append(effects, EffectCancelTimer{Kind: TimerHoldQuiet})
	}
	return Outcome{Effects: effects}
}

func (m *Machine) stepSteerSent(ev EventSteerSent) Outcome {
	if !ev.Taken {
		m.unread = slices.DeleteFunc(m.unread, func(u unreadSteer) bool {
			return u.gen == ev.Gen && u.steerID == ev.SteerID
		})
	}
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if ev.Gen != 0 && ev.Gen != p.gen {
		return Outcome{Reason: reasonStaleGen}
	}
	if p.steers.posting > 0 {
		p.steers.posting--
	}
	if p.steers.posting > 0 {
		return Outcome{}
	}
	if p.awaitingSteers {
		p.awaitingSteers = false
		return m.proceedAfterSteerWait(p, []Effect{EffectCancelTimer{Kind: TimerSteerWait}})
	}
	if m.phase == PhaseHeld && p.holdIdle && p.activeLookups == 0 && !p.quietRunning && p.busyCheck == nil {
		return Outcome{Effects: []Effect{m.scheduleQuiet(p)}}
	}
	return Outcome{}
}

func (m *Machine) stepSteerDropped(ev EventSteerDropped) Outcome {
	if m.prompt != nil && (ev.Gen == 0 || ev.Gen == m.prompt.gen) {
		m.prompt.steers.dropped = true
		return Outcome{}
	}
	if ids := m.forgetSteers(ev.Gen); len(ids) > 0 {
		return Outcome{Effects: []Effect{EffectForgetSteers{SteerIDs: ids}}}
	}
	return Outcome{}
}

func (m *Machine) stepUserMessage(ev EventUserMessage) Outcome {
	if !ev.Prompted && !ev.Report {
		return Outcome{Reason: reasonIgnoredUserMessage}
	}
	m.rootEnded = false
	m.lastUser = ev.MessageID
	p := m.prompt
	if p != nil && p.lostRunActive {
		p.lostRunIdleStreak = 0
	}
	if m.steered[ev.MessageID] || (p != nil && p.userMessages[ev.MessageID]) {
		return Outcome{Reason: reasonDuplicateUserMessage}
	}
	if ev.Prompted && !ev.Hidden {
		if steerID, ok := m.takeSteer(ev.Text, ev.MessageID); ok {
			return Outcome{Effects: []Effect{EffectUserMessageMatched{
				MessageID:      ev.MessageID,
				MatchedSteerID: steerID,
			}}}
		}
	}
	isEcho := false
	if p != nil {
		isEcho = m.rootAfter(p, ev.MessageID, ev.Text, ev.Hidden, ev.Report)
	}
	return Outcome{Effects: []Effect{EffectUserMessageMatched{
		MessageID: ev.MessageID,
		IsEcho:    isEcho,
	}}}
}

func (m *Machine) stepCompactionChanged(ev EventCompactionChanged) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	m.prompt.compacting = ev.Running
	return Outcome{}
}

func (m *Machine) stepMissedTurnEnd(ev EventMissedTurnEnd) Outcome {
	if m.prompt == nil {
		return Outcome{Reason: reasonNoPrompt}
	}
	p := m.prompt
	if p.root == RootOther && ev.FirstMessageID != "" && ev.FirstMessageID != m.lastUser {
		p.root = RootNone
	}
	return Outcome{}
}

func (m *Machine) takeSteer(text, messageID string) (uint64, bool) {
	i := slices.IndexFunc(m.unread, func(u unreadSteer) bool { return u.text == text })
	if i < 0 {
		return 0, false
	}
	steer := m.unread[i]
	p := m.prompt
	if p != nil && steer.gen != p.gen && !p.local && !p.queued && p.echo == "" && p.text == text {
		return 0, false
	}
	m.unread = slices.Delete(m.unread, i, i+1)
	m.steered[messageID] = true
	if p != nil {
		started := RootSteered
		if steer.gen != p.gen {
			started = RootReport
		}
		p.root = p.root.Or(started)
	}
	return steer.steerID, true
}

func (m *Machine) rootAfter(p *promptState, messageID, text string, hidden, report bool) bool {
	if p.userMessages == nil {
		p.userMessages = map[string]bool{}
	}
	p.userMessages[messageID] = true
	switch {
	case report:
		p.root = p.root.Or(RootReport)
		return false
	case hidden:
		p.root = RootOther
		return false
	default:
		isEcho := m.takeEcho(p, text, messageID)
		if isEcho || (p.echo != "" && text == continuation(p.sent)) {
			if p.root != RootOther {
				p.root = RootOwn
			}
			return isEcho
		}
		p.root = RootOther
		return false
	}
}

func (m *Machine) takeEcho(p *promptState, text, messageID string) bool {
	if p.local {
		return false
	}
	if p.echo != "" {
		return p.echo == messageID
	}
	if p.text != text || (text == "" && p.queued) {
		return false
	}
	p.text, p.echo = "", messageID
	return true
}

func (m *Machine) hasUnreadSteers(gen uint64) bool {
	return slices.ContainsFunc(m.unread, func(u unreadSteer) bool { return u.gen == gen })
}

func (m *Machine) steersOver(p *promptState) bool {
	return (p.steers.settled && !hasEndError(p.end)) || p.steers.dropped
}

func (m *Machine) forgetSteers(gen uint64) []uint64 {
	var forgotten []uint64
	m.unread = slices.DeleteFunc(m.unread, func(u unreadSteer) bool {
		if u.gen <= gen {
			forgotten = append(forgotten, u.steerID)
			return true
		}
		return false
	})
	return forgotten
}

func (m *Machine) maySteerRun(p *promptState) bool {
	return m.hasUnreadSteers(p.gen) || p.root == RootSteered
}

func (m *Machine) shouldCancelRootOnDisconnect(p *promptState, rootBusy bool) bool {
	if p.ownEnded && p.root == RootOther {
		return false
	}
	steered := m.maySteerRun(p) && p.root != RootOther
	owns := p.echo != "" || (p.ownEnded && p.root.TakesSteers())
	return owns && (!p.ownEnded || rootBusy || steered)
}

func (m *Machine) shouldRecheckSteer(p *promptState, failed bool) bool {
	if !failed || !m.hasUnreadSteers(p.gen) {
		p.steers.unchecked = 0
		return false
	}
	p.steers.unchecked++
	return p.steers.unchecked < m.cfg.MaxUncheckedSteer
}

func continuation(prompt string) string {
	return "The previous session was interrupted because it got too long, the initial user request was: `" + prompt + "`"
}
