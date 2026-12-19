package turn_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/turn"
)

func findEffect[T turn.Effect](effects []turn.Effect) (T, bool) {
	for _, ef := range effects {
		if v, ok := ef.(T); ok {
			return v, true
		}
	}
	var zero T
	return zero, false
}

func hasEffect[T turn.Effect](effects []turn.Effect) bool {
	_, ok := findEffect[T](effects)
	return ok
}

func findTimer(effects []turn.Effect, kind turn.TimerKind) (turn.EffectScheduleTimer, bool) {
	for _, ef := range effects {
		if t, ok := ef.(turn.EffectScheduleTimer); ok && t.Kind == kind {
			return t, true
		}
	}
	return turn.EffectScheduleTimer{}, false
}

func hasCancelTimer(effects []turn.Effect, kind turn.TimerKind) bool {
	for _, ef := range effects {
		if t, ok := ef.(turn.EffectCancelTimer); ok && t.Kind == kind {
			return true
		}
	}
	return false
}

func startPostedPrompt(t *testing.T, m *turn.Machine, runID, text string) uint64 {
	t.Helper()
	out := m.Step(turn.EventPromptBegin{RunID: runID, Text: text})
	require.NotNil(t, out.Transition)
	assert.Equal(t, turn.PhaseRunning, out.Transition.To)
	gen := m.Snapshot().Gen
	m.Step(turn.EventPromptPosted{Gen: gen})
	return gen
}

func settlePromptToHeld(t *testing.T, m *turn.Machine, runID, msgID string, end turn.End) turn.Outcome {
	t.Helper()
	m.Step(turn.EventFinishRecorded{MessageID: msgID, End: end})
	return m.Step(turn.EventRunCompleted{RunID: runID, MessageID: msgID})
}

func TestRunMatching(t *testing.T) {
	t.Run("finish before run_complete settles immediately", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventFinishRecorded{
			MessageID: "msg-1",
			End:       turn.End{Reason: turn.StopMaxTokens, Provider: "anthropic", Model: "claude"},
		})
		assert.Empty(t, out.Effects)
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		assert.True(t, m.HasFinish("msg-1"))
		assert.False(t, m.HasFinish("msg-other"))

		out = m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: "msg-1"})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseRunning, out.Transition.From)
		assert.Equal(t, turn.PhaseHeld, out.Transition.To)
		assert.True(t, m.Snapshot().OwnEnded)
		assert.Equal(t, turn.StopMaxTokens, m.Snapshot().End.Reason)
		assert.Equal(t, "anthropic", m.Snapshot().End.Provider)
	})

	t.Run("run_complete before finish schedules FinishGrace and settles on finish", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: "msg-1"})
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		sched, ok := findTimer(out.Effects, turn.TimerFinishGrace)
		require.True(t, ok, "expected TimerFinishGrace to be scheduled")
		assert.Equal(t, gen, sched.Fence.PromptGen)

		out = m.Step(turn.EventFinishRecorded{
			MessageID: "msg-1",
			End:       turn.End{Reason: turn.StopEndTurn},
		})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseHeld, out.Transition.To)
		assert.True(t, hasCancelTimer(out.Effects, turn.TimerFinishGrace))
		assert.True(t, m.Snapshot().OwnEnded)
	})

	t.Run("empty MessageID settles immediately without FinishGrace", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: ""})
		assert.False(t, hasEffect[turn.EffectScheduleTimer](out.Effects))
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.Equal(t, turn.StopEndTurn, m.Snapshot().End.Reason)
	})

	t.Run("empty MessageID with RunError fails prompt immediately", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: "", RunError: "provider error"})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, "provider error", commit.End.RunError)
		assert.True(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
	})

	t.Run("mismatched RunID is ignored with non-empty reason", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventRunCompleted{RunID: "run-other", MessageID: "msg-1"})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)
		assert.Equal(t, turn.PhaseRunning, m.Phase())
	})

	t.Run("FinishGrace expiry settles run", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		out := m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: "msg-1", Cancelled: true})
		sched, ok := findTimer(out.Effects, turn.TimerFinishGrace)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerFinishGrace, Fence: sched.Fence})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseHeld, out.Transition.To)
		assert.Equal(t, turn.StopCancelled, m.Snapshot().End.Reason)
	})

	t.Run("stale FinishGrace from earlier gen is ignored", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "first")

		out := m.Step(turn.EventRunCompleted{RunID: "run-1", MessageID: "msg-1"})
		sched1, ok := findTimer(out.Effects, turn.TimerFinishGrace)
		require.True(t, ok)

		// Hand off gen=1 and start gen=2.
		m.Step(turn.EventHandOff{})
		m.Step(turn.EventPromptFinished{Gen: 1})
		startPostedPrompt(t, m, "run-2", "second")

		// Stale FinishGrace from gen=1 must be rejected.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerFinishGrace, Fence: sched1.Fence})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		assert.False(t, m.Snapshot().OwnEnded)
	})

	t.Run("EventStoredSettled settles from recorded finish", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")

		// Unknown finish is rejected.
		out := m.Step(turn.EventStoredSettled{MessageID: "missing"})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseRunning, m.Phase())

		m.Step(turn.EventFinishRecorded{MessageID: "msg-stored", End: turn.End{Reason: turn.StopRefusal}})
		out = m.Step(turn.EventStoredSettled{MessageID: "msg-stored"})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseHeld, out.Transition.To)
		assert.Equal(t, turn.StopRefusal, m.Snapshot().End.Reason)
	})

	t.Run("EventLocalSettled ends locally executed prompt", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		out := m.Step(turn.EventPromptBegin{RunID: "compact-1", Text: "/compact", Local: true})
		require.NotNil(t, out.Transition)
		gen := m.Snapshot().Gen
		assert.True(t, m.Snapshot().Local)

		// Stale gen rejected.
		out = m.Step(turn.EventLocalSettled{Gen: gen + 1, End: turn.End{Reason: turn.StopEndTurn}})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseRunning, m.Phase())

		out = m.Step(turn.EventLocalSettled{Gen: gen, End: turn.End{Reason: turn.StopEndTurn}})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseHeld, out.Transition.To)
		assert.True(t, m.Snapshot().OwnEnded)
	})
}

