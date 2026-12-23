# ACP support

Complete reference of the [Agent Client Protocol][acp] (ACP) surface implemented, advertised, and omitted by `acp-bridge`.

`acp-bridge` speaks ACP over stdio (JSON-RPC 2.0) using [`github.com/coder/acp-go-sdk`][acp-go-sdk] and requires Crush `v0.105.0` or later (`crush.MinVersion`).

## Negotiated capabilities

### Advertised by the bridge

In `initialize`, `acp-bridge` returns `agentInfo` (`name: "acp-bridge"`, `version: <build version>`) and these capabilities:

| Capability | Value | Notes |
| --- | --- | --- |
| `loadSession` | `true` | Enables `session/load` with full history replay |
| `promptCapabilities.image` | `true` | Base64 `image/*` blocks forwarded to vision-capable models |
| `promptCapabilities.embeddedContext` | `true` | Embedded text, image, audio, and PDF resources forwarded as attachments |
| `promptCapabilities.audio` | `true` | Base64 `audio/*` blocks forwarded to audio-capable models |
| `sessionCapabilities.list` | `{}` | Enables `session/list` |
| `sessionCapabilities.resume` | `{}` | Enables `session/resume` without history replay |
| `sessionCapabilities.close` | omitted | Not advertised; see [ADR 5](../adr/0005-session-close-not-advertised.md) |
| `sessionCapabilities.delete` | `{}` | Enables [`session/delete`](#deleting-sessions) |
| `sessionCapabilities.fork` | omitted | Not advertised |
| `mcpCapabilities` | omitted | Client-supplied `mcpServers` are ignored; Crush uses its own MCP config |
| `_meta.steering.supported` (beside `agentCapabilities`) | `true` | Enables `_session/steering`; see [Steering](#steering) |

### Consumed from the editor

| Client capability | Bridge behaviour |
| --- | --- |
| `elicitation.form` | When present, Crush's `question` tool batches and missing MCP prompt arguments are sent as `elicitation/create` forms. When absent, the bridge uses the chat fallback. See [ADR 13](../adr/0013-questions-via-elicitation-or-chat-fallback.md). |
| `session.compaction` | When present, a compaction is sent as `compaction_update` and `compaction_summary_chunk`. When absent, the summary streams as agent text, followed by a separate agent message stating the outcome. Either way the summary omits the footer Crush writes for the model. See [ADR 18](../adr/0018-compaction-as-acp-compaction-updates.md) and [ADR 21](../adr/0021-compaction-summary-without-crush-footer.md). |
| `session.configOptions.boolean` | When present, a model with toggleable thinking and no effort levels exposes `thought_level` as a `boolean` option. When absent, the bridge exposes a two-value `select` (`off` and `on`). |
| `fs.readTextFile`, `fs.writeTextFile` | Ignored. Crush reads and writes files on disk directly. See [ADR 12](../adr/0012-no-editor-fs-terminal-delegation.md). |
| `terminal` | Ignored. Crush runs shell commands in its own environment. See [ADR 12](../adr/0012-no-editor-fs-terminal-delegation.md). |

## Agent methods

Methods the editor sends to `acp-bridge`.

### Supported methods

| Method | Behaviour |
| --- | --- |
| `initialize` | Negotiates protocol version and capabilities, selects the question strategy (`elicitation.form` or chat fallback), and records client info in diagnostics. |
| `session/new` | Opens or reuses the Crush workspace for `cwd` (or `--cwd`), creates a Crush session titled `ACP`, marks it as this client's current session, and returns `sessionId`, `configOptions` (`model`, `thought_level` when configurable, and `mode`), `models` (when Crush lists models, with per-model reasoning `_meta`), and `modes` (`coder`, `plan`). Empty sessions that never receive a prompt are deleted on bridge exit ([ADR 9](../adr/0009-delete-empty-sessions-on-exit.md), [ADR 20](../adr/0020-models-and-per-model-reasoning-metadata.md)). |
| `session/prompt` | Translates prompt blocks, checks that the model has vision for images and PDFs and audio for audio attachments, sends `POST /v1/workspaces/{id}/agent` with a fresh `run_id`, streams updates, and holds the prompt open until the prompt's own run and any subagent work it started have finished ([ADR 15](../adr/0015-hold-prompt-until-dispatched-subagents-report.md)). |
| `session/cancel` | Notification (returns no response). Cancels the root session and every held subagent with a run in flight and cancels active question batches; the pending `session/prompt` request returns `stopReason: "cancelled"`. |
| `_session/steering` | Extension method. Adds a message to the running turn without cancelling it; see [Steering](#steering). |
| `session/load` | Attaches to a stored Crush session in `cwd`, replays stored user messages, reasoning, tool calls, and assistant replies merged with content arriving on the live stream during the load, sends stored usage and plan, and returns `configOptions`, `models` (when Crush lists models), and `modes` ([ADR 27](../adr/0027-session-load-resume-and-paginated-list.md), [ADR 20](../adr/0020-models-and-per-model-reasoning-metadata.md)). |
| `session/resume` | Attaches to a stored Crush session without replaying message history, sends stored usage and plan, and returns `configOptions`, `models` (when Crush lists models), and `modes` ([ADR 27](../adr/0027-session-load-resume-and-paginated-list.md), [ADR 20](../adr/0020-models-and-per-model-reasoning-metadata.md)). |
| `session/list` | Lists non-empty, top-level Crush sessions sorted by `(updatedAt DESC, sessionId ASC, cwd ASC)` with stateless keyset cursor pagination (`50` per page, `-32602` on malformed cursors). With `cwd`, lists that directory; without `cwd`, lists directories open in this bridge plus other workspaces open in the Crush server's memory (filtered to `--cwd` when set), without opening new workspaces ([ADR 27](../adr/0027-session-load-resume-and-paginated-list.md)). |
| `session/delete` | Stops a session and deletes it from Crush for good; see [Deleting sessions](#deleting-sessions). |
| `session/set_mode` | Switches the workspace's main agent in Crush (`coder` or `plan`). Sends `config_option_update` to the requesting session, with `current_mode_update` when the session may show another mode, and both `current_mode_update` and `config_option_update` to other sessions open in that directory on the same bridge. Fails while a turn is running in that directory. Mode changes in one directory, through this method or the `mode` config option, reach Crush one at a time in the order the editor sent them. Cancelling a change that has reached Crush does not undo it: the response reports its result. See `current_mode_update` for changes made by another bridge or Crush client ([ADR 22](../adr/0022-read-mode-from-crush.md)). |
| `session/set_model` | Pins the requesting session's model in Crush (`provider/model`) using the same per-session pinning logic as `session/set_config_option` for `model`. Resets reasoning to the target model's default when the model differs from the session's current one (re-selecting the current model keeps its reasoning settings), ignores any `_meta.reasoningEffort`, returns `{}`, and sends `config_option_update` to the requesting session ([ADR 20](../adr/0020-models-and-per-model-reasoning-metadata.md)). |
| `session/set_config_option` | Supports `model` (`provider/model`), `thought_level` (effort level or thinking toggle for the active model), and `mode` (`coder` or `plan`). Model and `thought_level` changes pin only the requesting session in Crush from its next turn on without modifying `.crush/crush.json` ([ADR 17](../adr/0017-models-per-session.md)). Mode changes switch the workspace's main agent, return the updated `configOptions`, send `current_mode_update` to the requesting session, and send both `current_mode_update` and `config_option_update` to other sessions in that directory. |

### Steering

`_session/steering` lets an editor correct a turn while it runs ([ADR 24](../adr/0024-steer-a-running-turn.md)). The request takes `sessionId`, the same `prompt` content blocks as `session/prompt`, and an optional `_meta`:

```json
{
  "sessionId": "<session-id>",
  "prompt": [{"type": "text", "text": "Use tabs instead"}],
  "_meta": {"steering": {"idleBehavior": "promptRequired"}}
}
```

| Result | Meaning |
| --- | --- |
| `{"outcome": "injected"}` | Crush has the message. The model reads it at the turn's next step, after the tool calls under way. When the turn has no step left, Crush runs the message as another turn inside the same `session/prompt`. |
| `{"outcome": "promptRequired", "reason": "noRunningTurn"}` | Nothing was sent, and the turn is unchanged. Send the message with `session/prompt` once the running prompt has answered. |
| JSON-RPC error | The request is invalid (`-32602`), or Crush did not take the message. When Crush gave no answer, the error says that the message may still reach the turn. |

The result is `promptRequired` when:

- no turn is running, or the turn has sent its last reply;
- another Crush client's turn is running, or the prompt is queued behind one;
- another Crush client has added a message to the turn;
- the turn runs a skill without arguments that was queued behind another turn;
- a permission request or a question waits for an answer;
- the prompt is being cancelled;
- the session is being compacted, by `/compact` or by Crush itself;
- the prompt waits for subagents and the session itself runs no turn;
- the bridge lost its event stream and has not caught up;
- the message invokes an advertised [slash command](#slash-commands).

Further behaviour:

- **Order:** A session's steers reach Crush in the order the editor sent them. Crush can still swap two sent within moments of each other.
- **Content:** Images, audio, PDFs, and other blocks follow the rules in [Prompt content blocks](#prompt-content-blocks).
- **Display:** The editor that sent a steer shows it: the bridge sends that editor no `user_message_chunk` for it. Other clients of the session receive it as a user message, and `session/load` replays it where the model read it.
- **Note to the model:** Crush tells the model that the user sent the message while it was working. No client receives that note.
- **Cancel:** A `session/cancel` drops a steer that the model has not read.
- **Failed turns:** A steer that a failed turn did not read stays in Crush, and the model reads it with the next prompt.

An `idleBehavior` other than `promptRequired` is refused with invalid-params. The method is a subset of the one in `codex-acp`: without an `idleBehavior`, the bridge answers `promptRequired` where `codex-acp` starts a turn, and it never returns `startedNewTurn` or `failed`.

### Deleting sessions

`session/delete` deletes a session, its subagents' sessions, and their messages from Crush for good ([ADR 26](../adr/0026-delete-sessions.md)). The bridge stops the session first, so a running prompt answers `cancelled`.

| Result | Meaning |
| --- | --- |
| `{}` | Crush no longer has the session. A session that was already deleted gives the same result. |
| `-32602` | The ID is a subagent's, the bridge has not shown the session to the editor in an open workspace since it started (including a session shown only by a `session/list` without `cwd` from a workspace the bridge has not opened), or more than one directory has a session with the ID. For a session not yet in an open workspace, list the sessions of its directory with `cwd` first. |
| `-32603` | Crush did not stop or delete the session, or did not answer. The message says whether the session still exists. |

After an error, the session can still be used. Background shell jobs are not stopped.

When another Crush client deletes a session, a prompt running in it fails with `-32603` and a message that says so. ACP has no notification for a deleted session, so an idle one fails at its next request.

### Unsupported methods

| Method | Status | Reason |
| --- | --- | --- |
| `authenticate` | Returns `-32601` (method not found) | Crush resolves provider credentials from environment variables and local auth. |
| `logout` | Returns `-32601` (method not found) | Same as `authenticate`. |
| `session/close` | Not advertised; returns `-32601` | The bridge holds no per-session resources that process exit does not release ([ADR 5](../adr/0005-session-close-not-advertised.md)). |
| `session/fork` | Not advertised | Not supported by Crush server API. |
| `session/archive`, `session/unarchive` | Not advertised | Not supported by Crush server API. |
| `session/set_title` | Not advertised | Not implemented. |
| `session/status` | Not advertised | Not implemented. |

## Client methods

Methods `acp-bridge` calls on the editor.

| Method | Used | Behaviour |
| --- | --- | --- |
| `session/update` | Yes | Streams all conversation, tool, plan, mode, title, and usage updates. |
| `session/request_permission` | Yes | Prompts for tool approval with three ACP option IDs: `allow_once` (mapped to Crush `allow`), `allow_always` (mapped to Crush `allow_session`), and `reject_once` (mapped to Crush `deny`). Any other outcome or error falls through to denial. Subagent permission requests are forwarded on the root ACP session. |
| `elicitation/create` | Conditional | Used in `form` mode, only when the editor advertises `elicitation.form`, for Crush's `question` tool (when the batch does not ask for credentials) and for MCP prompt arguments. Elicitations an MCP server raises while it runs are not forwarded. |
| `$/cancel_request` | Yes | Sent by the ACP SDK when the bridge cancels a pending `elicitation/create` request (on `session/cancel`, remote resolution, tool completion, or turn end). |
| `fs/read_text_file`, `fs/write_text_file` | No | Crush accesses the filesystem directly ([ADR 12](../adr/0012-no-editor-fs-terminal-delegation.md)). |
| `terminal/*` | No | Crush executes commands in its own environment ([ADR 12](../adr/0012-no-editor-fs-terminal-delegation.md)). |

## Session updates

### Emitted `sessionUpdate` kinds

| `sessionUpdate` kind | Source and behaviour |
| --- | --- |
| `agent_message_chunk` | Incremental assistant text from Crush `message` snapshots. |
| `agent_thought_chunk` | Incremental reasoning text from Crush `reasoning` parts. |
| `user_message_chunk` | User messages typed in other Crush clients (such as the Crush TUI) and replayed user messages during `session/load`. The echo of the editor's own prompt is suppressed. |
| `tool_call` | Announces a tool call with kind, title, status, and (for subagents) `_meta.crushAcpBridge`. |
| `tool_call_update` | Streams complete tool input (title, file locations, `rawInput`, fragment or whole-file diffs), permission diffs before `session/request_permission`, question batch summaries, the live output of running shell commands (see [Shell commands](#shell-commands)), and final status (`completed` or `failed`) with output or whole-file diffs. |
| `plan` | Sent whenever Crush's `todos` list on the root session changes or is cleared, and after history on `session/load` and `session/resume`. Entries use imperative `content`, mapped status, and `medium` priority. Subagent todo lists are omitted. |
| `usage_update` | Context tokens (`prompt_tokens + completion_tokens`), the session model's `context_window` as `size`, and cumulative session cost in USD (including subagent cost, omitted when `0`). Omitted when the model's context window is unknown. Sent on change, model switch (if window changes), `session/load`, and `session/resume`. |
| `session_info_update` | Sent when Crush names a session after its first prompt or another client renames it. Carries `title` and ISO 8601 `updatedAt`. The initial `ACP` placeholder and subagent titles are suppressed. |
| `available_commands_update` | Sent after `session/new`, `session/load`, and `session/resume`, and again to every session in the directory when Crush's `skills_event` or `mcp_event` changes the list. See [Slash commands](#slash-commands). |
| `compaction_update`, `compaction_summary_chunk` | Sent when the editor advertises `session.compaction`: `in_progress` when Crush starts a summary, the summary text as it streams, then `completed` (with the whole `summary`), `failed` (with `error`), or `cancelled`. The summary includes Crush's recorded session memories and omits its `<compaction_info>` footer. From Crush `v1.0.0` a summary can cover only the older messages, with the recent ones kept in the session verbatim. `session/load` replays each stored summary once, with the status it ended with. An undone compaction sends nothing. A compaction previewed in another Crush client appears as `completed` before it is accepted ([ADR 21](../adr/0021-compaction-summary-without-crush-footer.md)). A compaction left open by a lost event stream is ended from the stored session on reconnect. |
| `current_mode_update` | Sent when `session/set_mode` or `session/set_config_option` (`mode`) changes the workspace mode: to other sessions in the same directory on `session/set_mode`, and to all sessions in that directory (including the requester) on `session/set_config_option`. After a `session/set_mode` response, the requester is also sent it when the mode has changed again, or when the last `current_mode_update`, `session/load` or `session/resume` response it was sent named another mode. The update carries the mode at the moment it is written. Also sent, with `config_option_update`, to every session in the directory when the mode the bridge reads from Crush differs from the one last shown, because another bridge or Crush client changed it. The bridge reads the mode when a session is opened (`session/new`, `session/load`, `session/resume`; that session's response carries the mode instead), when Crush accepts a prompt, and when it reconnects to a workspace Crush kept. Between those, a change made elsewhere is not shown ([ADR 22](../adr/0022-read-mode-from-crush.md)). |
| `config_option_update` | Sent when the workspace mode changes (to all sessions in that directory on `session/set_mode`, and to other sessions in that directory on `session/set_config_option` for `mode`), and to the requesting session after `session/set_model`. Each session receives its own `model` and `thought_level` alongside the updated `mode`. Switching `model` or `thought_level` through `session/set_config_option` returns the updated options in its response and emits no `config_option_update`. |

### Not emitted

| `sessionUpdate` kind | Status |
| --- | --- |
| `subagent_update` | Not emitted. Dispatched subagent tool calls and reports are relayed on the root session under namespaced tool call IDs (`<childSessionID>:<toolCallID>` and `report:<messageID>`). |

## Session config options

The bridge advertises session config options in this order:

1. **`model`** (`category: "model"`, `type: "select"`): Lists every model of every enabled provider in Crush. Each choice carries `_meta` describing that model's reasoning capabilities (`supportsReasoningEffort`, `reasoningEffort`, and `reasoningEfforts`), matching the entries in `models.availableModels` ([ADR 20](../adr/0020-models-and-per-model-reasoning-metadata.md)). Each choice's `description` is its provider's name. For T3 Code, the `name` also ends with the provider, as in `Claude Sonnet 4.6 (Anthropic)` ([ADR 29](../adr/0029-provider-in-model-names-for-t3-code.md)). Omitted when Crush lists no models or `GET …/config` fails. Switching to a different model updates or removes `thought_level` in the returned options, sets `default_max_tokens`, and resets `reasoning_effort` to the new model's `default_effort_level`. Re-selecting the active model preserves its existing `SelectedModel` fields.
2. **`thought_level`** (`category: "thought_level"`): Shown only when the active model supports configurable reasoning:
   - When the model defines `effort_levels`: `type: "select"` listing Crush's levels in provider order.
   - When `thinking` is `toggleable` with no `effort_levels`: `type: "boolean"` if the editor advertised `session.configOptions.boolean`, or a two-value `type: "select"` (`off` and `on`) otherwise.
   - Omitted when `thinking` is `never`, unset, or `always` with no `effort_levels`.
   - Changing `thought_level` preserves all other `SelectedModel` fields (`max_tokens`, `temperature`, `top_p`, `top_k`, `frequency_penalty`, `presence_penalty`, and `provider_options`).
3. **`mode`** (`category: "mode"`, `type: "select"`): Lists `coder` and `plan`, synchronised with legacy `modes` and `session/set_mode`. Always included, even when Crush lists no models.

## Prompt content blocks

| Block type | Supported | Mapping and validation |
| --- | --- | --- |
| `text` | Yes | Concatenated into the Crush prompt text. |
| `resource_link` | Yes | Inlined into prompt text as `[@<name>](<uri>)` so Crush can read the file with its own tools. |
| `image` | Yes | Base64-decoded `image/*` sent as a Crush attachment. Refused with invalid-params if the session's model is known to lack vision (`capabilities.vision: false`). |
| `resource` (`TextResourceContents`) | Yes | Sent as a `text/*` attachment (defaulting to `text/plain`), which Crush inlines into the prompt. |
| `resource` (`BlobResourceContents`) | Partial | Accepted for `text/*`, `image/*`, `audio/*`, and `application/pdf` (see [PDF documents](#pdf-documents)). Other binary MIME types (such as `application/zip`) are refused with invalid-params. |
| `audio` | Yes | Base64-decoded `audio/*` sent as a Crush attachment (normalised to lowercase without MIME parameters and named `audio`). Refused with invalid-params if the session's model is known to lack audio (`capabilities.audio: false`). |
| Image-only, audio-only, PDF-only, or empty prompt | No | Refused with invalid-params. Crush requires prompt text or at least one `text/*` attachment; for attachment-only prompts, the error instructs the user to include a text message with the attachment. |

A `session/prompt` message must be just under 10 MiB, including its base64-encoded attachments: the trace context the bridge adds to it counts towards the ACP library's 10 MiB limit. That holds about 7 MiB of attached files. The bridge refuses a larger request of any method with invalid-params and keeps the connection open.

### PDF documents

Embedded PDFs are sent to Crush as `application/pdf` attachments.

- **Type:** The MIME type matches in any case and with parameters (`application/pdf; version=1.7`). A resource with no MIME type, or `application/octet-stream`, is accepted as a PDF when its content starts with `%PDF-`. A `.pdf` file name alone is not enough.
- **Content:** A resource declared as a PDF is refused with invalid-params when its first 1,024 bytes hold no `%PDF-` header.
- **Name:** A PDF whose URI names no file is sent as `document.pdf`.
- **Model:** Crush reports no PDF capability and sends PDFs only to models with vision. The bridge refuses a PDF with invalid-params when the session's model lacks vision, or when it cannot read the model's capabilities from Crush.
- **Provider rejection:** Some models with vision reject PDFs, and providers reject damaged ones. The prompt then fails with the provider's error, such as `Crush ended the turn with an error: Bad Request: …`. Crush keeps the PDF in the session and sends it again with each later prompt, so those prompts can fail too. Continue in a new session.
- **Links:** A `resource_link` to a PDF sends only its path. Crush's `view` tool does not read PDFs, so embed the file for the model to read it directly.
- **Replay:** `session/load` replays the prompt's text without its attachments.

## Slash commands

The bridge advertises the commands Crush's TUI offers, in the same order ([ADR 19](../adr/0019-slash-commands-from-crush.md)). A prompt starting with `/<name>` runs the named command; a prompt naming no advertised command is sent to Crush as typed.

| Command | Behaviour |
| --- | --- |
| `compact` | Calls `POST …/summarize`. Refused with invalid-params when the prompt carries images, audio, or PDFs. The prompt ends `end_turn` once the summary is stored, or `cancelled` on `session/cancel`. |
| Skill (`label`, or `user:<name>`) | Only user-invocable skills. Sends the text after the command as the prompt, with the skill's `SKILL.md` attached as `text/markdown`. |
| MCP prompt (`<client_id>:<prompt_id>`) | Expands the prompt through `POST …/mcp/get-prompt` and sends the result. Arguments follow the command as `name=value` pairs, or as the whole text for a prompt with one argument. |

When an MCP prompt takes arguments and none were typed, or a required one is missing, the bridge asks for them in one `elicitation/create` form. Without `elicitation.form`, it replies in chat naming the missing arguments and how to type them, and the prompt ends without running. Custom commands from `.crush/commands` are not offered, because the Crush server exposes no endpoint for them.

## Stop reasons and errors

| Crush outcome | ACP `session/prompt` result |
| --- | --- |
| `end_turn` | `stopReason: "end_turn"` |
| `canceled` (or `session/cancel`) | `stopReason: "cancelled"` |
| `max_tokens` | `stopReason: "max_tokens"` |
| `error`, `content_filter`, `unknown` (with error details) | JSON-RPC error carrying Crush's error title and detail |
| Missing provider credentials | JSON-RPC error naming the provider and required environment variables, also placed in `error.data` (`provider`, `variables`) |
| Lost connection to a restarted server mid-turn | JSON-RPC error instructing the user to resend once reconnected ([ADR 8](../adr/0008-turn-failure-on-event-stream-loss.md), [ADR 10](../adr/0010-resubscribe-on-event-stream-loss.md)) |
| Run that ended while the event stream was down, with no recorded end of its turn | JSON-RPC error, after Crush has reported the session idle for 2 minutes, saying that the prompt may have been cancelled, have failed, or have hit a hook that ran for more than 2 minutes ([ADR 25](../adr/0025-fail-a-prompt-whose-run-was-lost.md)) |

## Questions and diffs

### Question batches

Crush's `question` tool is never mapped to `session/request_permission`, so editors with auto-approve permissions cannot answer questions accidentally.

- **With `elicitation.form`:** Each batch becomes one `elicitation/create` (`mode: "form"`) scoped to the session and tool call. Question `i` maps to field `q{i}` (`yes_no` and `single_choice` as titled `oneOf` strings, `multi_choice` as titled `anyOf` arrays, `free_text` as a string), with an optional `q{i}_custom` string on choice questions. No field is required; omitting a field skips that question. `accept` posts `questions/answer`, `decline` skips all questions so the turn continues, and `cancel` posts `questions/cancel` and ends the turn.
- **Without `elicitation.form` (or on fallback):** The bridge answers the batch immediately with empty responses and a `_question` note instructing the model to ask in plain chat text instead.
- **Credential guard:** Any batch whose text asks for a password, API key, token, or similar secret bypasses form elicitation and uses the chat fallback, complying with ACP's ban on collecting secrets in form mode.

### Tool diffs

Edit, multiedit, and write tool calls carry ACP `diff` content blocks when before-and-after content is available ([ADR 7](../adr/0007-diff-content-sources.md)). For permission requests on edit tools, the bridge sends a `tool_call_update` carrying the whole-file diff before `session/request_permission`. For an unprompted `write` (for example, after "allow for this session"), Crush provides only a unified diff string, which the bridge sends as tool text content.

### Shell commands

`bash`, `job_output`, `job_kill`, and `job_list` have kind `execute`.

While a foreground `bash` call or a waiting `job_output` call runs, `tool_call_update` notifications with status `in_progress` carry what the command has printed so far. Each one replaces the content before it and holds at most the last 8 KiB, starting with `…` when earlier output is cut. The final update replaces it with Crush's result.

The titles of background shell calls name the shell by its Crush ID, with the command it runs:

| Tool call | Title while it runs | Title once it completes |
| --- | --- | --- |
| `bash` with `run_in_background` | `Start background job: npm run dev` | `Background job 001 started: npm run dev` |
| `bash` that Crush moves to the background | Crush's description of the command | `Moved to background job 001: npm run dev` |
| `job_output` | `Read output of background job 001` | `Read output of background job 001: npm run dev` |
| `job_kill` | `Stop background job 001` | `Stop background job 001: npm run dev` |
| `job_list` | `List background jobs` | Unchanged |

- Titles show the command on one line, cut to 80 characters. The `bash` call's `rawInput` holds the whole command.
- A title keeps its first form when the call fails, or when the command ends before Crush makes it a background job.
- A `bash` call whose input the bridge did not see, as when the session is resumed during the call, is titled `Background job 001`, with Crush's description when there is one.
- `started` does not mean the job still runs. When Crush reports that a job has ended, the report appears as a tool call titled `Background job 001 finished: <label>`, inside a prompt or a load only.

## Trace context

Inbound ACP requests and notifications carrying `_meta.traceparent` continue the editor's W3C trace context in the bridge's diagnostic file (`remote_parent: true`). The bridge strips its internal trace stamps before writing outbound ACP messages to stdout ([ADR 14](../adr/0014-diagnostic-traces-through-meta-traceparent.md)).

[acp]: https://agentclientprotocol.com
[acp-go-sdk]: https://github.com/coder/acp-go-sdk
