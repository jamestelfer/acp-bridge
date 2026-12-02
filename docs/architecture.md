# Architecture

The bridge is an ACP agent on stdio that relays each ACP session to a Crush session on a `crush server`. Crush runs the model and every tool; the bridge translates and relays.

```
editor ──ACP/stdio──▶ crush-acp-bridge ──HTTP + SSE──▶ crush server ──▶ model, tools, SQLite
```

Decisions behind this design are in [adr/](adr/README.md). The Crush API it relies on is in [crush-server.md](crush-server.md).

## Components

| Package | Role |
|---|---|
| `cmd/crush-acp-bridge` | The `crush-acp-bridge` binary. Parses flags with urfave/cli v3, picks the server (`--crush-url`, `--managed` or `--shared`), builds the `Opener`, and calls `bridge.Serve`. |
| `internal/bridge` | The ACP agent. Implements the ACP methods, tracks directories and sessions, forwards translated updates, relays permission requests, settles question batches through a strategy, and reconnects. |
| `internal/translate` | Converts Crush SSE events and stored messages into ACP-shaped `Update` values. No ACP or HTTP dependency. |
| `internal/subagent` | Follows the Crush sessions subagents run in: which session each descends from. No ACP or HTTP dependency. |
| `internal/crush` | HTTP client for the Crush server API, over TCP or a Unix socket. `*crush.Workspace` satisfies `bridge.Backend`. |
| `internal/crushserver` | Runs Crush: `Start` supervises a child server for `--managed`; `EnsureShared` finds or starts the detached shared server for `--shared`. |
| `internal/fakecrush` | A stand-in Crush server for tests, including a mode in which the test binary acts as the `crush` executable. |
| `internal/live` | Tests behind the `live` build tag that drive the built binary against a real server. |

`bridge.Backend` is the seam between the agent and Crush. Bridge tests replace it with a fake that replays recorded traces; see [testing.md](testing.md).

## Server selection

- `--crush-url` connects to a server the user runs.
- `--managed` starts `crush server --host http://<free port>` as a child, with `CRUSH_SERVER_IDLE_TIMEOUT` raised to a day unless already set, and stops it on exit. The child's output goes to the bridge's log, never to stdout.
- `--shared` runs `EnsureShared` at start-up and before every workspace open, so a reconnect replaces a server that has gone.

Every mode pings `/v1/health` at start-up and fails with a clear message when the server is unreachable.

## Directories and sessions

The bridge opens one Crush workspace per directory the editor names (or per `--cwd`, when set) and reuses it for every session there. Opening runs outside the agent lock, so a slow open blocks only callers for that directory. Concurrent callers share one open; a failed open is retried by the next caller.

Each workspace has its own client ID and event stream. Each ACP session ID is the Crush session ID. On `session/new`, `session/load` and `session/resume` the bridge reports the session as this client's current session, because Crush delivers permission requests only to the client viewing the session.

Crush keeps one model and one main agent per directory, so model and mode changes apply to the directory and the bridge notifies the directory's other sessions.

Before `Serve` returns, the bridge deletes the sessions it created and the editor never prompted, when Crush still lists them as idle with no messages. Editors such as Paseo open such sessions to probe the agent. See [ADR 9](adr/0009-delete-empty-sessions-on-exit.md).

## Event flow

1. `Workspace.Events` opens `GET /v1/workspaces/{id}/events` and sends each SSE `data:` line on a channel.
2. One `follow` goroutine per directory reads the channel and feeds each event to the directory's `translate.Translator`.
3. The translator reads the envelope `{type, payload: {payload}}` and handles `message`, `permission_request`, `question_batch_request` (a `QuestionAsked` update, with `confirm_title` and `confirm_description`) and `question_batch_notification` (a `QuestionResolved` update). Crush publishes whole-message snapshots, so the translator remembers what it emitted per message and returns only new text, new reasoning, newly seen tool calls, tool input once complete, and tool results.
4. An assistant `finish` part whose reason ends the turn gives the turn's stop reason: `end_turn`, `canceled` (ACP `cancelled`), `max_tokens`, or `error`, `content_filter` and `unknown` (ACP `error`). A `run_complete` event (a `RunCompleted` update) ends a run; see below for how a prompt ends.
5. `forward` turns each update into an ACP `session/update`: user, agent and thought chunks, tool call start and updates (kind, title, locations, raw input, diffs, output), permission requests and questions (see below).

The bridge drops the echo of the editor's own prompt and forwards user messages typed in other Crush clients.

