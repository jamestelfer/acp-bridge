# Architecture

The bridge is an ACP agent on stdio that relays each ACP session to a Crush session on a `crush server`. Crush runs the model and every tool; the bridge translates and relays.

```mermaid
flowchart LR
    editor["ACP editor"] <-->|"ACP / stdio"| bridge["acp-bridge"]
    bridge <-->|"HTTP + SSE"| crush["crush server"]
    crush --> runtime["Models, tools, SQLite"]
```

Decisions behind this design are in [adr/](adr/README.md). The Crush API it relies on is in [reference/crush-server.md](reference/crush-server.md).

## Components

| Package | Role |
|---|---|
| `cmd/acp-bridge` | The `acp-bridge` binary. Parses flags with urfave/cli v3, picks the server (`--crush-url`, `--managed` or `--shared`), builds the `Opener`, and calls `bridge.Serve`. |
| `internal/bridge` | The ACP agent. Implements the ACP methods, tracks directories and sessions, forwards translated updates, relays permission requests, settles question batches through a strategy, and reconnects. |
| `internal/translate` | Converts Crush SSE events and stored messages into ACP-shaped `Update` values. No ACP or HTTP dependency. |
| `internal/subagent` | Follows the Crush sessions subagents run in: which session each descends from, which runs are in flight and which reports a held prompt is owed. No ACP or HTTP dependency. |
| `internal/crush` | HTTP client for the Crush server API, over TCP or a Unix socket. `*crush.Workspace` satisfies `bridge.Backend`. |
| `internal/crushserver` | Runs Crush: `Start` supervises a child server for `--managed`; `EnsureShared` finds or starts the detached shared server for `--shared` (through a short-lived `spawn-detached` intermediate, [ADR 16](adr/0016-launch-shared-server-via-reexec-intermediate.md)). |
| `internal/fakecrush` | A stand-in Crush server for tests, including a mode in which the test binary acts as the `crush` executable. |
| `internal/live` | Tests behind the `live` build tag that drive the built binary against a real server. |

`bridge.Backend` is the seam between the agent and Crush. Bridge tests replace it with a fake that replays recorded traces; see [CONTRIBUTING.md](../CONTRIBUTING.md).

## Server selection

- `--crush-url` connects to a server the user runs.
- `--managed` starts `crush server --host http://<free port>` as a child, with `CRUSH_SERVER_IDLE_TIMEOUT` raised to a day unless already set, and stops it on exit. The child's output goes to the bridge's log, never to stdout.
- `--shared` runs `EnsureShared` at start-up and before every workspace open, so a reconnect replaces a server that has gone. When it starts a server, it re-executes `acp-bridge spawn-detached`, which starts `crush server` detached and exits at once so that once the intermediate exits the server is no longer a descendant of the bridge ([ADR 16](adr/0016-launch-shared-server-via-reexec-intermediate.md)).

Every mode pings `/v1/health` at start-up and fails with a clear message when the server is unreachable.

## Directories and sessions

The bridge opens one Crush workspace per directory the editor names (or per `--cwd`, when set) and reuses it for every session there. Opening runs outside the agent lock, so a slow open blocks only callers for that directory. Concurrent callers share one open; a failed open is retried by the next caller.

Each workspace has its own client ID and event stream. Each ACP session ID is the Crush session ID. On `session/new`, `session/load` and `session/resume` the bridge reports the session as this client's current session, because Crush delivers permission requests only to the client viewing the session.

Crush keeps one main agent per directory, so a mode change applies to the directory and the bridge notifies the other sessions it holds in that directory; mode changes made by another client or bridge are invisible ([ADR 3](adr/0003-bridge-tracks-mode.md)). Each session has its own model: the model option shows the model `GET …/agent/sessions/{id}` reports for the session, and a change pins only that session with `POST …/agent/sessions/{id}/model`, leaving the directory's default and the other sessions alone ([ADR 17](adr/0017-models-per-session.md)).

