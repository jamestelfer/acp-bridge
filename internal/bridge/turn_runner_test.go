package bridge

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/turn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTurnCoordinator struct {
	mu       sync.Mutex
	notifyCh chan struct{}
	pending  []turn.Effect
	events   []turn.Event
	onStep   func(ev turn.Event) turn.Outcome

	idle          bool
	waitingOn     string
	rootBusy      bool
	activeLookups int
	busyChildren  []string
}

func newStubTurnCoordinator(onStep func(ev turn.Event) turn.Outcome) *stubTurnCoordinator {
	return &stubTurnCoordinator{
		notifyCh: make(chan struct{}, 1),
		onStep:   onStep,
		idle:     true,
	}
}

func (c *stubTurnCoordinator) Step(ev turn.Event) turn.Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	if c.onStep != nil {
		return c.onStep(ev)
	}
	return turn.Outcome{}
}

func (c *stubTurnCoordinator) DrainEffects() []turn.Effect {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.pending
	c.pending = nil
	return out
}

func (c *stubTurnCoordinator) Notify() <-chan struct{} {
	return c.notifyCh
}

func (c *stubTurnCoordinator) WorkSnapshot() (idle bool, waitingOn string, rootBusy bool, activeLookups int, busyChildren []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.idle, c.waitingOn, c.rootBusy, c.activeLookups, append([]string(nil), c.busyChildren...)
}

func (c *stubTurnCoordinator) enqueue(effects ...turn.Effect) {
	c.mu.Lock()
	c.pending = append(c.pending, effects...)
	c.mu.Unlock()
	select {
	case c.notifyCh <- struct{}{}:
	default:
	}
}

func (c *stubTurnCoordinator) recordedEvents() []turn.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]turn.Event(nil), c.events...)
}

type stubTurnBackend struct {
	mu              sync.Mutex
	sessions        []string
	sessionBusyFn   func(ctx context.Context, sessionID string) (bool, error)
	cancelFn        func(ctx context.Context, sessionID string) error
	confirmLostFn   func(ctx context.Context) lostConfirmOutcome
	cancelLostRunFn func(ctx context.Context, stored bool) bool
	onDeletedFn     func()
	cancelledIDs    []string
	deletedCalls    int
}

func (b *stubTurnBackend) SessionBusy(ctx context.Context, sessionID string) (bool, error) {
	if b.sessionBusyFn != nil {
		return b.sessionBusyFn(ctx, sessionID)
	}
	return false, nil
}

func (b *stubTurnBackend) Cancel(ctx context.Context, sessionID string) error {
	b.mu.Lock()
	b.cancelledIDs = append(b.cancelledIDs, sessionID)
	b.mu.Unlock()
	if b.cancelFn != nil {
		return b.cancelFn(ctx, sessionID)
	}
	return nil
}

func (b *stubTurnBackend) BusySessions() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.sessions...)
}

func (b *stubTurnBackend) ConfirmLost(ctx context.Context) lostConfirmOutcome {
	if b.confirmLostFn != nil {
		return b.confirmLostFn(ctx)
	}
	return lostConfirmOutcome{}
}

func (b *stubTurnBackend) CancelLostRun(ctx context.Context, _ turn.Fence, stored bool) bool {
	if b.cancelLostRunFn != nil {
		return b.cancelLostRunFn(ctx, stored)
	}
	return true
}

func (b *stubTurnBackend) RebuildLostRunHold(context.Context) {}

func (b *stubTurnBackend) CancelTimeout(fallback time.Duration) time.Duration { return fallback }

func (b *stubTurnBackend) FinishCancel(error) {}

func (b *stubTurnBackend) OnRootCancelled() {}

func (b *stubTurnBackend) OnSessionDeleted() {
	b.mu.Lock()
	b.deletedCalls++
	fn := b.onDeletedFn
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *stubTurnBackend) cancelled() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.cancelledIDs...)
}

type stubTurnFlusher struct {
	flushFn func(ctx context.Context)
	calls   int
	mu      sync.Mutex
}

