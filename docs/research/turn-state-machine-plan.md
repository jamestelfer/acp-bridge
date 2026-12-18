# Turn state machine: transition plan and scaffolding

**Implementation plan for a fresh session.** This document turns the principles in [turn-state-machine.md](turn-state-machine.md) and the findings in [concurrency.md](concurrency.md) into an executable work plan. It begins by laying down package boundaries, lint rules, and review rules so the new design stays pure during both the initial rebuild and future maintenance.

The plan assumes work starts on a new branch from the current tip. Intermediate commits do not need to keep the entire bridge working during the cut-over, provided every module meets its own test gates before wiring and the full verification gates pass before merge.

## Architecture and boundaries

The refactor isolates turn-lifecycle decisions in a new leaf package, `internal/turn`, and keeps `internal/bridge` responsible for I/O, locking, and protocol translation.

```
  follow / lookupThenDrain / Cancel / Steer / runPrompt
                           │
                           ▼  (typed turn.Event)
             ┌───────────────────────────┐
             │  Coordinator (trMu / mu)  │  ← serialises admission and commit
             │  ┌─────────────────────┐  │
             │  │  internal/turn      │  │  ← pure: phase, gen, workRev,
             │  │  Step(ev) → Effects │  │    promptRun, steers, childOpen,
             │  └─────────────────────┘  │    timer tokens, pendingCheck
             └─────────────┬─────────────┘
                           │  (typed turn.Effect)
                           ▼
             ┌───────────────────────────┐
             │  drivePrompt (runner)     │  ← timers, REST checks, cancels,
             │  + sender (reserved FIFO) │    flush; returns results as Events
             └───────────────────────────┘
```

### What stays outside `internal/turn`

Do not move these components into the state machine. Each solves a separate ordering or translation problem and already has its own tests:

- `acpTap`, `promptCancels`, and `turnLines` ([conn.go](../../internal/bridge/conn.go), [turn_lines.go](../../internal/bridge/turn_lines.go))
- `sender` ([sender.go](../../internal/bridge/sender.go))
- `translate.Translator` and `loadWindow` ([load_window.go](../../internal/bridge/load_window.go))
- `subagent.Tree` and `subagent.Tracker` ([work.go](../../internal/subagent/work.go)); `Tracker` supplies boolean and revision facts to `internal/turn`
- Straight-line request framing (`preparePrompt`, `postPrompt`, `answer` in [bridge.go](../../internal/bridge/bridge.go))

## Scaffolding (Gate 0)

Put the guardrails in place before writing transition logic. A package boundary enforced by `golangci-lint` and `go test` prevents I/O, timers, or locks from leaking into the core.

### 1. Lint rules in `.golangci.yaml`

Add three rules to [.golangci.yaml](../../.golangci.yaml):

1. **`depguard` purity rule for `internal/turn/`:**

   ```yaml
   turn-pure-core:
     list-mode: lax
     files:
       - "**/internal/turn/*.go"
       - "!**/*_test.go"
     deny:
       - pkg: time$
         desc: internal/turn is pure; request timers as effects and handle expiry as events.
       - pkg: context$
         desc: internal/turn performs no I/O or cancellation waits.
       - pkg: sync$
         desc: The coordinator in internal/bridge owns locking; internal/turn is single-threaded.
       - pkg: sync/
         desc: The coordinator in internal/bridge owns locking; internal/turn is single-threaded.
       - pkg: net/http$
         desc: internal/turn performs no I/O; return structured reasons in decisions.
       - pkg: io$
         desc: internal/turn performs no I/O; return structured reasons in decisions.
       - pkg: os$
         desc: internal/turn performs no I/O; return structured reasons in decisions.
       - pkg: log/slog$
         desc: internal/turn performs no logging; return structured reasons in decisions.
       - pkg: github.com/jamestelfer/acp-bridge/
         desc: internal/turn is a leaf package and must not import other internal packages.
       - pkg: github.com/coder/acp-go-sdk
         desc: Keep protocol types in internal/bridge; map stop reasons at the boundary.
   ```

