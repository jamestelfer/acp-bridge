# Review guidance

Rules for reviewing changes that lint cannot check. The rules lint does check are in `.golangci.yaml` (sloglint, forbidigo and depguard) and need no review. Requirement IDs (C3, E6 and so on) refer to `docs/diagnostics-requirements.md`; the record format is in the package docs of `internal/diag`.

## Diagnostics

- **A handler adopts the inbound span first.** Every `acp.Agent` method that does work starts with `ctx = a.adopt(ctx, req.Meta)`. Work done before that is not in the request's trace.
- **Detached work carries a span.** A goroutine that outlives the call that started it takes a context built from the owning span (a turn, tool call, permission or question context), never the bare `a.serveCtx`. The exception is work that belongs to no operation, such as a child process's output, which uses `diag.WithoutSpan` on purpose.
- **A span ends on every path.** Each `diag.Start` has an `End`, `Fail` or `Abandon` on every return, including errors and shutdown. Long-lived structs hold a `SpanContext` for the current turn or stream, never a span for a whole session (C5, C6).
- **Payloads are recorded only in three places:** the ACP taps (`internal/bridge/acptap.go`), `Client.do` and `Events` in `internal/crush`, and `follow`. A new place that calls `diag.Wire` records a payload twice.
- **Domain identifiers go on the span's start record**, or on its end record when they were not known at the start (C3). Later records of a span carry only the trace context. `session_id` is on a root span's start record, not on every record.
- **Trace scope changes only in `internal/diag`'s policy table** (C8). Call sites name an `Op`; none starts or avoids a trace by other means.
- **New Crush calls go through `Client.do`**, and new messages to the editor go through the `editorConn` wrapper in `internal/bridge/editor.go`, so each is a span with its payload recorded and its trace context stamped.
- **No redaction is added** (D3). The diagnostic file is local and private; do not filter, truncate or mask what is recorded.
- **Stderr is limited to E6's cases:** CLI usage errors, the one warning when the diagnostic file cannot be created, and one line when the bridge exits on a fatal error. Everything else is a diagnostic record. Stdout carries ACP only (E5).
- **A new record kind, op or domain identifier is documented** in `internal/diag/doc.go`, which the diagnosis skill reads.