func (f *stubTurnFlusher) Flush(ctx context.Context) {
	f.mu.Lock()
	f.calls++
	fn := f.flushFn
	f.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

func (f *stubTurnFlusher) flushCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func testRunnerTiming() timing {
	tm := defaultTiming()
	tm.HoldLimit = 10 * time.Second
	return tm
}

func TestDrivePromptTimersExpireOnVirtualClock(t *testing.T) {
	t.Parallel()

	tm := testRunnerTiming()
	cases := []struct {
		name string
		kind turn.TimerKind
		dur  time.Duration
	}{
		{name: "finish_grace", kind: turn.TimerFinishGrace, dur: tm.FinishGrace},
		{name: "hold_quiet", kind: turn.TimerHoldQuiet, dur: tm.HoldQuiet},
		{name: "hold_limit", kind: turn.TimerHoldLimit, dur: tm.HoldLimit},
		{name: "cancel_grace", kind: turn.TimerCancelGrace, dur: tm.CancelGrace},
		{name: "steer_wait", kind: turn.TimerSteerWait, dur: tm.SteerWait},
		{name: "lost_run_check", kind: turn.TimerLostRunCheck, dur: tm.LostRunCheck},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				wantFence := turn.Fence{PromptGen: 7, WorkRev: 3, Attempt: 2}
				var fired turn.EventTimerFired
				var firedAt time.Duration
				start := time.Now()

				coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
					if tf, ok := ev.(turn.EventTimerFired); ok {
						fired = tf
						firedAt = time.Since(start)
						return turn.Outcome{
							Effects: []turn.Effect{
								turn.EffectFlushAndAnswer{
									Gen: 7,
									End: turn.End{Reason: turn.StopEndTurn},
								},
							},
						}
					}
					return turn.Outcome{}
				})
				coord.enqueue(turn.EffectScheduleTimer{Kind: tc.kind, Fence: wantFence})

				done := make(chan turn.End, 1)
				go func() {
					done <- drivePrompt(
						t.Context(),
						slog.New(slog.DiscardHandler),
						"root-sid",
						1,
						nil,
						tm,
						coord,
						&stubTurnBackend{},
						&stubTurnFlusher{},
					)
				}()

				synctest.Wait()
				time.Sleep(tc.dur - time.Nanosecond)
				synctest.Wait()
				select {
				case end := <-done:
					require.Failf(t, "timer fired early", "returned %+v before %v", end, tc.dur)
				default:
				}

				time.Sleep(time.Nanosecond)
				synctest.Wait()
				select {
				case end := <-done:
					assert.Equal(t, turn.StopEndTurn, end.Reason)
				default:
					require.Fail(t, "timer did not fire at expected virtual time")
				}

				assert.Equal(t, tc.kind, fired.Kind)
				assert.Equal(t, wantFence, fired.Fence)
				assert.Equal(t, tc.dur, firedAt)
			})
		})
	}
}

func TestDrivePromptCancelTimerPreventsFiring(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tm := testRunnerTiming()
		coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
			if _, ok := ev.(turn.EventTimerFired); ok {
				require.Fail(t, "cancelled timer should not fire")
			}
			return turn.Outcome{}
		})
		coord.enqueue(turn.EffectScheduleTimer{
			Kind:  turn.TimerHoldQuiet,
			Fence: turn.Fence{PromptGen: 1, WorkRev: 1},
		})

		done := make(chan turn.End, 1)
		go func() {
			done <- drivePrompt(
				t.Context(),
				slog.New(slog.DiscardHandler),
				"root-sid",
				1,
				nil,
				tm,
				coord,
				&stubTurnBackend{},
				&stubTurnFlusher{},
			)
		}()

		synctest.Wait()
		time.Sleep(tm.HoldQuiet / 2)
		coord.enqueue(turn.EffectCancelTimer{Kind: turn.TimerHoldQuiet})
		synctest.Wait()

		time.Sleep(tm.HoldQuiet * 2)
		synctest.Wait()
		assert.Empty(t, coord.recordedEvents())

		coord.enqueue(turn.EffectFlushAndAnswer{Gen: 1, End: turn.End{Reason: turn.StopEndTurn}})
		synctest.Wait()
		end := <-done
		assert.Equal(t, turn.StopEndTurn, end.Reason)
	})
}