2. **`exhaustive` linter:** Enable `exhaustive` for `internal/turn` and `internal/bridge` switches on phase, event kind, and effect kind (or guard those switches with `//exhaustive:enforce`), so adding a new state, event, or effect fails lint until every switch handles it.
3. **`forbidigo` for turn timers:** Forbid `time\.AfterFunc` in `internal/bridge/turn*.go`, `internal/bridge/run.go`, `internal/bridge/hold.go`, and `internal/bridge/lost_run.go`, with a message pointing to effect-driven timers in `drivePrompt`.

### 2. AST purity test in `internal/turn/purity_test.go`

Model `internal/turn/purity_test.go` on [internal/crushevent/imports_test.go](../../internal/crushevent/imports_test.go). Parse every non-test `.go` file in `internal/turn/` with `go/parser` and `go/ast`, and assert:

- No `*ast.GoStmt` (no goroutines).
- No `*ast.ChanType` (no channels).
- No imports of `github.com/jamestelfer/acp-bridge/` packages.

### 3. Ethos block for `AGENTS.md`

Add a concise **Turn state machine** subsection under **Key conventions** in [AGENTS.md](../../AGENTS.md):

- **Decide in `internal/turn`, act in `internal/bridge`.** Turn lifecycle decisions (run matching, steer admission, busy-check commit, open child-call ownership, cancellation, and lost-run policy) live in `internal/turn`. Goroutines, timers, HTTP calls, and editor flushes live in `drivePrompt` and never make policy decisions.
- **No silent authority.** Every async effect (timer, REST check, cancel worker) carries `(promptGen, workRev)` or an attempt ID. Results return as typed events; `internal/turn` decides whether to accept or discard them.
- **One linearisation point per commitment.** Never read two independently locked snapshots and act on their combination. Any event that can invalidate a commit passes through the same coordinator boundary as the commit itself.
- **No `time.AfterFunc` or bare channels for turn state.** Turn timers are effects owned by `drivePrompt`, tested with `testing/synctest`.
- **Bug fixes start as pure event replays.** Reproduce a stuck or premature turn as a sequence of `turn.Event` values in `internal/turn` before touching `fakeCrush` or live tests.

### 4. Semantic review rules for `REVIEW.md`

Add a **Turn state machine** section to [REVIEW.md](../../REVIEW.md):

- **The runner is dumb.** Reject any `if` in `drivePrompt` that inspects `phase`, `ownEnded`, `steers`, or `Idle` before calling `Step`. Move that condition into `internal/turn`.
- **Every effect carries its fence.** Async effects carry `(promptGen, workRev)` or an attempt token, and completion events echo it untouched.
- **No dropped outcomes.** A transition may discard a stale event, never overwrite an unconsumed higher-precedence ending. Every new ending requires tests racing against hand-off, cancel, stream loss, and close.
- **Rejections carry a reason.** When `Step` ignores an event, it returns a constant reason string for diagnostic logging.
- **Keep straight-line code straight-line.** Do not move ordinary request/response paths (`preparePrompt`, `ListSessions`, `Initialize`) into `internal/turn`.
- **Commit and enqueue stay atomic.** Entering `phaseAnswering`, claiming `childOpen`, and queueing their fail updates onto `sender` happen together before releasing `trMu`; `sender.flush` runs outside all locks.

### 5. Frozen contract (`internal/turn/types.go`)

Define and freeze the core types in `internal/turn/types.go` before parallel work starts:

- `Phase`: `Idle`, `External`, `Running`, `Held`, `Cancelling`, `Answering`, `Closed`.
- `Fence`: `{PromptGen uint64, WorkRev uint64, Attempt uint64}`.
- `Event` interface (unexported marker) and concrete structs for every input: prompt begin/posted/local, run finish, `run_complete`, work changed/idle snapshot, steer begin/sent/dropped/user message, busy-check result, lost-run confirm result, timer fired, hand-off, cancel, disconnect, stream ended/resumed, session closed, child call opened/closed.
- `Effect` interface (unexported marker) and concrete structs for every output: schedule/cancel timer (`FinishGrace`, `HoldQuiet`, `HoldLimit`, `CancelGrace`, `SteerWait`, `LostRunCheck`), run busy check, confirm lost run, wait for steers in flight, cancel Crush runs, commit answer (with claimed `childOpen` IDs and stop reason/error), flush and answer.
- `Outcome`: `{Effects []Effect, Reason string, Transition *Transition}`.

