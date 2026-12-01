// Package diag records what the bridge does as structured log lines grouped
// into traces, so a local agent can reconstruct an interaction from the file.
//
// # File
//
// Open creates one new file per process in a directory: UTC start time and
// PID in the name, such as crush-acp-bridge-20261201T025552Z-4242.jsonl. Each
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
//	links           [{"trace_id","span_id"}] spans in other traces this work serves
//
// "span.end" closes a span. It carries op, duration_ms, status and any
// identifiers only learned during the span.
//
//	status  "ok", "error" or "abandoned"
//	error   the error text, when status is "error"
//	reason  why the span was abandoned, when status is "abandoned"
//
// A span that was started and never ended has no "span.end" record; that is a
// defect, and tests fail on it.
//
// "wire" is a payload exchanged with the editor or with Crush, at DEBUG only.
//
//	protocol      "acp", "crush_http" or "crush_sse"
//	direction     "in" or "out", from the bridge's side
//	bytes         the payload's length
//	payload       the payload: embedded as JSON when it is valid JSON, else a string
//	unattributed  why the record is on this span although it does not belong to it
//
// Any other record is an ordinary log call, stamped with the trace and span of
// the context it was logged with. A record logged with no span in its context
// (an ACP SDK log line, Crush server output) is its own trace of one record,
// marked one_record_trace: true.
//
// # Traces and spans
//
// A trace is one request-like unit of work. Only this package decides where a
// trace starts: callers name an Op, and an unexported table says whether that
// operation is a root or a child of the span in the context.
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
