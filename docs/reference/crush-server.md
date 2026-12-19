# Crush server reference

Facts about the `crush server` HTTP and SSE API and behaviour that `acp-bridge` relies on.

Established from Crush source (`v0.102.0` to `v0.105.0`), recorded traces, and live runs. `acp-bridge` requires Crush `v0.105.0` or later (`crush.MinVersion`). Re-verify these facts when upgrading the pinned Crush version.

## Endpoints

All paths are under `/v1`. Workspace paths are under `/v1/workspaces/{id}`, where `{id}` is returned by `POST /v1/workspaces`.

| Method and path | Body or query | Use |
| --- | --- | --- |
| `GET /v1/health` | — | Liveness check with empty body. Pinged at start-up and polled while starting a server. |
| `GET /v1/workspaces` | — | Lists workspaces currently open in the server's memory (`id` and `path`). Opens no new workspace and does not cover historical projects on disk. Used by `session/list` when `cwd` is omitted. |
| `POST /v1/workspaces` | `path`, `client_id`, `env` (`[]string` of `KEY=value`) | Opens a project directory. Returns workspace `id`, server `version` (such as `v0.105.0`), and `data_dir`, the directory that holds its sessions. Workspaces in one git repository can share a `data_dir`, each with its own runs and events. `client_id` must be a version 4 UUID. |
| `DELETE /v1/workspaces/{id}` | `?client_id=` | Releases this client's hold on the workspace while keeping other clients' holds. Called when refusing an unsupported server version. |
| `POST …/agent/init` | `interactive` | Builds the workspace's coder agent when absent (interactive or headless), or refreshes the existing agent's models. Returns `200` with empty body. Called with `interactive: true` after every open and reopen. |
| `GET …/events` | `?client_id=` | Workspace SSE event stream. |
| `POST …/current-session` | `?client_id=`, `session_id` | Reports which session this client views. Crush delivers permission requests only to a client viewing the session. |
| `POST …/sessions` | `title` | Creates a session and returns `id`. |
| `GET …/sessions` | — | Lists stored top-level sessions. Every session with a `parent_session_id` is left out, including finished `agent_dispatch` children. `GET …/sessions/{sid}` and `GET …/sessions/{sid}/messages` still serve such a session by its ID. |
| `GET …/sessions/{sid}` | — | Returns one stored session, including `parent_session_id`. Used for subagent sessions encountered before a `session` event names their parent. |
| `DELETE …/sessions/{sid}` | — | Deletes a session, its subagents' sessions, and their messages. Publishes one `session` event, `deleted`, for `sid` only. Does not stop a run in the session; the run fails when it next stores a message. |
| `GET …/sessions/{sid}/messages` | — | Returns a session's messages in order, matching the event stream's `message` payload shape. |
| `POST …/agent` | `session_id`, `prompt`, `attachments`, `run_id`, `hidden_user_message` | Starts a turn asynchronously, or adds to a running one (see [Messages sent during a turn](#messages-sent-during-a-turn)). Prompts sent while busy queue: a prompt without `run_id` folds into the running turn at its next step, while one with `run_id` runs as its own turn and echoes `run_id` on `run_complete`. Attachments carry `file_path`, `file_name`, `mime_type`, and base64 `content`. Crush inlines `text/*`, forwards `audio/*` to models with `capabilities.audio` and any other type to models with `capabilities.vision`, and silently drops the rest. From `v1.1.0`, Crush replaces secrets it recognises in inlined text, such as a `secret_token=…` or `api_key=…` assignment, with `[REDACTED:…]` placeholders before the model sees them; `option redact-secrets false` turns this off. There is no capability for PDFs. The provider layer (`fantasy` `v0.48.3`) then matches `application/pdf` exactly on every provider but Google, encodes only `audio/wav`, `audio/mpeg`, and `audio/mp3` on OpenAI Chat Completions, and drops other spellings and other binary types with only a warning in the server log. The server puts no limit on the body. Requires prompt text or a `text/*` attachment. |
| `POST …/agent/sessions/{sid}/cancel` | — | Cancels the running turn. Leaves dispatched subagents running; each subagent must be cancelled by its own session ID. A cancelled subagent still emits a `Stopped:` report without starting a parent turn. |
| `GET …/agent/sessions/{sid}` | — | Returns `id`, `title`, `is_busy`, and (from `v0.105.0`) `model` (`id`, `name`, `context_window`, `default_max_tokens`, `capabilities`, `reasoning`) and `model_cfg` (full `config.SelectedModel`, including `reasoning_effort`, `think`, and generation overrides). `is_busy` reflects active runs on subagents and backgrounded `agentic_fetch` calls (unlike `session` SSE events, where `is_busy` is always `false`). Leaves `parent_session_id` empty. |
| `POST …/agent/sessions/{sid}/model` | `model` (full `config.SelectedModel`) | From `v0.105.0`. Pins the session to a model selection (`provider`, `model`, `reasoning_effort`, `think`, and optional generation overrides) from its next turn on without changing the workspace's default model. Fails if the model cannot be built. |
| `POST …/permissions/grant` | `action`, `permission` | Answers a permission request. `permission` is the received payload; `action` is `allow`, `allow_session`, or `deny`. Returns `resolved` (`false` if another client answered first). |
| `POST …/questions/answer` | `batch_request_id`, `responses` | Answers a question batch. Each response carries `request_id` and one of `selected_ids`, `yes`, or `fill_in_text` (none skips the question), plus optional `notes` (`_question` applies to the whole question). Returns `resolved`. |
| `POST …/questions/cancel` | `batch_request_id` | Cancels a question batch, failing the `question` tool and ending the turn. Returns `resolved`. |
| `GET …/agent` | — | Returns `is_ready`, `is_busy`, `model`, `model_cfg`, and (from `v0.103.0`) `main_agent` (`coder` or `plan`), which is left out when no agent is ready. The bridge reads only `main_agent`. |
| `POST …/agent/main` | `agent_id` | Switches the workspace's main agent (`coder` or `plan`). |
| `POST …/agent/sessions/{sid}/summarize` | — | Compacts a session: the model writes a summary that stands in for older messages in later turns (see [Compaction](#compaction)). Answers once the summary is stored; the summary streams meanwhile as a `message` marked `is_summary_message`. Publishes no `run_complete`. Leaves an empty session as it is. Cancelling the session deletes the unfinished summary. From `v1.0.0`, accepts an optional body `{"instructions": "…"}`. |
| `DELETE …/agent/sessions/{sid}/summarize` | — | From `v1.0.0`, undoes the session's active compaction: deletes its summary message, then makes the previous summary active or restores the whole history (see [Compaction](#compaction)). Fails when there is nothing to undo or the session is busy. |
| `POST …/agent/sessions/{sid}/summarize/preview` | — | From `v1.0.0`, writes a summary as `POST …/summarize` does, but leaves the session's history in use. Accepts the same optional body and returns the preview. The bridge does not call it. |
| `POST …/agent/sessions/{sid}/summarize/preview/accept` | the returned preview | From `v1.0.0`, makes a previewed summary active. The bridge does not call it. |
| `DELETE …/agent/sessions/{sid}/summarize/preview/{cid}` | — | From `v1.0.0`, deletes a previewed summary. `cid` is its message ID. The bridge does not call it. |
| `GET …/skills` | — | Lists the workspace's skills: `id` (the path of its `SKILL.md`), `name`, `description`, `label` (the TUI command name, such as `project:name`), `source`, and `user_invocable`. |
| `POST …/skills/read` | `skill_id` | Returns a skill's base64 `content` (its `SKILL.md`) and `result.name`. |
| `GET …/mcp/prompts` | — | Lists the prompts of connected MCP servers: `id` (`<client_id>:<prompt_id>`), `title`, `description`, `client_id`, `prompt_id`, and `arguments` (`id`, `title`, `description`, `required`). |
| `POST …/mcp/get-prompt` | `client_id`, `prompt_id`, `args` | Expands an MCP prompt with its arguments and returns the text as `prompt`. |
| `GET …/config` | — | Returns workspace `models` (`large`, `small` as `config.SelectedModel`, including `reasoning_effort`, `think`, and optional generation overrides) and `providers` (`name`, `disable`, `models`). Each model includes `capabilities.vision`, `capabilities.audio`, `context_window` (`0` or absent when unknown), `default_max_tokens`, and `reasoning` (`thinking`, `effort_levels`, `default_effort_level`). |

## Status codes

Error responses return JSON `{"message": "…"}`. The Crush client maps key statuses as follows:

| Status | Condition | Client error |
| --- | --- | --- |
| `400` | `agent coordinator not initialized` on prompt (no provider credentials, or `agent/init` not called after `v0.104.0`) | `crush.ErrNoProvider` |
| `404` | Unknown workspace or resource | `crush.ErrNotFound` |
| `500` with the message `sql: no rows in result set` | Unknown session ([#188](https://github.com/jamestelfer/acp-bridge/issues/188)) | `crush.ErrNoSession`, which is also a `crush.ErrNotFound` |
| `409` | Session busy on prompt, or main agent change during a turn | `*crush.BusyError`, which matches `crush.ErrBusy` and keeps Crush's `message` |
| `500` | `coder agent configuration is missing` on `POST …/agent/init` | `crush.ErrNoProvider` |
| `500` | `failed to connect to database: data directory already in use by another crush process` | Data-directory lock conflict |

A prompt Crush refuses with a `409` reaches the editor as a JSON-RPC internal error (`-32603`) that starts `crush refused the prompt:`, gives Crush's reason, and says the prompt did not run and can be sent again. The HTTP method and path are left out. Crush v0.103.0 queues a prompt for a busy session and answers `409` only while the workspace is closing (unverified for v0.105.0).

## SSE events

Each SSE `data:` line is a JSON envelope:

```json
{"type": "message", "payload": {"type": "updated", "payload": {}}}
```

The outer `type` names the stream; the inner `type` is `created`, `updated`, or `deleted`; the inner `payload` holds the record. Observed types: `session`, `client_session`, `message`, `permission_request`, `permission_notification`, `question_batch_request`, `question_batch_notification`, `agent_event`, `mcp_event`, `skills_event`, `file`, and `run_complete`. The bridge processes `session`, `message`, `permission_request`, `permission_notification`, `question_batch_request`, `question_batch_notification`, `mcp_event`, `skills_event`, and `run_complete`.

### `session`

Whole session records matching `GET …/sessions`, emitted on creation and every save (title change, token update, todo change, or subagent cost roll-up).

- `prompt_tokens` holds the latest step's input, cache read, and cache write tokens; `completion_tokens` holds its output tokens. Their sum is the current context window usage rather than a cumulative session total.
- `cost` is cumulative USD across the session, including rolled-up subagent costs. It is `0` for flat-rate providers and estimated usage.
- `title` starts with the creator's title (the bridge sets `ACP`) and changes when Crush names the session or a client renames it. `updated_at` is Unix seconds (`0` when unset).
- `todos` is an array of `{content, status, active_form}` where `status` is `pending`, `in_progress`, or `completed`. Crush omits `todos` when cleared.

### `message`

Whole-message snapshots resent as content grows. Carries `id`, `session_id`, `role`, `provider`, `model`, and `parts` (`text`, `reasoning`, `tool_call`, `tool_result`, `finish`).

- A turn-ending assistant `finish` part has `reason` set to `end_turn`, `canceled`, `max_tokens`, `error`, `content_filter`, or `unknown`. An `error` finish carries `message` (title) and `details`.
- A summary message from `POST …/summarize` carries `is_summary_message: true`, both on the stream and in stored messages. It is an assistant message with `text` and `reasoning` parts, ending in a `finish` part. A cancelled summary is removed with a `deleted` change. From `v1.0.0` its text ends with generated text the model did not write; see [Compaction](#compaction).
- Tool result metadata for `edit` and `multiedit` carries `old_content` and `new_content` (omitted when empty). A `write` result carries only a unified `diff`.

### `run_complete`

Carries `session_id`, `run_id`, `message_id`, `text`, `error`, and `cancelled`.

- Prompts sent with a `run_id` always produce a dedicated `run_complete` echoing that `run_id`.
- Crush's event fan-in can deliver `run_complete` slightly before the final `message` update carrying `finish`.
- Stored messages from `GET …/sessions/{sid}/messages` never contain `run_complete`.
- A queued prompt that a cancel drops stores no message, and neither does a run that fails before it starts. `run_complete` is the only record of either end.

### Busy state and the prompt queue

Read in Crush v0.105.0 (`internal/agent/agent.go`) and checked by `just live -run TestLostRun`:

- `is_busy` on `GET …/agent/sessions/{sid}` is `true` from before `POST …/agent` answers until the run ends, and during a compaction. It does not count queued prompts.
- A prompt queues only behind an active run or compaction. Crush starts it when that run ends.
- `is_busy` is `false`, with prompts still queued, while the `TurnEnd` hooks of the run ahead and the `PreCompact` hooks of an automatic compaction run. A hook times out after 30 seconds by default, plus 1 second. When a `PreCompact` hook blocks the compaction, the `TurnEnd` hooks follow without a busy answer between them. So does the reply to an MCP channel, which takes up to 30 seconds.
- A run that ends with an error does not start the next queued prompt. The prompt stays queued in an idle session until the session's next run ends, or a cancel drops it.
- The message with a run's `finish` is not always its last. The results of the tool calls it ended on, and the summary of an automatic compaction, are stored after it.
- Each main agent (`coder`, `plan`) has its own queue. `POST …/agent/sessions/{sid}/cancel` clears only the current agent's.
- For a deleted session, `GET …/agent/sessions/{sid}` answers `500`, as do `GET` and `DELETE …/sessions/{sid}`.

### Messages sent during a turn

Read in Crush v0.105.0 (`internal/agent/agent.go`) and checked live with raw API calls, except where noted. `POST …/agent` answers `202` before Crush decides between these cases, so the answer does not tell them apart. They apply to a prompt without a `run_id`:

| The session | What becomes of the prompt |
| --- | --- |
| Has a turn with a step left | It joins the turn. Crush stores its user message before the next step, after the results of the tool calls under way. It gets no `run_complete`. |
| Has a turn on its last step | It runs as a turn of its own afterwards. The stream carries the first turn's last message, the user message, the second turn, a `run_complete` with no `run_id`, and then the first run's `run_complete`. |
| Is idle | It starts a run whose `run_complete` has no `run_id`. |
| Has a turn that then fails | It stays queued in the idle session, which is not busy, and joins the next run (source only). |
| Has a turn that is then cancelled | It is dropped, or its run ends at once as cancelled. |

When Crush compacts a long session during a run, it ends the turn and queues the rest of the run behind any message already waiting. The run carries on from a user message that starts ``The previous session was interrupted because it got too long, the initial user request was:`` and quotes the prompt (read in the source, not checked live).

`hidden_user_message: true` sets `hidden` on the stored message's `text` part, in events and in `GET …/sessions/{sid}/messages`. The Crush TUI does not draw such a message. Crush v0.105.0 writes no hidden messages of its own: each one came from a client. The bridge sends none.

Crush leads a prompt that joins a turn with a note to the model that the user sent it mid-turn. It leaves the note out when the prompt is hidden, and when the prompt gets a turn of its own. The note is stored in the text part's `context` field. Neither events nor `GET …/sessions/{sid}/messages` carry that field.

### `agent_event`

Agent notifications, named by `type`. The bridge does not process them.

`agent_finished` carries `session_id` and `session_title`. Crush publishes it as a turn ends (`sessionAgent.Run` in `internal/agent/agent.go`):

- A turn of a top-level session publishes one, including a turn started by a `sub_agent_report` (see [Subagent sessions and reports](#subagent-sessions-and-reports)).
- A subagent's turns that run its dispatched task or an `agent_send` message publish none. `coordinator.subAgentCall` in `internal/agent/coordinator.go` marks those calls `NonInteractive`.
- A subagent's turn started by a report, such as one from its own backgrounded `agentic_fetch`, publishes one with the subagent's `session_id` (`testdata/subagents/grandchild-fetch.sse`).
- A turn that is cancelled or whose run returns an error publishes none.
- A turn that Crush compacts part-way publishes an extra one before it continues. The subagent turns marked `NonInteractive` still publish none.

### `skills_event` and `mcp_event`

Workspace-wide events that carry no session. `skills_event` carries `states` (`name`, `path`, `state`, `error`) when the skill catalogue changes. `mcp_event` carries `type`, `name`, `state`, `tool_count`, and `prompt_count` when an MCP server's state changes. The bridge reads either as a sign that the directory's slash commands may have changed, and lists them again.

### `tool_progress`

Live output of a running shell command. Carries `session_id`, `tool_call_id`, `shell_id`, and `output`. Crush publishes it while a foreground `bash` call or a `job_output` call with `wait: true` runs (`internal/agent/tools/progress.go`):

- `output` is all the command has printed so far, standard output before standard error, or the last 64 KiB of it. Each event replaces the one before.
- Crush checks every 200 ms and publishes only when the output changed, so a command that prints nothing until it ends publishes none.
- A background shell that no call waits on publishes none.
- The events are not stored, and are ordered separately from `message` events, so one can arrive after the call's `tool_result`.
- Only clients viewing the session receive them, as for permission requests. A subagent's go to the clients viewing its root session.

`testdata/bash-progress.sse` records a foreground command, and `testdata/background-shells.sse` a wait on a background shell.

### Subagent sessions and reports

- Subagent sessions use IDs formatted as `<messageID>$$<toolCallID>` and carry `parent_session_id`. A write subagent's backgrounded `agentic_fetch` is a grandchild two levels below the root.
- Crush delivers a subagent's `permission_request` to the client viewing its **parent** session. Every workspace client receives the subagent's other events.
- `agent_dispatch` tool results return immediately with `metadata` JSON containing `label`. Backgrounded `agentic_fetch` results include `label` and `"backgrounded": true`; reopening `agent_send` results include `label` and `"reopened": true`.
- Each dispatch generation and backgrounded fetch ends with a `user` message carrying a `sub_agent_report` part (`label`, `output`, `failed`). A `Stopped:` report starts no parent turn.
- A backgrounded fetch sub-session publishes no `run_complete`; its run ends on its assistant `finish`.
- On Crush after `v0.104.0`, a `sub_agent_report` with a `job` field reports a finished background shell rather than a subagent.
- Background shell IDs (`001`, `002`, and so on, in hexadecimal) come from one counter for the whole server process, shared by every workspace and session. Each `bash` command that starts takes an ID, even one that finishes in the foreground. A session's first background shell therefore need not be `001` (`internal/shell/background.go`).
- `job_output` and `job_kill` reach only background shells started in the same workspace and root session tree. A root session and its subagents can read and stop each other's shells; an ID from any other session returns `background shell not found` (`internal/agent/tools/background_jobs.go` and `job_output.go`).
- A `bash` result's `metadata` has `shell_id` only when the command still runs as a background shell: one started with `run_in_background`, or one moved there after `auto_background_after` seconds (default `60`). A command started in the background that ends within a second has `background: true` and no `shell_id`.
- `job_output` and `job_kill` results carry `shell_id`, `command`, and `description` in `metadata`, and `job_output` also `done`. An error result, such as one for an unknown ID, has none.

### `permission_request`

Carries `id`, `session_id`, `tool_call_id`, `tool_name`, `description`, `action`, and `params`. For `edit`, `multiedit`, and `write`, `params` holds `file_path`, `old_content`, and `new_content`.

### `permission_notification`

Carries `session_id`, `tool_call_id`, `granted`, `denied`, and `cancelled`; it names the tool call, not the request. Crush sends it with all three flags `false` when it raises a request, and again with `granted` or `denied` when a client answers, or `cancelled` when the run is cancelled. A subagent's notification is delivered to the client viewing its parent, as its request is. The bridge reads a notification with a flag set as "Crush settled this request" and, if the editor still holds the request, withdraws it: the request's context ends, so the editor's dialog closes (`$/cancel_request`), nothing is sent to Crush, and the request's span ends `abandoned`. A request the bridge has already answered is left alone. Notifications lost while the stream is down are not recovered.

### `question_batch_request` and `question_batch_notification`

- `question_batch_request` carries `id` (batch ID), `session_id`, `tool_call_id`, `questions`, and optional `confirm_title` and `confirm_description`. Each question has `id`, `type` (`yes_no`, `single_choice`, `multi_choice`, `free_text`), `label`, `question`, `description`, and `choices` (`id`, `label`, `description`).
- `question_batch_notification` carries `batch_id` and `session_id` once resolved by any client.
- `questions/answer` keys on `batch_request_id` (`v0.102.0` onward), so a late answer for a resolved batch cannot hit a later batch (see [ADR 13](../adr/0013-questions-via-elicitation-or-chat-fallback.md)).

### Stream drops

Crush closes the SSE stream of a slow client; events published while unsubscribed are lost. A client may resubscribe with the same `client_id` while the workspace exists (a restarted server answers `404`). Calling `POST …/current-session` again re-delivers pending permission requests and question batches.

## Compaction

A compaction writes a summary message that stands in for part of a session's history in later turns. Crush compacts when a client calls `POST …/summarize`, or on its own when the context fills.

Up to `v0.105.0`, the summary replaces the whole history: the model sees it and the messages after it.

From `v1.0.0`, compaction keeps the most recent messages verbatim and summarises only the older ones. A session smaller than the tail is summarised whole:

- The kept tail defaults to 15% of the model's context window, and at least 4,096 tokens. `option compaction tail-tokens N` in a `crushrc` sets it, capped at 25% of the window.
- Crush stores which message the tail starts at, but the API does not expose it. The summary is stored after the kept messages but is sent to the model before them.
- Replaced messages stay stored, and `GET …/sessions/{sid}/messages` lists them all, every summary included, in creation order.
- Each compaction adds a summary message, so a stored session can hold several. The active one is the session's `summary_message_id`. A failed summary also stays stored, with an `error` finish, and never becomes active.
- Undo (`DELETE …/summarize`) deletes the active summary with a `deleted` change. Crush remembers one earlier summary, which becomes active again. A second undo in a row restores the whole history, and any older summaries stay stored.
- A previewed summary streams and is stored exactly like an adopted one, but `summary_message_id` does not name it until a client accepts it. Discarding it, or starting another compaction, deletes it with a `deleted` change.
- After the model finishes, Crush appends two blocks to the summary's text, in the same update as the `finish` part:
  - The recorded session memories, when `option compaction observe-memory true` is set: "Durable conclusions:" and "What happened:", one `- [e-<id>] <text>` entry per line. When some entries do not fit the memory budget, a last line counts those left out.
  - A footer for the model: `<compaction_info replaced_messages="…" replaced_tokens="…" kept_messages="…" kept_tokens="…" transcript_path="…" observed="…">`, then sentences restating the counts and pointing the model at the transcript of the replaced messages, then `</compaction_info>`. `transcript_path` and `observed` are omitted when empty or zero.
- The Crush TUI shows the memories with the summary, hides the footer, and shows its counts as a note. The bridge hides the footer and does not show the counts ([ADR 21](../adr/0021-compaction-summary-without-crush-footer.md)).
- Every compaction, manual or automatic, publishes `agent_event` notifications of type `summarize`. The bridge does not read them.

`testdata/compact-tail.sse` (three compactions with a kept tail, the last undone) and `testdata/compact-memory.sse` (with `observe-memory`) record this against `v1.0.0`, with `tail-tokens` set to `300`.

## Deadlines

The bridge bounds how long it waits for Crush, so a server that accepts a connection and never answers cannot hold a prompt for ever. A caller's own deadline wins when it is shorter.

| Call | Bound | Value |
| --- | --- | --- |
| REST call, request to the end of the response | `callWait` | 30 s |
| `POST /workspaces` and `POST …/agent/init` | `openWait` | 60 s |
| `POST …/agent/sessions/{sid}/summarize`, which waits for the whole summary | `summarizeWait` | 10 min |
| `GET …/events`, until the response headers arrive | `streamHeaderWait` | 30 s |

The stream itself is not bounded once its headers arrive: Crush sends no keepalive on a quiet stream, and a long tool call emits no events. A call that passes its bound fails with an error that says Crush did not answer within that time, and wraps `context.DeadlineExceeded`.

### Silent streams

A stream that sends no line (events or comments) for `streamIdle` (1 minute) makes the bridge ask `GET /v1/health`. A server that answers keeps the stream open: a long tool call emits no events, and Crush sends no keepalive, so silence alone is not a fault. The bridge asks again after each further idle minute. A server that does not answer, within `callWait`, ends the stream with an error recorded on the stream's span (`event stream idle and the server is not answering`), and the bridge treats it as a dropped stream: it resubscribes, or reconnects. This does not catch an event loop that is stuck while `/health` still answers; that needs a keepalive from Crush.

Measured against Crush v0.105.0 in one `just live -run TestSmoke` run (22 models, 12 minutes, 1,342 workspace opens): the longest time Crush took to answer, from its own request log, was 3.9 s for `POST /workspaces`, 1.1 s for a session model pin, 0.7 s for `GET …/agent/sessions/{id}`, 0.5 s for `POST …/agent/init`, and under 0.2 s for every other call, so the limits sit 15 times or more above the worst case seen. These are Crush's handler times. In a second full run, the bridge's own `crush.http` spans (710 bridge diagnostic files, 732 workspace opens) were longest for `POST /workspaces` at 1.7 s, then a model pin at 0.47 s, `agent/init` at 0.23 s and `GET …/agent/sessions/{id}` at 0.15 s; every other call took under 0.15 s.

## Version check

The bridge reads `version` from `POST /v1/workspaces` and rejects any release number older than `v0.105.0`, releasing its hold via `DELETE /v1/workspaces/{id}`. Only the `major.minor.patch` release core is compared (`v0.105.0-rc.1` is accepted; a pre-`v0.105.0` Go pseudo-version is rejected). Non-release versions such as `devel` or an empty version are accepted.

## Models and main agent

From `v0.105.0` ([charmbracelet/crush#4345][crush-4345]), each session runs on its own model:

1. A session pinned with `POST …/agent/sessions/{sid}/model` uses that pin.
2. Otherwise, a session that has replied uses its last reply's model while Crush still offers it.
3. Otherwise, the session follows the workspace's `models.large` default until its first turn pins it.

Model pins live in memory with the workspace. A server restart, or a spawned server closing the workspace once its clients leave, falls back to each session's last reply model. The bridge pins sessions without editing `.crush/crush.json` ([ADR 17](../adr/0017-models-per-session.md)). After it reconnects to a workspace Crush opened afresh, which has a new ID, it pins them again ([#159](https://github.com/jamestelfer/acp-bridge/issues/159)). Reopening a workspace Crush still holds returns the same ID and keeps its pins. The bridge's record lives in its own process, so a restarted bridge does not restore pins: in `--shared` mode Crush closes the workspace `CRUSH_SERVER_DETACH_GRACE` seconds after the old bridge's stream drops, and the new bridge shows the model Crush falls back to.

Pinning publishes no event (`coordinator.SetSessionModel` in `internal/agent/shared_models.go` only updates `sessionModels`). A client learns of another client's pin only by reading `GET …/agent/sessions/{sid}`.

The server holds one main agent (`coder` or `plan`) per workspace in memory. A workspace opened afresh starts on `plan` when the `default_mode` option is `plan` and a client asks for an interactive agent, as the bridge does, and on `coder` otherwise. `POST …/agent/main` ignores the request's context (`Backend.SetMainAgent` in `internal/backend/agent.go`), so a client that gives up on a request the server has read still changes the agent. It answers `409` while any session on the main agent has a turn accepted or running, from before `POST …/agent` answers until the turn ends.

Switching the main agent publishes no event ([#12](https://github.com/jamestelfer/acp-bridge/issues/12)). A client learns of another client's switch by reading `main_agent` from `GET …/agent`, which Crush's TUI polls. The bridge reads it when it opens a session and when Crush accepts a prompt ([ADR 22](../adr/0022-read-mode-from-crush.md)). `crush run` switches a workspace on `plan` to `coder` for its run, then back, unless another turn is running then (`useCoderAgent` in `internal/cmd/run.go`).

## Environment and agent initialisation

The first client to open a workspace supplies `env` as a JSON array of `KEY=value` strings (populated from `os.Environ()`; a JSON object is incompatible with the API). Crush resolves provider credentials from those entries and drops every provider whose credentials are missing:

- With no usable provider left, `POST …/agent/init` returns `500 coder agent configuration is missing` and prompts fail with `400 agent coordinator not initialized`.
- When another provider still has credentials, Crush replaces a dropped model with that provider's default and saves it as the global preferred model.

After `v0.104.0` ([charmbracelet/crush#4390][crush-4390]), opening a workspace does not build the agent until a client calls `POST …/agent/init`. The first client to call `agent/init` decides whether the workspace agent is interactive (with `question`, `agent_dispatch`, and background-job reports) or headless. The bridge always calls `agent/init` with `interactive: true` after every workspace open and reopen, ignoring `404` and the `500` missing-credentials error so credential diagnostics happen at prompt time.

## Lifetime, locks, and caches

- **Idle timeout:** A server marked as spawned for a client exits after `CRUSH_SERVER_IDLE_TIMEOUT` seconds (default `60`) with no workspace held. Setting `0` exits immediately on idle. It also closes a workspace once its last client leaves, after `CRUSH_SERVER_DETACH_GRACE` seconds (default `10`) for a dropped event stream.
- **Spawned marker:** Since `v0.103.0`, `crush server` honours the idle timeout and closes workspaces only when `CRUSH_SPAWNED_SERVER` is non-empty. Crush's own client sets `CRUSH_SPAWNED_SERVER=1` when it starts a server on demand (`spawnedServerEnv` in `internal/cmd/root.go`). Without it, the server ignores the idle timeout, refuses `POST /v1/control` `{"command":"shutdown"}`, and keeps every workspace it has hosted until it is killed. The variable is internal to Crush and undocumented. `acp-bridge` sets it on both `--shared` servers (#125) and `--managed` child servers; the `shared_server_isolation` case of `TestSmoke` fails if the shared server outlives its clients. External `--crush-url` servers run without it.
- **Data-directory lock:** Only `crush server` takes the `.crush/` database lock (`db.WithDataDirLock`). One server per project directory can run at a time. A plain `crush` TUI without `CRUSH_CLIENT_SERVER=1` takes no lock and runs in-process without live event sharing.
- **Shared server socket:** Defaults to `crush-<uid>.sock` in `$XDG_RUNTIME_DIR`, else `os.TempDir()` (`$TMPDIR`, or `/tmp` when unset), falling back to `/tmp/crush-<uid>.sock` when the full path exceeds 104 bytes. On Windows, uses named pipe `npipe:////./pipe/crush-<sid>.sock` with an owner-and-SYSTEM security descriptor. Both Crush and `acp-bridge` verify the peer user ID or SID before sending requests.
- **Detached launch:** In `--shared` mode, `acp-bridge` starts `crush server` through a short-lived `acp-bridge spawn-detached` intermediate so a parent-PID tree kill of the bridge cannot terminate the shared server ([ADR 16](../adr/0016-launch-shared-server-via-reexec-intermediate.md)).
- **Listen address:** `crush server` binds `--host` once, after it has loaded its configuration, and exits when it cannot, printing `Server error: failed to listen on <host:port>: …` to stderr. It binds port `0` but does not report the port it got, and it takes no listener from its parent. `GET /v1/health`, `GET /v1/version`, and `GET /v1/config` (which returns `{}`) do not tell one running server from another, so the bridge asks the operating system who is listening ([ADR 23](../adr/0023-check-the-managed-server-owns-its-port.md)). Checked on `v0.105.0`.
- **Per-host cache directories:** `crush server` writes logs under `$CRUSH_CACHE_DIR`, else `$XDG_CACHE_HOME/crush`, else `%LOCALAPPDATA%\crush\cache` (or `%USERPROFILE%\AppData\Local\crush\cache`) on Windows, else `~/.cache/crush`, inside `server-<encoded-host>/`. In `--managed` mode without `--listen`, the bridge deletes the temporary log files and cache directory on exit.

[crush-4345]: https://github.com/charmbracelet/crush/pull/4345
[crush-4390]: https://github.com/charmbracelet/crush/pull/4390
