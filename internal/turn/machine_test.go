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

		// OwnEnded prompt (PhaseHeld): rejected.
		mHeld := turn.NewMachine(turn.Config{})
		startPostedPrompt(t, mHeld, "r1", "hi")
		settlePromptToHeld(t, mHeld, "r1", "m1", turn.End{Reason: turn.StopEndTurn})
		out = mHeld.Step(turn.EventStreamResumed{})
		assert.NotEmpty(t, out.Reason)
		assert.Empty(t, out.Effects)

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

		// Two more idle checks -> confirm -> Confirmed: true emits EffectCancelCrush and commits ErrRunLost.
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

		out = m.Step(turn.EventLostRunConfirmResult{Fence: confirm.Fence, Confirmed: true})
		assert.Equal(t, turn.PhaseAnswering, m.Phase())
		cc, ok := findEffect[turn.EffectCancelCrush](out.Effects)
		require.True(t, ok)
		assert.True(t, cc.CancelRoot)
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
}