func TestDrivePromptBusyCheckTimeoutAndLateReturn(t *testing.T) {
	t.Parallel()

	t.Run("hanging_session_busy_times_out_at_RestCheckWait", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			wantFence := turn.Fence{PromptGen: 2, WorkRev: 5, Attempt: 1}
			start := time.Now()
			var gotResult turn.EventBusyCheckResult
			var gotAt time.Duration
			var observedErr error

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if res, ok := ev.(turn.EventBusyCheckResult); ok {
					gotResult = res
					gotAt = time.Since(start)
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectFlushAndAnswer{Gen: 2, End: turn.End{Reason: turn.StopEndTurn}},
						},
					}
				}
				return turn.Outcome{}
			})
			coord.idle = true
			coord.waitingOn = "none"
			coord.rootBusy = false
			coord.activeLookups = 0
			coord.enqueue(turn.EffectRunBusyCheck{Fence: wantFence})

			be := &stubTurnBackend{
				sessions: []string{"root-sid", "child-1"},
				sessionBusyFn: func(ctx context.Context, _ string) (bool, error) {
					<-ctx.Done()
					observedErr = ctx.Err()
					return false, ctx.Err()
				},
			}

			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					t.Context(),
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					nil,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			synctest.Wait()
			time.Sleep(tm.RestCheckWait - time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
				require.Fail(t, "busy check timed out early")
			default:
			}

			time.Sleep(time.Millisecond)
			synctest.Wait()
			end := <-done

			assert.Equal(t, turn.StopEndTurn, end.Reason)
			assert.Equal(t, tm.RestCheckWait, gotAt)
			require.ErrorIs(t, observedErr, context.DeadlineExceeded)
			assert.Equal(t, wantFence, gotResult.Fence)
			assert.True(t, gotResult.Failed)
			assert.Empty(t, gotResult.BusyID)
			assert.True(t, gotResult.Idle)
			assert.Equal(t, "none", gotResult.WaitingOn)
		})
	})

	t.Run("late_return_after_hand_off_does_not_panic_or_leak", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			busyStarted := make(chan struct{})
			releaseBusy := make(chan struct{})

			coord := newStubTurnCoordinator(nil)
			coord.enqueue(turn.EffectRunBusyCheck{Fence: turn.Fence{PromptGen: 3, WorkRev: 1}})

			be := &stubTurnBackend{
				sessions: []string{"root-sid"},
				sessionBusyFn: func(_ context.Context, _ string) (bool, error) {
					close(busyStarted)
					<-releaseBusy
					return false, nil
				},
			}

			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					t.Context(),
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					nil,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			<-busyStarted
			// Hand-off arrives while SessionBusy is still blocked.
			coord.enqueue(turn.EffectFlushAndAnswer{Gen: 3, End: turn.End{Reason: turn.StopEndTurn}})
			synctest.Wait()

			end := <-done
			assert.Equal(t, turn.StopEndTurn, end.Reason)

			// Late return after drivePrompt exited must neither panic nor leak.
			close(releaseBusy)
			synctest.Wait()
			assert.Empty(t, coord.recordedEvents())
		})
	})

	t.Run("late_return_after_cancel_does_not_panic_or_leak", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			busyStarted := make(chan struct{})
			releaseBusy := make(chan struct{})

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if _, ok := ev.(turn.EventContextCancelled); ok {
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectFlushAndAnswer{Gen: 4, End: turn.End{Reason: turn.StopCancelled}},
						},
					}
				}
				return turn.Outcome{}
			})
			coord.enqueue(turn.EffectRunBusyCheck{Fence: turn.Fence{PromptGen: 4, WorkRev: 1}})

			be := &stubTurnBackend{
				sessions: []string{"root-sid"},
				sessionBusyFn: func(_ context.Context, _ string) (bool, error) {
					close(busyStarted)
					<-releaseBusy
					return true, nil
				},
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					ctx,
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					nil,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			<-busyStarted
			cancel()
			synctest.Wait()

			end := <-done
			assert.Equal(t, turn.StopCancelled, end.Reason)

			close(releaseBusy)
			synctest.Wait()
			assert.Len(t, coord.recordedEvents(), 1)
		})
	})
}

