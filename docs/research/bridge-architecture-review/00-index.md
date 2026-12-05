# Research: architecture review of `internal/bridge`

Status: research notes for the owner's restructuring decision. Every question raised is decided or moved to a feature issue; decisions taken on 2026-12-05 and 2026-12-06 are listed under [Open questions](#open-questions). Accessed 2026-12-05. Bridge state: `origin/main` after PR [#176](https://github.com/jamestelfer/acp-bridge/pull/176), acp-go-sdk v0.20.0, Crush v0.105.0 minimum (`crush.MinVersion`).

The review asked one question: what in the bridge's structure makes the ACP features tracked in [#177](https://github.com/jamestelfer/acp-bridge/issues/177) hard to add, and what should change first.

## Documents

| File | Scope |
|---|---|
| [01-review-findings.md](01-review-findings.md) | The review: verdict; structural causes behind #177 with per-sub-issue friction; module depth; structures and locking; testability and coverage; performance benchmarks; reliability failure modes; six recommended changes |
| [02-telemetry-abstraction.md](02-telemetry-abstraction.md) | Options for abstracting the `internal/diag` span bookkeeping that runs through `internal/bridge` |
| [03-event-parsing.md](03-event-parsing.md) | How many times each incoming Crush event is parsed now, and after the proposed changes |
| [04-design-session-ownership.md](04-design-session-ownership.md) | Design: one owner per session, with explicit turn state and a single teardown |
| [05-design-capabilities-and-directory-routing.md](05-design-capabilities-and-directory-routing.md) | Design: retained client capabilities and directory-wide event routing |

Each document marks claims **Confirmed** / **Inferred** / **Unverified** and ends with its own open questions and references. Line numbers refer to the tree above.

## Findings

### Review (01)