Opening a workspace fails when Crush reports a release older than v0.105.0, the first with per-session models; the bridge then releases its hold on the workspace. A version that is not a release number is accepted.

Before `Serve` returns, the bridge deletes the sessions it created and the editor never prompted, when Crush still lists them as idle with no messages. Editors such as Paseo open such sessions to probe the agent. See [ADR 9](adr/0009-delete-empty-sessions-on-exit.md).

## Event flow

```mermaid
flowchart LR
    sse["Workspace.Events SSE"] --> follow["follow goroutine"]
    follow --> translator["translate.Translator"]
    follow --> tracker["subagent.Tracker"]
    translator --> forward["forward"]
    tracker --> forward
    forward -->|"session/update"| editor["ACP editor"]
    forward --> perms["askPermission goroutine"]
    forward --> questions["questionHandler goroutine"]
    perms -->|"session/request_permission"| editor
    questions -->|"elicitation/create"| editor
    perms -.->|"permissions/grant"| crush["crush server"]
    questions -.->|"questions/answer or cancel"| crush
```

1. `Workspace.Events` opens `GET /v1/workspaces/{id}/events` and sends each SSE `data:` line on a channel.
2. One `follow` goroutine per directory reads the channel and feeds each event to the directory's `translate.Translator`.
3. The translator reads the envelope `{type, payload: {payload}}` and handles `message`, `permission_request`, `question_batch_request` (a `QuestionAsked` update, with `confirm_title` and `confirm_description`) `question_batch_notification` (a `QuestionResolved` update) and `session` (a `SessionInfoChanged` update when a top-level session's title changes, a `UsageUpdated` update, only when the session's tokens in context or cost changed since the last it emitted for that session, and a `PlanUpdated` update when the session's todo list changed; see below). Crush publishes whole-message snapshots, so the translator remembers what it emitted per message and returns only new text, new reasoning, newly seen tool calls, tool input once complete, and tool results.
4. An assistant `finish` part whose reason ends the turn gives the turn's stop reason: `end_turn`, `canceled` (ACP `cancelled`), `max_tokens`, or `error`, `content_filter` and `unknown` (ACP `error`). A `run_complete` event (a `RunCompleted` update) ends a run; see below for how a prompt ends.
5. `forward` turns each update into an ACP `session/update`: user, agent and thought chunks, tool call start and updates (kind, title, locations, raw input, diffs, output), permission requests and questions (see below), plans, session info, and `usage_update` with the tokens in context (`prompt_tokens + completion_tokens`), the `context_window` of the session's model and the cost in USD (left out when Crush records `0`). A subagent session's usage is not forwarded, since Crush rolls its cost into the root's. While the context window is unknown no `usage_update` is sent, since ACP requires a size. The bridge reads each session's model from `GET …/agent/sessions/{id}`, and its window from the matching model in `GET …/config`, on that session's `session/new`, `session/load`, `session/resume` and model change, and when the window changed reports that session's last usage again; a change made by another Crush client is seen at the next of these. The image check before a prompt uses the session's model the same way. `session/load` and `session/resume` report the stored session's usage, when it has any.

A session's new title becomes a `session_info_update` with the title and `updatedAt` (Crush's `updated_at`, left out when `0`). The translator knows each session's title from the start, so only a change is sent: the `ACP` placeholder for a session the bridge creates, and for one it loads or resumes the stored title, which the editor has from `session/list`. A subagent's title is not forwarded. A load does not replay a title, since Crush stores no title history. After a resubscribe or reconnect, a title that changed while events were lost is read from `GET …/sessions` with the plans.

A session's todo list, which Crush's `todos` tool keeps on the session, becomes an ACP `plan` update. Crush resends the whole session, todos included, on every title, token or message count change, so the translator keeps each session's last list and reports only a changed one; an empty list is reported only when it clears a non-empty one, as Crush omits `todos` once it is empty. Each entry is the todo's `content` (the imperative, which stays the same across status changes, rather than `active_form`) with its status and `medium` priority, as Crush has none. The `todos` tool call is still shown as a tool call. A subagent's list is not the root session's plan and is not forwarded. `session/load` sends the stored list after the history, `session/resume` sends it on its own, and both seed the live translator with it; after a resubscribe or reconnect, the bridge reads the lists of the sessions it views from `GET …/sessions` and sends those that changed while events were lost.

