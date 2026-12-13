# Diagnostics

Schema and semantics of the JSON Lines diagnostic files written by `acp-bridge`.

Each bridge run creates one owner-only (`0600`) file inside `--log-dir` (`CRUSH_ACP_LOG_DIR`) named `acp-bridge-<YYYYMMDDTHHMMSSZ>-<pid>.jsonl`. The bridge never deletes diagnostic files. Records are structured [`log/slog`][slog] JSON lines grouped into traces ([ADR 14](../adr/0014-diagnostic-traces-through-meta-traceparent.md)).

> [!WARNING]
> At `--log-level debug`, diagnostic files record **unredacted** ACP messages, Crush HTTP payloads, SSE events, and forwarded environment variables. Treat them as private and do not share them without scrubbing secrets.

## Log levels

| Level | Recorded |
| --- | --- |
| `debug` | All spans, ordinary logs, and full `wire` payloads (`acp`, `crush_http`, `crush_sse`) |
| `info` (default) | Span starts, span ends, span links, and informational/warning/error log records; no `wire` payloads |
| `warn` (or `warning`) | Failed or abandoned `span.end` records, plus warning and error log records |
| `error` | Error log records only |
| `off` | Disables diagnostics; no file is created |

## Common fields

Every JSON line carries these five top-level fields:

| Field | Type | Description |
| --- | --- | --- |
| `time` | string | RFC 3339 timestamp in UTC |
| `level` | string | `DEBUG`, `INFO`, `WARN`, or `ERROR` |
| `msg` | string | Record kind (`span.start`, `span.end`, `span.link`, `wire`) or log message |
| `trace_id` | string | 32 lowercase hex characters identifying one request-like trace |
| `span_id` | string | 16 lowercase hex characters identifying one operation |

`trace_id` and `span_id` are random IDs. Domain identifiers (`session_id`, `tool_call_id`, `rpc.id`) appear as separate fields.

Keys are flat strings. Dots group related keys (`rpc.method`, `rpc.id`, `rpc.error_code`, `http.method`, `http.path`, `http.status`, `crush.version`, `crush.url`, `crush.mode`, `client.info`, `client.capabilities`, `flags.<name>`). Dots are literal characters in the key name, so `jq` reads `.["rpc.method"]` rather than `.rpc.method`.

## Record kinds

###### `span.start`

Opens an operation at `INFO` level. Carries `op` and the span's domain identifiers once; later records on the same span carry only `trace_id` and `span_id`.

