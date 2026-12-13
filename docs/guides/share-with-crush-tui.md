# Share with Crush TUI

This guide attaches the interactive Crush TUI to the same live session your ACP editor uses.

## Prerequisites

- `acp-bridge` running in `--shared` mode (recommended), `--managed --listen <host:port>`, or against an external `crush server`.
- Crush `v0.105.0` or later installed on your `PATH`.
- The same provider environment variables exported in your terminal if the TUI may be the first client to open the project directory (see [Configure provider credentials](provider-credentials.md)).

## Shared server

Every ACP session ID is the Crush session ID.

1. Start a session in your ACP editor and note the session ID, or list sessions in Crush.
2. Open a terminal and launch the Crush TUI with `CRUSH_CLIENT_SERVER=1`:

   ```sh
   CRUSH_CLIENT_SERVER=1 crush --cwd /path/to/project --session <session-id>
   ```

   To open the project without picking a specific session ID, omit `--session <session-id>` and choose the session from Crush's session picker.

The TUI connects to the per-user shared server automatically and displays turns initiated from your editor as they stream. When you send a prompt from the TUI, `acp-bridge` forwards `user_message_chunk`, assistant, and tool `session/update` notifications to the editor. Whether the editor renders those out-of-turn updates live depends on the client: Paseo renders them immediately, whereas clients that only process message and tool updates during an active `session/prompt` or `session/load` (such as CodeCompanion.nvim v20.3.0) display TUI-initiated turns only when the session is reloaded.

## Managed or external servers

1. Pass `--host` alongside `CRUSH_CLIENT_SERVER=1` matching the address of the running server:

   ```sh
   CRUSH_CLIENT_SERVER=1 crush --host http://127.0.0.1:8484 --cwd /path/to/project --session <session-id>
   ```

   For a custom Unix socket, pass `--host unix:///path/to/crush.sock`.

2. Confirm live sharing by sending a prompt from your editor. The TUI displays the turn as it streams. Sending a prompt from the TUI forwards `session/update` notifications to the editor; editors that render out-of-turn updates display that turn live as well.

Without `CRUSH_CLIENT_SERVER=1`, `crush` ignores `--host` and runs its own in-process agent against SQLite. Sessions still appear in history, though turns are not shared live between the TUI and the editor until a restart.

## Session clean-up and permissions

- **Empty sessions:** When `acp-bridge` exits cleanly (including on `SIGINT` or `SIGTERM`), it deletes sessions it created that never received a prompt from any client ([ADR 9](../adr/0009-delete-empty-sessions-on-exit.md)). Any session prompted from either the editor or the TUI is kept.
- **Deleting sessions:** Deleting a session in the editor stops it first, including a turn you started in the TUI, and removes it from Crush for good. When you delete a session in the TUI, a prompt running in it fails in the editor with a message that says so. An idle session stays open in the editor, and its next prompt fails the same way ([ADR 26](../adr/0026-delete-sessions.md)).
- **Permissions:** Crush delivers permission requests to the clients viewing the session and accepts the first answer it receives. Answering a permission request in the TUI settles the server-side request immediately, and the editor's approval prompt closes (`$/cancel_request`); any answer the editor already sent is not undone. `session/cancel` in the editor closes its open approval prompts and denies those requests in Crush. If the editor disconnects mid-turn, `acp-bridge` cancels the runs the editor's prompt started (not turns you started in the TUI) so they stop spending tokens, and sends no answer for the permission requests the editor still held: cancelling the run makes Crush cancel them.
- **Steering:** A message the editor adds to its running turn with `_session/steering` appears in the TUI's queue until the model reads it, and then in the conversation. Clearing the queue in the TUI drops it. The editor cannot steer a turn you started in the TUI ([ADR 24](../adr/0024-steer-a-running-turn.md)).
- **Questions:** When the editor advertises `elicitation.form`, answering a question batch in the TUI resolves it and withdraws the editor's open form via `$/cancel_request`. When the editor lacks `elicitation.form`, `acp-bridge` immediately resolves question batches with skipped answers and a chat-fallback note before the TUI user can answer them ([ADR 13](../adr/0013-questions-via-elicitation-or-chat-fallback.md)).
- **Modes and models:** Switching models in the editor pins only that session. After Crush restarts or closes the workspace, `acp-bridge` pins each session it pinned to the editor's choice again, so a TUI change the editor has not read since is replaced. Switching mode (`coder` or `plan`) changes the main agent for every client open in that directory. A mode changed in the TUI or through another bridge reaches the editor when you next send a prompt or open a session in that directory. Until then, the editor can still display `plan` after the workspace switches to `coder` ([ADR 22](../adr/0022-read-mode-from-crush.md)).