func TestHoldAndQuiescence(t *testing.T) {
	t.Run("idle with zero lookups schedules HoldQuiet and relevant work restarts it", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "run-1", "hello")
		settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})
		assert.Equal(t, turn.PhaseHeld, m.Phase())

		// Active lookups block TimerHoldQuiet.
		out := m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 1, Relevant: false})
		assert.False(t, hasEffect[turn.EffectScheduleTimer](out.Effects))
		assert.Equal(t, uint64(0), m.Snapshot().WorkRev)

		// Lookups reach 0 and idle -> schedules TimerHoldQuiet.
		out = m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 0, Relevant: false})
		sched1, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		assert.Equal(t, gen, sched1.Fence.PromptGen)
		assert.Equal(t, uint64(0), sched1.Fence.WorkRev)

		// Unrelated event (Relevant: false) leaves workRev unchanged and does not reschedule.
		out = m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 0, Relevant: false})
		assert.Empty(t, out.Effects)
		assert.Equal(t, uint64(0), m.Snapshot().WorkRev)

		// Relevant event increments workRev and restarts TimerHoldQuiet.
		out = m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 0, Relevant: true})
		sched2, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		assert.Equal(t, uint64(1), m.Snapshot().WorkRev)
		assert.Equal(t, uint64(1), sched2.Fence.WorkRev)
		assert.Greater(t, sched2.Fence.Attempt, sched1.Fence.Attempt)

		// Old TimerHoldQuiet fence is rejected.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: sched1.Fence})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)

		// Current TimerHoldQuiet emits EffectRunBusyCheck carrying (gen, workRev, attempt).
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: sched2.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)
		assert.Equal(t, gen, check.Fence.PromptGen)
		assert.Equal(t, uint64(1), check.Fence.WorkRev)
		assert.Greater(t, check.Fence.Attempt, sched2.Fence.Attempt)
	})

	t.Run("HoldLimit expiry commits stop reason so far", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{HoldLimitEnabled: true})
		gen := startPostedPrompt(t, m, "run-1", "hello")
		out := settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})
		limitTimer, ok := findTimer(out.Effects, turn.TimerHoldLimit)
		require.True(t, ok)

		// Later root turn updates stop reason so far.
		m.Step(turn.EventRootTurnEnded{MessageID: "msg-2", End: turn.End{Reason: turn.StopMaxTokens}})

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldLimit, Fence: limitTimer.Fence})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseAnswering, out.Transition.To)
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, gen, commit.Gen)
		assert.Equal(t, turn.StopMaxTokens, commit.End.Reason)
		assert.True(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
	})
}

func TestCommitFencing(t *testing.T) {
	t.Run("idle BusyCheckResult commits only when gen, workRev, attempt, Idle, ActiveLookups match", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "run-1", "hello")
		settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})

		out := m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 0})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)

		// Wrong gen rejected.
		badGen := check.Fence
		badGen.PromptGen = gen + 99
		out = m.Step(turn.EventBusyCheckResult{Fence: badGen, Idle: true})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())

		// Wrong attempt rejected.
		badAttempt := check.Fence
		badAttempt.Attempt++
		out = m.Step(turn.EventBusyCheckResult{Fence: badAttempt, Idle: true})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())

		// Matching fence with ActiveLookups > 0 rejected (does not commit).
		out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, Idle: true, ActiveLookups: 1})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())

		// Now run a fresh quiet -> busy check -> idle with ActiveLookups == 0 -> commits!
		out = m.Step(turn.EventWorkChanged{Idle: true, ActiveLookups: 0})
		quiet2, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet2.Fence})
		check2, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)

		out = m.Step(turn.EventBusyCheckResult{Fence: check2.Fence, Idle: true, ActiveLookups: 0})
		require.NotNil(t, out.Transition)
		assert.Equal(t, turn.PhaseAnswering, out.Transition.To)
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, gen, commit.Gen)
		assert.Equal(t, turn.StopEndTurn, commit.End.Reason)
		assert.True(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
	})

	t.Run("work starting and ending during busy check increments workRev and rejects stale idle result", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")
		settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})

		out := m.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)

		// Work starts and finishes while busy check is in flight.
		m.Step(turn.EventWorkChanged{Idle: false, Relevant: true})
		out = m.Step(turn.EventWorkChanged{Idle: true, Relevant: true})
		assert.Equal(t, uint64(2), m.Snapshot().WorkRev)
		assert.True(t, hasEffect[turn.EffectScheduleTimer](out.Effects))

		// Stale idle result from earlier workRev is rejected!
		out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, Idle: true})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})

	t.Run("busy result restarts TimerHoldQuiet", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "run-1", "hello")
		settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})

		out := m.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)

		out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, BusyID: "child-1", Idle: true})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		_, ok = findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.True(t, ok, "busy reply should restart TimerHoldQuiet")
	})

	t.Run("failed read applies MaxUncheckedSteer retry policy when unread steers exist", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{MaxUncheckedSteer: 3})
		gen := startPostedPrompt(t, m, "run-1", "hello")
		// Echo prompt so root is RootOwn, then admit a steer that stays unread.
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hello", Prompted: true})
		out := m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "steer-1", RootBusy: true})
		dec, ok := findEffect[turn.EffectSteerDecision](out.Effects)
		require.True(t, ok)
		require.True(t, dec.Admitted)
		m.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: true})

		settlePromptToHeld(t, m, "run-1", "msg-1", turn.End{Reason: turn.StopEndTurn})
		out = m.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)

		// First 2 failed checks retry (unchecked = 1, 2 < 3).
		for i := range 2 {
			out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
			check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
			require.True(t, ok, "iteration %d", i)

			out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, Failed: true, Idle: true})
			assert.Equal(t, turn.PhaseHeld, m.Phase(), "iteration %d should retry", i)
			assert.NotEmpty(t, out.Reason)
			quiet, ok = findTimer(out.Effects, turn.TimerHoldQuiet)
			require.True(t, ok, "iteration %d should reschedule HoldQuiet", i)
		}

		// 3rd failed check reaches MaxUncheckedSteer (3) and commits.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, Failed: true, Idle: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})
}

