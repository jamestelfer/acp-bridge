# Crush server reference

Facts about the `crush server` API and behaviour that the bridge relies on. They were established from Crush's source (0.102.0 to 0.105.0), recorded traces and live runs; a fact that holds only from a later version names it. The bridge supports Crush v0.105.0 and later (`crush.MinVersion`). Re-check them when moving to a new Crush version.

## Endpoints

All paths are under `/v1`. Workspace paths are under `/workspaces/{id}`, where `{id}` is the ID returned when the workspace was opened.

| Method and path | Body or query | Use |
|---|---|---|
| `GET /health` | | Liveness. The body is empty. The bridge pings it at start-up and polls it while a server starts. |
| `POST /workspaces` | `path`, `client_id`, `env` | Opens a project. Returns `id`, and `version`, the server's Crush version (such as `v0.105.0`); it is the only response the bridge uses that carries the version. `client_id` must be a version 4 UUID. See [Version](#version). |
| `DELETE /workspaces/{id}` | `?client_id=` | Releases this client's hold on the workspace; other clients' holds are kept. The bridge calls it only when it refuses the server's version. |
| `POST …/agent/init` | `interactive` | Builds the workspace's coder agent when it has none, interactive or headless as asked; otherwise refreshes the existing agent's models. Returns `200` with an empty body. The bridge calls it with `interactive: true` after every workspace open and reopen. See [Agent initialisation](#agent-initialisation). |
| `GET …/events` | `?client_id=` | The workspace's SSE stream. |
| `POST …/current-session` | `?client_id=`; `session_id` | Reports which session the client views. Permission requests reach only the client viewing the session. |
| `POST …/sessions` | `title` | Creates a session. Returns `id`. |
| `GET …/sessions` | | Lists sessions, including sub-agent sessions. |
| `GET …/sessions/{sid}` | | One stored session, with `parent_session_id`. The bridge reads it for a subagent's session it meets before any `session` event named the parent. `GET …/agent/sessions/{sid}` cannot serve: of the session record it fills in only `id` and `title` (`internal/backend/session.go` `GetAgentSession`). |
| `DELETE …/sessions/{sid}` | | Deletes a session and its messages. |
| `GET …/sessions/{sid}/messages` | | A session's messages, in order, in the shape of the event stream's `message` payloads. |
| `POST …/agent` | `session_id`, `prompt`, `attachments`, `run_id` | Starts a turn. Returns at once; the turn runs on the server. A prompt sent while the session is busy is queued; one without a `run_id` is folded into the running turn at its next step, one with a `run_id` runs as its own turn and its `run_complete` echoes the `run_id` (`drainQueueForStep` in Crush v0.103.0 `internal/agent/agent.go`). Each attachment has `file_path`, `file_name`, `mime_type` and base64 `content`. Crush inlines `text/*` attachments into the prompt, passes `image/*` and `audio/*` ones to a model with that capability, and drops them silently otherwise. A prompt needs text or a text attachment. |
| `POST …/agent/sessions/{sid}/cancel` | | Cancels the running turn. Cancelling a session leaves the subagents it dispatched running (`coordinator.go` L1670–1681 at v0.103.0); each is cancelled by its own session ID. A cancelled subagent still reports, `Stopped:`, without starting a turn. |
| `GET …/agent/sessions/{sid}` | | `id`, `title`, `is_busy`, and, from v0.105.0, `model` and `model_cfg`. `is_busy` is true while the session has a run in flight, a subagent's and a backgrounded `agentic_fetch`'s included, unlike the `is_busy` of `session` events, which is always false. It leaves `parent_session_id` empty. The workspace-wide `GET …/agent` `is_busy` does not count detached subagents. `model_cfg` (`provider`, `model`) is the model the session's next turn runs on and `model` its `catwalk.Model`, with `context_window` and `capabilities.vision`; both are zero when the workspace has no agent or the model fails to build. See [Models](#models). |
| `POST …/agent/sessions/{sid}/model` | `model` (`provider`, `model`) | From v0.105.0. Pins the session to a model from its next turn on, leaving the workspace's models unchanged. Fails when the model does not build. |
| `POST …/permissions/grant` | `action`, `permission` | Answers a permission request. `permission` is the request payload as received; `action` is `allow`, `allow_session` or `deny`. Returns `resolved`: Crush takes the first answer and ignores the rest, so it is false when another client viewing the session answered first (`internal/permission/permission.go` L236–266 at v0.103.0). |
| `POST …/questions/answer` | `batch_request_id`, `responses` | Answers a question batch. Each response has `request_id` (the question's `id`) and one of `selected_ids`, `yes` or `fill_in_text`; a response with none skips the question. A response may also carry `notes`, a map of free text by choice ID; the key `_question` holds a note on the question as a whole, which Crush prints to the model with the answer (`formatAnswer` in Crush's `internal/agent/tools/question.go`). Returns `resolved`, false when the batch was no longer pending. |
| `POST …/questions/cancel` | `batch_request_id` | Cancels a question batch. The question tool fails with `User cancelled this question` and the turn ends. Returns `resolved`. |
| `POST …/agent/main` | `agent_id` | Sets the main agent, `coder` or `plan`. |
| `GET …/config` | | The workspace's configuration: `models` (`large`, `small`) and `providers`, each with `name`, `disable` and `models`. A model's `capabilities.vision` says whether it accepts images, and its `context_window` (from `catwalk.Model`) how many tokens its context holds; `0` or absent means unknown, as for many custom and local models. |

## Status codes

A failed request carries a JSON body, `{"message": "…"}`. The client includes the message in its error.

- `409 Conflict`: the session is busy. Returned for a prompt while a turn runs, including a turn another client started, and for a main agent change during a turn. The client maps it to `crush.ErrBusy`.
- `404 Not Found`: no such workspace, session or resource. The client maps it to `crush.ErrNotFound`.
- `400 Bad Request` with `agent coordinator not initialized` for a prompt: the workspace has no agent, because no provider had credentials when it opened, or, after v0.104.0, because no client has called `POST …/agent/init`. The client maps it to `crush.ErrNoProvider`.
- `500` with `coder agent configuration is missing` for `POST …/agent/init`: Crush cannot build the agent because no provider has credentials. The client maps it to `crush.ErrNoProvider`.
- `500` with `failed to connect to database: data directory already in use by another crush process`: another server holds the project's data directory.

## Events

Each SSE `data:` line is a JSON envelope:

```json
{"type": "message", "payload": {"type": "updated", "payload": { … }}}
```

The outer `type` names the stream; the inner `type` is `created` or `updated`; the inner `payload` is the object. Types seen in traces: `session`, `client_session`, `message`, `permission_request`, `permission_notification`, `question_batch_request`, `question_batch_notification`, `agent_event`, `file` and `run_complete`. The bridge reads `session`, `message`, `permission_request`, `question_batch_request`, `question_batch_notification` and `run_complete`.

- `session` payloads are whole session records, the shape `GET …/sessions` returns, sent on creation and on every save: a title change, a step's usage, a subagent's cost rolling up. `prompt_tokens` is the latest step's input, cache reads and cache writes, and `completion_tokens` its output; each step overwrites both, so their sum is what the context window holds, the figure Crush compares with `context_window` to auto-summarise (`internal/agent/agent.go`), not a total across turns. `cost` is the session's cumulative cost in USD, `0` for flat-rate providers and estimated usage (`estimated_usage`). Crush adds a subagent's cost to its parent's as the subagent's grows (`agent_dispatch.go`, `rollUpDispatchCost` at v0.103.0), so the root's `cost` already includes its subagents; in `subagents/dispatch-write.sse` the root's cost rises after the subagent's `run_complete` with its tokens unchanged.
- A `session` record's `title` is, in `created`, the one its creator gave (the bridge's `ACP`, or `trace` in the recorded traces). It changes when Crush names the session after its first prompt or a client renames it; most `updated` events repeat it, and Crush can resend the creator's title in an `updated` before it names the session (`edit-permission.sse` event 8). `updated_at` is Unix seconds, `0` for unset, and is often unchanged between events. `GET …/sessions` returns the same `title` and `updated_at`.
- A `session` record also carries the session's `todos`, `[{content, status, active_form}]`, which the `todos` tool replaces whole on each call. `status` is `pending`, `in_progress` or `completed`; the tool rejects any other. `content` is the task in the imperative and stays the same across status changes; `active_form` is its present continuous. Crush resends the whole session on every change to it, such as its title, token counts or message count, so an unchanged list arrives many times: in `todos-plan.sse` 11 `session` events carry a list but only 4 distinct ones. The field is `omitempty`, so a cleared list arrives as no `todos` field at all. The tool saves the session, and its `session` event arrives, before the tool's result message. `GET …/sessions` and `GET …/sessions/{sid}` return the same `todos`.

