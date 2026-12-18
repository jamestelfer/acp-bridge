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

- **The runner is dumb.** Reject any `if` in `drivePrompt` that inspects `phase`, `ownEnded`, `steers`, or `Idle` before calling `Step`. Move that condition into `internal/turn`.
- **Every effect carries its fence.** Async effects carry `(promptGen, workRev)` or an attempt token, and completion events echo it untouched.
- **No dropped outcomes.** A transition may discard a stale event, never overwrite an unconsumed higher-precedence ending. Every new ending requires tests racing against hand-off, cancel, stream loss, and close.
- **Rejections carry a reason.** When `Step` ignores an event, it returns a constant reason string for diagnostic logging.
- **Keep straight-line code straight-line.** Do not move ordinary request/response paths (`preparePrompt`, `ListSessions`, `Initialize`) into `internal/turn`.
- **Commit and enqueue stay atomic.** Entering `phaseAnswering`, claiming `childOpen`, and queueing their fail updates onto `sender` happen together before releasing `trMu`; `sender.flush` runs outside all locks.
