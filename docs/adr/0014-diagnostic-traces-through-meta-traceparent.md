# 14. Record diagnostics as traces, carried through `_meta.traceparent`

- **Status**: Accepted
- **Date**: 2026-12-01

## Context

An engineer's local agent should be able to say how the bridge handled an interaction from recorded evidence alone, without guessing or reproducing it. From the evidence it should answer:

- whether an editor request reached the bridge, and what it contained;
- what the bridge sent to Crush and what came back, in what order and when;
- what the bridge sent the editor as a result;
- where processing stopped, stalled or diverged, and what error it hit;
- how long each stage took;
- which configuration and versions were in effect.

That needs every piece of evidence for one interaction to be findable without joining records by time or by matching identifiers. The evidence is local feedback for the engineer and their agents, not something to share or upload.

`acp-go-sdk` shapes what the bridge can do. It roots every handler's context in `context.Background()`, never shows a handler the JSON-RPC ID or the raw bytes, and writes each message as one line under a mutex. Crush's event stream is shared by every session of a directory, so one event does not name the request that caused it. The ACP specification says implementations SHOULD reserve `traceparent`, `tracestate` and `baggage` in `_meta` for W3C trace context ([ACP extensibility](https://agentclientprotocol.com/protocol/v1/extensibility)).

## Decision

- **Correlation is a trace context.** The bridge mints W3C-format trace and span IDs from `crypto/rand`. A domain identifier (ACP session, Crush session, tool call, JSON-RPC ID) is never reused as an ID; it is a field on the span that names it, on the span's start record, or on its end record when it is learned during the span.
- **A trace is one request-like unit of work, never a session or a process.** Each inbound ACP request or notification, each turn Crush runs for another client, each event-stream subscription, reconnect and clean-up, and start-up is its own trace. Work shared across traces, such as a directory's event stream, is linked, from the work that is served to the stream.
- **Only `internal/diag` decides where a trace starts.** Call sites name an operation kind; an unexported table in `diag` says which kinds start a trace. No call site chooses a root.
- **Taps on stdin and stdout carry the context in `_meta.traceparent`.** The reader tap starts a span for each inbound request, records the line as received, and writes the span's `traceparent` into `params._meta` before the SDK sees the line, so the handler the SDK calls can continue the span. The bridge's own sends are stamped from the sending span's context. The writer tap reads the stamp, strips it, and records the stripped line once on the stamped span, so the editor receives each message unchanged. Only the stamp is added or removed; the rest of a line is left as it was.
- **An editor's trace is continued.** When an inbound message already carries a valid `traceparent`, the request's root span takes the editor's trace ID and has the editor's span as its parent. That parent is not in the file.
- **Payloads are recorded only at debug, once, and unredacted.** ACP lines by the taps, Crush HTTP by the client's request path, Crush events where the bridge routes them. The file is local, private (mode 0600) and never uploaded; no redaction is attempted.
- **One file per process, written with `log/slog` as JSON lines.** The record format is documented in the package documentation of `internal/diag`, which the diagnosis skill is written from. Lint (sloglint, forbidigo, depguard) and `REVIEW.md` keep the rules above from eroding.
- **Diagnostics are on by default and use the `--log-*` flags.** `--log-level` (default `info`; `off` writes no file) and `--log-dir` are each backed by an environment variable. There is no format flag, because the format is fixed. The bridge never deletes a file.
- **Stdout carries only ACP, and stderr only three things:** CLI usage errors, one warning when the file cannot be created (the bridge then runs without diagnostics), and one line when it exits on a fatal error. Everything else is a diagnostic record.
- **Crush's version comes only from traffic the bridge already exchanges.** The bridge adds no call for it and never runs or locates the Crush binary. When the traffic carries no version, the version is recorded as `unknown`.
- **Out of scope:** network export, replay or fixture generation, file retention, redaction, and tooling for reading the file beyond the diagnosis skill.
- **Record keys are dotted where they would nest, and underscored within a level.** The rule matches OpenTelemetry's naming guidance, which says: "Use namespacing. Delimit the namespaces using a dot character", "Use underscore only when using dot (namespacing) does not make sense or changes the semantic meaning of the name", and "For each multi-word component of a dot-delimited name, separate the words by underscores (i.e. use snake_case)" (<https://opentelemetry.io/docs/specs/semconv/general/naming/>). A dot is used only where the prefix is a real group of several keys: `rpc.method`, `rpc.id`, `rpc.error_code`; `http.method`, `http.path`, `http.status`; `crush.version`, `crush.url`, `crush.mode`; `client.info`, `client.capabilities`. A key with no group stays one segment (`session_id`, `tool_name`, `tool_call_id`, `permission_id`, `batch_id`, `elicitation_form`, `protocol`, `protocol_version`). No name is both a value and a group. The keys are flat strings, not `slog.Group` values. The record envelope (`time`, `level`, `msg`, `trace_id`, `span_id`, `parent_span_id`) is unchanged.
- **Lint does not check key names.** sloglint v0.12.0 offers only snake, kebab, camel and pascal case for keys (`key_checks.go:45-54`), none of which accepts dots, so its naming check was dropped and nothing replaces it.

## Consequences

- An agent finds everything the bridge did for a session by reading the `session_id` on root span starts, then following links, instead of correlating by time.
- The editor sees no new fields. A message the bridge sent that cannot be stripped is reported at WARN and sent as it is.
- The parent of an editor-continued trace is missing from the file by construction.
- Diagnostic records appear in the file only because call sites pass the right context; the taps, `Client.do` and `follow` are the places that record payloads, and a new one would record a payload twice. `REVIEW.md` says so.
- The span and record names are a contract with the skill. A change to them changes `internal/diag/doc.go` and the skill together.
- Moving to the OpenTelemetry SDK, or exporting records elsewhere, changes `internal/diag` and not the call sites, because call sites use only `Start`, `End`, `Fail`, `Abandon`, `Link` and `Wire`.