func TestSteering(t *testing.T) {
	t.Run("Steerable table", func(t *testing.T) {
		tests := []struct {
			name     string
			setup    func(m *turn.Machine)
			rootBusy bool
			hasAsks  bool
			want     bool
		}{
			{
				name:     "idle session not steerable",
				setup:    func(*turn.Machine) {},
				rootBusy: true,
				want:     false,
			},
			{
				name: "unposted running prompt not steerable",
				setup: func(m *turn.Machine) {
					m.Step(turn.EventPromptBegin{RunID: "r1", Text: "hi"})
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
				},
				rootBusy: true,
				want:     false,
			},
			{
				name: "posted running prompt with RootOwn is steerable",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
				},
				rootBusy: true,
				want:     true,
			},
			{
				name: "pending ask blocks steering",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
				},
				rootBusy: true,
				hasAsks:  true,
				want:     false,
			},
			{
				name: "compacting blocks steering",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
					m.Step(turn.EventCompactionChanged{Running: true})
				},
				rootBusy: true,
				want:     false,
			},
			{
				name: "stale stream blocks steering",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
					m.Step(turn.EventStreamEnded{})
				},
				rootBusy: true,
				want:     false,
			},
			{
				name: "RootOther blocks steering",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					m.Step(turn.EventUserMessage{MessageID: "u1", Text: "other client", Prompted: true})
				},
				rootBusy: true,
				want:     false,
			},
			{
				name: "held prompt with RootReport is steerable",
				setup: func(m *turn.Machine) {
					startPostedPrompt(t, m, "r1", "hi")
					settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})
					m.Step(turn.EventUserMessage{MessageID: "u-rep", Report: true})
				},
				rootBusy: true,
				want:     true,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				m := turn.NewMachine(turn.Config{})
				tc.setup(m)
				assert.Equal(t, tc.want, m.Steerable(tc.rootBusy, tc.hasAsks))
			})
		}
	})

	t.Run("steer admitted during busy check increments workRev and posting blocks commit until SteerSent", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "r1", "hi")
		settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})
		m.Step(turn.EventUserMessage{MessageID: "u-rep", Report: true})

		out := m.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)

		// Admit steer while busy check is in flight.
		revBefore := m.Snapshot().WorkRev
		out = m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 10, Text: "extra", RootBusy: true})
		dec, ok := findEffect[turn.EffectSteerDecision](out.Effects)
		require.True(t, ok)
		assert.True(t, dec.Admitted)
		assert.Greater(t, m.Snapshot().WorkRev, revBefore)

		// Stale idle result is rejected.
		out = m.Step(turn.EventBusyCheckResult{Fence: check.Fence, Idle: true})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseHeld, m.Phase())

		// WorkChanged while posting > 0 does not schedule HoldQuiet yet.
		out = m.Step(turn.EventWorkChanged{Idle: true})
		assert.False(t, hasEffect[turn.EffectScheduleTimer](out.Effects))

		// Failed steer (!Taken) drops unread entry and wakes check by scheduling HoldQuiet.
		out = m.Step(turn.EventSteerSent{Gen: gen, SteerID: 10, Taken: false})
		quiet2, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)

		// Subsequent failed busy check does NOT trigger steer recheck because unread entry was dropped!
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet2.Fence})
		check2, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventBusyCheckResult{Fence: check2.Fence, Failed: true, Idle: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})

	t.Run("steer starting a turn updates final stop reason", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "r1", "hi")
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})

		// Admit and send steer.
		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "keep going", RootBusy: true})
		m.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: true})

		// First turn ends, then steer starts a new turn before run_complete.
		m.Step(turn.EventRootTurnEnded{MessageID: "a1", End: turn.End{Reason: turn.StopEndTurn}})
		out := m.Step(turn.EventUserMessage{MessageID: "u-steer", Text: "keep going", Prompted: true})
		matched, ok := findEffect[turn.EffectUserMessageMatched](out.Effects)
		require.True(t, ok)
		assert.Equal(t, uint64(1), matched.MatchedSteerID)
		assert.Equal(t, turn.RootSteered, m.Snapshot().Root)

		// Steer's turn ends with StopMaxTokens before prompt's own run_complete arrives.
		m.Step(turn.EventRootTurnEnded{MessageID: "a2", End: turn.End{Reason: turn.StopMaxTokens}})
		m.Step(turn.EventFinishRecorded{MessageID: "a1", End: turn.End{Reason: turn.StopEndTurn}})
		m.Step(turn.EventRunCompleted{RunID: "r1", MessageID: "a1"})

		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.Equal(t, turn.StopMaxTokens, m.Snapshot().End.Reason)
	})

	t.Run("cancel closes steers and waits for steers in flight before CancelCrush and CancelGrace", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "r1", "hi")
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "steer", RootBusy: true})

		out := m.Step(turn.EventCancel{RootBusy: true, BusyChildren: []string{"c1"}})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.True(t, m.Snapshot().SteersClosed)
		assert.True(t, hasEffect[turn.EffectWaitSteersSent](out.Effects))
		_, hasSteerWait := findTimer(out.Effects, turn.TimerSteerWait)
		assert.True(t, hasSteerWait)
		assert.False(t, hasEffect[turn.EffectCancelCrush](out.Effects), "must not cancel Crush before steers finish")
		_, hasCancelGrace := findTimer(out.Effects, turn.TimerCancelGrace)
		assert.False(t, hasCancelGrace, "must not start CancelGrace before steers finish")

		// Steer POST finishes -> cancels TimerSteerWait, emits EffectCancelCrush + TimerCancelGrace.
		out = m.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: true})
		assert.True(t, hasCancelTimer(out.Effects, turn.TimerSteerWait))
		cc, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)
		assert.True(t, cc.CancelRoot)
		assert.Equal(t, []string{"c1"}, cc.ChildTargets)
		assert.False(t, cc.Disconnect)
		_, hasCancelGrace = findTimer(out.Effects, turn.TimerCancelGrace)
		assert.True(t, hasCancelGrace)
	})

	t.Run("disconnect closes steers and waits for steers in flight before Disconnect CancelCrush", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m, "r1", "hi")
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "steer", RootBusy: true})

		out := m.Step(turn.EventDisconnect{RootBusy: true, BusyChildren: []string{"c1"}})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.True(t, m.Snapshot().SteersClosed)
		assert.True(t, hasEffect[turn.EffectWaitSteersSent](out.Effects))
		steerTimer, ok := findTimer(out.Effects, turn.TimerSteerWait)
		require.True(t, ok)
		assert.False(t, hasEffect[turn.EffectCancelCrush](out.Effects))

		// TimerSteerWait fires -> emits EffectCancelCrush(Disconnect: true) and commits StopCancelled.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerSteerWait, Fence: steerTimer.Fence})
		cc, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)
		assert.True(t, cc.Disconnect)
		assert.True(t, cc.CancelRoot)
		assert.Equal(t, []string{"c1"}, cc.ChildTargets)
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, turn.StopCancelled, commit.End.Reason)
	})
}

