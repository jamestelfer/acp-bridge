# 28. Pure turn state machine

- **Status**: Accepted
- **Date**: 2026-12-19

## Context

A session's turn lifecycle coordinates overlapping events from three independent actors: the ACP editor (`session/prompt`, `session/cancel`, hand-off, disconnect), the Crush event stream (user echoes, assistant finishes, `run_complete`, subagent activity, stream drops), and asynchronous recovery timers and REST checks (finish grace, hold quiet, hold limit, cancel grace, steer wait, lost-run checks).

Previously, turn policy, timers (`time.AfterFunc`), locks, Crush REST calls, and editor flushes were interwoven across `internal/bridge`. Adding steering ([ADR 24](0024-steer-a-running-turn.md)), held subagents ([ADR 15](0015-hold-prompt-until-dispatched-subagents-report.md)), lost-run recovery ([ADR 25](0025-fail-a-prompt-whose-run-was-lost.md)), and session deletion ([ADR 26](0026-delete-sessions.md)) created subtle ordering and fencing hazards that were difficult to reproduce deterministically.

## Decision

Separate turn lifecycle policy from concurrency, timers, and I/O into three strict layers:

1. **Pure decision core (`internal/turn`)**: A single-threaded, zero-I/O leaf package owning `Machine`, `Phase`, `Event`, `Effect`, and `Fence`. `Machine.Step(Event) Outcome` is a pure function with one top-level exhaustive type switch over `Event`. It imports no `time`, `context`, `sync`, `net/http`, `io`, `os`, `log/slog`, ACP SDK, or other internal packages.
2. **Coordinator (`internal/bridge/turn_coord.go`)**: The single serialisation boundary (`stepTurn` under `workspace.trMu` → `session.mu`, and `session.stepLocked` under `session.mu`). Every transition into `turn.Machine` passes through `turn_coord.go`, which refreshes work snapshots under `trMu`, validates prompt ownership (`expectedPrompt`), reserves final child-call failure updates on the ordered sender FIFO before publishing `EffectFlushAndAnswer`, and cleans up forgotten steer timestamps.
3. **Effect runner (`internal/bridge/turn_runner.go`)**: `drivePrompt` executes returned `Effect` values outside all locks — running timers, read-only REST observations, authorised Crush cancellations, and `Agent.flush` — and feeds fenced completion `Event` values back into the coordinator.

Five invariants govern this boundary:

- **Separate observation from mutation**: Read-only effects (`EffectRunBusyCheck`, `EffectCheckLostRun`, `EffectConfirmLostRun`) gather facts and return fenced results. Only `internal/turn`, after validating `PromptGen`, `Attempt`, and live `WorkRev`, authorises mutating effects (`EffectCancelLostRun`, `EffectCancelCrush`, `EffectCommitAnswer`).
- **Reserve before answering**: Claimed child-call failure updates enter the sender FIFO before `EffectFlushAndAnswer` is published to the runner, and `commitAnswer` defers `EffectFlushAndAnswer` while admitted steer POSTs are in flight (bounded by `TimerSteerWait`).
- **Scope async events to prompt generation**: Because `turn.Machine` is session-wide, cancellation, hand-off, disconnect, and runner callbacks carry the owning prompt's `Gen` and validate `expectedPrompt` at the coordinator boundary.
- **Linearise invalidating state under `trMu`**: State that can invalidate an idle commit or alter hold quiescence (including new parent-lookup admission in `parking.go` and drain snapshots) is read and updated under `workspace.trMu`.
- **Enforce statically**: `depguard` (`turn-pure-core`), `forbidigo` (no `time.AfterFunc`), `exhaustive`, `gochecksumtype` on `turn.Event` and `turn.Effect`, `internal/turn/purity_test.go`, and `internal/bridge/turn_boundary_test.go` enforce the boundary in CI.

## Consequences

- Turn policy and race sequences are testable deterministically in `internal/turn` without sockets, clocks, or goroutines, and runner timer mechanics are testable in virtual time with `testing/synctest`.
- Adding a new `Event` or `Effect` fails `just lint` until `Machine.Step` and `turnRunner.exec` handle it.
- Straight-line request/response paths (`Initialize`, `ListSessions`, `preparePrompt`) stay outside `internal/turn`.
- Contract-boundary regressions (coordinator-worker-sender ordering and real SSE dispatch invalidation) remain covered by gated integration tests in `internal/bridge/turn_race_test.go`.