func TestDrivePromptLostRunEffects(t *testing.T) {
	t.Parallel()

	t.Run("check_lost_run_handles_deleted_session", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			wantFence := turn.Fence{PromptGen: 5, Attempt: 1}
			var got turn.EventLostRunCheckResult

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if res, ok := ev.(turn.EventLostRunCheckResult); ok {
					got = res
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectFlushAndAnswer{Gen: 5, End: turn.End{Err: turn.ErrClosed}},
						},
					}
				}
				return turn.Outcome{}
			})
			coord.enqueue(turn.EffectCheckLostRun{Fence: wantFence})

			be := &stubTurnBackend{
				sessionBusyFn: func(_ context.Context, _ string) (bool, error) {
					return false, crush.ErrNoSession
				},
			}

			end := drivePrompt(
				t.Context(),
				slog.New(slog.DiscardHandler),
				"root-sid",
				1,
				nil,
				tm,
				coord,
				be,
				&stubTurnFlusher{},
			)

			require.ErrorIs(t, end.Err, turn.ErrClosed)
			assert.Equal(t, wantFence, got.Fence)
			assert.True(t, got.Deleted)
			assert.Equal(t, 1, be.deletedCalls)
		})
	})

	t.Run("confirm_lost_run_feeds_result_back", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			wantFence := turn.Fence{PromptGen: 6, Attempt: 2}
			var got turn.EventLostRunConfirmResult

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if res, ok := ev.(turn.EventLostRunConfirmResult); ok {
					got = res
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectFlushAndAnswer{Gen: 6, End: turn.End{Err: turn.ErrRunLost}},
						},
					}
				}
				return turn.Outcome{}
			})
			coord.enqueue(turn.EffectConfirmLostRun{Fence: wantFence})

			be := &stubTurnBackend{
				confirmLostFn: func(_ context.Context) lostConfirmOutcome {
					return lostConfirmOutcome{confirmed: true, stored: true}
				},
			}

			end := drivePrompt(
				t.Context(),
				slog.New(slog.DiscardHandler),
				"root-sid",
				1,
				nil,
				tm,
				coord,
				be,
				&stubTurnFlusher{},
			)

			require.ErrorIs(t, end.Err, turn.ErrRunLost)
			assert.Equal(t, wantFence, got.Fence)
			assert.True(t, got.Confirmed)
			assert.False(t, got.Settled)
		})
	})
}