func TestChildCallsAndOwnership(t *testing.T) {
	t.Run("commit claims only its own gen open calls sorted deterministically", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen1 := startPostedPrompt(t, m, "r1", "first")
		m.Step(turn.EventChildCallOpened{Gen: gen1, ToolCallID: "c1:tc-b"})
		m.Step(turn.EventChildCallOpened{Gen: gen1, ToolCallID: "c1:tc-a"})
		m.Step(turn.EventChildCallOpened{Gen: gen1, ToolCallID: "c1:tc-closed"})
		m.Step(turn.EventChildCallClosed{ToolCallID: "c1:tc-closed"})
		assert.True(t, m.HasOpenChildCall("c1:tc-a"))
		assert.False(t, m.HasOpenChildCall("c1:tc-closed"))

		// Hand off gen=1: claims gen=1's calls sorted.
		out := m.Step(turn.EventHandOff{})
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"c1:tc-a", "c1:tc-b"}, commit.ClaimedChildCalls)
		assert.False(t, m.HasOpenChildCall("c1:tc-a"))
		assert.False(t, m.HasOpenChildCall("c1:tc-b"))
	})

	t.Run("superseded gen claims nothing and does not touch newer gen child calls", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		gen1 := startPostedPrompt(t, m, "r1", "first")
		m.Step(turn.EventHandOff{})

		// gen=2 replaces gen=1 and opens a child call.
		gen2 := startPostedPrompt(t, m, "r2", "second")
		m.Step(turn.EventChildCallOpened{Gen: gen2, ToolCallID: "c2:tc-1"})

		// Late EventPromptFinished for gen=1 is rejected as stale.
		out := m.Step(turn.EventPromptFinished{Gen: gen1})
		assert.NotEmpty(t, out.Reason)
		assert.True(t, m.HasOpenChildCall("c2:tc-1"))
		assert.Equal(t, gen2, m.Snapshot().Gen)
	})

	t.Run("refused POST (!posted) claims nothing", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		m.Step(turn.EventPromptBegin{RunID: "r1", Text: "first"})
		gen := m.Snapshot().Gen
		m.Step(turn.EventChildCallOpened{Gen: gen, ToolCallID: "c1:tc-1"})

		out := m.Step(turn.EventHandOff{})
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Empty(t, commit.ClaimedChildCalls)
		assert.True(t, m.HasOpenChildCall("c1:tc-1"))
	})

	t.Run("local compaction claims open calls on any end", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		m.Step(turn.EventPromptBegin{RunID: "compact-1", Text: "/compact", Local: true})
		gen := m.Snapshot().Gen
		assert.False(t, m.Snapshot().Posted)
		m.Step(turn.EventChildCallOpened{Gen: gen, ToolCallID: "c1:tc-z"})
		m.Step(turn.EventChildCallOpened{Gen: 0, ToolCallID: "c1:tc-a"}) // Gen 0 defaults to active prompt

		out := m.Step(turn.EventLocalSettled{Gen: gen, End: turn.End{Err: errors.New("compact failed")}})
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"c1:tc-a", "c1:tc-z"}, commit.ClaimedChildCalls)
	})
}

func TestCompetingEndings(t *testing.T) {
	t.Run("hand-off beats HoldQuiet and restBusy", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "hi")
		settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})

		out := m.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)

		// Hand-off arrives before HoldQuiet fires.
		out = m.Step(turn.EventHandOff{})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasCancelTimer(out.Effects, turn.TimerHoldQuiet))
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		// Subsequent HoldQuiet expiry and BusyCheckResult are rejected without double commit.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)
	})

	t.Run("hand-off beats ContextCancelled before EventCancel, but Cancel beats HandOff once received", func(t *testing.T) {
		// Case 1: ContextCancelled -> HandOff (HandOff wins with stop reason so far).
		m1 := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m1, "r1", "hi")
		settlePromptToHeld(t, m1, "r1", "m1", turn.End{Reason: turn.StopMaxTokens})
		m1.Step(turn.EventContextCancelled{})
		assert.Equal(t, turn.PhaseCancelling, m1.Phase())

		out := m1.Step(turn.EventHandOff{})
		assert.Equal(t, turn.PhaseAnswering, m1.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, turn.StopMaxTokens, commit.End.Reason)

		// Case 2: EventCancel -> HandOff (Cancel wins; HandOff rejected).
		m2 := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m2, "r1", "hi")
		out = m2.Step(turn.EventCancel{RootBusy: true})
		assert.Equal(t, turn.PhaseCancelling, m2.Phase())
		grace, ok := findTimer(out.Effects, turn.TimerCancelGrace)
		require.True(t, ok)

		out = m2.Step(turn.EventHandOff{})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)
		assert.Equal(t, turn.PhaseCancelling, m2.Phase())

		out = m2.Step(turn.EventTimerFired{Kind: turn.TimerCancelGrace, Fence: grace.Fence})
		assert.Equal(t, turn.PhaseAnswering, m2.Phase())
		commit, ok = findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, turn.StopCancelled, commit.End.Reason)
	})

	t.Run("stream loss fails prompt immediately when no steers or !ownEnded, holds when steers begun and ownEnded", func(t *testing.T) {
		streamErr := errors.New("stream lost")

		// Without steers: fails immediately.
		m1 := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m1, "r1", "hi")
		out := m1.Step(turn.EventStreamEnded{Err: streamErr})
		assert.Equal(t, turn.PhaseAnswering, m1.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, commit.End.Err, streamErr)

		// With steers begun and ownEnded: enters/stays in hold (awaitSteers) and commits streamErr when hold settles.
		m2 := turn.NewMachine(turn.Config{})
		gen := startPostedPrompt(t, m2, "r1", "hi")
		m2.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		m2.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "s1", RootBusy: true})
		m2.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: true})
		settlePromptToHeld(t, m2, "r1", "m1", turn.End{Reason: turn.StopEndTurn})

		out = m2.Step(turn.EventStreamEnded{Err: streamErr})
		assert.Equal(t, turn.PhaseHeld, m2.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		// Hold settles -> commits streamErr.
		out = m2.Step(turn.EventWorkChanged{Idle: true})
		quiet, ok := findTimer(out.Effects, turn.TimerHoldQuiet)
		require.True(t, ok)
		out = m2.Step(turn.EventTimerFired{Kind: turn.TimerHoldQuiet, Fence: quiet.Fence})
		check, ok := findEffect[turn.EffectRunBusyCheck](out.Effects)
		require.True(t, ok)
		out = m2.Step(turn.EventBusyCheckResult{Fence: check.Fence, Idle: true})
		assert.Equal(t, turn.PhaseAnswering, m2.Phase())
		commit, ok = findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, commit.End.Err, streamErr)
	})

	t.Run("SessionClosed is terminal and cannot reopen", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "hi")

		out := m.Step(turn.EventSessionClosed{Err: turn.ErrClosed})
		assert.Equal(t, turn.PhaseClosed, m.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, commit.End.Err, turn.ErrClosed)

		// PromptFinished does not reopen PhaseClosed.
		m.Step(turn.EventPromptFinished{Gen: 1})
		assert.Equal(t, turn.PhaseClosed, m.Phase())

		// New prompt is rejected with ErrClosed.
		out = m.Step(turn.EventPromptBegin{RunID: "r2", Text: "after close"})
		assert.NotEmpty(t, out.Reason)
		rej, ok := findEffect[turn.EffectBeginRejected](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, rej.Err, turn.ErrClosed)
		assert.Equal(t, turn.PhaseClosed, m.Phase())

		// ExternalWork cannot reopen PhaseClosed.
		out = m.Step(turn.EventExternalWork{})
		assert.NotEmpty(t, out.Reason)
		assert.Equal(t, turn.PhaseClosed, m.Phase())
	})

	t.Run("disconnect never cancels RootOther", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		m.Step(turn.EventPromptBegin{RunID: "r1", Text: "queued", RootBusy: true})
		m.Step(turn.EventPromptPosted{Gen: 1})
		assert.Equal(t, turn.RootOther, m.Snapshot().Root)

		out := m.Step(turn.EventDisconnect{RootBusy: true, BusyChildren: []string{"c1"}})
		cc, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)
		assert.False(t, cc.CancelRoot, "must not cancel another client's root turn")
		assert.Equal(t, []string{"c1"}, cc.ChildTargets)
		assert.True(t, cc.Disconnect)
	})

	t.Run("SessionDeleting rejects new prompt with ErrDeleting", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		m.Step(turn.EventSessionDeleting{})
		out := m.Step(turn.EventPromptBegin{RunID: "r1", Text: "hi"})
		assert.NotEmpty(t, out.Reason)
		rej, ok := findEffect[turn.EffectBeginRejected](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, rej.Err, turn.ErrDeleting)
	})
}

