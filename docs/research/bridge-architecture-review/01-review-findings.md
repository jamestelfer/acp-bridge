# Architecture review of `internal/bridge`: findings

Status: findings for the owner's restructuring decision. Decisions taken on 2026-12-05 are recorded under [Open questions](#open-questions) and in [7](#7-recommended-changes). Reviewed 2026-12-05 against `origin/main` after PR [#176](https://github.com/jamestelfer/acp-bridge/pull/176) (release 0.4.0 plus the docs restructure), acp-go-sdk v0.20.0, Crush v0.105.0 minimum (`crush.MinVersion`, `internal/crush/version.go:12`). Line numbers refer to that tree and go stale as soon as `internal/bridge` changes.

Six reviews ran in parallel: fit of the session-lifecycle features of [#177](https://github.com/jamestelfer/acp-bridge/issues/177), fit of its content and config features, module depth, test architecture, performance, and reliability. This note merges them.

Marks: **Confirmed** means read in the source at the tree above, or measured during the review. **Inferred** means reasoning from confirmed facts that no run showed. **Unverified** means read in an external source that was not re-checked. Measurements were taken during the review and not re-run for this note. [Verification](#verification) lists the line references re-checked for this note and the corrections made.

## Summary

1. **The bridge is well tested from the outside.** Tests drive the real ACP `ClientSideConnection` over pipes against recorded Crush SSE traces through the `Backend` seam (`internal/bridge/bridge.go:30`). Coverage is 94.4–94.6% for `internal/bridge` and 84.7% in total; 5 runs had 0 failures. **Confirmed.**
2. **The leaf packages are deep.** `subagent`, `diag` and `crushserver` hide a lot behind small interfaces; `translate` is deep inside but leaks a wide union and raw Crush JSON. **Confirmed.**
3. **`internal/bridge` is one god object.** `Agent` has 111 methods over 6 concerns in 5,495 production lines, with no internal seams. Per-session state has no owner and sits in 7 stores. **Confirmed.**
4. **Every #177 feature lands in `Agent`.** Of the 15 sub-issues examined, 5 are high friction (#145, #147, #149, #156, #157) and #160 is medium–high. Each traces to one or more of 8 structural causes. **Confirmed** for the causes; the friction grades are **Inferred**.
5. **Speed is not the constraint.** An update costs about 200 µs end to end, about 0.6% of one core during a streamed answer. The limit is the per-directory `trMu`, held across the editor write and up to 4 HTTP GETs. **Confirmed (measured).**
6. **Three high-severity reliability gaps:** a crashed `--managed` Crush is never restarted, Crush HTTP calls have no deadline, and a hung `Grant` blocks re-delivery of that permission. **Confirmed** from source; no failure was induced.
7. **Six changes are recommended, in order.** The first two (one owner per session; retained client capabilities plus a directory-wide route) unblock 9 of the #177 sub-issues examined. See [Recommended changes](#7-recommended-changes).

## 1. Structural issues that block #177

### 1.1 The eight causes

1. **A session cannot be removed.** Per-session state is spread over 7 owners: `a.sessions` (`bridge.go:192`); the session's own run, hold and turn (`bridge.go:232-262`); `a.asking` and `a.batches` (`bridge.go:198-199`); `sessionTrace` (`turns.go:19-28`); `subagent.Tracker` (`subagent/work.go:39`); and `subagent.Tree` (`subagent/tree.go:43-46`). Nothing deletes from `a.sessions`; a session is created in `attach` (`bridge.go:457-459`) and lives until the process ends. `Tree` has no delete method and no child index. The `Translator`'s 13 maps (`translate/translate.go:195-211`) are keyed by message, part or tool-call ID with no session index, so they cannot be pruned by session. Blocks #145 and #147. **Confirmed.**
2. **Turn state has no authority.** Whether a session is running, awaiting a permission or question, or idle is spread over `s.active`, `s.run`, `s.hold` (`bridge.go:241-262`), `Tracker.busy` (`subagent/work.go:39,167-180`), `a.asking` (keyed by permission ID with no session, `bridge.go:1324-1334`) and diagnostic spans (`s.trace.asks`, `turns.go:350`). `Tracker.busy` is the only record covering other clients' runs, and it lives in the hold package. Needed by #133, #149 and #150. **Confirmed.**
   - #133's premise is stale. `Workspace.Prompt` always sets a `run_id` (`crush/client.go:368-371`), and Crush never folds a prompt that carries one into the running turn (`docs/reference/crush-server.md`). Steering needs Crush's `hidden_user_message` on a separate path. **Confirmed** in the bridge; Crush's folding rule is **Unverified** beyond the reference doc.
3. **Client capabilities are discarded.** `Initialize` (`bridge.go:374-394`) derives only the question strategy from `Elicitation.Form` (`:376`). `recordNegotiation` marshals the full capabilities into a diagnostic span (`editor.go:92-94`) and nothing keeps them. #149, #156 and #160 have nothing to gate on. `configOptions(models)` (`models.go:35`) takes no capabilities. **Confirmed.**
4. **Each new update kind is wired by hand in about 9 places** (see [1.3](#13-change-amplification)). Child-session suppression is done 3 different ways, and catch-up after a lost stream re-feeds title and plan but not usage (`plan.go:93-94`). **Confirmed.**
5. **Workspace-wide events have no route.** `forward` routes only by `u.SessionID` (`bridge.go:1145-1150`); an update for no known session falls into `forwardChild` and is dropped when `rootOf` finds nothing (`child.go:107-110`). Crush's `skills_event`, `mcp_event` and `permission_mode_changed` carry no session. Blocks #157 and #161. **Confirmed** for the bridge; the Crush event shapes are **Unverified** here.
6. **Config state lives in ad hoc maps.** The mode is per directory in `a.modes` (`bridge.go:191`) and is restored in `connect` (`bridge.go:685-692`), where a failure fails the whole reconnect attempt. Model pins are never recorded: `SetSessionConfigOption` calls `SetSessionModel` and stores nothing (`models.go:131-135`). `fakeCrush.pins` survives a simulated restart, so the fake cannot reproduce pin loss. Blocks #159; shapes #160 and #161. **Confirmed.**
7. **`a.sessions` has three roles.** It is the set of sessions the editor can see, the set of root sessions, and the set reported to Crush as current: `reportSessions` calls `SetCurrentSession` on every entry in the directory (`bridge.go:1128-1134`). It also feeds `deleteEmpty`, `catchUp`, `sessionsIn` and `rootOf`. #149 wants child sessions as real ACP sessions, which would put them in all three roles at once. **Confirmed.**
8. **Each Crush capability touches four places.** `Backend` (18 methods, `bridge.go:30`), `crush.Workspace`, `fakeCrush` (`bridge_test.go:147`) and `internal/fakecrush`. The two fakes already disagree: `fakeCrush.SessionModel` returns the pin or else the default model (`bridge_test.go:282-284`), and the HTTP fake returns only the pin. `StreamSpan` and `CrushVersion` bypass `Backend` through anonymous interface assertions (`bridge.go:735`, `:1415`). **Confirmed.**

### 1.2 Friction per #177 sub-issue

| Issue | Lands in | Causes hit | Friction |
|---|---|---|---|
| [#133](https://github.com/jamestelfer/acp-bridge/issues/133) `_session/steering` | New `HandleExtensionMethod`; `Initialize` `_meta`; a new `Backend.Steer` in `crush.Workspace` and both fakes | 2, 8; needs a per-session lock because the SDK runs requests concurrently | Medium |
| [#145](https://github.com/jamestelfer/acp-bridge/issues/145) `session/delete` | `sessions.go`, `unsupported.go`, `cleanup.go`; `Backend.DeleteSession` exists | 1; the request carries no `cwd` | High |
| [#146](https://github.com/jamestelfer/acp-bridge/issues/146) `session/set_title` | `crush/sessions.go` (GET then full-row PUT), a 19th `Backend` method, both fakes, `KnowTitle` | 8 | Medium |
| [#147](https://github.com/jamestelfer/acp-bridge/issues/147) `session/close` | `CloseSession` | 1; finding descendants means scanning all of `Tree.parent` | High |
| [#148](https://github.com/jamestelfer/acp-bridge/issues/148) list pagination | `ListSessions` (`sessions.go:186`); a server-level lister, because `Opener` is per directory (`bridge.go:56`) | none | Low |
| [#149](https://github.com/jamestelfer/acp-bridge/issues/149) native `subagent_update` | About 8 files: `Prompt` (`beginHold`, `awaitWork`), `forwardChild`/`showsChild`, `routeEvent`, `Cancel`, `closeChildCalls` | 2, 3, 7; a capability branch at about 6 sites | High |
| [#150](https://github.com/jamestelfer/acp-bridge/issues/150) `session/status` | New `UnstableSessionStatus` | 1 ("open" means "ever attached"), 2 | Low |
| [#151](https://github.com/jamestelfer/acp-bridge/issues/151) audio prompts | `prompt.go:25,62`; `checkVision`; the capability decode duplicated in `crush/models.go` | none | Low |
| [#152](https://github.com/jamestelfer/acp-bridge/issues/152) PDF resources | `prompt.go:113`; `checkVision` | none | Low |
| [#156](https://github.com/jamestelfer/acp-bridge/issues/156) compaction updates | A new kind; the message change type plumbed through `Feed`; a translator map; suppress `TurnEnded` on summary messages; load and catch-up behaviour | 3, 4 | High |
| [#157](https://github.com/jamestelfer/acp-bridge/issues/157) available commands | About 4 `Backend` methods and both fakes; echo suppression (`bridge.go:316-326`, `ownTurn`) must see expanded text | 4, 5, 8 | High |
| [#158](https://github.com/jamestelfer/acp-bridge/issues/158) read main agent | `Backend.MainAgent`, both fakes (`fakecrush` has no `/agent/main` route); the read must precede `a.mu` in `attach` | 6, 8 | Low–medium |
| [#159](https://github.com/jamestelfer/acp-bridge/issues/159) re-apply pins | A pin store; re-apply in `reconnect` after `reportSessions`; a fake that drops pins on restart | 6 | Medium |
| [#160](https://github.com/jamestelfer/acp-bridge/issues/160) `thought_level` and mode | `ModelRef` holds only provider and model (`crush/models.go:13`); `SetSessionConfigOption` rejects any non-model option (`models.go:110-112`) | 3, 6, 8 | Medium–high |
| [#161](https://github.com/jamestelfer/acp-bridge/issues/161) permission modes | Repeats the `a.modes` pattern; `permission_mode_changed` is workspace-wide; permission options are hard-coded in `askPermission` (`bridge.go:1371-1375`) | 5, 6 | Medium (needs a design decision) |

Grades are the reviewers' judgement from reading the code (**Inferred**); the sites are **Confirmed**.

### 1.3 Change amplification

PRs [#169](https://github.com/jamestelfer/acp-bridge/pull/169) (usage), [#170](https://github.com/jamestelfer/acp-bridge/pull/170) (plan) and [#171](https://github.com/jamestelfer/acp-bridge/pull/171) (title) each added one session-record update kind. **Confirmed** from the GitHub API.

| PR | Files | Production Go | Tests, snapshots, traces | Docs |
|---|---|---|---|---|
| #169 usage | 22 | 10 | 9 | 3 |
| #170 plan | 20 | 8 | 8 | 4 |
| #171 title | 23 | 5 | 15 | 3 |

The 9 wiring sites for one session-record kind:

1. `Kind` and `kindNames` (`translate/translate.go:16-80`).
2. `Update` fields (`translate/translate.go:89-162`).
3. A translator state map in `New()` (`translate/translate.go:219`).
4. The decode and the `deleted` clean-up (`translate/session.go`).
5. The `forward` switch and `showSessionRecord` (`bridge.go:1180-1196`).
6. A child filter.
7. A restore call in `session/load` (`sessions.go:69-70`).
8. A restore call in `session/resume` (`sessions.go:143-144`).
9. `catchUpSessions` (`plan.go:75-97`).

The three kinds suppress subagent sessions three different ways:

- Usage is dropped in `forwardChild` (`child.go:104-106`), because Crush rolls a child's cost into its parent's.
- Title is dropped by a `ParentID` check in the translator (`translate/session.go:58`).
- Plan is dropped only because `relayChild`'s switch has no case for it (`child.go:137-157`).

The title PR also changed 6 snapshot files of unrelated tests, because every recorded trace now emits the new kind. `diag`, `routeEvent`, `isTurnWork` and `fakecrush` were untouched by all three. **Confirmed.**

### 1.4 Where the three translation paths diverge

Live `Feed` and stored `FeedMessage` share the message rules (`translate/translate.go:262`, `t.message`). The code around each call is written three times: `replay` with a fresh translator that also seeds `w.tr` (`sessions.go:57-67`), `catchUpTurn`, and `rebuildHold`. Replay calls the same `forward` (`sessions.go:65`), so live side effects run during `session/load`. **Confirmed.** A replayed `TurnEnded` could overwrite a held prompt's stop reason through `noteRootTurn`, and a summary message's `finish` part could end the editor's turn mid-run. **Inferred**; neither was reproduced.

## 2. Module depth

| Package | Verdict | Evidence |
|---|---|---|
| `subagent` | Deep, pure | `Tree` has 4 methods; `Tracker` about 11 over 419 lines; stdlib imports only. `Observe` decodes the event itself (`subagent/work.go:219`). `SetBusy` lets callers write its state directly (`:176`). |
| `diag` | Deep | Callers use `Start`, `End`/`Fail`/`Abandon`, `Wire` and `Adopt`. The op list is bridge-specific (`diag/span.go:26-40`). See [02](02-telemetry-abstraction.md). |
| `crushserver` | Deep | `Start`/`Stop`/`URL` and `EnsureShared` hide the process lifecycle. `SpawnDetachedCommand` exposes `urfave/cli` from a library package (`crushserver/shared.go:188`). |
| `translate` | Deep core, leaky output | Snapshot-to-delta diffing is hidden; no ACP or HTTP imports. `Update` is a 33-field union over 15 kinds (`translate.go:89-162`) and passes raw Crush JSON on (`RawInput`, `RawParams`, `RawPermission`, `Metadata`), so `bridge/diff.go` and `bridge/tool.go` re-parse Crush tool schemas. No forget method. |
| `crush` | Thin client, appropriately shallow | `Workspace` mirrors the REST API 1:1 and hides transport, peer checks and the SSE pump. It imports `diag` for spans in `do` (`crush/client.go:182`). |
| `fakecrush` | Test infrastructure in the production tree | `Hooks` (7 callbacks) plus `Handler`. A second fake beside `fakeCrush` (`bridge_test.go:147`, about 50 knob fields). |
| `cmd/acp-bridge` | Appropriate | `run()` is testable without `os.Exit`. |
| `bridge` | Shallow inside a narrow shell | One entry point, `Serve`. `Backend` (18 methods) is a good fake seam; `questionHandler` (`questions.go:23-25`) is the only internal strategy seam. Tests reach internals through `export_test.go`. |

All **Confirmed** by reading.

### 2.1 Concern map of `Agent`

| Concern | Methods | Files |
|---|---|---|
| ACP handlers and session lifecycle | 28 | `bridge.go` 10, `sessions.go` 8, `models.go` 3, `modes.go` 2, `credentials.go` 2, `prompt.go` 2, `cleanup.go` 1 |
| Subagent relay and hold | 21 | `child.go` 10, `hold.go` 11 |
| Diagnostic spans only | 20 | `turns.go` 14, `editor.go` 4, `recordTurnEnd`, `linkTurnsToStream` |
| Workspace, stream, reconnect and catch-up | 16 | `bridge.go:612-1135` |
| Rendering events to the editor | 15 | `bridge.go:1139-1300`, `plan.go` 3, `usage.go` 4 |
| Permissions and questions | 11 | `bridge.go:1301-1412`, `questions.go` 7 |

Per-file method counts sum to 111 (`grep '^func (a \*Agent)'`). **Confirmed.** The split by concern is the reviewer's classification.

Cross-concern coupling, all **Confirmed**:

- `forward`'s `TurnEnded` case touches 4 concerns in 4 lines: `cancelBatches`, `endTurn`, `recordFinish` and `noteRootTurn` (`bridge.go:1170-1174`).
- `a.ctxFor` has 14 production call sites; most sit in rendering code, so every editor send first looks up a span.
- `closeChildCalls` builds a fake `translate.Update` only to close a span (`child.go:293`).
- Span-only code is about 1,230 of 5,495 production lines (about 22%): `turns.go` 440, `acptap.go` 420, `acpjson.go` 192, about 120 in `editor.go`, and about 55 in `settleRecorder` (`questions.go:86-136`). [02](02-telemetry-abstraction.md) examines this.

## 3. Structures and locking

- **The `session` comment is wrong.** It says "tracks one in-flight turn" (`bridge.go:231`). The struct lives from `attach` until exit and also holds per-session registries (`views`, `announced`, `window`, `created`). **Confirmed.**
- **Turn state is about 9 fields with no state enum:** `turn`, `active`, `sent`, `ownMessage`, `run`, `hold`, and `trace.turn`/`external`/`last`. They sit behind 4 locks plus atomics; `heldPrompt` adds 4 channels and 3 `sync.Once`. **Confirmed.**
- **`a.mu` is locked at 27 production sites** and guards 8 maps or flags from 4 concerns: workspaces, reconnects, modes, sessions, asking, batches, batch runs and `closing` (`bridge.go:188-209`). **Confirmed** (re-counted; the review said 28).
- **Locks:** `Agent.mu`, `trMu` per workspace, 6 per-session mutexes, `heldPrompt.mu`, `settleRecorder.mu`, the tap mutexes, `Tracker.mu` and `Tree.mu`. No lock order is written down. The only note is on `trMu` (`docs/architecture.md:124`). One implicit order exists: `runMu`, then `holdMu`, then `h.mu` (`run.go:126` to `hold.go:93-104`). **Confirmed.**
- **The SDK dispatches requests concurrently**, so any per-session serialisation (for #133) needs a new lock. **Confirmed** in acp-go-sdk v0.20.0 `connection.go`.

## 4. Testability and coverage

Measured in `internal/bridge` during the review (**Confirmed**):

| Metric | Value |
|---|---|
| Wall time, `-race -count=1` | 31.4 s and 31.0 s (user CPU 10.5 s and 14.8 s) |
| Wall time without `-race` | 27.4 s for 222 top-level tests summing to 26.5 s |
| `t.Parallel()` calls | 0 |
| Flakes | 0 failures in 5 runs (2 with `-race`, 1 verbose, 2 with coverage) |
| Five slowest tests | 12.1 s together, about 44% of the package |
| Coverage | `internal/bridge` 94.4–94.6%; total 84.7%; `translate` 75% from its own tests and 90.9% with `-coverpkg=./internal/...` |
| `time.Sleep` in tests | 11 in `internal/bridge`, 15 across `internal/` (re-counted) |
| `Eventually` in tests | 78 in `internal/bridge`, 88 across `internal/` (re-counted) |

The five slowest: `TestEOFAbandonsRequestsLeftUnanswered` 5.05 s; three tests at about 2.0 s each, the `cancelGrace`; `TestRunCompleteWhoseFinishNeverArrivesStillEndsThePrompt` 1.02 s, the `finishGrace`.

Findings:

- **High: timeouts are fixed constants with no clock.** Only `holdQuiet`, `holdLimit`, `replyWait` and run IDs are settable. Fixed: `cancelGrace` 2 s (`bridge.go:561`), `finishGrace` 1 s (`run.go:17`), `cleanupWait` 5 s (`bridge.go:156`), `reconnectWait` 30 s (`bridge.go:1054`), `handOffWait` 5 s (`hold.go:42`), and a 5 s resubscribe wait. The timeout branches never run: `bridge.go:1070-1071` and `hold.go:176-177` are uncovered. Some sleeps exist to show nothing happens, which passes under load whether or not the code is right. **Confirmed.**
- **High: `fakeCrush` cannot fail its reads.** It has no error knob for `Messages`, `SessionBusy` or `Sessions`. Uncovered as a result: `catchUp`, `catchUpTurn`, `rebuildHold`, `restBusy`, the `cancelHeld` error path, a hold ended by a lost stream, `learnParents` failure (`child.go:77-80`), `deleteEmpty` list failure, `reportSessions` and `subscribe` failure. **Confirmed.**
- **High: the fakes model Crush, nothing checks them against Crush, and they disagree.** `SessionModel` differs between the fakes (cause 8). `fakeCrush.DeleteSession` leaves the session in `stored`. `Prompt` replays one script for every prompt onto one channel shared by every session and directory. 29 of 33 recorded traces carry no `run_id`, and `withRunID` adds one, so end-by-`run_id` is mostly tested against data the fake made up. **Confirmed** (trace count re-checked).
- **Medium: live tests are manual.** The 4 tests in `internal/live` are not in CI; `.github/workflows/ci.yml` runs `just test` and `go test -race ./...`. No trace records the Crush version that produced it; seven top-level traces predate Crush v0.104 and the `MinVersion` raise to v0.105.0. **Confirmed.**
- **Strength:** the `Backend` seam keeps tests realistic without HTTP.

A #145 happy-path test is about 40 lines with existing helpers. Asserting "list no longer shows it" needs a fake change; "the bridge forgets the session" is only observable indirectly, since `export_test.go` exposes no session table. Deleting a busy session or one with subagents needs a new live-recorded trace and pays the 2 s `cancelGrace`. #147, #149 and #156 carry the same trace-recording cost. **Inferred.**

## 5. Performance

**Method.** Two throwaway benchmark files, `internal/translate/zz_perf_bench_test.go` and `internal/bridge/zz_perf_bench_test.go`, run with `go test ./internal/translate -bench . -benchmem` and `go test ./internal/bridge -run TestPerf -v`, then deleted. The end-to-end run used `fakeCrush`, the real ACP pipes and an editor that discards updates. Machine: Apple M5 Pro, Go 1.27.4. Crush internals were read from v0.103.0 in the module cache; v0.105.0 is assumed to behave the same (**Inferred**).

Per-decoder cost (**Confirmed**, measured):

| Input | `KeysOf` | `Feed` | `Observe` |
|---|---|---|---|
| `long-text-cancel.sse` (64 events, 4 KB average) | 4.6 µs/event | 8.6 µs/event | 4.6 µs/event |
| `two-children.sse` | 1.4 µs/event | 1.8 µs/event | 1.4 µs/event |
| One 80 KB snapshot | 67 µs, 183 KB, 9 allocs | 130 µs, 357 KB, 12 allocs | 60 µs, 91 KB, 6 allocs |

A 20k-token (80 KB) answer end to end (**Confirmed**, measured):

| Snapshots | SSE bytes | Wall | CPU | Allocated |
|---|---|---|---|---|
| 500 | 21.7 MB | 123 ms | 111 ms | 169 MB |
| 2000 | 86.8 MB | 373 ms | 373 ms | 669 MB |
| 6000 | 260 MB | 1.21 s | 1.25 s | 2.0 GB |

That is about 200 µs per update and about 7.7× the received bytes allocated. Crush debounces message updates to 33 ms, so a turn sees at most about 30 events per second; at 200 µs each the bridge uses about 0.6% of one core. A recorded Gemini turn sent 34 snapshots for 8.6 KB, which extrapolates to about 320 per 20k tokens. **Inferred** from the measurements.

Findings:

- **Low: each snapshot is decoded several times.** `follow` calls `KeysOf`, `Feed` and `Observe` on the same bytes under `trMu` (`bridge.go:754-775`). `KeysOf` decodes the envelope and then the inner payload (`translate/keys.go:33-102`); `Feed` decodes the envelope, the message and each part's data (`translate/translate.go:264-363`); `Observe` decodes again (`subagent/work.go:219`). The review counted about 7 decodes for a message snapshot. Because each snapshot is the whole message, total CPU grows with the square of answer length; at the rates above it does not matter. [03](03-event-parsing.md) has the exact count now and after the proposed changes. **Confirmed.**
- **Medium: a slow editor stalls the directory.** `follow` holds `trMu` while `forward` writes to stdout under the SDK's `writeMu`, with no deadline (`bridge.go:754-775`, `send` at `:1139-1143`). Adding 1 ms to each stdout write took the 2000-snapshot turn from 0.37 s to 3.91 s (1.95 ms per event), and the fake's `Prompt` stayed blocked throughout. **Confirmed**, measured.
- **Medium: an unknown parent freezes the directory for up to 5 s.** `learnTree` runs under `trMu` (`bridge.go:757`) and makes up to `maxParentWalk` sequential `GET` session calls bounded by `learnTreeWait` 5 s (`child.go:47,53-92`). `session/new`, `session/load` and `session/resume` also take `trMu`. One unknown child-session event plus a slow `Session` call made `session/new` in the same directory take 4.95 s, and held every event for that time. The path runs only when the child's `session created` event was missed: after a stream gap, or for trees started by another client. **Confirmed**, measured.
- **Low: Crush rarely drops the bridge, and the bridge recovers.** The bridge buffers 64 events and allows SSE lines from 64 KB to 32 MB (`crush/client.go:455,482`). Crush gives each subscriber a 4096-item queue, merges pending snapshots of the same message, and closes the stream only on overflow. **Unverified** for v0.105.0.
- **Low: memory grows linearly and is never freed.** Translator plus Tracker hold 1.35–1.64 KB per message (N = 1k and 10k); `Tree` 114 B per session; `Agent.sessions` 661 B per session. 10k messages is about 16 MB. **Confirmed**, measured.
- With `--log-level debug`, `diag.Wire` logs every full payload, so the diagnostic file grows by the SSE byte count: about 260 MB for the 6000-snapshot turn. **Inferred.**

## 6. Reliability

The bridge recovers from a dropped event stream and from a restarted shared or `--crush-url` server. It chooses resubscribe or reconnect with a 5 s ping, replays in-flight turns from stored messages, backs off from 100 ms to 5 s (`bridge.go:1078-1079`), and in shared mode ensures the server is up before every reopen (`cmd/acp-bridge/main.go:438-452`). **Confirmed** from source; no failure was induced for this review.

| # | Severity | Failure | Evidence | What the user sees |
|---|---|---|---|---|
| 1 | High | `--managed` Crush crashes | The exit goroutine only logs and closes `s.done` (`crushserver/crushserver.go:134-142`); `s.done` is read only by `pollHealthy` and `Stop`. `ensure` is a no-op outside shared mode (`main.go:440`). `reconnect` retries forever (`bridge.go:1094-1107`). | Every prompt waits 30 s, then fails with "crush is unreachable; the bridge is still reconnecting" (`bridge.go:1071`), until the editor restarts the agent. |
| 2 | High | Crush hung or half-open | `http.Client{}` has no timeout (`crush/client.go:44,52`). The SSE pump has no idle deadline. `reportSessions` and `catchUpSessions` run on a context with no deadline after a reconnect (`bridge.go:1117-1118`), so `reconnects[cwd]` stays set. | The turn spins until `session/cancel` frees it after 2 s. A hung reconnect gives every prompt the 30 s error. |
| 3 | High | `Grant` hangs | `backend.Grant` runs with no timeout (`bridge.go:1393`); `doneAsking` runs only after it returns (`:1409`); `startAsking` refuses an ID already in `a.asking` (`:1324-1334`). | After a reconnect Crush re-delivers the permission, the bridge never asks again, and the turn sticks. |
| 4 | Medium | Editor disconnects mid-turn | `interrupted` returns a cancelled stop reason on `conn.Done()` (`hold.go:340-341`); only `Cancel` calls `backend.Cancel` (`bridge.go:575`). A pending permission falls through to `Deny` and a `Grant` (`bridge.go:1379-1393`). | With `--shared` or `--crush-url` the Crush run keeps spending tokens; the automatic deny overrides a TUI user watching the same session (**Inferred**). |
| 5 | Medium | Two clients answer one permission | `translate` has no "permission resolved" kind (`translate.go:16-31`); the losing answer only logs a warning (`bridge.go:1400-1403`). Permission requests are not withdrawn on `session/cancel` (`docs/architecture.md:87`); question batches are. | The editor's dialog stays open after the TUI answered, and the editor user's choice is ignored. |
| 6 | Medium | Crush version skew | Checked only when a workspace opens (`crush/client.go:140`); `reconnect` treats every `connect` error, including `ErrUnsupportedVersion`, as temporary (`bridge.go:1103-1106`). A `devel` build passes (`crush/version.go:18-21`). | A fresh start reports skew clearly on `session/new`. A downgrade while running retries forever behind the misleading row 1 error. |
| 7 | Medium | Subagent hold with no limit | `--subagent-hold-limit` defaults to 0, meaning none (`main.go:202-204,380`; `hold.go:211-216`). | A held prompt can wait indefinitely; cancelling is the only way out. |
| 8 | Low | Missing credentials | `noProviderError` and `describe` name the provider and variables (`credentials.go`). Detection is by keyword; the provider table follows Crush 0.102.0. | Actionable messages. |
| 9 | Low | Stream lost during a turn; busy session | `errStreamLost` is sent only after resubscribe fails. `crush.ErrBusy` on a prompt is not translated. | The stream message is actionable; a busy session shows a raw "session is busy" HTTP error. |
| 10 | Low | Shutdown clean-up (ADR 9) | A `closing` flag blocks new prompts; clean-up is capped by `cleanupWait` 5 s (`bridge.go:156`). | Safe. A `SIGKILL` leaves probe sessions behind. |
| 11 | Low | Long-running process | `a.sessions` and translator maps are never pruned (cause 1). An SSE line over 32 MiB ends the stream; catch-up recovers. | Memory grows slowly. |

Severity is the reviewer's judgement (**Inferred**); the evidence column is **Confirmed**.

## 7. Recommended changes

Each change has a sub-issue of [#178](https://github.com/jamestelfer/acp-bridge/issues/178), whose "Implementation order" section sequences them with the #177 features they unblock. Each change lists what it unblocks; [04](04-design-session-ownership.md) and [05](05-design-capabilities-and-directory-routing.md) design the first two. None of them changes the ACP surface the bridge advertises or the Crush API calls it makes.

1. **One owner per session.** Explicit turn state on `session` (idle, running, awaiting permission or question), one teardown path, and `Forget(session)` on `Translator`, `Tracker` and `Tree`, which needs a session-to-IDs index in the translator. Fixes the `session` comment and writes down the lock order. Unblocks #133, #145, #147, #149 and #150, and bounds the memory growth in [5](#5-performance). Files: `bridge/bridge.go`, `bridge/run.go`, `bridge/hold.go`, `bridge/child.go`, `bridge/cleanup.go`, `bridge/questions.go`, `subagent/tree.go`, `subagent/work.go`, `translate/translate.go`.
2. **Keep negotiated client capabilities on `Agent`, and add a directory-wide route.** `Initialize` stores `acp.ClientCapabilities`; `configOptions` and `forward` read them. A `forwardWorkspace(cwd, u)` fans an update without a session out to the sessions in that directory. Unblocks capability gating for #149, #156 and #160, and workspace events for #157 and #161. Files: `bridge/bridge.go`, `bridge/models.go`, `bridge/editor.go`.
3. **One table entry per update kind** holding decode, dedup, child policy, emit, restore on load, and catch-up. `restoreUsage`, `restorePlan` and `catchUpSessions` iterate it; child filtering moves to one place. Cuts the 9 wiring sites for #156 and #157 and fixes the missing usage catch-up. Files: `translate/session.go`, `translate/translate.go`, `bridge/usage.go`, `bridge/plan.go`, `bridge/child.go`, `bridge/bridge.go`.
4. **Take network calls and editor writes out of `trMu`.** Translate under the lock, then hand updates to a per-directory sender that keeps them in order. Queue a child's events while its unknown parent is looked up. Decode each event once into a shared envelope for `KeysOf`, `Feed` and `Observe`. Removes the 5 s directory freeze and the editor-write stall; no #177 sub-issue depends on it, but #149's native child sessions would route more traffic through the same lock (**Inferred**). Files: `bridge/bridge.go`, `bridge/child.go`, `bridge/sessions.go`, `translate/keys.go`, `translate/translate.go`, `subagent/work.go`.
5. **Reliability.** Supervise the managed child through a `Done` channel and restart it from `ensure`; give `crush.Client.do` a default deadline and the SSE pump an idle watchdog; time-box `Grant` and the post-reconnect calls; treat `ErrUnsupportedVersion` as permanent and report it; cancel prompted Crush runs on editor disconnect; withdraw permission requests that Crush resolves elsewhere. Fixes failure rows 1–6. Files: `crushserver/crushserver.go`, `cmd/acp-bridge/main.go`, `crush/client.go`, `bridge/bridge.go`, `bridge/hold.go`, `translate/translate.go`.
6. **Tests.** A `timing` option (or clock) covering every constant in [4](#4-testability-and-coverage), then `t.Parallel()`; per-method error knobs on `fakeCrush`; `DeleteSession` that removes from `stored`; per-session scripts; one contract test run through `fakeCrush` and through `crush.Workspace` against `fakecrush.Handler`; the Crush version stamped in every trace by `scripts/record-trace`, with unit tests that fail on a trace older than `crush.MinVersion`. Removes about 12 s of fixed waits, covers the recovery error paths, and lowers the test cost of #145, #147, #149, #156, #158 and #159. Files: `bridge/bridge.go`, `bridge/hold.go`, `bridge/run.go`, `bridge/export_test.go`, `bridge/bridge_test.go`, `fakecrush/fakecrush.go`, `scripts/record-trace`, the trace tests in `translate/recorded_test.go`.

Cause 6 (config state in ad hoc maps) is not a refactor: it is #159's bug (pins lost on a Crush restart) and #160's feature. Decided 2026-12-05: #159 records each session's pin on `session` and re-applies it after a reconnect, as `a.modes` already does for mode; #160 extends the same record with reasoning settings. Change 1 only drops the record at teardown.

Change 6 has no CI job. Decided 2026-12-05: no scheduled `just live -run TestSmoke` job for now; the version stamp and the `crush.MinVersion` check replace it, because they need no provider credential or token spend in CI. They catch stale traces, not Crush behaviour changes; revisit later.

## Verification

Line references re-checked against the tree on 2026-12-05 with `read` and `grep`, and corrected where the reviews had drifted:

| Claim | Result |
|---|---|
| Managed child exit only logged (`crushserver.go:134-142`) and `ensure` a no-op outside shared mode (`main.go:440`) | Confirmed |
| `reconnect` retries every `connect` error | Confirmed at `bridge.go:1094-1107`; the review cited `:1101-1104` |
| `http.Client{}` without timeout (`crush/client.go:44,52`) | Confirmed |
| `startAsking`, `Grant`, `doneAsking` (`bridge.go:1324-1334`, `:1393`, `:1409`) | Confirmed |
| `learnTree` under `trMu`, `learnTreeWait` 5 s (`child.go:47,53-64`; `bridge.go:754-775`) | Confirmed |
| `Agent` fields guarded by `a.mu` (`bridge.go:188-209`) | Confirmed |
| `a.mu.Lock()` sites | 27 in production code; the review said 28 |
| `session` comment | At `bridge.go:231`; the review cited `:233` |
| Session created in `attach` | `bridge.go:457-459` |
| `Initialize` keeps only the form flag | Confirmed at `bridge.go:374-394` |
| `forward` routing and `TurnEnded` case | `bridge.go:1145-1150` and `:1170-1174`; the review cited `:1171-1175` |
| Version check location | `crush/client.go:140`; the review cited `:150-154`, which is now `release` |
| `Translator` maps, `Update` fields, kinds | 13 maps, 33 fields, 15 kinds: confirmed |
| `Tree` has no delete; `Tracker.busy` | Confirmed (`subagent/tree.go:43-62`, `subagent/work.go:39`) |
| Child suppression three ways; catch-up omits usage | Confirmed (`child.go:104`, `translate/session.go:58`, `child.go:137-157`, `plan.go:93-94`) |
| Fixed timeouts | Confirmed; `handOffWait` timeout branch at `hold.go:176` |
| 0 `t.Parallel()`; 29 of 33 traces without `run_id`; CI steps | Confirmed; `time.Sleep` 11 in `internal/bridge` (review: 13) |
| PRs #169, #170, #171 file counts | 22, 20, 23: confirmed from the GitHub API |

The reviews were run on a checkout of the same tree, so unchecked references are expected to hold; they were not all re-read.

## Open questions

- **Config state.** Decided 2026-12-05: #159 owns the per-session config record and re-applies recorded pins after a Crush restart (see the note under [7](#7-recommended-changes)). Unverified: whether Crush emits an event when another client changes a session's pin; without one, a recorded pin can be stale.
- **#149's session model.** Moved to #149: native child sessions want `a.sessions` split into editor-visible, root and reported-as-current sets. Changes 1 and 2 make that possible; the split belongs to #149's design.
- **#133 steering path.** Moved to #133: mid-turn steering through Crush's `hidden_user_message` on a new `Backend` method is #133's own proposal. #133's premise that the bridge folds a mid-turn prompt into the running turn is out of date: every prompt carries a `run_id` (cause 2).
- **Telemetry seam.** Decided 2026-12-05: #179 adopts [02](02-telemetry-abstraction.md)'s option B, so the session and turn types own their spans; it removes the duplicate state machine rather than moving it behind an observer.
- **Replay side effects.** Decided 2026-12-05: `session/load` replay only renders and never drives turn state (#179 step 7, [04](04-design-session-ownership.md#migration)); that step's test covers the held-prompt stop reason, which was not reproduced here.
- **CI change.** Decided 2026-12-05: no live-smoke CI job for now. `scripts/record-trace` stamps each trace with the Crush version that produced it, and the unit tests fail on a trace older than `crush.MinVersion`: no provider credential or token spend in CI, and no `.github/workflows/` change. It catches stale traces, not Crush behaviour changes; revisit later.

## References

- Issues: [#133](https://github.com/jamestelfer/acp-bridge/issues/133), [#145](https://github.com/jamestelfer/acp-bridge/issues/145)–[#152](https://github.com/jamestelfer/acp-bridge/issues/152), [#156](https://github.com/jamestelfer/acp-bridge/issues/156)–[#161](https://github.com/jamestelfer/acp-bridge/issues/161), [#177](https://github.com/jamestelfer/acp-bridge/issues/177)
- PRs: [#169](https://github.com/jamestelfer/acp-bridge/pull/169), [#170](https://github.com/jamestelfer/acp-bridge/pull/170), [#171](https://github.com/jamestelfer/acp-bridge/pull/171), [#176](https://github.com/jamestelfer/acp-bridge/pull/176)
- Bridge source: `internal/bridge/` (`bridge.go`, `child.go`, `hold.go`, `run.go`, `sessions.go`, `plan.go`, `models.go`, `questions.go`, `turns.go`, `editor.go`, `bridge_test.go`), `internal/translate/` (`translate.go`, `keys.go`, `session.go`), `internal/subagent/` (`tree.go`, `work.go`), `internal/crush/` (`client.go`, `version.go`, `models.go`), `internal/crushserver/` (`crushserver.go`, `shared.go`), `internal/fakecrush/fakecrush.go`, `cmd/acp-bridge/main.go`
- Docs: `docs/architecture.md`, `docs/reference/crush-server.md`, [ADR 9](../../adr/0009-delete-empty-sessions-on-exit.md), [ADR 10](../../adr/0010-resubscribe-on-event-stream-loss.md), [ADR 15](../../adr/0015-hold-prompt-until-dispatched-subagents-report.md)
- acp-go-sdk v0.20.0: `connection.go` (concurrent request dispatch, `writeMu`)
- Crush v0.103.0 module cache: `pubsub/broker.go`, `server/proto.go`, `message/message.go` (`defaultUpdateDebounce`)
