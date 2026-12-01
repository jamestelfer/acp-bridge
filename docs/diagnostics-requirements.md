# Diagnostic harness requirements

These requirements describe what a good diagnostic harness for crush-acp-bridge does. They state intent and constraints, not design. A designer works from them and raises gaps as questions rather than filling them (J4).

## A. Purpose and audience

- **A1.** The harness lets an engineer's local agent determine how the bridge processed an interaction from recorded evidence, not inference or reproduction.
- **A2.** It serves self-support: the engineer running the bridge and the agents working with them.
- **A3.** An agent gets a useful diagnosis cheaply: few tool calls, little context, no prior knowledge of the source.
- **A4.** Diagnostic output is local feedback and is not designed to be shared or uploaded.
- **A5.** Replay and fixture generation are out of scope.

## B. Outcomes

An agent can answer from the evidence alone:

- **B1.** Did a given editor request reach the bridge, and what did it contain?
- **B2.** What did the bridge send to Crush, and what came back, in what order and when?
- **B3.** What did the bridge send to the editor as a result?
- **B4.** Where did processing stop, stall or diverge, and what error was observed there?
- **B5.** How long did each stage take?
- **B6.** Which configuration and versions were in effect: bridge, Crush, negotiated editor capabilities, model and provider?

## C. Correlation