func TestLostRun(t *testing.T) {
	t.Run("StreamResumed starts TimerLostRunCheck only when !local && !ownEnded", func(t *testing.T) {
		// Local prompt: rejected.
		mLocal := turn.NewMachine(turn.Config{})
		mLocal.Step(turn.EventPromptBegin{RunID: "c1", Text: "/compact", Local: true})
		out := mLocal.Step(turn.EventStreamResumed{})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)

		// OwnEnded prompt (PhaseHeld): does not start TimerLostRunCheck and does not
		// rearm HoldQuiet early before catch-up completes.
		mHeld := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, mHeld, "r1", "hi")
		settlePromptToHeld(t, mHeld, "r1", "m1", turn.End{Reason: turn.StopEndTurn})
		mHeld.Step(turn.EventWorkChanged{Idle: true})
		mHeld.Step(turn.EventStreamEnded{})
		out = mHeld.Step(turn.EventStreamResumed{})
		_, hasLost := findTimer(out.Effects, turn.TimerLostRunCheck)
		assert.False(t, hasLost)
		_, hasQuiet := findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.False(t, hasQuiet)

		// Rearming happens when catch-up finishes and reports fresh work state.
		out = mHeld.Step(turn.EventWorkChanged{Idle: true, Relevant: true})
		_, hasQuiet = findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.True(t, hasQuiet)

		// Normal running prompt: schedules TimerLostRunCheck.
		mRun := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, mRun, "r1", "hi")
		out = mRun.Step(turn.EventStreamResumed{})
		_, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		assert.True(t, ok)
	})

	t.Run("busy reply or session event resets idle streak and quiet checks trigger confirm", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 2})
		startPostedPrompt(t, m, "r1", "hi")

		out := m.Step(turn.EventStreamResumed{})
		timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		// 1st idle reply (streak = 1 < 2).
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)
		assert.False(t, hasEffect[turn.EffectConfirmLostRun](out.Effects))

		// Busy reply resets streak to 0.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok = findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: true})
		timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		// 1st idle reply again (streak = 1), then relevant work event resets streak to 0.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok = findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)
		m.Step(turn.EventWorkChanged{Relevant: true})

		// Now 2 consecutive idle replies trigger EffectConfirmLostRun and close steers.
		for i := range 2 {
			out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
			chk, ok = findEffect[turn.EffectCheckLostRun](out.Effects)
			require.True(t, ok, "step %d", i)
			out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
			if i == 0 {
				timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
				require.True(t, ok)
				assert.False(t, hasEffect[turn.EffectConfirmLostRun](out.Effects))
			}
		}
		confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)
		assert.True(t, m.Snapshot().SteersClosed)

		// Unconfirmed result resets streak, reopens steers, and reschedules TimerLostRunCheck.
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: false})
		assert.NotEmpty(t, out.Reason)
		assert.False(t, m.Snapshot().SteersClosed)
		timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		// Two more idle checks -> confirm -> Confirmed: true emits EffectCancelLostRun,
		// and EventLostRunCancelResult{Cancelled: true} commits ErrRunLost.
		for i := range 2 {
			out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
			chk, ok = findEffect[turn.EffectCheckLostRun](out.Effects)
			require.True(t, ok)
			out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
			if i == 0 {
				timer, ok = findTimer(out.Effects, turn.TimerLostRunCheck)
				require.True(t, ok)
			}
		}
		confirm, ok = findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)

		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true, Stored: true})
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		cancelEff, ok := findEffect[turn.EffectCancelLostRun](out.Effects)
		require.True(t, ok)
		assert.True(t, cancelEff.Stored)
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		out = m.Step(turn.EventLostRunCancelResult{Fence: cancelEff.Fence, Cancelled: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, commit.End.Err, turn.ErrRunLost)
		assert.True(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
	})

	t.Run("unconfirmed lost run does not reopen steers if cancelled", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "hi")
		out := m.Step(turn.EventStreamResumed{})
		timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)

		// Cancel arrives while confirm is in flight.
		m.Step(turn.EventCancel{RootBusy: true})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.True(t, m.Snapshot().SteersClosed)

		// Late unconfirmed result must NOT reopen steers.
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: false})
		assert.NotEmpty(t, out.Reason)
		assert.True(t, m.Snapshot().SteersClosed)
	})

	t.Run("work change during confirmation invalidates fence before cancel is authorised", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "hi")
		out := m.Step(turn.EventStreamResumed{})
		timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)

		// Intervening relevant work advances WorkRev.
		m.Step(turn.EventWorkChanged{Relevant: true, RootBusy: true})

		// Confirmation with old WorkRev is rejected; no EffectCancelLostRun is emitted.
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		assert.Equal(t, "work_changed", out.Reason)
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		assert.False(t, hasEffect[turn.EffectCancelLostRun](out.Effects))
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
		assert.False(t, m.Snapshot().SteersClosed)
		_, hasTimer := findTimer(out.Effects, turn.TimerLostRunCheck)
		assert.True(t, hasTimer)
	})

	t.Run("failed cancel restarts lost run checks instead of failing prompt", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "hi")
		out := m.Step(turn.EventStreamResumed{})
		timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		cancelEff, ok := findEffect[turn.EffectCancelLostRun](out.Effects)
		require.True(t, ok)

		out = m.Step(turn.EventLostRunCancelResult{Fence: cancelEff.Fence, Cancelled: false})
		assert.Equal(t, turn.PhaseRunning, m.Phase())
		assert.False(t, m.Snapshot().SteersClosed)
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
		_, hasTimer := findTimer(out.Effects, turn.TimerLostRunCheck)
		assert.True(t, hasTimer)
	})

	t.Run("stored recovery during confirmation reopens steering in PhaseHeld", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "hi")
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		out := m.Step(turn.EventStreamResumed{})
		timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
		require.True(t, ok)

		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
		require.True(t, ok)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
		require.True(t, ok)
		assert.True(t, m.Snapshot().SteersClosed)

		// Stored catch-up settles the own run into PhaseHeld (busy child keeps it held).
		m.Step(turn.EventWorkChanged{Idle: false, RootBusy: true, BusyChildren: []string{"c1"}, Relevant: true})
		m.Step(turn.EventFinishRecorded{MessageID: "a1", End: turn.End{Reason: turn.StopEndTurn}})
		m.Step(turn.EventStoredSettled{MessageID: "a1"})
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.False(t, m.Snapshot().SteersClosed)
		assert.True(t, m.Steerable(true, false))

		// Subsequent Settled result from the worker is safely ignored and steering stays open.
		m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Settled: true})
		assert.False(t, m.Snapshot().SteersClosed)
		assert.True(t, m.Steerable(true, false))
	})

	t.Run("cancelled run_complete during EffectCancelLostRun waits for cancel result to distinguish ErrRunLost from StopCancelled", func(t *testing.T) {
		runToCancel := func(t *testing.T) (*turn.Machine, turn.EffectCancelLostRun) {
			t.Helper()
			m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
			startPostedPrompt(t, m, "r1", "hi")
			out := m.Step(turn.EventStreamResumed{})
			timer, ok := findTimer(out.Effects, turn.TimerLostRunCheck)
			require.True(t, ok)

			out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
			chk, ok := findEffect[turn.EffectCheckLostRun](out.Effects)
			require.True(t, ok)
			out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
			confirm, ok := findEffect[turn.EffectConfirmLostRun](out.Effects)
			require.True(t, ok)
			out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
			cancelEff, ok := findEffect[turn.EffectCancelLostRun](out.Effects)
			require.True(t, ok)
			return m, cancelEff
		}

		// Case 1: our lost-run cancel succeeds -> ErrRunLost.
		m1, cancelEff1 := runToCancel(t)
		out := m1.Step(turn.EventRunCompleted{RunID: "r1", Cancelled: true})
		assert.Equal(t, turn.PhaseRunning, m1.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		out = m1.Step(turn.EventLostRunCancelResult{Fence: cancelEff1.Fence, Cancelled: true})
		assert.Equal(t, turn.PhaseAnswering, m1.Phase())
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		require.ErrorIs(t, commit.End.Err, turn.ErrRunLost)

		// Case 2: another client cancelled the run and our lost-run cancel fails ->
		// retained completion settles normally with StopCancelled.
		m2, cancelEff2 := runToCancel(t)
		m2.Step(turn.EventRunCompleted{RunID: "r1", Cancelled: true})
		assert.Equal(t, turn.PhaseRunning, m2.Phase())

		m2.Step(turn.EventLostRunCancelResult{Fence: cancelEff2.Fence, Cancelled: false})
		assert.Equal(t, turn.PhaseHeld, m2.Phase())
		assert.Equal(t, turn.StopCancelled, m2.Snapshot().End.Reason)
	})
}