func TestDrivePromptCancelGraceStartsAfterSteerWait(t *testing.T) {
	t.Parallel()

	t.Run("cancel_grace_starts_after_steer_wait_expires", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			// SteerWait (3s) > CancelGrace (2s) so an early CancelGrace would be obvious.
			require.Greater(t, tm.SteerWait, tm.CancelGrace)

			start := time.Now()
			var steerWaitFiredAt time.Duration
			var cancelGraceFiredAt time.Duration

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				switch e := ev.(type) {
				case turn.EventContextCancelled:
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectWaitSteersSent{Fence: turn.Fence{PromptGen: 8, Attempt: 1}},
							turn.EffectScheduleTimer{
								Kind:  turn.TimerSteerWait,
								Fence: turn.Fence{PromptGen: 8, Attempt: 1},
							},
						},
					}
				case turn.EventTimerFired:
					switch e.Kind {
					case turn.TimerSteerWait:
						steerWaitFiredAt = time.Since(start)
						return turn.Outcome{
							Effects: []turn.Effect{
								turn.EffectScheduleTimer{
									Kind:  turn.TimerCancelGrace,
									Fence: turn.Fence{PromptGen: 8, Attempt: 2},
								},
								turn.EffectCancelCrush{
									Fence:      turn.Fence{PromptGen: 8, Attempt: 2},
									CancelRoot: true,
								},
							},
						}
					case turn.TimerCancelGrace:
						cancelGraceFiredAt = time.Since(start)
						return turn.Outcome{
							Effects: []turn.Effect{
								turn.EffectFlushAndAnswer{
									Gen: 8,
									End: turn.End{Reason: turn.StopCancelled},
								},
							},
						}
					}
				default:
				}
				return turn.Outcome{}
			})

			ctx, cancel := context.WithCancel(t.Context())
			be := &stubTurnBackend{}
			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					ctx,
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					nil,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			synctest.Wait()
			cancel()
			synctest.Wait()

			// Past CancelGrace, still inside SteerWait: must not finish yet.
			time.Sleep(tm.CancelGrace)
			synctest.Wait()
			select {
			case <-done:
				require.Fail(t, "prompt ended before SteerWait completed")
			default:
			}
			assert.Empty(t, be.cancelled())

			// Advance to SteerWait expiry: CancelCrush fires, CancelGrace starts.
			time.Sleep(tm.SteerWait - tm.CancelGrace)
			synctest.Wait()
			select {
			case <-done:
				require.Fail(t, "prompt ended before CancelGrace completed")
			default:
			}
			assert.Equal(t, tm.SteerWait, steerWaitFiredAt)
			assert.Equal(t, []string{"root-sid"}, be.cancelled())

			// Advance through CancelGrace: prompt finishes with StopCancelled.
			time.Sleep(tm.CancelGrace)
			synctest.Wait()
			end := <-done
			assert.Equal(t, turn.StopCancelled, end.Reason)
			assert.Equal(t, tm.SteerWait+tm.CancelGrace, cancelGraceFiredAt)
		})
	})

	t.Run("cancel_grace_starts_when_steer_finishes_early", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			start := time.Now()
			var cancelGraceFiredAt time.Duration

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				switch e := ev.(type) {
				case turn.EventContextCancelled:
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectWaitSteersSent{Fence: turn.Fence{PromptGen: 9, Attempt: 1}},
							turn.EffectScheduleTimer{
								Kind:  turn.TimerSteerWait,
								Fence: turn.Fence{PromptGen: 9, Attempt: 1},
							},
						},
					}
				case turn.EventTimerFired:
					if e.Kind == turn.TimerSteerWait {
						require.Fail(t, "TimerSteerWait should have been cancelled when steer finished")
					}
					if e.Kind == turn.TimerCancelGrace {
						cancelGraceFiredAt = time.Since(start)
						return turn.Outcome{
							Effects: []turn.Effect{
								turn.EffectFlushAndAnswer{
									Gen: 9,
									End: turn.End{Reason: turn.StopCancelled},
								},
							},
						}
					}
				default:
				}
				return turn.Outcome{}
			})

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					ctx,
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					nil,
					tm,
					coord,
					&stubTurnBackend{},
					&stubTurnFlusher{},
				)
			}()

			synctest.Wait()
			cancel()
			synctest.Wait()

			// Steer POST finishes after 1.5s: coordinator cancels SteerWait (original
			// deadline at 3s) and starts CancelGrace (fires at 3.5s), so the runner
			// stays alive past SteerWait's original deadline and proves cancellation.
			steerDoneAt := 1500 * time.Millisecond
			time.Sleep(steerDoneAt)
			coord.enqueue(
				turn.EffectCancelTimer{Kind: turn.TimerSteerWait},
				turn.EffectScheduleTimer{
					Kind:  turn.TimerCancelGrace,
					Fence: turn.Fence{PromptGen: 9, Attempt: 2},
				},
			)
			synctest.Wait()

			time.Sleep(tm.CancelGrace - time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
				require.Fail(t, "CancelGrace fired early")
			default:
			}

			time.Sleep(time.Millisecond)
			synctest.Wait()
			end := <-done
			assert.Equal(t, turn.StopCancelled, end.Reason)
			assert.Equal(t, steerDoneAt+tm.CancelGrace, cancelGraceFiredAt)
			for _, ev := range coord.recordedEvents() {
				if tf, ok := ev.(turn.EventTimerFired); ok {
					assert.NotEqual(t, turn.TimerSteerWait, tf.Kind, "cancelled SteerWait must not fire")
				}
			}
		})
	})
}