- **Well tested from the outside, one god object inside.** Tests drive the real ACP connection against recorded Crush traces; `internal/bridge` coverage is 94.4–94.6%. `Agent` has 111 methods over 6 concerns and per-session state sits in 7 stores with no owner ([01 Summary](01-review-findings.md#summary), [01 §2](01-review-findings.md#2-module-depth)).
- **Eight structural causes block #177.** Sessions cannot be removed; turn state has no authority; client capabilities are discarded; each update kind is wired in about 9 places; workspace-wide events have no route; config state lives in ad hoc maps; `a.sessions` has three roles; each Crush capability touches four places ([01 §1](01-review-findings.md#1-structural-issues-that-block-177)).
- **Friction.** Of 15 #177 sub-issues examined, #145, #147, #149, #156 and #157 are high friction and #160 is medium–high ([01 §1.2](01-review-findings.md#12-friction-per-177-sub-issue)). PRs #169, #170 and #171 each touched 20–23 files to add one update kind ([01 §1.3](01-review-findings.md#13-change-amplification)).
- **Performance is adequate; the lock is the limit.** About 200 µs per update and 0.6% of one core during a streamed answer. The per-directory `trMu` is held across the editor write and up to 4 parent-lookup GETs: a 1 ms slower editor write took a 2000-update turn from 0.37 s to 3.91 s ([01 §5](01-review-findings.md#5-performance)).
- **Reliability.** Three high-severity gaps: a crashed `--managed` Crush is never restarted, Crush HTTP calls have no deadline, and a hung `Grant` blocks re-delivery of a permission ([01 §6](01-review-findings.md#6-reliability)).
- **Six recommended changes:** one owner per session (#179); retained client capabilities and a directory-wide route (#180); one table entry per update kind (#185); network calls and editor writes out of `trMu` with one parse per event (#186); reliability fixes (#183, and #184 after #179); test timing, fake fidelity and version-stamped traces (#182) ([01 §7](01-review-findings.md#7-recommended-changes)). The first two unblock 9 of the #177 sub-issues examined. [#178](https://github.com/jamestelfer/acp-bridge/issues/178) holds the implementation order.

### Telemetry abstraction (02)

- **Yes, but only the turn-tracking layer needs it.** The boundary taps (ACP line taps, `editorConn` stamping, `crush.Client.do`, the one `diag.Wire` in `follow`, about 646 lines) are already middleware and stay. The problem is `sessionTrace` and `turns.go` (about 555 lines, 20 of `Agent`'s 111 methods): a second turn state machine kept only for spans, driven from 31 business call sites, and the only holder of pending asks per session and of other clients' turns ([02](02-telemetry-abstraction.md)).
- **Recommendation: option B.** The turn, ask and tool-call types from 04 own their spans and start or end them on the same transition that changes state. An observer interface (A) would move the duplicate state machine rather than remove it; edge-only middleware (C) cannot attach Crush events to tool-call and ask spans, so it breaks the diagnostic file; the OpenTelemetry API (D) has no `abandoned` status. The diagnostic file format and the skill recipes are unchanged; five PRs, the first taking 17 methods off `Agent`.

### Event parsing (03)

- **Only change 4 cuts parses.** Today every `message` event is read in 6 full passes (two each in `KeysOf`, `Feed` and `Observe`) plus 1–2 per part; other events take 4–6, and debug logging adds 2. Changes 1, 2, 5 and 6 leave this unchanged; change 3 helps only if table entries read a parsed event ([03](03-event-parsing.md)).
- **One pass after change 4**, with a streaming parser in a new leaf package reused per workspace; tool-result `metadata` (JSON in a string) keeps its own pass. A throwaway prototype measured 4.1–4.4× less CPU on recorded traces and 6.5× on an 80 KB snapshot, with 3.7–6.1× fewer bytes allocated. Decoder reuse is required: a decoder per event allocated 2.1× more than today.
- **The quadratic cost stays.** Crush sends the whole message on every update (one 9,249-byte message arrived as 34 snapshots totalling 208 KB); only a Crush-side change removes that.

### Design: session ownership (04)

- **Explicit turn state.** Each `session` gets one phase (idle, external, running, held, cancelling, closed), a set of pending asks, and one `session.mu` in place of 7 per-session mutexes, with a written lock order `trMu` → `session.mu` → leaves. A `status()` snapshot answers #133, #150 and #149 ([04](04-design-session-ownership.md)).
- **One prompt value per `session/prompt`**, with a generation number, fixes two inferred hand-off races. `Agent.asking`, `Agent.batches` and the `settling` flag move onto the session.
- **One teardown.** `Agent.dropSession` releases every owner, using new `Tree` child index and `Forget`, `Tracker.Forget`, and a Translator keyed by session; shutdown is the first caller. Seven PRs; only the last (load replay stops changing live turn state) changes behaviour.

### Design: capabilities and directory routing (05)

- **Capabilities kept once.** `Initialize` stores an immutable `clientCaps` (elicitation form, compaction, boolean config, subagents) in an `atomic.Pointer`; the first `initialize` wins. Each gate is checked where the choice is made, not by a filter in `forward` ([05](05-design-capabilities-and-directory-routing.md)).
- **Directory route.** Scope is a column of the per-kind table (change 3), so `Update` gains no routing field. `forwardWorkspace` keeps the last value per directory under `trMu` and sends it to root sessions in ID order, to a loaded or resumed session before its response, and to a new session only after its `session/new` response is written. The existing mode fan-out in `modes.go` is the first consumer, which fixes an inferred ordering race. Three PRs; the third (translator scope) ships as the first PR of #157.

## Open questions

Collected from each document; see each for detail.

### Decided

- 2026-12-05: #159 owns the per-session config record (model pin, later reasoning settings) and re-applies recorded pins after a Crush restart; it is not part of change 1 ([01](01-review-findings.md#open-questions)).
- 2026-12-05: no live-smoke CI job for now. `scripts/record-trace` stamps each trace with the Crush version that produced it, and the unit tests fail on a trace older than `crush.MinVersion`: no provider credential or token spend in CI. It catches stale traces, not Crush behaviour changes; revisit later ([01](01-review-findings.md#open-questions)).
- 2026-12-05: span ownership follows 02's option B, carried by #179 ([01](01-review-findings.md#open-questions), [02](02-telemetry-abstraction.md)).
- 2026-12-05: `session/load` replay only renders and never drives turn state (#179 step 7) ([04](04-design-session-ownership.md#open-questions), [01](01-review-findings.md#open-questions)).
- 2026-12-05: the `session closed` teardown reason is added when #145 or #147 ships; shutdown keeps "the bridge is stopping" ([02](02-telemetry-abstraction.md#open-questions)).
- 2026-12-05: the first `initialize` wins; a repeat keeps the first caps and logs a warning, because rejecting it would change the ACP surface ([05](05-design-capabilities-and-directory-routing.md#open-questions)).
- 2026-12-05: directory values reach a loaded or resumed session before its response, matching `restorePlan`; a new session gets them after its response ([05](05-design-capabilities-and-directory-routing.md#open-questions)).
- 2026-12-05: 05's PR 3 (translator workspace scope) ships as the first PR of #157, because alone its only consumer would be a log line ([05](05-design-capabilities-and-directory-routing.md#open-questions)).
- 2026-12-06: the bridge does not ask Crush for part deltas for now. The snapshot cost is under 1% of a core and shows only in debug diagnostic files and remote `--crush-url` bandwidth; asking Crush, or recording deltas in the debug file, would each change a contract the bridge depends on. Revisit if either becomes a reported problem ([03](03-event-parsing.md#open-questions)).
- 2026-12-06: adding an update kind takes 4 sites in 2 files: the `Kind` constant, its `kinds` entry and its `Update` field in `translate`, and one bridge entry. One site overall would mean moving ACP rendering into `translate`. #178's acceptance criterion says so ([#185](https://github.com/jamestelfer/acp-bridge/issues/185)).
- 2026-12-06: a permission grant to Crush is time-boxed at 10 s, starting after the editor answers; the user's decision has no deadline. When Crush re-delivers a request whose grant failed, the bridge first sends an agent message saying why it is asking again ([#184](https://github.com/jamestelfer/acp-bridge/issues/184)).
- Moved to [#186](https://github.com/jamestelfer/acp-bridge/issues/186): `StreamSpan()` on `Backend`, and whether `Backend.Messages` and `Backend.Events` carry parsed events. #186 keeps all three as they are and parses in `follow` ([02](02-telemetry-abstraction.md#open-questions), [03](03-event-parsing.md#open-questions)).
- Implementer's choice in #179: `settleRecorder`'s end attributes, `Keys.Role`, and whether the Translator and Tracker ignore unattached sessions ([02](02-telemetry-abstraction.md#open-questions), [04](04-design-session-ownership.md#open-questions)).
- Implementer's choice in #186: typed tool `input`/`params`/`metadata`, a pre-validated `diag.Wire` payload, and a field-order trace check ([03](03-event-parsing.md#open-questions)).

### Moved to feature issues

- #133: steering through `hidden_user_message` (#133's own proposal), into another client's turn, and on an idle root with children working. #133's premise that the bridge folds a mid-turn prompt into the running turn is out of date: every prompt carries a `run_id` ([01](01-review-findings.md#open-questions), [04](04-design-session-ownership.md#open-questions)).
- #145: whether another client's `session deleted` event drops the bridge's session ([04](04-design-session-ownership.md#open-questions)).
- #147: whether Crush's current-session record is one per client or a set ([04](04-design-session-ownership.md#open-questions)).
- #149: splitting `a.sessions`, `running` for a held root, and directory values for restricted child sessions ([01](01-review-findings.md#open-questions), [04](04-design-session-ownership.md#open-questions), [05](05-design-capabilities-and-directory-routing.md#open-questions)).
- #161: seeding the permission-mode slot from Crush's `permission_mode` at workspace open ([05](05-design-capabilities-and-directory-routing.md#open-questions)).

## References

- Tracking issue: [#177](https://github.com/jamestelfer/acp-bridge/issues/177)
- Earlier research in this format: [`../acp-subagents-background/`](../acp-subagents-background/00-index.md)
- Design and decisions: [`docs/architecture.md`](../../architecture.md), [`docs/adr/`](../../adr/README.md)