| Field | Description |
| --- | --- |
| `op` | Operation kind (see [Operations](#operations)) |
| `parent_span_id` | Parent span ID within the same trace, when present |
| `remote_parent` | `true` when `parent_span_id` came from an editor's `_meta.traceparent` |
| `links` | Array of `{"trace_id", "span_id"}` objects linking related spans in other traces |
| `unparented` | `true` when a child operation started with no parent span (indicates a defect) |
| `unknown_op` | `true` when started with the zero `Op` (indicates a defect) |

###### `span.link`

Adds `links` (`[{"trace_id", "span_id"}]`) to an already-open span at `INFO` level. For example, a prompt trace links to a replacement event stream after a resubscribe.

###### `span.end`

Closes an operation. Emitted at `INFO` when `status` is `ok`, and at `WARN` when `status` is `error` or `abandoned`.

| Field | Description |
| --- | --- |
| `op` | Operation kind |
| `duration_ms` | Elapsed duration in milliseconds (float) |
| `status` | `ok`, `error`, or `abandoned` |
| `error` | Error message when `status` is `error` |
| `reason` | Abandonment reason when `status` is `abandoned` |

A `span.start` with no matching `span.end` means the operation was still running when the process exited or crashed.

###### `wire`

Records one protocol message at `DEBUG` level only.

| Field | Description |
| --- | --- |
| `protocol` | `acp`, `crush_http`, or `crush_sse` |
| `direction` | `in` or `out`, from the bridge's perspective |
| `bytes` | Payload length in bytes |
| `payload` | Embedded JSON value when valid JSON, otherwise a string (`""` when empty) |
| `unattributed` | Reason the record could not be placed on a matching operation span |

Additional fields by protocol:

- `crush_http`: `http.method`, `http.path`, `headers` (bridge-set headers only), and `http.status` on responses.
- `crush_sse`: stream request and response headers appear with an empty payload on `crush.stream`; each SSE event is recorded once on the most specific active span (`permission`, `question`, `tool_call`, or the turn). Trailing events after a turn carry `after_turn_end: true` and `ms_since_turn_end`.
- `acp`: inbound lines are recorded as received on `acp.in`; outbound lines are recorded with internal trace stamps stripped on the span that sent them. `$/cancel_request` is recorded on the span of the cancelled request.

###### Ordinary log records

Any record whose `msg` is not `span.start`, `span.end`, `span.link`, or `wire` is an ordinary log entry (for example, `workspace opened`, `held prompt settled`, or `command failed`). Records logged without a span context, such as ACP SDK logs or child Crush server output, carry `one_record_trace: true` and form single-record traces.

## Operations

A trace represents one request-like unit of work, never an entire session. Root operations start new traces; child operations hang under the active span in context.

### Root operations

| `op` | Scope | Notable fields |
| --- | --- | --- |
| `bridge.start` | Process start-up until ACP serving begins | Start: `flags.<name>`, `crush.mode`, `version`, `release`. End: `crush.url`, `crush.version` (`unknown` until first workspace open) |
| `acp.in` | One inbound ACP request or notification | Start: `rpc.method`, `rpc.id` (requests), `session_id` (when present). End: `session_id` (for `session/new`), `rpc.error_code`, `provider`, `model`, `stop_reason`, `run_id`, optional `lost_run_outcome` (`ended`, `stored`, `gave_up`, `deleted`, `disconnected`, `handed_off`, or `cancelled` when a stream reconnect occurred during the turn) (for prompts); `steer_outcome` (for `_session/steering`, which is linked to the turn it arrived in); `protocol_version`, `elicitation_form`, `session_compaction`, `config_boolean`, `subagents`, `initialize_repeated` (a repeat only), `client.capabilities`, `client.info` (for `initialize`) |
| `crush.turn` | A turn run by another Crush client | Start: `session_id`, linked to event stream. End: `provider`, `model`, `stop_reason` |
| `crush.subscribe` | Initial workspace event-stream subscription | Links to the `acp.in` span that opened the workspace |
| `crush.reconnect` | Reconnecting after a dropped stream or server restart | End: `attempts` |
| `cleanup` | Deleting unprompted empty sessions before exit | None |

### Child operations

| `op` | Scope | Notable fields |
| --- | --- | --- |
| `acp.out` | One outbound request from the bridge to the editor (including `session/request_permission` under `permission` and `elicitation/create` under `question`) | Start: `rpc.method`, `rpc.id`. Abandoned with `reason: "withdrawn by the bridge"` on `$/cancel_request` |
| `tool_call` | One tool call inside a turn | Start: `tool_call_id`, `tool_name`. End: `outcome` (`completed` or `failed`) |
| `permission` | One permission exchange under a `tool_call` | Start: `permission_id`, `tool_name`, optional `child_session_id`. End: `action`, `resolved` |
| `question` | One question batch under a `tool_call` (form elicitations appear as child `acp.out` spans with `rpc.method: "elicitation/create"`) | Start: `batch_id`, `questions`. End: `outcome` (`answered` or `cancelled`), `resolved` or `reply: "lost"` |
| `crush.http` | One HTTP call to Crush | Start: `http.method`, `http.path`. End: `http.status`, optional `read_error` |
| `crush.stream` | One open SSE stream under `crush.subscribe` or `crush.reconnect` | End: `stream_end` (`eof` or `cancelled`) |

## Unattributed reasons

When a wire record cannot be matched to an active span, `unattributed` explains why:

| Reason | Meaning |
| --- | --- |
| `event for an untracked session` | SSE event arrived for a session this bridge has not attached to |
| `unparseable event: …` | SSE data line was not valid Crush envelope JSON |
| `event names no session` | SSE payload contained no `session_id` |
| `session metadata outside a turn` | `session` or `client_session` event arrived while no turn was active (names the preceding turn when one ended recently) |
| `no turn in progress for the session` | Content or lifecycle event arrived while no turn was active |

For step-by-step investigation queries and the agent skill, see [Diagnose a turn](../guides/diagnose-a-turn.md) and [`internal/diag/doc.go`](../../internal/diag/doc.go).

[slog]: https://pkg.go.dev/log/slog