### 6. Characterisation tests on current code

Write a new `internal/bridge/turn_race_test.go` with explicit gates before changing production behaviour:

1. **Late child cleanup:** Pause a posted prompt `gen=1` after hand-off before `stopShowing`, let `gen=2` start and open a child tool call, release `gen=1`, and assert `gen=2`'s child call is not marked failed.
2. **Work during busy check:** Pause `restBusy` for `gen=1`, deliver a subagent event that creates a new report obligation, return the earlier idle reply, and assert `gen=1` does not answer early.

Record whether each test fails on the baseline so defect fixes stay distinct from behaviour-preserving refactoring.

## Execution waves

About 60–70% of the work runs in parallel across three waves separated by two serial gates.

```
Gate 0 (serial)           Branch setup + scaffolding (.golangci.yaml, purity_test.go,
                          AGENTS.md, REVIEW.md) + frozen internal/turn/types.go
                          + turn_race_test.go
         │
         ▼
Wave 1 (3 parallel)       ├── Track A: internal/turn core + pure table/replay tests
                          ├── Track B: internal/bridge/turn_runner.go + synctest tests
                          └── Track C: internal/bridge/parking.go activeLookups + tests
         │
         ▼
Gate 1 (serial, 1 owner)  Phase 4 cut-over: wire coordinator + runner into Agent/session,
                          delete old wait loops and prompt channels, green up -race
         │
         ▼
Wave 2 (parallel)         ├── Tier B & C live smoke verification
                          ├── Update docs/architecture.md lock order
                          └── (Optional Phase 5) Peel off Agent clusters:
                                ├── Directory/config controller
                                ├── Session registry and deletion
                                └── Workspace stream runner
```

### Wave 1 parallel tracks (disjoint file ownership)

#### Track A: `internal/turn` core

- **Owns:** `internal/turn/machine.go`, `internal/turn/run.go`, `internal/turn/steer.go`, `internal/turn/machine_test.go`.
- **Does not edit:** `internal/turn/types.go`, anything in `internal/bridge/`.
- **Must cover in pure table and replay tests:**
  - **Run matching:** `finish` before `run_complete`; `run_complete` before `finish`; empty `MessageID`; mismatched `RunID` ignored; `FinishGrace` expiry; stale `FinishGrace` from earlier `gen` ignored.
  - **Hold and quiescence:** Idle with zero debt and zero lookups schedules `HoldQuiet`; relevant work restarts `HoldQuiet` and increments `workRev`; unrelated event leaves `workRev` unchanged; `HoldQuiet` expiry emits busy-check effect carrying `(gen, workRev, attempt)`; `HoldLimit` expiry commits stop reason so far.
  - **Commit fencing:** Idle result commits only when `gen`, `workRev`, and `activeLookups == 0` all match; work that starts and ends during the check increments `workRev` and rejects the stale idle result; busy result restarts `HoldQuiet`; failed read applies `maxUncheckedSteer` retry policy when unread steers exist.
  - **Steering:** Steer admitted only when steerable; steer admitted during busy check increments `workRev`; `posting > 0` blocks commit until `SteerSent`; failed steer drops unread entry and wakes check; steer starting a turn updates final stop reason; cancel and disconnect close steers and emit `WaitSteersSent` before `CancelCrush`.
  - **Child calls and ownership:** `childOpen` tagged by `gen`; commit claims only its own `gen`'s open calls; superseded `gen` claims nothing; refused `POST` (`!posted`) claims nothing; local compaction claims open calls on any end.
  - **Competing endings:** Hand-off beats `HoldQuiet` and `restBusy`; cancel beats hand-off once stopping; stream loss fails prompt (with `awaitSteers` when unread steers exist); `SessionClosed` is terminal; back-to-back endings never drop a higher-precedence outcome.
  - **Lost run:** `StreamResumed` starts `LostRunCheck` only when `!local && !ownEnded`; busy reply or session event resets idle streak; `LostRunQuiet` emits `ConfirmLost`; failed confirm or busy recheck resets streak and reopens steers; confirmed lost emits `CancelCrush` and fails with `errRunLost`.