A permission request runs in its own goroutine, so a slow answer does not stall the stream. For edit tools, a tool call update carrying the diff goes first; see [ADR 7](adr/0007-diff-content-sources.md). Allow once, allow for the session and reject map to Crush's `allow`, `allow_session` and `deny`; any other outcome, including an error, denies.

A question batch also runs in its own goroutine, after a tool call update that lists its questions. The goroutine calls a `questionHandler`, a strategy that `Initialize` selects: `elicitationQuestionHandler` when the editor advertises `elicitation.form`, else `chatFallbackQuestionHandler`. See [ADR 13](adr/0013-questions-via-elicitation-or-chat-fallback.md); it replaces [ADR 11](adr/0011-questions-as-permission-requests.md).

- **Form elicitation.** The whole batch is one `elicitation/create` (mode `form`), scoped to the session and the question tool call. Question `i` is field `q{i}`: `yes_no` and `single_choice` are a titled `oneOf` string, `multi_choice` a titled `anyOf` array, `free_text` a string; `single_choice` and `multi_choice` questions add an optional `q{i}_custom` string. A field's title is the question's `label` (the question text when the label is empty), with the question text as its description when the form has several questions and a label. No field is `required`: an omitted field means the user skipped that question. `accept` is mapped to `questions/answer` (choice IDs are checked against those offered; a single choice plus custom text sends the selection with the custom text in the `_question` note; a multi-choice sends both as `selected_ids` and `fill_in_text`). `decline` answers every question as skipped, so the turn continues. `cancel`, or an action the bridge does not know, calls `questions/cancel`, which ends the turn.
- **Chat fallback.** The batch is answered at once with one empty answer per question, each carrying a `_question` note that tells the model the client has no question form, not to call `question` again, and to ask in plain text or state its assumptions. It never calls `session/request_permission`, `elicitation/create` or `questions/cancel`.
- **Fallbacks inside the form strategy.** A batch whose text asks for a credential goes to the chat fallback without a form, since ACP forbids collecting secrets in form mode. The guard (`asksForCredentials`) flags any credential noun in a question, label, description or choice unless the sentence reads as design discussion; a miss would break the ACP rule, while a false positive only moves one batch to chat. An `elicitation/create` that fails with the context still live (for example `-32601`), or whose response the SDK cannot decode (a `null` field value fails decoding), also goes to the chat fallback.
- **Cancellation.** Each batch runs under a context that is cancelled on `session/cancel`, on `question_batch_notification` (Crush resolved it, for example in another client), when the question tool call finishes, and when the turn ends. Cancelling the context of a pending `elicitation/create` makes the SDK send `$/cancel_request` to the editor, and a cancelled batch never posts a late answer or cancel to Crush.
- **Not done: `session/request_permission` is not cancelled on `session/cancel`.** Issue #44 listed applying the same turn-scoped cancellation to permission requests as something to consider; it was left out because it needs the same registry for permissions and a decision on whether to still send Crush a denial. It is open work, not a decision.

A prompt waits on its session's `turn` channel for the end of its own Crush run (issue #119):

- Every `POST /agent` carries a fresh `run_id`. Crush never folds a prompt that carries one into another turn, and the run's `run_complete` echoes it.
- The prompt ends on the `run_complete` with its `run_id`, not on the first `finish` in the session. A prompt sent while a subagent's report turn runs is queued behind that turn, so the report turn's `finish` comes first; it ends nothing. Another client's run, which carries no `run_id` or a different one, ends nothing either.
- The stop reason is the `finish` of the message the `run_complete` names. Crush's event fan-in can deliver the `run_complete` before that message's final update, so the bridge waits up to 1 second for it. A `run_complete` with `cancelled` ends the prompt `cancelled`; one with `error` and no error `finish` fails it. One that names no message, such as a queued prompt that a cancel dropped, ends the prompt at once.
- The echo check lasts until the prompt returns, so a queued prompt's own user message, which Crush stores only when its run starts, is still dropped.

On `session/cancel`, the bridge asks Crush to cancel and waits up to 2 seconds for the cancelled run to end, then answers `cancelled`.

## Subagents

Crush runs a dispatched subagent, and an `agentic_fetch` that moved to the background, in a child session (`<messageID>$$<toolCallID>`) whose `parent_session_id` names the session that started it. The editor knows only the ACP sessions, so the bridge relays a child's work through its **root**, the ACP session the child descends from (`internal/bridge/child.go`).