- `message` payloads are whole-message snapshots, resent as the message grows. Each carries `id`, `session_id`, `role` and `parts`. Part types include `text`, `reasoning`, `tool_call`, `tool_result` and `finish`.
- An assistant `finish` part's `reason` is `end_turn`, `canceled`, `max_tokens`, `error`, `content_filter` or `unknown`, or a value for a tool round trip that does not end the turn. An `error` finish carries `message`, a title such as `Provider Error` or `Unauthorized`, and `details`. An assistant message also carries the `provider` and `model` that ran it.
- `run_complete` (Crush's `proto.RunComplete`: `session_id`, `run_id`, `message_id`, `text`, `error`, `cancelled`) is the end of a run. Crush emits it when the session's queue has drained: a turn that hands off to a queued call emits none unless its own prompt carried a `run_id`, so one run, such as a subagent's report turn followed by a queued report or prompt, can span several turns, each ending with a `finish` and an `agent_event` `agent_finished`. A run started by a prompt that carried a `run_id` always gets its own `run_complete`, which echoes the `run_id` (`sessionAgent.Run` in Crush v0.103.0 `internal/agent/agent.go`, `outerOwesRunComplete`). A queued prompt that a cancel drops gets one with `cancelled` and no `message_id` (`settleDroppedCalls`); a cancelled parent gets one with `cancelled` and no `agent_finished`. Crush flushes a run's messages before it publishes `run_complete`, but its event fan-in does not keep the two in order, so the final message update, with its `finish`, can arrive just after (`collide-report-turn-runid.sse` events 59 and 61; on cancel, `long-text-cancel.sse`). In `long-text-cancel.sse` (Crush v0.102.0) the cancelled run's `run_complete` has no `cancelled`, so the `canceled` `finish` is what reports the cancel there. Stored messages never include `run_complete`.
- Subagent sessions (`<messageID>$$<toolCallID>`) send `run_complete` without a `run_id` and no `agent_finished`. Their `session` events carry `parent_session_id`, the session that started them; a write subagent's backgrounded `agentic_fetch` is a grandchild, two levels below the root. Crush sends a subagent's `permission_request` to the client viewing the **parent** session (`docs/research/acp-subagents-background/07-recorded-traces.md`, finding 3), and every client of the workspace receives the subagent's other events.
- **Subagent work** (Crush v0.103.0; `docs/research/acp-subagents-background/08-turn-policy-spike.md` Q1–Q3, recorded in `testdata/subagents/`). An `agent_dispatch` tool result returns at once; its `metadata` (a JSON document in a string) carries the subagent's `label`. A backgrounded `agentic_fetch` result carries `label` and `"backgrounded": true`; an `agent_send` result that reopens a finished subagent carries `label` and `"reopened": true`, and the reopened run reports again, while one folded into a running run carries only `label`. Each dispatch generation and backgrounded fetch ends with exactly one report into the calling session: a `user` message with a `sub_agent_report` part carrying the same `label` and the `output` (and `failed` when it failed), 8–27 ms after the subagent's `run_complete` when it starts a parent turn at once, or later when the parent is busy and it queues. A `Stopped:` report, after `agent_stop` or a cancel, starts no turn. A backgrounded fetch sub-session publishes no `run_complete`: its run ends at its assistant `finish`. A subagent woken by a report into it (from its own backgrounded fetch) owes no report upward. On Crush after v0.104.0 a `sub_agent_report` with a `job` field reports a finished background shell, not a subagent. No event says a report is pending.
- `permission_request` payloads carry `id`, `session_id`, `tool_call_id`, `tool_name`, `description`, `action` and `params`. For `edit`, `multiedit` and `write`, `params` holds `file_path`, `old_content` and `new_content`.
- `question_batch_request` payloads carry `id` (the batch), `session_id`, `tool_call_id`, `questions`, and `confirm_title` and `confirm_description` for a batch of several. Each question has `id`, `type` (`yes_no`, `single_choice`, `multi_choice` or `free_text`), `label`, `question`, `description` and, for the choice types, `choices` of `id`, `label` and `description`. Crush's `question` tool raises it and blocks until the batch is answered or cancelled. Only an interactive agent has the tool; the bridge asks for one (see [Agent initialisation](#agent-initialisation)). `question_batch_notification` (`batch_id`, `session_id`) follows when the batch is resolved, whoever resolved it. Crush enforces the limit on questions per batch itself before it raises the batch. Crush v0.102.0 and main key `questions/answer` on `batch_request_id`: `internal/backend/question.go` passes `req.BatchRequestID` to `Questions.Answer`, and `questionService.Answer` in `internal/question/question.go` takes the pending batch by that ID and returns false if it is not pending. A late answer for a resolved batch therefore does not land on a newer one. The earlier Crush behaviour, where it could, is described in [ADR 13](adr/0013-questions-via-elicitation-or-chat-fallback.md)'s Context with an amendment; the bridge still drops answers for a batch it knows is gone.
- Tool result metadata of `edit` and `multiedit` holds `old_content` and `new_content`. A `write` result holds only a unified `diff`. Crush omits empty content, so a missing `old_content` means a new or empty file.
- A server that drops a slow client ends its stream. Events published while a client is unsubscribed are lost. A client may subscribe again with the same `client_id`; a server that does not serve the workspace answers `404`. Reporting the current session again re-delivers pending permission requests and question batches.

## Sessions

`GET …/sessions` returns objects with `id`, `parent_session_id` (set for a sub-agent's session), `title`, `message_count`, `prompt_tokens`, `completion_tokens`, `cost`, `created_at`, `updated_at` and `is_busy`, among others. `created_at` and `updated_at` are Unix seconds; `0` means unset.

## Main agent

The server holds the main agent per workspace, in memory, starting on `coder`. No endpoint reads it back.

## Models

From v0.105.0 ([charmbracelet/crush#4345](https://github.com/charmbracelet/crush/pull/4345)) each session runs on its own model (`sessionSelection` in `internal/agent/shared_models.go`):

- A session pinned with `POST …/agent/sessions/{sid}/model` runs on that model.
- Otherwise a session that has replied runs on its last reply's model while Crush still offers it, and is pinned to it.
- Otherwise it follows the workspace's large model (`GET …/config` `models.large`) until its first turn pins it.

Pins live in memory, so a restarted server falls back to each session's last reply's model. Changing the workspace's large model (`POST …/config/model`, which writes `.crush/crush.json` at scope `1`, or the global preference at scope `0`) moves only sessions with no pin and no reply. Crush's TUI pins the session it views and also saves the pick as the global preferred model. The bridge pins only ([ADR 17](adr/0017-models-per-session.md)).

## Version

The bridge reads the version from `POST /workspaces` and refuses a release older than v0.105.0 before it asks for an agent, then releases its hold with `DELETE /workspaces/{id}`. Only the release number is compared: `v0.105.0-rc.1` is accepted, and a Go pseudo-version of a commit before v0.105.0, such as `v0.104.1-0.20261201…`, is not. A version that is not a release number, such as `devel` from a plain `go build` of Crush, or none at all, is accepted.

## Environment

Clients send their environment in `env` when opening a workspace. The server resolves provider credentials, such as `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`, from it. The first client to open a project sets its environment for every later client.

Crush drops a provider whose credentials are missing when it loads the workspace's configuration (`internal/config/load.go`): Vertex AI without both `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`, Bedrock without AWS credentials, and any other provider whose `api_key` resolves empty. With no provider left, Crush builds no agent and refuses every prompt with `400`; `GET …/config` then still names the dropped provider in `models.large`, but lists none of its models. While another provider has credentials, Crush instead replaces a selected model whose provider it dropped with that provider's default model, and saves the replacement to the global configuration as the preferred model.

## Agent initialisation

Crush v0.102.0 to v0.104.0 build the workspace's coder agent, interactive, when the workspace opens, if a provider has credentials. Crush `main` after v0.104.0 ([charmbracelet/crush#4390](https://github.com/charmbracelet/crush/pull/4390)) no longer does: `internal/app/app.go` `New` leaves the agent to its caller, and until a client calls `POST …/agent/init`, `GET …/agent` reports `is_ready: false` and every prompt fails with `400 agent coordinator not initialized`. The endpoint itself is the same in every version from v0.102.0 (`internal/server/proto.go` `handlePostWorkspaceAgentInit`, `internal/backend/agent.go` `InitAgent`):

- With no agent, it builds one, interactive or headless as `interactive` asks. The first client to ask decides for every client of the workspace, and Crush never replaces the agent afterwards (`Workspace.initAgent`). An interactive agent has the `question` tool, `agent_dispatch` and background-job reports; a headless one does not.
- With an agent already built, it keeps it, interactivity included, and refreshes its models (`UpdateModels`). A headless request first waits for MCP initialisation.
- It answers `404 workspace not found` for an unknown workspace. A server without the endpoint would answer `404` too.
- With no provider credentials, building fails with `500 coder agent configuration is missing`, and the prompt is then refused with `400 agent coordinator not initialized`.

The bridge calls it with `interactive: true` after every workspace open and every reopen after a reconnect (`crush.Client.OpenWorkspace`), so its agent keeps the interactive tools. It ignores a `404` and the `500` for missing credentials, which leaves a credentials problem to be explained when the prompt is refused; any other failure fails the open.

Observed live, with Vertex AI credentials and then without, against fresh projects:

| Crush | `is_ready` after open | Prompt before init | `agent/init` | Prompt after init | `agent/init` without credentials |
|---|---|---|---|---|---|
| v0.102.0 | `true` | `202` | `200` | `202` | `500 coder agent configuration is missing` |
| v0.103.0 | `true` | `202` | `200` | `202` | `500 coder agent configuration is missing` |
| `main`, 2026-12-01 build | `false` | `400 agent coordinator not initialized` | `200` | `202` | `500 coder agent configuration is missing` |

## Lifetime

- The server exits after `CRUSH_SERVER_IDLE_TIMEOUT` seconds (default 60) with no workspace held, counting from start-up if no client ever opens one.
- `CRUSH_SERVER_IDLE_TIMEOUT=0` shuts the server down as soon as it goes idle. It does not disable the shutdown.

## Shared server and data-directory lock

- Only servers take the data-directory lock (`db.WithDataDirLock`). One server per project data directory (`.crush/`) can run.
- The per-user shared server listens on `crush-<uid>.sock` in `$XDG_RUNTIME_DIR`, else the temporary directory, else `/tmp` when the path exceeds 104 bytes (`internal/server.DefaultHost`). On Windows it uses the named pipe `npipe:////./pipe/crush-<sid>.sock`, keyed by the user's SID, bound with an owner-and-SYSTEM-only security descriptor. Crush's client checks that the server runs as the current user before sending anything: the pipe server's SID on Windows, the socket peer's uid elsewhere (`internal/client/peer_unix.go`). The bridge makes the same checks.
- A server that finds a live one on its socket exits with "address already in use". Crush's `<socket>.lock` guards simultaneous binds and stale-socket removal.
- The bridge starts a shared server through a short-lived `acp-bridge spawn-detached` intermediate rather than as a direct child, so once the intermediate exits a supervisor's parent-PID tree-kill from the bridge no longer reaches the shared server ([ADR 16](adr/0016-launch-shared-server-via-reexec-intermediate.md)).
- `crush` with `CRUSH_CLIENT_SERVER=1` connects to the shared server, or to the server named by `--host`.
- A plain `crush` without `CRUSH_CLIENT_SERVER=1` ignores `--host` and runs its own agent in-process. It takes no lock, so it runs alongside a server and writes the same SQLite file. It sees no live events from the server: the two do not see each other's turns until a restart.

## Cache directories

The server keeps a cache directory per host under Crush's cache root, named after the address, for example `server-tcp___127.0.0.1_<port>/` (`internal/cmd/root.go`, `perHostServerDir`). The root is `$CRUSH_CACHE_DIR`, else `$XDG_CACHE_HOME/crush`, else `%LOCALAPPDATA%\crush\cache` or `%USERPROFILE%\AppData\Local\crush\cache` on Windows, else `~/.cache/crush` (`internal/config.GlobalCacheDir`).

- A `crush server` run writes only its log there: `crush.log`, plus `crush-<timestamp>.log` backups when lumberjack rotates it. Clients that spawn a server also write `start.lock`, `client.log`, `stdout.log` and `stderr.log`.
- `--managed` without `--listen` picks a random port, which no later run reuses. Once the server exits, the bridge removes its logs and then the directory, keeping both when anything else is in it ([#10](https://github.com/jamestelfer/acp-bridge/issues/10)).
- `--managed --listen` keeps the directory, so `crush logs --host` still finds the log. `--shared` uses one fixed socket and one directory.