The bridge drops the echo of the editor's own prompt and forwards user messages typed in other Crush clients.

A permission request runs in its own goroutine, so a slow answer does not stall the stream. For edit tools, a tool call update carrying the diff goes first; see [ADR 7](adr/0007-diff-content-sources.md). Allow once, allow for the session and reject map to Crush's `allow`, `allow_session` and `deny`; any other outcome, including an error, denies.

A question batch also runs in its own goroutine, after a tool call update that lists its questions. The goroutine calls a `questionHandler`, a strategy that `Initialize` selects: `elicitationQuestionHandler` when the editor advertises `elicitation.form`, else `chatFallbackQuestionHandler`. See [ADR 13](adr/0013-questions-via-elicitation-or-chat-fallback.md); it replaces [ADR 11](adr/0011-questions-as-permission-requests.md).

- **Form elicitation.** The whole batch is one `elicitation/create` (mode `form`), scoped to the session and the question tool call. Question `i` is field `q{i}`: `yes_no` and `single_choice` are a titled `oneOf` string, `multi_choice` a titled `anyOf` array, `free_text` a string; `single_choice` and `multi_choice` questions add an optional `q{i}_custom` string. A field's title is the question's `label` (the question text when the label is empty), with the question text as its description when the form has several questions and a label. No field is `required`: an omitted field means the user skipped that question. `accept` is mapped to `questions/answer` (choice IDs are checked against those offered; a single choice plus custom text sends the selection with the custom text in the `_question` note; a multi-choice sends both as `selected_ids` and `fill_in_text`). `decline` answers every question as skipped, so the turn continues. `cancel`, or an action the bridge does not know, calls `questions/cancel`, which ends the turn.
- **Chat fallback.** The batch is answered at once with one empty answer per question, each carrying a `_question` note that tells the model the client has no question form, not to call `question` again, and to ask in plain text or state its assumptions. It never calls `session/request_permission`, `elicitation/create` or `questions/cancel`.
- **Fallbacks inside the form strategy.** A batch whose text asks for a credential goes to the chat fallback without a form, since ACP forbids collecting secrets in form mode. The guard (`asksForCredentials`) flags any credential noun in a question, label, description or choice unless the sentence reads as design discussion; a miss would break the ACP rule, while a false positive only moves one batch to chat. An `elicitation/create` that fails with the context still live (for example `-32601`), or whose response the SDK cannot decode (a `null` field value fails decoding), also goes to the chat fallback.
- **Cancellation.** Each batch runs under a context that is cancelled on `session/cancel`, on `question_batch_notification` (Crush resolved it, for example in another client), when the question tool call finishes, and when the turn ends. Cancelling the context of a pending `elicitation/create` makes the SDK send `$/cancel_request` to the editor, and a cancelled batch never posts a late answer or cancel to Crush.
- **Not done: `session/request_permission` is not cancelled on `session/cancel`.** Issue #44 listed applying the same turn-scoped cancellation to permission requests as something to consider; it was left out because it needs the same registry for permissions and a decision on whether to still send Crush a denial. It is open work, not a decision.

