# Review guidance

Rules for reviewing changes that lint cannot check. The rules lint does check are in `.golangci.yaml` (sloglint, forbidigo and depguard) and need no review. The trace model is in [ADR 14](docs/adr/0014-diagnostic-traces-through-meta-traceparent.md); the record format is in the package docs of `internal/diag`.

## Diagnostics

- **A handler adopts the inbound span first.** Every `acp.Agent` method that does work starts with `ctx = a.adopt(ctx, req.Meta)`. Work done before that is not in the request's trace.
- **Detached work carries a span.** A goroutine that outlives the call that started it takes a context built from the owning span (a turn, tool call, permission or question context), never the bare `a.serveCtx`. The exception is work that belongs to no operation, such as a child process's output, which uses `diag.WithoutSpan` on purpose.
- **A span ends on every path.** Each `diag.Start` has an `End`, `Fail` or `Abandon` on every return, including errors and shutdown. Long-lived structs hold a `SpanContext` for the current turn or stream, never a span for a whole session.
- **Payloads are recorded only in three places:** the ACP taps (`internal/bridge/acptap.go`), `Client.do` and `Events` in `internal/crush`, and `follow`. A new place that calls `diag.Wire` records a payload twice.
- **Domain identifiers go on the span's start record**, or on its end record when they were not known at the start. Later records of a span carry only the trace context. `session_id` is on a root span's start record, not on every record.
- **Trace scope changes only in `internal/diag`'s policy table**. Call sites name an `Op`; none starts or avoids a trace by other means.
- **New Crush calls go through `Client.do`**, and new messages to the editor go through the `editorConn` wrapper in `internal/bridge/editor.go`, so each is a span with its payload recorded and its trace context stamped.
- **No redaction is added**. The diagnostic file is local and private; do not filter, truncate or mask what is recorded.
- **Stderr carries only three things:** CLI usage errors, the one warning when the diagnostic file cannot be created, and one line when the bridge exits on a fatal error. Everything else is a diagnostic record. Stdout carries ACP only while serving (the hidden `spawn-detached` helper writes only the started child's PID to stdout for its caller).
- **A new record kind, op or domain identifier is documented** in `internal/diag/doc.go`, which the diagnosis skill reads.

## Turn state machine

The boundary is defined in [ADR 28](docs/adr/0028-pure-turn-state-machine.md). Lint and AST tests enforce package purity, `time.AfterFunc` prohibition, `turn.Event`/`turn.Effect` sum-type exhaustiveness (`gochecksumtype`), and single-entry-point stepping (`turn_boundary_test.go`). Reviewers check what static analysis cannot:

- **The runner is dumb.** Reject any `if` in `drivePrompt` that inspects `phase`, `ownEnded`, `steers`, or `Idle` before calling `Step`. Move that condition into `internal/turn`.
- **Never mix observation and mutation in one effect.** Read-only workers (`EffectRunBusyCheck`, `EffectCheckLostRun`, `EffectConfirmLostRun`) return facts only. `internal/turn` validates `PromptGen`, `Attempt`, and live `WorkRev` before authorising mutating effects (`EffectCancelLostRun`, `EffectCancelCrush`, `EffectCommitAnswer`).
- **Every async effect carries its fence, and every async event carries its prompt `Gen`.** Completion events echo their `Fence` untouched, and asynchronous callers (`Cancel`, `handOff`, `drivePrompt`, catch-up) pass `Gen` and `expectedPrompt` so a superseded prompt can never mutate its replacement.
- **Reserve updates and drain steers before `EffectFlushAndAnswer`.** Entering `PhaseAnswering`, claiming `childOpen`, and queueing their fail updates onto `sender` happen under `trMu` *before* `EffectFlushAndAnswer` is published to `p.pending`; `commitAnswer` defers `EffectFlushAndAnswer` while `steers.posting > 0` (up to `TimerSteerWait`); `sender.flush` runs outside all locks.
- **Linearise invalidating state under `trMu`.** Any state that can invalidate an idle commit or change hold quiescence (such as parking lookup admission or drain notifications) must refresh its snapshot and advance `WorkRev` inside `trMu`.
- **Keep exhaustive switches free of `default:`.** When adding a new `Event` or `Effect`, handle it explicitly in `Machine.Step` and `turnRunner.exec` instead of adding a catch-all `default:` branch that defeats `gochecksumtype`.
- **No dropped outcomes.** A transition may discard a stale event, never overwrite an unconsumed higher-precedence ending. Every new ending requires tests racing against hand-off, cancel, stream loss, and close.
- **Rejections carry a reason.** When `Step` ignores an event, it returns a constant reason string for diagnostic logging.
- **Keep straight-line code straight-line.** Do not move ordinary request/response paths (`preparePrompt`, `ListSessions`, `Initialize`) into `internal/turn`.
- **Test at contract boundaries, not only component boundaries.** Pair pure `internal/turn` sequence tests and virtual-time `synctest` runner tests with gated integration tests in `internal/bridge/turn_race_test.go` that pause the real worker call and feed real SSE frames through `streamRunner.dispatch`.