#### Track B: `drivePrompt` effect runner

- **Owns:** `internal/bridge/turn_runner.go`, `internal/bridge/turn_runner_test.go`.
- **Does not edit:** `internal/turn/types.go`, existing `internal/bridge/*.go` files.
- **Design:** Accepts narrow interfaces (`turnCoordinator`, `turnBackend`, `turnFlusher`) so tests run in isolation with an in-memory stub.
- **Must cover with `testing/synctest`:**
  - Virtual-clock expiry of `FinishGrace`, `HoldQuiet`, `HoldLimit`, `CancelGrace`, `SteerWait`, and `LostRunCheck`/`LostRunQuiet` with zero wall-clock sleeps.
  - Hanging `restBusy` cancelled at `RestCheckWait`, feeding `BusyCheckResult(failed)` back; late return after hand-off or cancel neither panics nor leaks goroutines (`synctest.Wait`).
  - On `session/cancel` with a steer POST in flight, `CancelGrace` starts only after `SteerWait` completes.
  - `conn.Done()` runs `cancelAfterDisconnect` bounded by `CleanupWait`, cancels only owned runs (never `rootOther`), and returns `cancelled` without waiting for Crush confirmation.
  - `FlushAndAnswer` waits on `sender.flush` outside locks before returning, even when `ctx` is cancelled.

#### Track C: `parking` unresolved-lookup counter

- **Owns:** [internal/bridge/parking.go](../../internal/bridge/parking.go), [internal/bridge/parking_internal_test.go](../../internal/bridge/parking_internal_test.go).
- **Design:** Add a lock-free or leaf `activeLookups` counter on `workspace` / `parking` that increments **before** `park()` returns `true` and decrements **only after** `lookupThenDrain()` finishes its final `dispatch()` (under `trMu`), or on failure, timeout (`LearnTreeWait`), or session drop. Never nest `park.mu` and `trMu`.
- **Must cover in gated `-race` tests:**
  - `activeLookups > 0` from the moment the first unknown-child event parks until its last queued event finishes `dispatch`.
  - Lookup failure (`ErrNotFound`), timeout (`LearnTreeWait`), and mid-lookup session drop all return `activeLookups` to `0` and wake held prompts.

### Gate 1: Cut-over and rewire (single owner)

Rewire `internal/bridge` to use `internal/turn`, `drivePrompt`, and `activeLookups`:

1. Replace `promptRun`, `promptSteers`, `childOpen`, and `phase` mutation logic in [turn.go](../../internal/bridge/turn.go), [run.go](../../internal/bridge/run.go), [hold.go](../../internal/bridge/hold.go), [lost_run.go](../../internal/bridge/lost_run.go), [steer.go](../../internal/bridge/steer.go), [child.go](../../internal/bridge/child.go), and [teardown.go](../../internal/bridge/teardown.go) with `coordinator.step(...)`.
2. Collapse `prompt`'s six channels (`ended`, `changed`, `resumed`, `handOff`, `cancel`, `done`) to `notify` (cap 1) and `done` (for `handOff` waiters).
3. Delete `awaitRun`, `awaitWork`, `interrupted`, `awaitCancelled`, and `quietPeriod`, replacing them with `drivePrompt`.
4. Enforce atomic commit under `trMu` → `s.mu`: check `activeLookups == 0`, `s.prompt == p`, `workRev`, and `a.work.Idle(p.work)`; close steers, enter `phaseAnswering`, claim `p`'s `childOpen`, and enqueue fail updates onto `sender` before unlocking `trMu`.
5. Run `turn_race_test.go` and the full `internal/bridge` and `internal/subagent` suites under `-race`.

### Wave 2: Verification, docs, and optional `Agent` split

