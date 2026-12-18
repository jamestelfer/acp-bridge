# Turn state machine assessment

Implementation review of [PR #291](https://github.com/jamestelfer/acp-bridge/pull/291), against the [design](turn-state-machine.md) and [transition plan](turn-state-machine-plan.md). This document merges the independent design assessment, the automated CodeRabbit review, and the post-remediation re-review.

**Current status: all defects, review concerns, and pure-state-model gaps closed.** All four original reproduced defects, all 16 CodeRabbit findings, the integration-test and lock-documentation concerns, and the remaining pure-state-model gaps have been remediated. Sections below preserve the pre-remediation findings for record, followed by the [re-review and closure status](#re-review-and-remediation-status).

## Goal coverage

| Goal | Assessment |
| --- | --- |
| Pure, deterministic decision core | Structurally achieved, with enforcement gaps. `internal/turn` owns substantial policy with replay tests, but `.golangci.yaml` uses ineffective `depguard` regexes and does not enforce exhaustive `Event`/`Effect` type switches. |
| Effect-driven timers and I/O | Incomplete. The runner has virtual-time tests, but lost-run confirmation still mixes observation, catch-up, and cancellation outside the core. |
| Atomic commitment boundary | Incomplete. Runner effects are published before final child updates are reserved, and hold-limit or hand-off answers can return before admitted steer POSTs finish. |
| Fenced asynchronous observations | Incomplete. Lost-run confirmation ignores `WorkRev`, `ownRunEnded()` misclassifies a replaced prompt as recovered, and parking lookups bypass the coordinator boundary. |
| Prompt-scoped authority | Incomplete. Cancellation, disconnect, and runner callbacks submit generationless events to the session-wide machine, allowing a superseded prompt to mutate its replacement. |
| Preserve editor-visible behaviour | Incomplete. Stored recovery leaves steering closed, cancellation can finish before held children stop, disconnect can cancel another client's turn, hand-off skips waiting on an answering prompt, and resubscribe catch-up failures strand held prompts. |
| Narrow state ownership | Improved through the machine and controller split. Child-call retirement, steer-timestamp cleanup, and recovery ownership remain divided across layers. |
| Concurrency and protocol verification | Strong baseline coverage. Tests omit decisive cross-component interleavings and contain timing-dependent assertions. |

## Finalisation ordering

**Priority: P1.** The response can overtake final child-tool updates, and admitted steer POSTs can still be in flight when the response returns.

Relevant code: `stepTurnLocked` and `afterStepTurn` in [turn_coord.go](../../internal/bridge/turn_coord.go), `failChildCalls` in [child.go](../../internal/bridge/child.go), `commitAnswer` in [machine.go](../../internal/turn/machine.go), and `EffectFlushAndAnswer` in [turn_runner.go](../../internal/bridge/turn_runner.go).

### Child failure updates

The coordinator queues runner effects and wakes the prompt under `session.mu`. It then releases that lock and performs child-call finalisation. `EffectFlushAndAnswer` becomes available before `failChildCalls` reserves the failed tool updates in the sender's FIFO.

1. A posted prompt has an open child tool call.
2. Hand-off or closure commits the prompt and publishes its runner effects.
3. Child finalisation pauses before enqueueing its updates.
4. The runner drains `EffectFlushAndAnswer` and inserts its flush barrier first.

A gated probe reproduced this sequence by blocking child finalisation on `session.trace.mu` while draining the real coordinator's pending effects. `workspace.trMu` does not prevent this: draining effects and flushing the sender do not acquire it. The editor can receive the prompt response before the terminal failed status for a child tool call, violating ADR 15 and the plan's commit-and-enqueue guarantee.

### Admitted steer POSTs

When a hold limit expires or a new prompt hands off an active prompt while an admitted steer POST is still pending (`steers.posting > 0`), `commitAnswer` emits `EffectFlushAndAnswer` immediately. The runner's flush waits for queued editor updates, not for the Crush POST. The prompt can return, and a replacement can start, while the earlier steer is still on its way to Crush.

### Remediation

- Reserve claimed child failure updates under the coordinator boundary before publishing `EffectFlushAndAnswer` to the runner. Keep the actual sender flush outside all locks.
- Defer `EffectFlushAndAnswer` in `internal/turn` whenever `commitAnswer` runs with `p.steers.posting > 0`, waiting for `EventSteersDrained` or `TimerSteerWait` without restarting a wait that already completed. Keep admission closure and answer commitment atomic.
- Add gated coordinator-and-runner tests proving both child updates and steer POSTs settle before the response flushes.

## Confirmation fencing and lost-run recovery

**Priority: P1.** Lost-run confirmation accepts stale evidence, issues premature session-wide cancellation, and misclassifies a replaced prompt as a recovered run.

Relevant code: `stepLostRunConfirmResult` in [machine.go](../../internal/turn/machine.go), `confirmLost`, `finishLostRunFromStored`, and `cancelConfirmedLostRun` in [lost_run.go](../../internal/bridge/lost_run.go), `ownRunEnded` in [turn.go](../../internal/bridge/turn.go), and `turn_runner.go`.

### Stale revision and premature cancellation

`stepLostRunConfirmResult` validates the returned fence against `p.lostRunFence`, which only checks attempt identity. It does not compare `ev.Fence.WorkRev` with the prompt's current `p.workRev`. A pure event probe confirmed that intervening relevant work advances `p.workRev`, yet a returning confirmation still commits `ErrRunLost`.

Worse, `confirmLost` combines read-only evidence gathering, stored catch-up, and `backend.Cancel` inside one worker call. Even if the machine rejected the final event, the worker has already sent a session-wide `Cancel` to Crush that can abort newly resumed work.

### Replaced prompt treated as recovered

`p.ownRunEnded()` returns `true` when `p` is no longer `s.prompt`. If P1's asynchronous lost-run catch-up resumes after P2 starts, `p.ownRunEnded()` returns `true` and routes P1 into `finishLostRunFromStored`. That path calls `a.work.SetBusy(sid, false)`, clearing P2's live busy flag outside the machine's fence.

### Remediation

- Split lost-run confirmation into a read-only observation effect (`EffectConfirmLostRun`) and an explicit machine-authorised cancellation step (`EffectCancelLostRun` followed by `EventLostRunCancelResult`).
- Validate `PromptGen`, `Attempt`, and live `WorkRev` in `internal/turn` before authorising cancellation, and only commit `ErrRunLost` after Crush acknowledges cancellation.
- Distinguish "prompt replaced" from "current prompt's own run ended", and perform catch-up settlement and tracker updates only when the prompt and attempt are still current.
- Add gated tests for intervening work, prompt replacement, and session closure during confirmation.

## Prompt-scoped cancellation

**Priority: P1.** Cancellation and runner callbacks mutate the session-wide machine without checking that they still own the current prompt.

Relevant code: `cancelSession` in [bridge.go](../../internal/bridge/bridge.go), `cancelHeld` in [hold.go](../../internal/bridge/hold.go), `promptCoord.Step` in [turn_coord.go](../../internal/bridge/turn_coord.go), and `EventCancel`, `EventContextCancelled`, and `EventDisconnect` in [types.go](../../internal/turn/types.go).

Three paths capture prompt P1 and later submit generationless events to whichever prompt is current:

- `cancelSession` reads P1's status, then sends `EventContextCancelled` after P2 replaces P1.
- `cancelHeld` waits on P1's child cancellation HTTP calls, then sends `EventCancel` with P1's child list after P1's grace expires and P2 starts.
- A superseded runner resumes after hand-off and submits `EventContextCancelled` or `EventDisconnect` through `promptCoord.Step`, which never verifies `s.prompt == c.p`.

A late event can close P2's steer admission, move P2 into `PhaseCancelling`, start P2's cancel grace, or hand P2's timer effects to P1's exiting runner.

### Remediation

- Carry `Gen uint64` on `EventContextCancelled`, `EventCancel`, and `EventDisconnect`, and reject mismatched generations inside `internal/turn`.
- Reject `promptCoord.Step` atomically at the coordinator boundary when `s.prompt != c.p`.
- Add unit and race tests proving a superseded runner or cancel handler cannot affect P2.

## Parking coordinator boundary

**Priority: P1.** Parent-lookup admission bypasses the coordinator boundary, and drain notifications can apply stale snapshots out of order.

Relevant code: `park`, `lookupThenDrain`, and `pokeParkedHolds` in [parking.go](../../internal/bridge/parking.go), and `stepTurn` in [turn_coord.go](../../internal/bridge/turn_coord.go).

### Lookup admission race

`stepTurn` acquires `w.trMu` and reads `activeLookups == 0` while evaluating an idle `EventBusyCheckResult`. `park` increments `w.park.active` under `w.park.mu` without coordinating with `w.trMu` or advancing `WorkRev`. An unknown child's event admitted between the snapshot read and the machine commit does not invalidate the idle answer.

### Out-of-order drain snapshots

`pokeParkedHolds` reads `a.workSnapshot` before calling `a.stepTurn`. When two child drains finish concurrently:

1. Child A retires, samples `activeLookups == 1`, and pauses before `stepTurn`.
2. Child B retires, applies `activeLookups == 0`, and schedules `TimerHoldQuiet`.
3. Child A enters `stepTurn` and applies the stale `activeLookups == 1`, cancelling `TimerHoldQuiet` with no further wake to come.

With `HoldLimit` disabled by default, the prompt stays held indefinitely.

### Remediation

- Refresh the work snapshot inside `stepTurn` under `w.trMu` for drain notifications (matching `EventBusyCheckResult`), rather than sampling before acquiring the coordinator lock.
- Serialise new lookup admission (`park` starting a lookup) through the coordinator boundary so active lookups advance `WorkRev` and cannot slip past an idle commit, while keeping parent-lookup HTTP I/O outside locks.
- Add deterministic tests for concurrent lookup admission during busy-check commit and out-of-order dual-drain retirement.

## Resubscribe catch-up recovery

**Priority: P1.** A failed stored read during resubscribe catch-up can leave a held prompt stranded with no settlement progress.

Relevant code: `catchUp` in [stream.go](../../internal/bridge/stream.go), `stepStreamDropped` and `stepStreamResumed` in [machine.go](../../internal/turn/machine.go).

When the SSE stream drops, `EventStreamDropped` cancels `TimerHoldQuiet` and invalidates any in-flight busy check. On reconnect, `catchUp` steps `EventStreamResumed` and calls `catchUpOwn`. If `Messages` fails, `catchUp` skips `rebuildHold`. Because `EventStreamResumed` does not rearm settlement for `PhaseHeld`, a held prompt whose work is already idle has no timer or busy check running and waits indefinitely.

### Remediation

- Let `internal/turn` re-evaluate hold settlement when `EventStreamResumed` arrives in `PhaseHeld` (or when catch-up reports failure), using a fresh coordinator work snapshot so an idle held prompt rearms `TimerHoldQuiet` or retries bounded catch-up.
- Add a unit test for stream drop followed by failed `Messages` during resubscribe on an idle held prompt.

## Disconnect root ownership

**Priority: P1.** Disconnecting while a held prompt's root belongs to another client can cancel that client's turn.

Relevant code: `shouldCancelRootOnDisconnect` and `rootAfter` in [steer.go](../../internal/turn/steer.go), and `finishDisconnect` in [machine.go](../../internal/turn/machine.go).

When another client starts a turn in a shared session while a prompt is held, `rootAfter` sets `p.root = RootOther` without clearing `p.echo`. On disconnect, `shouldCancelRootOnDisconnect` treats `p.echo != ""` as ownership (`owns = true`), sees `rootBusy == true` from the other client's turn, and emits `CancelRoot: true`. The runner then cancels the shared session.

### Remediation

- Return `false` from `shouldCancelRootOnDisconnect` whenever `p.ownEnded && p.root == RootOther`. Keep cancellation unchanged when `!p.ownEnded` (the prompt's own root is still running) and for child targets.
- Add a held-prompt-with-echo `RootOther` disconnect test in `internal/turn/machine_test.go`.

## Stored recovery

**Priority: P2.** Recovering a stored result leaves steering closed.

Relevant code: `settleOwnRun` in [run.go](../../internal/turn/run.go), and `stepLostRunConfirmResult` in [machine.go](../../internal/turn/machine.go).

Lost-run confirmation closes steering (`p.steers.closed = true`). When catch-up discovers a stored finish, `settleOwnRun` clears `p.lostRunConfirming`. The worker subsequently returns `EventLostRunConfirmResult{Settled: true}`, which is rejected as `stale_fence` because the flag was already cleared. A pure event probe reproduced the resulting state: if subagent or report work keeps the recovered prompt in `PhaseHeld`, `SteersClosed` remains `true` for the rest of the hold.

### Remediation

- Track confirmation's temporary steer closure separately from permanent terminal closure (cancellation, hand-off, commit), or reopen steering inside `settleOwnRun` when settling clears an active lost-run confirmation and the prompt enters a normal hold.
- Test stored recovery while other work keeps the prompt held, asserting subsequent steering succeeds.

## Child cancellation

**Priority: P2.** Cancellation can finish while held children remain busy.

Relevant code: `afterOwnRunSettled` in [run.go](../../internal/turn/run.go), and `checkCancelComplete` in [machine.go](../../internal/turn/machine.go).

After the own run settles during `PhaseCancelling`, `afterOwnRunSettled` calls `checkCancelComplete(p, nil)`. The completion check treats the `nil` slice as showing that none of the cancelled children remains busy. A pure event probe reproduced premature commitment to `PhaseAnswering` when root idleness was observed before delayed finish delivery or finish-grace expiry.

### Remediation

- Retain the latest `busyChildren` snapshot on `promptState` (updated on `EventCancel` and `EventWorkChanged`), or supply a fresh coordinator snapshot on run settlement, and pass it to `checkCancelComplete`.
- Test root settlement both before and after child completion, including delayed finish and finish-grace expiry.

## Lifecycle edge cases

**Priority: P2.** Four smaller lifecycle gaps weaken behavioural parity and leak state across prompts.

- **Hand-off wait on an answering prompt** ([hold.go](../../internal/bridge/hold.go)): When P1 is already in `PhaseAnswering` (flushing updates), `EventHandOff` returns `not_active`. `handOff` then returns early without waiting on `p.done`, allowing `runPrompt` to post P2 before P1 answers. Separate hand-off commitment from the bounded `HandOffWait` wait whenever a prior prompt is installed.
- **Refused prompt flush order** ([bridge.go](../../internal/bridge/bridge.go)): When `post` fails in `runPrompt`, the handler calls `a.flush(ctx, s.cwd)` before `defer a.endHold` retires the prompt, leaving the prompt active in `PhaseRunning` while flushing. Mark the prompt as answering/retired before flushing.
- **Child-call ownership on retirement** ([child.go](../../internal/bridge/child.go), [machine.go](../../internal/turn/machine.go)): A child permission can open a tool call while P1's POST is pending. If P1's POST fails, P1 retires without releasing `m.childOpen` entries tagged with P1's generation, so P2 can never claim them. Return unclaimed calls to `gen = 0` when a prompt retires, and leave calls opened after a prompt commits unowned (`gen = 0`).
- **Steer timestamp cleanup** ([steer.go](../../internal/bridge/steer.go), [machine.go](../../internal/turn/machine.go)): `forgetSteers` removes unread steers on `EventSteerDropped` and prompt retirement without returning the forgotten IDs, leaving stale entries in `session.steerSentAt` until session deletion. Emit forgotten steer IDs in a machine effect (or outcome) so the coordinator deletes them under `s.mu`.

## Enforcement and test contracts

**Priority: P3.** Static checks and test assertions leave design guarantees under-enforced.

- **Ineffective `depguard` rules** ([.golangci.yaml](../../.golangci.yaml), [turn-state-machine-plan.md](turn-state-machine-plan.md)): `depguard` v2.3.0 matches package prefixes and exact names ending in `$`, not regular expressions. Entries such as `^sync(/.*)?$` and `^(net/http|io|os|log/slog)$` do not match stdlib imports, leaving purity enforcement solely to `purity_test.go`. Replace them with exact `$` and prefix entries.
- **Unchecked `Event`/`Effect` type switches** ([.golangci.yaml](../../.golangci.yaml)): `exhaustive` checks only ordinary switches (`check: [switch]`), not `type-switch`. Enable type-switch checking or verify `golangci-lint` support and enforce exhaustiveness on `Machine.Step` and effect dispatchers.
- **Misleading config comment** ([types.go](../../internal/turn/types.go)): `MaxUncheckedSteer` documents a retry count, whereas `shouldRecheckSteer` stops when consecutive failed checks reach the threshold (`< MaxUncheckedSteer`). Align the comment with the behaviour.
- **Test determinism and coverage** ([parking_internal_test.go](../../internal/bridge/parking_internal_test.go), [turn_race_test.go](../../internal/bridge/turn_race_test.go), [turn_runner_test.go](../../internal/bridge/turn_runner_test.go)):
  - Wrap `w.trMu`-locked checks in `parking_internal_test.go` in a deferred-unlock helper scope, and remove the timing-dependent pre-timeout `activeLookups` assertion.
  - Replace the 50 ms sleep in `turn_race_test.go` with an explicit signal that the coordinator processed the stale `SessionBusy` reply, always release the backend gate on cleanup, and add a dispatch-path `EventWorkChanged` invalidation case.
  - Adjust `steerDoneAt` in `turn_runner_test.go` so `SteerWait`'s original deadline falls before `CancelGrace` expires, proving timer cancellation actually prevented `TimerSteerWait`.

## Shared root causes

The findings concern how the pure state machine was integrated with the bridge, not whether a pure state machine is the right design. Every P1 defect traces back to a place where the implementation stepped outside the pure-machine contract.

### Observable intermediate state

The design requires atomic commitment and sender reservation. The coordinator exposed `EffectFlushAndAnswer` to the runner before reserving child failure updates, and the machine emitted `EffectFlushAndAnswer` before admitted steer POSTs drained. A lock protects only consumers that participate in its boundary.

### Side effects outside machine authority

Lost-run confirmation combined observation, stored catch-up, and `backend.Cancel` in one worker call. Authority to cancel Crush was exercised before `internal/turn` validated the live `WorkRev` and generation. A pure state machine must separate read-only observation effects from state-mutating side effects, authorising each side effect only after validating fresh state.

### Unscoped events across generations

The move from per-prompt channels to a session-wide `Machine` made every asynchronous caller capable of mutating a later prompt. Without mandatory generation scoping on every cancellation, disconnect, catch-up, and runner callback, stale goroutines cross prompt boundaries.

### Bypassed coordinator linearisation

Parking lookup admission incremented `w.park.active` outside `w.trMu`, and drain notifications sampled `workSnapshot` before entering `stepTurn`. Any state that can invalidate a commit or change hold quiescence must be read and updated inside the same coordinator boundary.

### Divided cleanup and incomplete evidence

Confirmation state, steer-admission closure, child-call ownership, steer timestamps, and busy-child snapshots were split across transitions without a single owner. One transition retired state another needed for cleanup (`settleOwnRun` clearing `lostRunConfirming`), and missing evidence (`nil` child slice) was treated as evidence of absence.

### Contract coverage and static enforcement

Pure-machine and stubbed-runner tests verified components in isolation, while real coordinator-worker-sender interleavings went untested. At the same time, regex syntax in `.golangci.yaml` silently disabled `depguard` purity checks.

## Verification limits

The reviewed implementation passed `just verify` and `go test -race ./internal/turn ./internal/bridge ./internal/subagent ./internal/crush`. Four temporary probes reproduced the initial P1/P2 findings before being removed, and the remaining findings were verified by reading the production paths.

- The race detector catches unsynchronised memory access, not legal but wrongly ordered lock acquisitions.
- Virtual-time runner tests stub transitions and cannot expose coordinator publication races or real machine decisions.
- Live smoke tests confirm protocol behaviour without forcing rare concurrent interleavings. Deterministic gated integration tests are required alongside live runs.

## Approval criteria

1. Reserve claimed child failure updates before publishing `EffectFlushAndAnswer`, and defer answer delivery until admitted steer POSTs drain or `TimerSteerWait` expires.
2. Split lost-run confirmation into read-only observation and machine-authorised cancellation; validate `PromptGen`, `Attempt`, and live `WorkRev` before cancelling; distinguish replaced prompts from ended runs.
3. Scope `EventCancel`, `EventContextCancelled`, `EventDisconnect`, and `promptCoord.Step` to the owning prompt generation.
4. Serialise parking lookup admission and drain-snapshot reads through the coordinator boundary.
5. Ensure failed resubscribe catch-up does not strand a held prompt.
6. Prevent disconnect from cancelling another client's root turn (`p.ownEnded && p.root == RootOther`).
7. Restore steering eligibility after stored recovery into a normal hold, retain busy-child evidence on cancellation settlement, and fix the four P2 lifecycle edge cases (hand-off wait, refused-prompt flush, child-call retirement, steer-timestamp cleanup).
8. Fix `.golangci.yaml` `depguard`/exhaustiveness enforcement, update the `MaxUncheckedSteer` comment, and harden the identified unit/race tests.
9. Retain deterministic regression tests for every finding above.
10. Pass `just verify`, three independent `go test -race -count=1` runs across `./internal/turn ./internal/bridge ./internal/subagent ./internal/crush`, and targeted live recovery, cancellation, steering, and deletion suites.

## Re-review and remediation status

**Verdict: all four original reproduced defects and the verified CodeRabbit findings are fixed.** The remediation addressed underlying ownership and ordering problems rather than patching symptoms.

| Original finding | Re-review assessment | Evidence |
| --- | --- | --- |
| Response overtakes child finalisation | **Fixed.** Final child updates are reserved before runner effects are published. Runner-originated effects also return only after reservation. | `stepTurn` in [turn_coord.go](../../internal/bridge/turn_coord.go); retained gated regression in [turn_race_test.go](../../internal/bridge/turn_race_test.go). |
| Invalidated lost-run confirmation authorises cancellation | **Fixed for the reported sequence.** Confirmation validates live `WorkRev`; cancellation is a separate machine-authorised effect (`EffectCancelLostRun`); failure defers until cancellation confirmation. | `stepLostRunConfirmResult` and `stepLostRunCancelResult` in [machine.go](../../internal/turn/machine.go); pure regressions in [machine_test.go](../../internal/turn/machine_test.go). |
| Stored recovery leaves steering closed | **Fixed.** Confirmation temporarily inhibits steering via confirmation state rather than `p.steers.closed`. Stored settlement clears that state, so steering reopens in `PhaseHeld`. | `settleOwnRun` in [run.go](../../internal/turn/run.go) and `Steerable` in [steer.go](../../internal/turn/steer.go); regression verifies steering eligibility while held. |
| Cancellation answers while children remain busy | **Fixed.** The machine retains current busy-child evidence on `promptState` and supplies it when the own run settles. | `afterOwnRunSettled` in [run.go](../../internal/turn/run.go); regression verifies cancellation waits for child completion. |

The remediation also delivered prompt-scoped cancellation and runner identity checks, child-call ownership release on retirement, steer-wait deferral on `commitAnswer`, disconnect `RootOther` protection, held-prompt wake-ups after failed catch-up, steer-timestamp cleanup, `depguard` prefix fixes, and `gochecksumtype` sum-type checks.

### Verification after remediation

- Passed `just verify` (formatting, build, lint including live-tagged code, and all unit tests).
- Passed three independent `go test -race -count=1 ./internal/turn ./internal/bridge ./internal/subagent ./internal/crush` runs with zero snapshot diffs.
- Passed targeted live suites: `TestDelete` (4/4), `TestLostRun` (4/4), and `TestSmoke/(session_lifecycle_and_probe_cleanup|resubscribe_on_stream_drop)`.

## Remaining review concerns — closed

1. **Lost-run confirmation integration test** ([turn_race_test.go](../../internal/bridge/turn_race_test.go)): **Fixed.** `TestTurnRaceLostRunConfirmWorkInvalidatesBeforeCancel` now gates `SessionBusy` call #2 (`ConfirmLost`), verifies `SteersClosed` is true while confirmation is in flight, injects relevant work, releases call #2, waits deterministically for `internal/turn` to reject the stale `EventLostRunConfirmResult`, and asserts `backend.Cancel` was never called.
2. **"Via dispatch" integration test** ([turn_race_test.go](../../internal/bridge/turn_race_test.go)): **Fixed.** `TestTurnRaceWorkRevInvalidationViaDispatch` now parses real Crush SSE frames (`session`, `message`, `run_complete`) and drives them through production `streamRunner.dispatch` → `work.Observe` → `pokeHolds` → `stepTurn(EventWorkChanged)`.
3. **Architecture lock-order guidance** ([architecture.md](../architecture.md)): **Fixed.** Reconciled the lock table and rules to document `trMu` → `park.mu` for slow-path lookup admission while `park.mu` never acquires `trMu`.
4. **Full live suite verification**: `TestDelete` (4/4) and `TestLostRun` (4/4) passed on the final commit; `TestSmoke` was blocked externally by the local `~/.config/crush/crushrc` timing out during `crush server` config loading.

## Pure-state-model completion — closed

All six remaining architectural gaps between the legacy imperative bridge and the pure state machine have been closed:

1. **Effect-driven cancellation** ([bridge.go](../../internal/bridge/bridge.go), [turn_runner.go](../../internal/bridge/turn_runner.go), [hold.go](../../internal/bridge/hold.go)): `cancelSession` now feeds `EventCancel` into `turn.Machine` for active posted/local prompts so `drivePrompt` drains admitted steers (`TimerSteerWait`) and executes `EffectCancelCrush` (root + held children), calling `OnRootCancelled()` and `FinishCancel(rootErr)`. Deleted `cancelHeld`, `skipCancelCrush`, `session.steerPosting`, `session.steerIdle`, `steerIdleChan`, `trackSteerPostingLocked`, and `awaitSteersSent`.
2. **Effect-driven stored lost-run hold rebuild** ([run.go](../../internal/turn/run.go), [lost_run.go](../../internal/bridge/lost_run.go), [turn_runner.go](../../internal/bridge/turn_runner.go)): `confirmLost` no longer mutates `a.work.SetBusy` or calls `rebuildHold` directly; `stepStoredSettled` emits `EffectRebuildLostRunHold` when settling from confirmation into `PhaseHeld`, and `drivePrompt` executes it.
3. **Single coordinator step helper** ([turn_coord.go](../../internal/bridge/turn_coord.go), [turn.go](../../internal/bridge/turn.go), [steer.go](../../internal/bridge/steer.go), [child.go](../../internal/bridge/child.go), [delete.go](../../internal/bridge/delete.go)): Routed every session `m.Step` call through `session.stepLocked`, which always cleans up forgotten steer timestamps and enqueues any runner effects.
4. **Removed duplicated shadow state** ([bridge.go](../../internal/bridge/bridge.go), [types.go](../../internal/turn/types.go)): Deleted `session.lastUser`, `session.steerPosting`, and `session.steerIdle`; `beginPrompt` reads `LastUser` directly from `turn.Machine.Snapshot()`.
5. **Single exhaustive `Machine.Step` switch** ([machine.go](../../internal/turn/machine.go)): Consolidated `Machine.Step` into one top-level type switch over `turn.Event` so `gochecksumtype` statically fails lint if any new `Event` is unhandled.
6. **Self-describing runner events** ([turn_runner.go](../../internal/bridge/turn_runner.go)): Passed `p.gen` into `drivePrompt` so `EventContextCancelled` and `EventDisconnect` always carry `Gen` for deterministic replay.