func TestAssessmentRegressions(t *testing.T) {
	t.Run("cancellation waits for retained busy children when own run settles after root idle", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "hi")
		gen := m.Snapshot().Gen

		out := m.Step(turn.EventCancel{Gen: gen, RootBusy: true, BusyChildren: []string{"child-1"}})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		cancelEff, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)

		// Root cancel finishes; child-1 is still busy.
		out = m.Step(turn.EventRootCancelDone{Fence: cancelEff.Fence, RootBusy: false, BusyChildren: []string{"child-1"}})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		// Own run settles now: child-1 is still busy, so machine MUST stay in PhaseCancelling.
		m.Step(turn.EventFinishRecorded{MessageID: "m1", End: turn.End{Reason: turn.StopCancelled}})
		out = m.Step(turn.EventRunCompleted{RunID: "r1", MessageID: "m1", Cancelled: true})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))

		// Once child-1 finishes, cancellation commits.
		out = m.Step(turn.EventWorkChanged{Idle: true, RootBusy: false, BusyChildren: nil, Relevant: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})

	t.Run("disconnect does not cancel root when held prompt with echo has RootOther", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "hi")
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		require.Equal(t, "u1", m.Snapshot().Echo)
		settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})

		// Another client sends a message in the shared session -> RootOther while echo remains set.
		m.Step(turn.EventUserMessage{MessageID: "u2", Text: "other client", Prompted: true})
		require.Equal(t, turn.RootOther, m.Snapshot().Root)
		require.Equal(t, "u1", m.Snapshot().Echo)

		out := m.Step(turn.EventDisconnect{Gen: m.Snapshot().Gen, RootBusy: true, BusyChildren: []string{"child-1"}})
		cc, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)
		assert.False(t, cc.CancelRoot)
		assert.Equal(t, []string{"child-1"}, cc.ChildTargets)
	})

	t.Run("prompt-scoped cancel, context cancel, disconnect, and hand-off reject stale gen", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "p1")
		gen1 := m.Snapshot().Gen
		m.Step(turn.EventHandOff{Gen: gen1})
		m.Step(turn.EventPromptFinished{Gen: gen1})

		startPostedPrompt(t, m, "r2", "p2")
		gen2 := m.Snapshot().Gen
		require.NotEqual(t, gen1, gen2)

		for _, ev := range []turn.Event{
			turn.EventContextCancelled{Gen: gen1},
			turn.EventCancel{Gen: gen1, RootBusy: true},
			turn.EventDisconnect{Gen: gen1, RootBusy: true},
			turn.EventHandOff{Gen: gen1},
		} {
			out := m.Step(ev)
			assert.Equal(t, "stale_prompt_gen", out.Reason)
			assert.Empty(t, out.Effects)
			assert.Equal(t, turn.PhaseRunning, m.Phase())
			assert.False(t, m.Snapshot().SteersClosed)
		}
	})

	t.Run("commitAnswer defers FlushAndAnswer while admitted steer POST is in flight", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{HoldLimitEnabled: true})
		startPostedPrompt(t, m, "r1", "hi")
		gen := m.Snapshot().Gen
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "hi", Prompted: true})
		m.Step(turn.EventWorkChanged{Idle: false, RootBusy: true, Relevant: true})
		settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})

		// Admit a steer POST (now posting == 1).
		out := m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 7, Text: "steer", RootBusy: true})
		dec, ok := findEffect[turn.EffectSteerDecision](out.Effects)
		require.True(t, ok)
		require.True(t, dec.Admitted)

		// Hand-off commits immediately, closes steers, emits EffectCommitAnswer,
		// but defers EffectFlushAndAnswer until steer drains.
		out = m.Step(turn.EventHandOff{Gen: gen})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, m.Snapshot().SteersClosed)
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
		assert.False(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
		_, hasSteerWait := findTimer(out.Effects, turn.TimerSteerWait)
		assert.True(t, hasSteerWait)

		// Once steer POST completes, EffectFlushAndAnswer is emitted.
		out = m.Step(turn.EventSteerSent{Gen: gen, SteerID: 7, Taken: true})
		assert.True(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
		assert.True(t, hasEffect[turn.EffectCancelTimer](out.Effects))
	})

	t.Run("retired prompt releases unclaimed child calls and post-commit calls stay unowned", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		m.Step(turn.EventPromptBegin{RunID: "r1", Text: "p1"})
		gen1 := m.Snapshot().Gen

		// Child call opens while P1 POST is pending.
		m.Step(turn.EventChildCallOpened{ToolCallID: "tc-unposted"})
		// P1 POST fails and retires without claiming tc-unposted.
		m.Step(turn.EventPromptFinished{Gen: gen1})

		// P2 posts and commits; it must claim tc-unposted.
		startPostedPrompt(t, m, "r2", "p2")
		gen2 := m.Snapshot().Gen
		out := m.Step(turn.EventHandOff{Gen: gen2})
		commit, ok := findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"tc-unposted"}, commit.ClaimedChildCalls)

		// A child call opened while P2 is already in PhaseAnswering must stay unowned
		// so P3 can claim it.
		m.Step(turn.EventChildCallOpened{ToolCallID: "tc-after-commit"})
		m.Step(turn.EventPromptFinished{Gen: gen2})

		startPostedPrompt(t, m, "r3", "p3")
		out = m.Step(turn.EventHandOff{Gen: m.Snapshot().Gen})
		commit, ok = findEffect[turn.EffectCommitAnswer](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"tc-after-commit"}, commit.ClaimedChildCalls)
	})

	t.Run("forgotten unread steers emit EffectForgetSteers", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "p1")
		gen := m.Snapshot().Gen
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "p1", Prompted: true})

		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 42, Text: "steer", RootBusy: true})
		m.Step(turn.EventSteerSent{Gen: gen, SteerID: 42, Taken: true})
		m.Step(turn.EventSteerDropped{Gen: gen})

		out := m.Step(turn.EventPromptFinished{Gen: gen})
		forgot, ok := findEffect[turn.EffectForgetSteers](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []uint64{42}, forgot.SteerIDs)
	})

	t.Run("explicit cancel waits for EventRootCancelDone and reconciles newly busy children", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "p1")
		settlePromptToHeld(t, m, "r1", "m1", turn.End{Reason: turn.StopEndTurn})
		gen := m.Snapshot().Gen

		// Own run ended, root idle, no busy children yet: EventCancel must NOT commit
		// ahead of root Cancel completion.
		out := m.Step(turn.EventCancel{Gen: gen, RootBusy: false, BusyChildren: nil})
		assert.Empty(t, out.Reason)
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
		cancelEff, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)

		// Child becomes busy while root cancel was in flight: EventRootCancelDone
		// reconciles child-late into cancelledKids, emits EffectCancelChildren, and keeps PhaseCancelling.
		out = m.Step(turn.EventRootCancelDone{Fence: cancelEff.Fence, RootBusy: false, BusyChildren: []string{"child-late"}})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.False(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
		cancelKids, ok := findEffect[turn.EffectCancelChildren](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"child-late"}, cancelKids.ChildTargets)

		// Once child-late stops, cancellation commits.
		out = m.Step(turn.EventWorkChanged{Idle: true, RootBusy: false, BusyChildren: nil, Relevant: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})

	t.Run("own run settlement during lost-run steer wait retires wait so returning POST arms hold quiet", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "p1")
		gen := m.Snapshot().Gen
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "p1", Prompted: true})
		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "s1", RootBusy: true})

		out := m.Step(turn.EventStreamResumed{})
		timer, _ := findTimer(out.Effects, turn.TimerLostRunCheck)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, _ := findEffect[turn.EffectCheckLostRun](out.Effects)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, _ := findEffect[turn.EffectConfirmLostRun](out.Effects)
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		_, hasSteerWait := findTimer(out.Effects, turn.TimerSteerWait)
		require.True(t, hasSteerWait)

		// Own run settles while steer POST is still in flight -> PhaseHeld + cancel TimerSteerWait + rebuild hold.
		m.Step(turn.EventWorkChanged{Idle: true})
		m.Step(turn.EventFinishRecorded{MessageID: "m1", End: turn.End{Reason: turn.StopEndTurn}})
		out = m.Step(turn.EventRunCompleted{RunID: "r1", MessageID: "m1"})
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.True(t, hasEffect[turn.EffectRebuildLostRunHold](out.Effects))
		cancelledSteerWait := false
		for _, eff := range out.Effects {
			if ct, ok := eff.(turn.EffectCancelTimer); ok && ct.Kind == turn.TimerSteerWait {
				cancelledSteerWait = true
			}
		}
		assert.True(t, cancelledSteerWait)

		// Steer POST returns -> must schedule TimerHoldQuiet, NOT TimerCancelGrace.
		out = m.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: true})
		_, hasQuiet := findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.True(t, hasQuiet)
		_, hasCancelGrace := findTimer(out.Effects, turn.TimerCancelGrace)
		assert.False(t, hasCancelGrace)
	})

	t.Run("expired steer wait does not skip wait for a newly admitted steer POST", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "p1")
		gen := m.Snapshot().Gen
		m.Step(turn.EventUserMessage{MessageID: "u1", Text: "p1", Prompted: true})
		m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 1, Text: "s1", RootBusy: true})

		out := m.Step(turn.EventStreamResumed{})
		timer, _ := findTimer(out.Effects, turn.TimerLostRunCheck)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, _ := findEffect[turn.EffectCheckLostRun](out.Effects)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, _ := findEffect[turn.EffectConfirmLostRun](out.Effects)
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		sw, ok := findTimer(out.Effects, turn.TimerSteerWait)
		require.True(t, ok)

		// Steer wait expires, lost-run cancel fails, steering reopens.
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerSteerWait, Fence: sw.Fence})
		cancelEff, ok := findEffect[turn.EffectCancelLostRun](out.Effects)
		require.True(t, ok)
		m.Step(turn.EventLostRunCancelResult{Fence: cancelEff.Fence, Cancelled: false})

		// First POST finishes, then a new steer POST #2 is admitted.
		m.Step(turn.EventSteerSent{Gen: gen, SteerID: 1, Taken: false})
		out = m.Step(turn.EventSteerBegin{TargetGen: gen, SteerID: 2, Text: "s2", RootBusy: true})
		dec, ok := findEffect[turn.EffectSteerDecision](out.Effects)
		require.True(t, ok)
		require.True(t, dec.Admitted)

		// Hand-off must defer EffectFlushAndAnswer and wait for POST #2.
		out = m.Step(turn.EventHandOff{Gen: gen})
		assert.False(t, hasEffect[turn.EffectFlushAndAnswer](out.Effects))
		_, hasWait := findTimer(out.Effects, turn.TimerSteerWait)
		assert.True(t, hasWait)
	})

	t.Run("AllowLostRunCancel rejects fence once WorkRev advances", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "p1")
		out := m.Step(turn.EventStreamResumed{})
		timer, _ := findTimer(out.Effects, turn.TimerLostRunCheck)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, _ := findEffect[turn.EffectCheckLostRun](out.Effects)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, _ := findEffect[turn.EffectConfirmLostRun](out.Effects)
		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		cancelEff, ok := findEffect[turn.EffectCancelLostRun](out.Effects)
		require.True(t, ok)

		assert.True(t, m.AllowLostRunCancel(cancelEff.Fence))

		// Relevant work advances WorkRev -> fence is no longer authorized.
		m.Step(turn.EventWorkChanged{Relevant: true, RootBusy: true})
		assert.False(t, m.AllowLostRunCancel(cancelEff.Fence))

		// Worker reports Cancelled: false -> machine restarts lost-run checks.
		out = m.Step(turn.EventLostRunCancelResult{Fence: cancelEff.Fence, Cancelled: false})
		_, hasNextCheck := findTimer(out.Effects, turn.TimerLostRunCheck)
		assert.True(t, hasNextCheck)
	})

	t.Run("explicit cancel settles retained cancelled run_complete from lost-run cancel", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "p1")
		gen := m.Snapshot().Gen
		out := m.Step(turn.EventStreamResumed{})
		timer, _ := findTimer(out.Effects, turn.TimerLostRunCheck)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, _ := findEffect[turn.EffectCheckLostRun](out.Effects)
		out = m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})
		confirm, _ := findEffect[turn.EffectConfirmLostRun](out.Effects)
		m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})

		// Cancelled run_complete without message ID arrives while lost-run cancel is pending.
		m.Step(turn.EventRunCompleted{RunID: "r1", Cancelled: true})
		require.False(t, m.Snapshot().OwnEnded)

		// Explicit cancel takes over and settles the retained completion.
		out = m.Step(turn.EventCancel{Gen: gen, RootBusy: false})
		assert.Equal(t, turn.PhaseCancelling, m.Phase())
		assert.True(t, m.Snapshot().OwnEnded)
		cancelEff, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)

		// Once root cancel returns, cancellation commits immediately without waiting for grace.
		out = m.Step(turn.EventRootCancelDone{Fence: cancelEff.Fence, RootBusy: false})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		assert.True(t, hasEffect[turn.EffectCommitAnswer](out.Effects))
	})

	t.Run("settlement during lost-run confirmation defers hold quiet until rebuild completes", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{LostRunQuietChecks: 1})
		startPostedPrompt(t, m, "r1", "p1")
		m.Step(turn.EventWorkChanged{Idle: true})
		out := m.Step(turn.EventStreamResumed{})
		timer, _ := findTimer(out.Effects, turn.TimerLostRunCheck)
		out = m.Step(turn.EventTimerFired{Kind: turn.TimerLostRunCheck, Fence: timer.Fence})
		chk, _ := findEffect[turn.EffectCheckLostRun](out.Effects)
		m.Step(turn.EventLostRunCheckResult{Fence: chk.Fence, Busy: false})

		// Own run settles while confirming: emits EffectRebuildLostRunHold and does NOT arm TimerHoldQuiet yet.
		m.Step(turn.EventFinishRecorded{MessageID: "m1", End: turn.End{Reason: turn.StopEndTurn}})
		out = m.Step(turn.EventRunCompleted{RunID: "r1", MessageID: "m1"})
		assert.Equal(t, turn.PhaseHeld, m.Phase())
		assert.True(t, hasEffect[turn.EffectRebuildLostRunHold](out.Effects))
		_, hasQuiet := findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.False(t, hasQuiet, "TimerHoldQuiet must wait for rebuildHold's EventWorkChanged")

		// Rebuild completes with idle work snapshot -> arms TimerHoldQuiet.
		out = m.Step(turn.EventWorkChanged{Idle: true, Relevant: true})
		_, hasQuiet = findTimer(out.Effects, turn.TimerHoldQuiet)
		assert.True(t, hasQuiet)
	})

	t.Run("newly busy held child during explicit cancel emits EffectCancelChildren on EventWorkChanged", func(t *testing.T) {
		m := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, m, "r1", "p1")
		gen := m.Snapshot().Gen

		out := m.Step(turn.EventCancel{Gen: gen, RootBusy: true, BusyChildren: nil})
		cancelEff, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)

		// Child becomes busy before root cancel returns.
		out = m.Step(turn.EventWorkChanged{RootBusy: true, BusyChildren: []string{"child-early"}, Relevant: true})
		kids, ok := findEffect[turn.EffectCancelChildren](out.Effects)
		require.True(t, ok)
		assert.Equal(t, []string{"child-early"}, kids.ChildTargets)

		// Root cancel returns with the same child still busy: deduplicated (no second EffectCancelChildren).
		out = m.Step(turn.EventRootCancelDone{Fence: cancelEff.Fence, RootBusy: false, BusyChildren: []string{"child-early"}})
		assert.False(t, hasEffect[turn.EffectCancelChildren](out.Effects))
	})
}