1. Update the lock-order table and turn-lifecycle notes in [docs/architecture.md](../architecture.md).
2. Run Tier A, B, and C verification gates.
3. **Optional Phase 5 (peel `Agent` apart):** Once Gate 1 is green, extract three disjoint clusters from `Agent` in parallel:
   - **Directory and config controller:** `directory.go`, `modes.go`, `models.go`, `commands.go`.
   - **Session registry and deletion:** `sessions.go`, `delete.go`, `teardown.go`.
   - **Workspace stream runner:** `follow`, `resubscribe`, `reconnect`, `catchUp` in `bridge.go`.

## Smoke-test gates

### Tier A: Fast local contract gate (after Gate 1)

```sh
just verify
go test -race ./internal/turn ./internal/bridge ./internal/subagent ./internal/crush
```

Every existing suite must pass with zero unintended diffs in `internal/bridge/__snapshots__/`. Repeat `-race` across 3–5 separate `go test` invocations (never `-count=N`, because `go-snaps` names snapshots by call order).

### Tier B: Targeted live smoke checks

Run against a live `crush server`:

1. **Core turn, hold, cancel, and steer** ([smoke_test.go](../../internal/live/smoke_test.go)):
   - `TestSmoke/session_lifecycle_and_probe_cleanup`
   - `TestSmoke/resubscribe_on_stream_drop`
   - `TestSmoke/models/.*/subagent_dispatch_is_held`
   - `TestSmoke/models/.*/cancel_stops_held_subagents`
   - `TestSmoke/models/.*/cancel_mid_turn_then_continue`
   - `TestSmoke/models/.*/steer_running_turn`
   - `TestSmoke/models/.*/concurrent_sessions_one_bridge`
   - `TestSmoke/models/.*/cancel_while_permission_pending`
   - `TestSmoke/models/.*/cancel_while_question_pending`
   - `TestSmoke/models/.*/compact_command`
   - `TestSmoke/models/.*/load_replays_tool_history`
2. **Stream-gap recovery** ([lost_run_live_test.go](../../internal/live/lost_run_live_test.go)):
   - `queued_prompt_cancelled_in_the_gap`
   - `turn_ahead_fails_in_the_gap`
   - `queued_prompt_waits_out_a_turn_end_hook`
   - `own_run_ends_on_a_tool_call_in_the_gap`
3. **Session deletion** ([delete_live_test.go](../../internal/live/delete_live_test.go)):
   - `from_the_editor`
   - `in_directories_that_share_a_store`
   - `by_another_client`
   - `by_another_client_in_a_stream_gap`

### Tier C: Full pre-merge gate

```sh
just live -run TestSmoke
just live -run 'TestLostRun|TestDelete|TestHold'
```

## Definition of done

1. `internal/turn` exists with `depguard` rules in [.golangci.yaml](../../.golangci.yaml) and `internal/turn/purity_test.go` passing under `just verify`.
2. [AGENTS.md](../../AGENTS.md) and [REVIEW.md](../../REVIEW.md) carry the ethos and semantic review rules.
3. No `time.AfterFunc` or `time.NewTicker` remains in turn state; all turn timers run in `drivePrompt` and have `testing/synctest` coverage.
4. `prompt` keeps only `notify` and `done` channels.
5. Both gated tests in `turn_race_test.go` pass under `-race`.
6. [docs/architecture.md](../architecture.md) reflects the updated lock order and ownership boundary.
7. Tier A, B, and C gates pass.

## Kick-off prompt for a new session

Paste this to start execution cleanly in a new session:

> Read `docs/research/turn-state-machine-plan.md` and `docs/research/turn-state-machine.md`. Start a new branch for this work and execute Gate 0 first: add the `internal/turn` scaffolding (`.golangci.yaml` rules, `internal/turn/purity_test.go`, `AGENTS.md` ethos, `REVIEW.md` rules), freeze `internal/turn/types.go`, and add the two gated characterisation tests in `internal/bridge/turn_race_test.go`. Run `just verify` to confirm Gate 0 is solid, then fan out Wave 1 (Tracks A, B, and C) in parallel against the frozen contract.