func TestDrivePromptDisconnectCancel(t *testing.T) {
	t.Parallel()

	t.Run("cancels_only_owned_targets_and_returns_immediately", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			var gotDisconnect turn.EventDisconnect

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if d, ok := ev.(turn.EventDisconnect); ok {
					gotDisconnect = d
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectCancelCrush{
								Fence:        turn.Fence{PromptGen: 10},
								CancelRoot:   false, // e.g. root belongs to another client
								ChildTargets: []string{"child-1", "child-2"},
								Disconnect:   true,
							},
							turn.EffectFlushAndAnswer{
								Gen: 10,
								End: turn.End{Reason: turn.StopCancelled},
							},
						},
					}
				}
				return turn.Outcome{}
			})
			coord.rootBusy = true
			coord.busyChildren = []string{"child-1", "child-2"}

			be := &stubTurnBackend{}
			connDone := make(chan struct{})
			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					t.Context(),
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					connDone,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			synctest.Wait()
			start := time.Now()
			close(connDone)
			synctest.Wait()

			end := <-done
			assert.Equal(t, turn.StopCancelled, end.Reason)
			assert.Zero(t, time.Since(start))
			assert.True(t, gotDisconnect.RootBusy)
			assert.Equal(t, []string{"child-1", "child-2"}, gotDisconnect.BusyChildren)
			assert.Equal(t, []string{"child-1", "child-2"}, be.cancelled())
		})
	})

	t.Run("disconnect_cancel_bounded_by_CleanupWait", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			tm := testRunnerTiming()
			var cancelErr error

			coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
				if _, ok := ev.(turn.EventDisconnect); ok {
					return turn.Outcome{
						Effects: []turn.Effect{
							turn.EffectCancelCrush{
								Fence:        turn.Fence{PromptGen: 11},
								CancelRoot:   true,
								ChildTargets: []string{"child-1"},
								Disconnect:   true,
							},
							turn.EffectFlushAndAnswer{
								Gen: 11,
								End: turn.End{Reason: turn.StopCancelled},
							},
						},
					}
				}
				return turn.Outcome{}
			})

			be := &stubTurnBackend{
				cancelFn: func(ctx context.Context, _ string) error {
					<-ctx.Done()
					cancelErr = ctx.Err()
					return ctx.Err()
				},
			}

			connDone := make(chan struct{})
			done := make(chan turn.End, 1)
			go func() {
				done <- drivePrompt(
					t.Context(),
					slog.New(slog.DiscardHandler),
					"root-sid",
					1,
					connDone,
					tm,
					coord,
					be,
					&stubTurnFlusher{},
				)
			}()

			synctest.Wait()
			start := time.Now()
			close(connDone)
			synctest.Wait()

			time.Sleep(tm.CleanupWait - time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
				require.Fail(t, "disconnect cancel returned before CleanupWait elapsed")
			default:
			}

			time.Sleep(time.Millisecond)
			synctest.Wait()
			end := <-done

			assert.Equal(t, turn.StopCancelled, end.Reason)
			assert.Equal(t, tm.CleanupWait, time.Since(start))
			require.ErrorIs(t, cancelErr, context.DeadlineExceeded)
			assert.Equal(t, []string{"root-sid", "child-1"}, be.cancelled())
		})
	})
}

func TestDrivePromptFlushAndAnswerRunsOutsideLocksEvenWhenCancelled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tm := testRunnerTiming()
		flushStarted := make(chan struct{})
		releaseFlush := make(chan struct{})
		var flushCtxErr error
		var lockFreeDuringFlush bool

		coord := newStubTurnCoordinator(func(ev turn.Event) turn.Outcome {
			if _, ok := ev.(turn.EventContextCancelled); ok {
				return turn.Outcome{
					Effects: []turn.Effect{
						turn.EffectFlushAndAnswer{
							Gen: 12,
							End: turn.End{Reason: turn.StopCancelled},
						},
					},
				}
			}
			return turn.Outcome{}
		})

		flusher := &stubTurnFlusher{
			flushFn: func(ctx context.Context) {
				flushCtxErr = ctx.Err()
				// Verify coordinator lock is not held while Flush runs.
				lockFreeDuringFlush = coord.mu.TryLock()
				if lockFreeDuringFlush {
					coord.mu.Unlock()
				}
				close(flushStarted)
				<-releaseFlush
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan turn.End, 1)
		go func() {
			done <- drivePrompt(
				ctx,
				slog.New(slog.DiscardHandler),
				"root-sid",
				1,
				nil,
				tm,
				coord,
				&stubTurnBackend{},
				flusher,
			)
		}()

		synctest.Wait()
		cancel()
		<-flushStarted
		synctest.Wait()

		// drivePrompt must wait for Flush to complete before returning.
		select {
		case <-done:
			require.Fail(t, "drivePrompt returned before Flush finished")
		default:
		}

		close(releaseFlush)
		synctest.Wait()

		end := <-done
		assert.Equal(t, turn.StopCancelled, end.Reason)
		assert.Equal(t, 1, flusher.flushCalls())
		require.NoError(t, flushCtxErr)
		assert.True(t, lockFreeDuringFlush)
	})
}