A prompt waits on its own `ended` channel for the end of its own Crush run (issue #119):

- Every `POST /agent` carries a fresh `run_id`. Crush never folds a prompt that carries one into another turn, and the run's `run_complete` echoes it.
- The prompt ends on the `run_complete` with its `run_id`, not on the first `finish` in the session. A prompt sent while a subagent's report turn runs is queued behind that turn, so the report turn's `finish` comes first; it ends nothing. Another client's run, which carries no `run_id` or a different one, ends nothing either.
- The stop reason is the `finish` of the message the `run_complete` names. Crush's event fan-in can deliver the `run_complete` before that message's final update, so the bridge waits up to 1 second for it. A `run_complete` with `cancelled` ends the prompt `cancelled`; one with `error` and no error `finish` fails it. One that names no message, such as a queued prompt that a cancel dropped, ends the prompt at once.
- The echo check lasts until the prompt returns, so a queued prompt's own user message, which Crush stores only when its run starts, is still dropped.

The prompt is then **held** until the work it started has finished ([ADR 15](adr/0015-hold-prompt-until-dispatched-subagents-report.md), issue #62), because Crush's `agent_dispatch` returns at once and a subagent's report later starts a parent turn no client prompted. `internal/subagent.Tracker` follows the work from the stream (`internal/bridge/hold.go` wires it in):

- **Held work.** The root (the ACP session) and the held children: `agent_dispatch` children, backgrounded `agentic_fetch` children called by the root or a held child, and children an `agent_send` reopened during the hold. Children started before the prompt are not held for; their reports still wake the root, whose runs are held for.
- **Idle.** The prompt's own run has ended; the root has no run in flight (an assistant message `created` starts one, the root's `run_complete` ends it); no held child has one (`run_complete`, or a fetch sub-session's turn-ending `finish`); and no report is owed (one per dispatch, backgrounded fetch or reopening `agent_send` result, keyed by calling session and `label`, paid by a `sub_agent_report` without `job` with that `label` in that session). Once all hold and have stayed so, with no change to the held work, for 400 ms, `GET …/agent/sessions/{id}` must report `is_busy: false` for the root and every held child, or the quiet period starts again.
- **Stop reason.** The prompt answers with the stop reason of the root's last turn: the report turn's, when one ran. An error ends the prompt at once only when it ends the prompt's own run.
- **Cancel.** `session/cancel` cancels the root and every held child with a run in flight, and answers `cancelled` once those runs have ended, or after 2 seconds. It does not wait for the children's `Stopped:` reports, which start no turn.
- **A second prompt.** A `session/prompt` that arrives while one is held answers the held prompt at once with its stop reason so far, then runs and is held itself; the first prompt's work carries on. The ACP Go SDK cancels the older prompt's context when the newer one registers, so a prompt whose context ends waits briefly to learn whether a new prompt or `session/cancel` ended it.
- **Limit.** `--subagent-hold-limit` (off by default) bounds the wait after the prompt's own run has ended; the prompt then answers with its stop reason so far.
- **Not held for.** Background-job reports (`job` set), results reported into a child after it reported, and reports from children of earlier prompts. Outside a prompt they reach the editor as before.

On `session/cancel` with no prompt waiting, the bridge asks Crush to cancel the root.

## Subagents

Crush runs a dispatched subagent, and an `agentic_fetch` that moved to the background, in a child session (`<messageID>$$<toolCallID>`) whose `parent_session_id` names the session that started it. The editor knows only the ACP sessions, so the bridge relays a child's work through its **root**, the ACP session the child descends from (`internal/bridge/child.go`).

- `internal/subagent.Tree` records each session's parent from `session` events and walks up to the root, through grandchildren too. For an event from a child session the tree does not know, such as one created before this client subscribed (after `session/load`), `follow` reads the parents from `GET …/sessions/{id}` before it forwards the event.
- A child's permission request is asked in the root session (#63). Its tool call is announced there first, under the ID `<childSessionID>:<toolCallID>`, so it cannot collide with the root's own; the answer goes back to Crush as the child's request, exactly as Crush sent it. When the child's result arrives, the tool call is completed in the root session.
- While a prompt is held for a child (ADR 15), the child's tool calls, and those of the fetch it runs, are shown in the root session under the same namespaced IDs, titled with the child's label (from the `agent_dispatch` or `agentic_fetch` result's `metadata`, else the nearest labelled ancestor's) and with `_meta.crushAcpBridge` naming the child session and label (#64). A `sub_agent_report` (the translator's `SubagentReported` update) is shown as a finished tool call, `report:<messageID>`, in the session it lands in, inside a prompt or a load only. The child's text and reasoning are not forwarded. A shown child tool call still open when the prompt answers is marked failed, so none is left pending. `agent_dispatch`, `agent_send`, `agent_status` and `agent_stop` are titled from their input.
- Crush takes the first answer to a request. When another client viewing the session answered first, the grant returns `resolved: false`; the bridge logs `permission answer lost to another client` and records `resolved` on the permission span.

## Reconnect

When a stream ends while the bridge runs and the server still serves the workspace, the bridge subscribes again as the same client. Turns in flight keep waiting; the bridge reports its sessions again, sending each viewed session's stored title, usage and plan, in that order, when they differ from what the editor has (sessions it does not view, and records that did not change, send nothing), and catches up on each turn from the stored messages. Stored messages never hold a `run_complete`, so catch-up feeds the messages from the prompt's own user message on (the last user message, when its echo has not arrived) and ends the prompt's own run at the first assistant message whose `finish` ends a turn and that nothing but the next run's user message follows. It keeps feeding after that, since the turns that follow, such as a subagent's report turn, belong to the held prompt. A held prompt's work is rebuilt as well: the `agent_dispatch`, `agentic_fetch` and `agent_send` results and `sub_agent_report` parts in the root's stored messages give the children dispatched, backgrounded or reopened in the gap (by the `$$` rule) and the reports owed, matched by label; the held children's stored messages are read and fed the same way; and REST `is_busy` gives the runs in flight. When the server is gone or has forgotten the workspace, the directory's turns fail and the bridge reconnects with backoff, restoring the mode and current sessions. Prompts sent after the stream ends wait until it is back. Details and limits are in [ADR 10](adr/0010-resubscribe-on-event-stream-loss.md).

## Locking and ownership

- `Agent.mu` guards the maps of directories, sessions, modes and pending reconnects, and each workspace's current backend. It is never held across network calls.
- Each workspace's `trMu` is held while an event is translated and forwarded, so the editor sees updates in order. `session/load` holds it while it replays, so the live stream waits.
- The directory's translator lives for the bridge's lifetime, across reconnects and loads.
- No Crush call runs under `trMu`. An event of a child session whose parents the bridge does not know, such as one from before the client subscribed, is parked: the event stream goroutine puts it in the workspace's `park` queue for that session, and one goroutine reads the parents from Crush (at most `maxParentWalk` `GET …/sessions/{id}` calls, bounded by `LearnTreeWait`) and then handles the session's parked events, taking `trMu` for each. A session has one queue, so its events keep their order, and an event that arrives while the queue is being drained joins it. Events of other sessions are handled meanwhile, so a stuck lookup holds up neither `session/new`, `session/load` nor the root's updates; an update of the child and one of the root may reach the editor in either order. A held prompt (ADR 15) is not finished while any session of its directory has a queue, since the parked events may be the work it is held for: the prompt answers only after the child's work has reached the editor. The order between them is not kept: while a lookup is slow, the root's report can reach the editor before the child's tool calls (the root's updates continue). The queue ends within `LearnTreeWait`, and the drain wakes the prompt when it empties.
- A session's turn state is its `phase` (`idle`, `external`, `running`, `held`, `cancelling`, `closed`), its `prompt` and its pending asks, all behind `session.mu`. `phase` is `running` from `session/prompt` until the prompt's own run ends, `held` while the prompt waits for the work it started (ADR 15), `cancelling` from `session/cancel` or the SDK cancelling the prompt's context until Crush confirms, and `idle` when the prompt has returned. `external` (another client's turn) and `stale` (the event stream dropped) are recorded in spans for now; #179 PR 5 moves them here, and `closed` is set by teardown in PR 6. `session.status()` reads the phase, the prompt's echo record and the asks under one lock, and `steerable()` on it is #133's "a turn is running and not waiting on the user".
- A `prompt` is one `session/prompt` call and everything the call owns: its echo record, its Crush run, what it holds for, and its own `ended`, `changed`, `handOff`, `cancel` and `done` channels. Each prompt has a generation number, and only the session's current prompt is changed by an event or by finishing, so a prompt that returns after another has begun (a hand-off that gave up after `handOffWait`) cannot clear the new prompt's echo record or take its end. Turns started by other clients end in the session without completing a later prompt, because an end goes to the session's current prompt only.
- The `follow` goroutine owns the event channel, re-subscribes, and replaces the backend on reconnect.
- A session holds its pending asks (`session.asks`): the permission requests the editor is answering and the question batches in progress, each registered once per kind and ID, so a re-delivered request or batch is not asked twice. A batch stays registered once its outcome reaches Crush, until Crush resolves it, its tool call finishes, or the session is cancelled or its turn ends; one whose outcome did not reach Crush is dropped so a re-delivery is handled again. Each ask has its own registration number, its own cancel function (for a batch) and its own span, so a failed run cannot end or drop a later registration of the same batch ID.
- Lock order: a workspace's `trMu`, then any of the leaves (a workspace's park lock is never taken under `trMu`; it is held only to look at the queue and may take the tree and `Agent.mu` inside, and nothing is held while a lookup runs): `session.mu`, `Agent.mu`, the subagent tracker and tree, and the session's view and trace locks. The leaves are not taken under one another (`session.mu` and the trace lock are never held together). `session.mu` guards the turn state and the asks; nothing is sent to the editor and no Crush call is made under it, and a cancel function runs after it is released.
- `Agent.caps` holds the capabilities the first `initialize` offered; it is set once and read without a lock. Each question batch picks its strategy from it when the batch arrives (a form if the editor offered elicitation forms, else chat); a repeated `initialize` changes nothing. `Agent.questions`, when set (only by a test option), overrides that choice.

## Diagnostics

The diagnostic file lets an engineer's agent work out how the bridge handled an interaction from the file alone. Each run writes one file of JSON lines (`--log-dir`, `--log-level`; [ADR 14](adr/0014-diagnostic-traces-through-meta-traceparent.md)). The records form traces: one trace per request-like unit of work, never a session. `internal/diag` owns the model and the record format, which its package documentation describes; the skill at `.agents/skills/diagnose-acp-bridge/SKILL.md` teaches an agent to read the file.

- **Where traces start.** An inbound ACP request or notification (`acp.in`), a turn another Crush client runs (`crush.turn`), each event-stream subscription and reconnect, clean-up, and start-up (`bridge.start`). A policy table in `internal/diag` is the only place that says so.
- **How ACP lines are attributed.** Taps on stdin and stdout (`internal/bridge/acptap.go`) start the `acp.in` span, stamp its `traceparent` into `params._meta` for the handler to adopt, record each line once, and strip the stamp before the editor sees a line. An editor's own `traceparent` continues its trace.
- **What happens to requests in flight when stdin ends.** The ACP SDK closes `Done` and cancels its handlers' contexts as soon as stdin ends, before those handlers have written their responses. An editor that sends its requests and closes stdin, as a pipe does, still reads stdout, so `Serve` waits up to 5 seconds for the tap to see every request it read answered, and only then abandons the remaining `acp.in` spans with reason `connection closed` (#108). A prompt cancelled by the disconnect answers `cancelled` at once: the bridge sent Crush no cancel, so there is no confirmation to wait for.
- **How Crush traffic is attributed.** `crush.Client.do` makes each HTTP call a `crush.http` span under its caller. `follow` records each event once on the most specific span it belongs to: a permission or question, a tool call, or the turn. The span tree under a turn is the tool calls, and under them the permissions and questions, and the requests those send to the editor.
- **What is recorded.** Span starts and ends at info; ACP, Crush HTTP and Crush event payloads at debug, unredacted. The file is created owner-only and is never deleted by the bridge.
- **What lint enforces.** Records use the diag logger and the context-carrying `slog` methods; stdout and stderr are touched only by `cmd/acp-bridge/main.go`; sends to the editor go through the `editorConn` wrapper. `REVIEW.md` lists what lint cannot check.