- `internal/subagent.Tree` records each session's parent from `session` events and walks up to the root, through grandchildren too. For an event from a child session the tree does not know, such as one created before this client subscribed (after `session/load`), `follow` reads the parents from `GET …/sessions/{id}` before it forwards the event.
- A child's permission request is asked in the root session (#63). Its tool call is announced there first, under the ID `<childSessionID>:<toolCallID>`, so it cannot collide with the root's own; the answer goes back to Crush as the child's request, exactly as Crush sent it. When the child's result arrives, the tool call is completed in the root session.
- Crush takes the first answer to a request. When another client viewing the session answered first, the grant returns `resolved: false`; the bridge logs `permission answer lost to another client` and records `resolved` on the permission span.

## Reconnect

When a stream ends while the bridge runs and the server still serves the workspace, the bridge subscribes again as the same client. Turns in flight keep waiting; the bridge reports its sessions again and catches up on each turn from the stored messages. Stored messages never hold a `run_complete`, so catch-up feeds the messages from the prompt's own user message on (the last user message, when its echo has not arrived) and ends the prompt at the first assistant message whose `finish` ends a turn and that nothing but the next run's user message follows. It stops feeding there: what follows belongs to a later run. When the server is gone or has forgotten the workspace, the directory's turns fail and the bridge reconnects with backoff, restoring the mode and current sessions. Prompts sent after the stream ends wait until it is back. Details and limits are in [ADR 10](adr/0010-resubscribe-on-event-stream-loss.md).

## Locking and ownership

- `Agent.mu` guards the maps of directories, sessions, modes and pending reconnects, and each workspace's current backend. It is never held across network calls.
- Each workspace's `trMu` is held while an event is translated and forwarded, so the editor sees updates in order. `session/load` holds it while it replays, so the live stream waits.
- The directory's translator lives for the bridge's lifetime, across reconnects and loads.
- A session's `active` flag is set while a prompt waits, so turn ends from other clients do not complete a later prompt. The `turn` channel holds at most one pending end.
- The `follow` goroutine owns the event channel, re-subscribes, and replaces the backend on reconnect.
- `Agent.asking` holds the IDs of permission requests the editor is answering, and of question batches in progress, so a re-delivered request or batch is not asked twice. A batch stays recorded once its outcome reaches Crush, until Crush resolves it, its tool call finishes or its turn ends; one whose outcome did not reach Crush is dropped so a re-delivery is handled again. `Agent.batches` holds each active batch's cancel function, with a run number so a failed run cannot drop a later registration of the same batch ID.
- `Agent.questions` is set in `Initialize` and read by batch goroutines, both under `Agent.mu`.

## Diagnostics

The diagnostic file lets an engineer's agent work out how the bridge handled an interaction from the file alone. Each run writes one file of JSON lines (`--log-dir`, `--log-level`; [ADR 14](adr/0014-diagnostic-traces-through-meta-traceparent.md)). The records form traces: one trace per request-like unit of work, never a session. `internal/diag` owns the model and the record format, which its package documentation describes; the skill at `.agents/skills/diagnose-crush-acp-bridge/SKILL.md` teaches an agent to read the file.

- **Where traces start.** An inbound ACP request or notification (`acp.in`), a turn another Crush client runs (`crush.turn`), each event-stream subscription and reconnect, clean-up, and start-up (`bridge.start`). A policy table in `internal/diag` is the only place that says so.
- **How ACP lines are attributed.** Taps on stdin and stdout (`internal/bridge/acptap.go`) start the `acp.in` span, stamp its `traceparent` into `params._meta` for the handler to adopt, record each line once, and strip the stamp before the editor sees a line. An editor's own `traceparent` continues its trace.
- **What happens to requests in flight when stdin ends.** The ACP SDK closes `Done` and cancels its handlers' contexts as soon as stdin ends, before those handlers have written their responses. An editor that sends its requests and closes stdin, as a pipe does, still reads stdout, so `Serve` waits up to 5 seconds for the tap to see every request it read answered, and only then abandons the remaining `acp.in` spans with reason `connection closed` (#108). A prompt cancelled by the disconnect answers `cancelled` at once: the bridge sent Crush no cancel, so there is no confirmation to wait for.
- **How Crush traffic is attributed.** `crush.Client.do` makes each HTTP call a `crush.http` span under its caller. `follow` records each event once on the most specific span it belongs to: a permission or question, a tool call, or the turn. The span tree under a turn is the tool calls, and under them the permissions and questions, and the requests those send to the editor.
- **What is recorded.** Span starts and ends at info; ACP, Crush HTTP and Crush event payloads at debug, unredacted. The file is created owner-only and is never deleted by the bridge.
- **What lint enforces.** Records use the diag logger and the context-carrying `slog` methods; stdout and stderr are touched only by `cmd/crush-acp-bridge/main.go`; sends to the editor go through the `editorConn` wrapper. `REVIEW.md` lists what lint cannot check.