- **C1.** Correlation uses an OTel-style trace context: W3C-format trace and span IDs minted by the bridge, except where K1 continues an editor's trace.
- **C2.** Domain identifiers (ACP session, Crush session, tool-call, JSON-RPC request IDs) are never reused as trace or span IDs.
- **C3.** A span's start record carries its domain identifiers once. Later records in that span carry only the trace context. An identifier learned only mid-span (such as the session ID during `session/new`) goes on the span's end record instead.
- **C4.** Hierarchy comes from span parentage, not composite or hierarchical IDs.
- **C5.** Trace context moves through `context.Context`. A span context may also be held on a long-lived structure (a session, a workspace) where that is needed to parent work that outlives the request that started it. No other correlation mechanism exists.
- **C6.** A trace is one fine-grained, request-like unit of work with a finite lifetime:
  - each inbound ACP request (a prompt turn is the `session/prompt` request);
  - each turn Crush runs outside an active bridge request (another client's turn), from its first event to its end, including any permissions and questions it raises;
  - each event-stream subscription, reconnect and clean-up;
  - start-up, which carries the configuration and version record for B6.

  A record with no enclosing operation (a malformed inbound line, a log record from the ACP SDK, managed Crush server output) is its own one-record trace.

  A trace is never a session or a process. The ACP session ID is a domain identifier on the root span of each of its traces.
- **C7.** Within a trace, spans follow the work: prompt turn → tool call → permission or elicitation exchange; each Crush call or event stream is a span under the operation that made it. Work shared across traces, such as a directory's event stream, links to the traces it serves. The designer may refine this.
- **C8.** Only `internal/diag` decides where a trace starts. Call sites never choose a root, so the trace scope stays cheap to change.
- **C9.** A tool-call span ends with an outcome, or as abandoned when its turn or stream ends first.

## D. Content

- **D1.** Records are ordinary structured log lines with machine-parseable fields. Each line carries `trace_id` and `span_id`. Span start and end are records; the end record includes duration.
- **D2.** At debug level, records hold complete wire payloads in both directions: ACP JSON-RPC with the editor, and Crush HTTP (headers and bodies) and SSE.
- **D3.** Content is not filtered or redacted. Secret detection and handling are entirely out of scope. This includes the user's environment, which the bridge sends to Crush when it opens a workspace (`POST /v1/workspaces`); it is recorded verbatim.
- **D4.** Each wire record is attributed to the span of the operation it belongs to. An agent never joins records by time or by matching IDs. A record the bridge cannot attribute (malformed input, an event for an untracked session) goes on the nearest enclosing span with the reason. Each payload is recorded once.

## E. Output and configuration

- **E1.** Output goes to a local file only. Network export is out of scope.
- **E2.** Each process writes its own file.
- **E3.** Diagnostic settings are CLI flags, each backed by an environment variable through urfave/cli v3's flag sources. They keep the existing `--log-*` family of names (`--log-level`, `CRUSH_ACP_LOG_LEVEL`, and so on) rather than introducing new ones; their meaning changes to govern the file. `--log-format` and `CRUSH_ACP_LOG_FORMAT` are removed, since D1 fixes the format.
- **E4.** Flag defaults turn diagnostics on, at info level, writing to a default location.
- **E5.** Diagnostic output never goes to stdout, which carries ACP.
- **E6.** Production code writes to stderr only for CLI usage errors, the warning in E8, and a one-line message when the bridge exits on a fatal error (such as Crush being unreachable at start-up). Test code is exempt. The existing stderr logging is removed.
- **E7.** A level of `off` disables the file.
- **E8.** If the file cannot be created, the bridge warns once on stderr and continues without diagnostics.
- **E9.** File retention and clean-up are out of scope for now.

## F. Enforcement

- **F1.** Logging invariants are enforced at lint or compile time where possible, runtime checks being the fallback. These include no unstructured logging calls, the stdout and stderr rules in E5 and E6, and root-span creation only in `internal/diag`.
- **F2.** `REVIEW.md` records review guidance lint cannot enforce.

## G. Discoverability

- **G1.** A skill in the bridge repository, under `.agents/skills/`, teaches the user's agent to diagnose the bridge from its output: where the file is, how records, spans and traces relate, and how to find every trace for a session.
- **G2.** CLI usage text points to the skill. That is how agents discover it. A released build links to the skill at its own release tag; an unreleased build links to it on `main`.
- **G3.** Tooling for reading or summarising output is out of initial scope.

## H. Versions

- **H1.** The bridge's version is injected at build time from the version text committed in the repository, and is used everywhere the bridge reports a version, including the diagnostic file and what it advertises to editors. An unreleased build adds a prerelease suffix to that version.
- **H2.** The bridge records Crush's version only when it is present in traffic the bridge already exchanges with Crush. It adds no Crush API call for it, never runs or locates the Crush binary, and never infers the version otherwise. Absent from the wire, the version is recorded as unknown.

## I. Delivery

- **I1.** One parent issue states the goal and the section B outcomes at a high level.
- **I2.** Child issues are sized for a single sub-agent. Each states what is required and what will be true when done, and leaves implementation detail to the implementer.
- **I3.** New dependencies are acceptable. The criteria are usefulness and maintenance health, not binary size.
- **I4.** The `AGENTS.md` convention "Service configuration is environment variables, not flags" is corrected to match E3.

## J. Design principle

- **J1.** The bridge is a small, prerelease program; the initial implementation stays proportionate.
- **J2.** Structure the code so later upgrades (full OTel SDK, other exporters, reading tools) change one place, not every call site.
- **J3.** When a requirement can be met simply now or generally later, choose the simple form that keeps the general path open.
- **J4.** Build only what these requirements state. Do not widen scope or add features, settings or mechanisms that seem nice but were not asked for. Raise gaps as questions rather than filling them.
- **J5.** The bridge is unreleased, so there is no compatibility to preserve. Flags, output and behaviour change freely.

## K. Settled design decisions

- **K1.** The trace context for an ACP message travels in its `_meta.traceparent` field in W3C format. The bridge stamps inbound messages before the ACP SDK sees them and outbound messages before the SDK writes them, and strips the stamp from outbound messages so the editor receives them unchanged.
- **K2.** When an inbound message already carries a valid `traceparent`, the request's root span continues that trace: it takes the editor's trace ID, and its parent is the editor's span. The parent span is not in the file; the skill says so. Other `_meta` trace fields, such as `baggage`, are recorded with the payload and otherwise ignored.
