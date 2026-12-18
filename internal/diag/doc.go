// Package diag records what the bridge does as structured log lines grouped
// into traces, so a local agent can reconstruct an interaction from the file.
//
// # File
//
// Open creates one new file per process in a directory: UTC start time and
// PID in the name, such as acp-bridge-20261201T025552Z-4242.jsonl. Each
// line is one JSON object.
//
// # Fields on every record
//
//	time      RFC 3339, UTC
//	level     DEBUG, INFO, WARN or ERROR
//	msg       the record kind, below, or the message of an ordinary log call
//	trace_id  32 lower-case hex characters
//	span_id   16 lower-case hex characters
//
// IDs are random and are never an ACP session, Crush session, tool-call or
// JSON-RPC request ID; those are ordinary fields on the record that names them.
//
// Keys are flat strings. A dot joins a group to a name only where several keys
// share the group (rpc.method, rpc.id, rpc.error_code; http.method, http.path,
// http.status; crush.version, crush.url, crush.mode; client.info,
// client.capabilities), and underscores join the words of one name. A key with
// no group is one segment (session_id, tool_name, duration_ms). The dot is part
// of the key, not a path into an object.
//
// # Record kinds
//
// "span.start" opens a span. It carries op (the operation kind), and the
// span's domain identifiers, once, as extra fields. Later records of the span
// carry only trace_id and span_id.
//
//	parent_span_id  the parent's span ID, when there is one
//	remote_parent   true when parent_span_id came from an incoming traceparent;
//	                that span is not in the file
//	unparented      true when an operation that should have a parent had none;
//	                it is a defect, and tests fail on it
//	unknown_op      true when the span was started with the zero Op, recorded
//	                as op "unknown"; it is a defect, and tests fail on it
//	links           [{"trace_id","span_id"}] spans in other traces this work serves
//
// "span.link" adds links to a span after it started, with a links field as on
// span.start. A prompt turn links to the directory's event stream when it
// starts and, through span.link, to a later stream that delivers its events
// after a resubscribe.
//
// For example, a prompt turn that a later stream now delivers:
//
//	{"time":"2026-12-01T03:05:09Z","level":"INFO","msg":"span.link",
//	 "links":[{"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","span_id":"00f067aa0ba902b7"}],
//	 "trace_id":"b5da23da0b3ee5334081cf4bd7ec8e93","span_id":"0db80577ed6b57e2"}
//
// "span.end" closes a span. It carries op, duration_ms, status and any
// identifiers only learned during the span. duration_ms is a float, in
// milliseconds.
//
//	status  "ok", "error" or "abandoned"
//	error   the error text, when status is "error"
//	reason  why the span was abandoned, when status is "abandoned"
//
// A span.start and a span.end are INFO, except that a span.end with status
// "error" or "abandoned" is WARN. A file opened at warn or error level
// therefore holds no span starts and no successful ends, but still shows every
// failure.
//
// A span that was started and never ended has no "span.end" record; that is a
// defect, and tests fail on it.
//
// "wire" is a payload exchanged with the editor or with Crush, at DEBUG only.
//
//	protocol      "acp", "crush_http" or "crush_sse"
//	direction     "in" or "out", from the bridge's side
//	bytes         the payload's length in bytes
//	payload       the payload: embedded as JSON when it is valid JSON, else a
//	              string; an empty payload is recorded as ""
//	unattributed  why the record is on this span although it does not belong to it
//
// A crush.http span's end record also carries read_error when a successful
// response's body could not be read in full and the caller wanted no result.
//
// A crush_http wire record is one request (direction "out") or one response
// (direction "in") of a crush.http span, and also carries http.method,
// http.path and headers, an object of header name to a list of values. A
// response record also has http.status. Request headers are those the bridge
// sets, not the ones Go's HTTP transport adds. An event stream (crush.stream)
// records its request and response headers as crush_sse records with an empty
// payload; individual events are recorded separately.
//
// An ACP line is one acp wire record, recorded once. An inbound line is
// recorded as received (an editor's own traceparent included) on the acp.in
// span it starts. An outbound line is recorded with the bridge's stamp removed,
// on the span that sent it; a response goes on the span of the request it
// answers. A line that belongs to no span, such as a malformed line or an
// update sent outside any request, is a one-record trace whose unattributed
// field says why. $/cancel_request goes on the span of the request it names.
//
// acp.in domain identifiers: rpc.method, rpc.id (requests only, as sent)
// and session_id on the start record when the message names one; session/new,
// which has none yet, puts session_id on its end record. An acp.in span for a
// request ends when its response is written (status from result or error); one
// for a notification ends when its handler returns; one still open at shutdown
// ends abandoned with reason "connection closed". The initialize span's end
// record has what the editor offered: protocol_version, the four gates the
// bridge reads (elicitation_form, session_compaction, config_boolean and
// subagents, as the first initialize set them), client.capabilities and
// client.info; a repeated initialize adds initialize_repeated: true. A
// session/cancel span links to the session's prompt span. An editor's
// traceparent in _meta continues its trace (remote_parent); the bridge adds its
// own to messages only between its taps and strips it before the editor sees
// them.
//
// Crush events (protocol crush_sse, direction "in", payload the event as sent)
// are recorded once each, as they arrive, on the most specific span they belong
// to: the permission or question batch, else the tool call, else the turn (the
// prompt's acp.in span, or a crush.turn for another client's turn), else the
// turn that ended last, which events trailing a turn belong to; such a record
// carries after_turn_end: true and ms_since_turn_end, so it is not read as part
// of the turn, and session or client_session bookkeeping that trails a turn is
// unattributed with a reason naming that turn ("... follows the acp.in turn that
// ended 1200ms earlier"). An event that
// belongs to no span is on the crush.stream span (the subscription's span for a
// backend that opens no stream span) with an unattributed reason: "event for an
// untracked session", "unparseable event: ...", "event names no session",
// "session metadata outside a turn" (a session or client_session event with no
// turn under way) or "no turn in progress for the session". An event from a
// subagent's session is recorded on the spans of the ACP session it descends
// from, as that session's own events are, but never starts a crush.turn.
//
// The span tree under a turn: tool_call (tool_call_id, tool_name; ends with
// outcome "completed" or "failed"), and under it permission (permission_id,
// tool_name, and child_session_id for a subagent's request asked through the
// root session, whose tool_call_id is <child_session_id>:<tool call ID>; ends
// with action allow, allow_session or deny, and resolved, Crush's reply saying
// whether this answer decided the request, when the grant call succeeded) and question
// (batch_id, questions; ends with outcome "answered" or "cancelled", and
// either resolved, Crush's reply saying whether this call resolved the batch
// (false: another client got there first), or reply "lost" when no reply was
// read, so whether it resolved the batch is unknown). Each outbound ACP request they cause is an acp.out
// child of theirs, and the Crush calls they make are crush.http children. A
// tool_call, permission or question still open when its turn ends, the stream
// is lost, or its tool call finishes first, ends abandoned with the reason; a
// subagent's tool_call and permission (tool_call_id
// <child_session_id>:<tool call ID>) are left open when the root's turn ends,
// and a subagent's tool_call still open when its held prompt answers ends
// failed.
// The end record of a prompt's acp.in span and of a crush.turn carries provider,
// model and stop_reason. A prompt's also carries run_id, the run ID the bridge
// sent with the prompt, which Crush echoes on the run's run_complete event.
// When the event stream dropped and resumed while a prompt waited for its own
// run, its span.end also carries lost_run_outcome (ended, stored, gave_up,
// deleted, disconnected, handed_off or cancelled), and ordinary log records on the span
// record when the lost-run check started, when Crush first reported the session
// idle, why the idle count reset (reason and idle_for), and whether stored
// messages settled the prompt or the bridge gave up and cancelled.
//
// A _session/steering request (ADR 24) is an acp.in span linked to the turn it
// arrived in. Its end record carries steer_outcome: injected or promptRequired.
// "message not steered" on it says why a prompt is required. "steered message
// read by the model" (message_id, waited) is on the span of the turn that read it.
//
// A prompt is held after its own run ends until the subagent work it started
// has finished (ADR 15), so its acp.in span covers the subagents' runs, their
// reports and the root turns those reports start; their events are recorded on
// it. A held prompt ends with one of these records on its span: "held prompt
// settled" (held_children; rest_checks_busy, how many times Crush's
// GET …/agent/sessions/{id} still reported a held session busy), "held prompt
// handed off to a new prompt", "held prompt reached its limit" (WARN; limit,
// waiting_on). "cancelling held subagent" (child_session_id) records each
// subagent session/cancel stops. busy_session_id names a held session Crush
// reported busy or whose state could not be read.
//
// "turn step" records a turn state machine transition in internal/turn (ADR 28).
// Phase transitions, rejected events and answer commits are recorded at INFO;
// all other steps are recorded at DEBUG. Fields are strictly structural (never
// prompt or message text): event, from, to, gen, work_rev, and when present
// cause, reason, effects, and (at DEBUG) fence_gen, fence_rev and fence_attempt.
//
// A crush.turn starts at the first event that shows another client's turn under
// way, with session_id, and ends at the turn's finish, when a prompt starts, or
// when the stream ends. A prompt's acp.in span links to the event stream when it
// starts, and gets a span.link to a later stream that delivers its events after
// a resubscribe. A crush.subscribe or crush.reconnect links to the stream it
// replaces, or to the request that opened the workspace.
//
// crush.subscribe and crush.reconnect are the roots under which an event stream
// is opened; they link to the acp.in span of the request that opened the
// workspace, when there was one.
//
// Any other record is an ordinary log call, stamped with the trace and span of
// the context it was logged with. A record logged with no span in its context
// (an ACP SDK log line, Crush server output) is its own trace of one record,
// marked one_record_trace: true. Its span_id matches no span.start.
//
// # Traces and spans
//
// A trace is one request-like unit of work. Only this package decides where a
// trace starts: callers name an Op, and an unexported table says whether that
// operation is a root or a child of the span in the context. Only this package
// can make an Op.
//
// The op values, roots first:
//
//	bridge.start        root: start-up. Its start record carries every flag in
//	                    effect as flags.<name> (hyphens as underscores, e.g.
//	                    flags.crush_url, flags.log_level), crush.mode, version
//	                    and release; its end record carries crush.url and
//	                    crush.version
//	acp.in              root: one inbound ACP request or notification; a prompt
//	                    turn is the session/prompt request. Starts with
//	                    rpc.method, rpc.id (requests only) and session_id
//	                    when the message names one; a continued editor trace
//	                    shows as remote_parent. Ends with the response: status
//	                    ok, or error with rpc.error_code and the error message
//	crush.turn          root: a turn Crush runs for another client, from its
//	                    first event to its end; starts with session_id and links
//	                    to the stream that delivered it
//	crush.subscribe     root: an event-stream subscription, the trace in which
//	                    it is set up and its first stream opened
//	crush.reconnect     root: a reconnect
//	cleanup             root: clean-up
//	acp.out             child: one request the bridge sends the editor, under the
//	                    span that sent it; starts with rpc.method and rpc.id,
//	                    ends with the editor's response, or abandoned (reason
//	                    "withdrawn by the bridge") when the bridge sends
//	                    $/cancel_request; a response that still arrives is
//	                    recorded on the span and does not change how it ended
//	tool_call           child: a tool call within a turn
//	permission          child: a permission exchange
//	question            child: a question batch
//	crush.http          child: one HTTP call to Crush; starts with http.method
//	                    and http.path, ends with http.status when a response came
//	crush.stream        child: one open event stream, under the operation that
//	                    opened it (crush.subscribe or crush.reconnect, so the
//	                    stream's life and its events are in that trace). It ends
//	                    with stream_end "eof" when the server closed the stream
//	                    while the bridge still wanted it, or "cancelled" when
//	                    the bridge stopped it; a read error fails the span.
//
// A SpanContext held on a struct is restored with ContextWith onto a context
// that already carries the logger (WithLogger); a context without one records
// nothing.
//
// Hold the span of the current turn, and of a directory's event stream, on a
// long-lived struct; never a span for a whole session. The ACP session ID goes
// on the start record of each trace's root span only, and a later record
// carries just the trace context.
//
// # Content
//
// Records are not filtered or redacted. Treat the file as private.
package diag
