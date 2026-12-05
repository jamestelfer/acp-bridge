# Telemetry abstraction in `internal/bridge`

Status: findings and a recommendation for the owner, 2026-12-05, against `origin/main` at PR #176. #179 adopts the recommendation (option B); decisions on the open questions are recorded under [Open questions](#open-questions). Read-only study: no production code changed, no tests run. Line counts come from a throwaway `go/parser` walk of the package's non-test files (deleted afterwards) and from `grep`.

Marks, as in `docs/research/acp-subagents-background/`: **Confirmed** means read in the code at the cited lines or counted. **Inferred** means it follows from confirmed code but nothing ran it. **Unverified** means not checked.

## Answer

Yes, but the part that needs a better abstraction is narrower than "telemetry". The bridge's telemetry has two layers:

1. **Boundary instrumentation** (ACP taps, `editorConn` stamping, `adopt`, `crush.Client.do`/`Events`, `follow`'s one `diag.Wire`). It sits exactly where ADR 14 and `REVIEW.md` say it must, records each payload once, and is already middleware. Leave it alone.
2. **A shadow turn state machine** (`sessionTrace` and the `turns.go` methods). It tracks turns, other clients' turns, tool calls and pending asks in parallel with the behavioural state, and business code drives it from 31 call sites. This is the problem.

The recommended fix is option B below: the session/turn types proposed in item 1 (`04-design-session-ownership.md`) own their spans, so a span starts or ends in the same transition that changes the state. A concrete diag-backed `turnTrace` type, called on transitions, is the seam. No observer interface and no no-op implementation: `diag` already records nothing when the context carries no logger (`span.go:79-84`). This restructuring alone does not reduce how often each Crush event is parsed. That reduction comes from the shared decode in `03-event-parsing.md`; see [Parsing](#parsing).

## Current state

### What exists only for telemetry

| Layer | Code | Lines | Mark |
|---|---|---|---|
| Boundary | `acptap.go` without `awaitReplies`/`written` (behaviour, see below) | ≈394 of 420 | Confirmed |
| Boundary | `acpjson.go` (stamp/strip `_meta.traceparent` by byte offset) | 192 | Confirmed |
| Boundary | `editor.go`: `editorConn` + `stampedMeta` (15-50), `adopt` (77-83), `recordNegotiation` (85-101) | 60 | Confirmed |
| Shadow state | `turns.go` (whole file) | 440 | Confirmed |
| Shadow state | `editor.go`: `trackTurn` (52-75), `turnLinks` (103-123) | 45 | Confirmed |
| Shadow state | `questions.go:86-136` `settleRecorder` | 51 | Confirmed |
| Shadow state | `bridge.go:546-555` `recordTurnEnd`, `bridge.go:866-874` `linkTurnsToStream` | 19 | Confirmed |
| Root spans inline | `subscribe`, `resubscribe`, `reconnect`, cleanup in `Serve`, `streamOf` (`bridge.go:131-133, 713-740, 836-862, 1086-1091`) | ≈30 | Confirmed |
| **Total** | | **≈1,231 of 5,495 (22%)**: boundary ≈646, shadow ≈555, roots ≈30 | Confirmed |

`internal/crush` adds its own: `Client.do` (`client.go:179-246`) makes each call a `crush.http` span with two wire records, and `Events` (`client.go:427-461`) a `crush.stream` span; `Workspace.stream` (`client.go:95-105`) holds the stream's `SpanContext`.

**Agent methods that exist only for telemetry: 20 of 111 (18%).** 14 in `turns.go` (`ctxFor`, `routeEvent`, `streamCtx`, `startExternalTurn`, `endExternalTurn`, `startTool`, `startToolSpan`, `endTool`, `startAsk`, `endAsk`, `abandonOpen`, `abandonAll`, `endTurn`, `abandonAllTurns`), 4 in `editor.go` (`trackTurn`, `adopt`, `recordNegotiation`, `turnLinks`), 2 in `bridge.go` (`recordTurnEnd`, `linkTurnsToStream`). On other types: 8 `sessionTrace` methods, `openSpans.abandon`, 4 `settleRecorder` methods, 15 `acpTap` methods. **Confirmed.**

### Call sites

| Call | Sites outside its own file | Where | Mark |
|---|---|---|---|
| `ctxFor` (span lookup before a send) | 10 (+4 inside `turns.go`) | `bridge.go:1152, 1221, 1239, 1265, 1290, 1312`; `child.go:287, 321`; `plan.go:17`; `questions.go:54` | Confirmed |
| Span lifecycle: `startTool`/`startToolSpan` 2, `endTool` 2, `startAsk` 2, `endAsk` 4, `endTurn` 1, `endExternalTurn` 1, `abandonOpen` 1, `abandonAllTurns` 1, `trackTurn` 1, `routeEvent` 1, `recordTurnEnd` 1, `linkTurnsToStream` 1 | 18 | `bridge.go:126, 490, 535, 763, 779, 857, 1037, 1173, 1245, 1264, 1289, 1316, 1409`; `child.go:293`; `questions.go:62, 77, 79, 81` | Confirmed |
| Business code writing span-only state (`settling`) | 3 | `bridge.go:1392`; `questions.go:99, 106` (via `settleRecorder`, built at `questions.go:70`) | Confirmed |
| **Business code driving the shadow** | **31** | | Confirmed |
| `adopt` (handler entry, required by `REVIEW.md:7`) | 10 | `bridge.go:375, 403, 465, 566`; `sessions.go:22, 136, 184`; `models.go:106, 108`; `modes.go:45` | Confirmed |
| `a.tap.addEndAttrs` | 4 | `bridge.go:441, 500, 553`; `editor.go:100` | Confirmed |
| `diag.Wire` | 6 | `acptap.go:120` (behind `t.wire`, 12 callers), `bridge.go:767`; `crush/client.go:204, 218, 431, 441` | Confirmed |
| `diag.Start` in bridge | 9 | `acptap.go` 2, `bridge.go` 4 (roots), `turns.go` 3 | Confirmed |

The boundary calls (`adopt`, `addEndAttrs`, `diag.Wire`, root `diag.Start`) are where ADR 14 requires them. The 31 shadow calls are spread through rendering, permission, question and subagent code.

### Where span state and behaviour cross

No business code branches on span state today: `ctxFor`'s `ok` result is read only by `routeEvent` (`turns.go:141`). **Confirmed.** The coupling runs the other way. The shadow holds facts that behaviour lacks, and behaviour has to feed it inputs that exist only for it:

1. **`s.trace.asks` is the only per-session list of pending asks** (`turns.go:27, 348-361`). `a.asking` is keyed by permission ID with no session (`bridge.go:1321-1335`); `a.batches` covers questions only. Item 1's "awaiting" state needs this list. **Confirmed.**
2. **`s.trace.turn`/`external` is the only record that another Crush client is running a turn in a session** (`turns.go:20-21`). `routeEvent` derives it from `isTurnWork` (`turns.go:89-98, 126-127`). `s.active` covers only this editor's prompts. #133 and #150 need this fact. **Confirmed.**
3. **`settling` is span state that business code must set.** `askPermission` stores it before `Grant` (`bridge.go:1392`, "from here this goroutine ends the permission span"). Questions wrap the `Backend` in `settleRecorder` only to set it and to collect end attributes (`questions.go:70, 86-136`). The rule it encodes (an ask whose outcome is being posted must not be abandoned by a turn or tool end) is ask lifecycle, kept in the telemetry layer. **Confirmed.**
4. **`closeChildCalls` builds a fake `translate.Update{ToolCallID, IsError: true}` to close a span** (`child.go:293`), because `endTool` takes an `Update` (`turns.go:314`). **Confirmed.**
5. **The shadow models more lifecycle than behaviour does.** `endTool` abandons the asks under a finished tool call (`turns.go:318-331`). Behaviour cancels question batches for that tool call (`bridge.go:1227`), but a permission whose tool call finished is never withdrawn from the editor (Reliability report: "permission answered elsewhere not withdrawn"). **Confirmed** for the code; the user-visible effect is from the Reliability report.
6. **The subagent-outlives-turn policy is written twice.** `takeOwnOpen` keeps child spans open using `subagent.IsChild` (`turns.go:234-239`); `s.childOpen` and `closeChildCalls` keep the same set for the editor (`bridge.go:265-268`, `child.go:270-296`). **Confirmed.**
7. **Event order in `follow` is set by attribution.** `Feed` runs before `routeEvent` "only so an event that starts another client's turn is recorded inside that turn" (`bridge.go:755-772`). **Confirmed.**
8. **Behaviour lives inside the ACP tap.** `awaitReplies`/`written` (`acptap.go:61-77, 250-258`) let `Serve` wait for in-flight responses at disconnect (#108, `bridge.go:141-151`), because only the tap sees a response written. **Confirmed.** This is reasonable placement and is not proposed to move.
9. **The ask span's context is the ask's work context.** `startAsk` returns the context that `askPermission` uses for `RequestPermission` and `Grant` (`bridge.go:1316-1318`) and that `beginBatch` wraps for the question's cancellation (`questions.go:62-63`). So any seam must return contexts. A fire-and-forget listener cannot do the job. **Confirmed.**
10. **Stream span identity bypasses `Backend`** through a type assertion (`bridge.go:734-740`) and sits on `workspace.stream` (`bridge.go:222`). **Confirmed.** Out of scope here; listed in [Open questions](#open-questions).

Smaller findings: `diag.OpElicitation` (`span.go:37`) is never started anywhere, yet `doc.go:210` documents it. The skill's op list leaves it out (`SKILL.md` section 2). **Confirmed.** `translate.Keys.Role` is set (`keys.go:45`) and never read in production code. **Confirmed.**

### Invariants any change must keep

Taken from ADR 14, `internal/diag/doc.go`, `REVIEW.md:5-16` and `.agents/skills/diagnose-acp-bridge/SKILL.md`:

- One trace per request-like unit (`acp.in`, `crush.turn`, `crush.subscribe`, `crush.reconnect`, `cleanup`, `bridge.start`), never per session. Only the policy table (`span.go:44-51`) picks roots.
- Each payload is recorded once, on the most specific span: ask, else tool call, else turn, else the last turn, with `after_turn_end`/`ms_since_turn_end`. Otherwise it is unattributed with one of the fixed reasons (`doc.go:110-125`; skill recipe E lists them).
- Recording happens only in the taps, `Client.do`/`Events` and `follow` (`REVIEW.md:10`).
- Sends to the editor carry the sending span's `traceparent` in `_meta`. The writer tap strips it (`editor.go:15-50`, lint rule `.golangci.yaml:87-88`).
- The span tree under a turn is tool_call → permission/question → acp.out/crush.http. Open spans end abandoned with these reasons, which the skill and doc quote: `turn ended`, `stream lost`, `stream ended`, `the tool call finished first`, `a prompt started` (as `ended_by`), `a prompt started first`, `the batch was withdrawn before it was answered`, `the bridge is stopping`, `connection closed`, `withdrawn by the bridge`.
- Subagent tool_call/permission spans (`<child>:<id>`) outlive the root's turn. A subagent's tool_call still open when its held prompt answers ends failed.
- Every started span ends on every path. `diagtest.New` fails a test on a never-ended, unparented or unknown-op span (`diagtest.go:40-58, 98-128`).

Tests that guard the contract: 38 tests in `acp_trace_test.go` (18), `event_routing_test.go` (15) and `turns_internal_test.go` (5); 8 span-tree snapshots in `__snapshots__/event_routing_test.snap` (`rec.Tree()`); `WireDuplicates` checks in `acp_trace_test.go`, `event_routing_test.go` and `tool_order_test.go`. **Confirmed.**

## Options

| | A. Observer interface | B. Spans owned by domain objects (item 1) | C. Boundary middleware only | D. OpenTelemetry API |
|---|---|---|---|---|
| Shape | `turnObserver` with `OnTurnStarted`, `OnToolStarted`, `OnAskStarted`, `OnTurnEnded`…; a diag implementation and a no-op | `turn`/`ask`/`toolCall` (04) carry a span handle; a concrete `turnTrace` starts and ends spans in the transition that changes state, and answers `contextFor`/`route` | `Backend` decorator (or `http.RoundTripper`) for Crush calls, `editorConn` and taps for ACP, context propagation; no domain spans | `go.opentelemetry.io/otel/trace` behind `diag`, or replacing it; a custom `SpanProcessor` writes the same JSONL |
| What moves | `turns.go` and `trackTurn`/`turnLinks` into the diag observer; the 31 call sites become observer calls | `sessionTrace` fields into 04's types (`asks`, `phase=external`, `settling`); `turns.go` methods onto `turnTrace`; `ctxFor` becomes one lookup per update in `forward` | `crush.http` from `Client.do` into a decorator; tool_call/permission/question/crush.turn spans have nowhere to live | `diag.Start/End/Fail/Abandon/Link` internals; possibly call sites |
| What stays | Taps, `editorConn`, `Client.do`, `follow`'s Wire, `diag` | Same, plus `diag`'s API and policy table unchanged | Taps, `editorConn` | Shadow state machine; all bridge call sites (ADR 14 consequences) |
| Shadow state machine | **Stays**: the observer must still track turn/tool/ask to return the most specific context (finding 9) | **Removed**: one state machine, spans follow it | Removed with the domain spans | Stays |
| Business-code calls | 31 → ≈31 renamed calls | 31 → 0 direct span calls; transitions the item-1 code makes anyway, plus 1 context lookup per update | 31 → 0 | 31 unchanged |
| Tests | Unit tests could assert observer calls with a fake, which is weaker than `diagtest`; the 38 contract tests unchanged | `turns_internal_test.go` (5) becomes turn-transition tests that check phase and records together; 8 snapshots and the other 33 tests must pass unchanged | Snapshots change: tool_call/permission/question nodes disappear | `diagtest` rewritten against an exporter; snapshot statuses change |
| Risk to file contract | Low: same records | Medium during migration (span start and end points move); guarded by snapshots and `diagtest.Problems` | **Breaks** `doc.go:110-143` and skill recipes B–D (a `tool_call` holds its tool's events) | High: OTel has no `abandoned` status, writes on end, and has no root policy table; ADR 14 rules out export |
| Interaction with item 1 | Independent, so it can ship first, but item 1 then needs its own ask registry and external-turn phase, which duplicates the observer's | Depends on 04; supplies 04's per-session ask registry, external phase and teardown | Independent | Independent |
| No-op value | Little: `diag` already discards without a logger (`span.go:79-84`); ID generation still runs (`ids.go:14-24`) | n/a | n/a | n/a |
| Verdict | Moves the problem without removing it | **Recommended** | Rejected: cannot place SSE events on domain spans | Rejected: cost with no gain on the actual problem |

**Notes on C.** A `Backend` decorator sees `Grant(ctx, raw, action)`, not HTTP method, path, headers and status, so it would record less than `Client.do` does today (`client.go:182-221`). An `http.RoundTripper` could reproduce `crush.http`, but would have to tee bodies that `do` already reads whole. It would save about 20 lines in `crush` and change `REVIEW.md:10` and ADR 14's list of recording points. **Inferred.** The domain spans and the "most specific span" rule for SSE events need turn, tool and ask state, which no boundary has.

**Notes on D.** OTel's SDK can emit start records from `SpanProcessor.OnStart`, but `abandoned` would become an attribute on `Error` or `Unset`, and the root policy would still need a `diag` wrapper. Today's 6 direct module dependencies (`go.mod:5-12`) would grow by the OTel API and SDK modules plus their transitive dependencies. **Inferred.** It changes `diag` and leaves the bridge's shadow state machine where it is.

**Why not an interface in B.** There is one real implementation. Tests already observe spans through `diagtest`, which checks the file itself. A fake observer would check calls instead of records, which is a weaker test. An interface can be added if a second implementation ever exists. 04 calls the same seam "the observer" and gives it an opaque span handle on `ask` and `turn`. `turnTrace` below is that observer, as a concrete type.

## Recommendation: B, through a concrete `turnTrace`

### Sketch

```go
// turnTrace records a session's turn as diag spans. The session's turn
// (04) decides state under s.mu; turnTrace is called after unlock with the
// transition, so no log write happens under s.mu. It never decides state.
type turnTrace struct {
	serve context.Context // logger, no span
	// Span handles written only by turnTrace, stored on 04's types:
	//   turn.span  spanRef  // acp.in context (prompt) or the crush.turn it started
	//   turn.last  lastTurn // SpanContext, op, ended-at, for trailing events
	//   ask.obs    askSpan
	//   toolCall.obs spanRef
}

type spanRef struct {
	ctx  context.Context // carries the span; children start from it
	span *diag.Span      // nil when the span belongs to someone else (acp.in: the tap ends it)
}

type askSpan = spanRef

// Transitions. Start before publish: the span exists before its handle is
// visible. End after unpublish: the handle is gone before the end record.
func (t *turnTrace) promptStarted(ctx context.Context, ended *spanRef) spanRef // ends ended with ended_by "a prompt started"
func (t *turnTrace) externalStarted(sessionID string, stream *diag.SpanContext) spanRef
func (t *turnTrace) turnEnded(tr transition, open openSet)                // crush.turn End(provider, model, stop_reason); open abandoned "turn ended"
func (t *turnTrace) toolStarted(turn spanRef, id, name string) spanRef
func (t *turnTrace) toolFinished(tc spanRef, failed bool, orphans []askSpan) // orphans abandoned "the tool call finished first"
func (t *turnTrace) askOpened(parent spanRef, op diag.Op, attrs ...slog.Attr) askSpan // ctx is the ask's work context
func (t *turnTrace) askClosed(a askSpan, err error, abandoned string, attrs ...slog.Attr)
func (t *turnTrace) closed(open openSet, reason string)                   // stream lost, shutdown, session close

// Lookups, read from 04's turn under s.mu by the caller.
func (t *turnTrace) route(w *workspace, s *session, keys translate.Keys, keysErr error, updates []translate.Update) (context.Context, string, []slog.Attr)
```

What changes for callers:

- `ctxFor` + send (10 sites) becomes: `forward` resolves the target span once per update (ask > tool > turn > last turn) and passes the context to the renderer. `ToolCallStarted` uses the context `toolStarted` returns.
- `startAsk` returns the `askSpan`. The ask's `settling` is a field of 04's `ask` and is set by the ask's own `settle()` method. `settleRecorder` keeps only the end attributes (`outcome`, `resolved`/`reply`); whether they stay unchanged is the implementer's choice in #179 (open question 3).
- `closeChildCalls` calls `tc.fail(reason)` on 04's `toolCall`. No synthetic `Update`.
- `abandonAllTurns`, `abandonAll` and `abandonOpen` become 04's `session.close(reason)` and the stream-loss transition, with `takeOpen(force)` semantics kept (`turns.go:226-267`).

What does not change: `internal/diag` (API, policy table, record format), `acptap.go`, `acpjson.go`, `editorConn`, `adopt`, `addEndAttrs`, `crush.Client.do`/`Events`, `follow`'s single `diag.Wire`, the root spans in subscribe/resubscribe/reconnect/cleanup, `diagtest`, and every reason string listed under [Invariants](#invariants-any-change-must-keep).

### Migration, in small PRs

Each PR must leave the 8 `event_routing_test.snap` trees, the `WireDuplicates` checks and `diagtest.Problems` unchanged and passing.

1. **Move without changing behaviour (independent of item 1).** Rename `sessionTrace` to `turnTrace` state and move the 14 `turns.go` methods plus `trackTurn`, `turnLinks` and `linkTurnsToStream` off `Agent`, passing `serveCtx` and the stream explicitly. Agent goes from 111 methods to 94. `turns_internal_test.go` retargets.
2. **Remove synthetic inputs.** `endTool(id, failed)` replaces the `Update` parameter (`child.go:293`). `startAsk` returns an `askSpan` handle with `settle()` instead of a bare `*atomic.Bool` (`turns.go:349-361`, `bridge.go:1392`, `questions.go:70`). Delete `OpElicitation` from `span.go:37` and `doc.go:210`. It is never emitted and the skill already omits it, so the file does not change.
3. **Land with 04's turn phases.** `phase=external` replaces `trace.turn`/`external`. `turn.asks` with `ask.obs` replaces `trace.asks`. `settling` becomes ask state. `turnTrace` is called with 04's `transition` after `s.mu` is released. The race guarded by `TestExternalTurnNeverSurvivesUnderAPromptsTurn` (`turns_internal_test.go:40`) is now decided by the phase change under `s.mu`.
4. **One lookup per update.** `forward` resolves the target context once. All 10 `ctxFor` render sites go.
5. **Teardown.** 04's `session.close(reason)` ends open spans through `turnTrace.closed`. The new reason `session closed` goes into `doc.go` and skill recipe C's reason notes; shutdown keeps `the bridge is stopping`. This is the only file-contract addition, and it ships with #145 or #147 (open question 1).

After step 5 the shadow state machine is gone. `turnTrace` owns only `turn.last`, the trailing-turn data that exists purely for attribution. Business code no longer starts, ends or looks up spans directly. **Inferred** size: `turns.go` drops from 440 lines to about 250 of `turnTrace`, because lifecycle bookkeeping (`takeOpenWhere`, map management) moves to 04's types, where the behaviour needs it anyway.

## Parsing

Telemetry's share of the per-event parse count (`03-event-parsing.md` owns the full count):

- `routeEvent` is the only production reader of `Keys.ToolCallIDs`, `PermissionID` and `BatchID` (`turns.go:130-131`). For a `message` event, `KeysOf` decodes the envelope, the message, and every `tool_call`/`tool_result` part's data, just to collect `ToolCallIDs` (`keys.go:31-50, 95-107`). The per-part decodes exist only for attribution. The envelope and message decodes also serve `learnTree` (`child.go:53-64`: `Type`, `SessionID`, `ParentSessionID`). **Confirmed.**
- At debug level, `diag.Wire` validates each payload (`jsontext.Value.IsValid`, a full scan) and copies it (`Clone`) (`wire.go:59-64`). slog's JSON handler then encodes it. **Confirmed** for validate and copy. The encoder's extra pass is **Inferred**. At the default `info` level `Wire` returns at the `Enabled` check (`wire.go:41-45`).

None of options A–C changes the number of parses: they move who calls `diag`, not what is decoded. **Inferred.** B helps 03 in one way: once `route` reads 04's open tool calls and takes the event's tool-call IDs from the single decoded event that 03 proposes, `KeysOf`'s per-part decodes can go. That removes 1 decode per tool part of each `message` snapshot. A snapshot carries every tool call of the turn so far, so this grows with turn length. **Inferred.**

## Open questions

1. **Teardown reason.** Decided 2026-12-05: session close gets a new `session closed` reason, added to `doc.go` and the skill when #145 or #147 ships; shutdown keeps "the bridge is stopping". Reusing `turn ended` would hide why the turn ended.
2. **`StreamSpan()` on `Backend`.** Moved to [#186](https://github.com/jamestelfer/acp-bridge/issues/186), which keeps the type assertion (`bridge.go:734-740`) because it changes no other `Backend` method. Folding it into `Backend` would fit [#182](https://github.com/jamestelfer/acp-bridge/issues/182)'s contract test; neither issue commits to it.
3. **`settleRecorder`'s end attributes.** Implementer's choice in #179: keep `outcome`, `resolved` and `reply: lost` as they are, which needs a return value from `questionHandler.Handle` (`questions.go:23-25`), or drop them.
4. **`Keys.Role`.** Implementer's choice in #179: it has no production reader; drop it or keep it for tests.

## References

- [ADR 14](../../adr/0014-diagnostic-traces-through-meta-traceparent.md); `internal/diag/doc.go`, `span.go`, `ids.go`, `wire.go`, `handler.go`, `diagtest/diagtest.go`
- `.agents/skills/diagnose-acp-bridge/SKILL.md`; `REVIEW.md` (Diagnostics); `.golangci.yaml:34-88, 161-175`; `docs/architecture.md:131-140`
- `internal/bridge/turns.go`, `editor.go`, `acptap.go`, `acpjson.go`, `questions.go:19-136`, `child.go:95-296`, `bridge.go:81-151, 215-275, 546-555, 713-874, 1032-1038, 1139-1412`, `plan.go:13-19`; `internal/crush/client.go:95-105, 179-246, 427-461`; `internal/translate/keys.go`
- Diagnostics PRs: #100, #101, #102, #103, #104, #105, #106, #114, #143; disconnect handling #108
- Related research: `00-index.md`, `01-review-findings.md`, `03-event-parsing.md`, `04-design-session-ownership.md`, `05-design-capabilities-and-directory-routing.md` in this directory
- Issues the recommendation unblocks with item 1: #133, #145, #147, #150
