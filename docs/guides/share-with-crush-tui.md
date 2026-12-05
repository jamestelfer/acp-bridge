# Share sessions with Crush TUI

This guide attaches the interactive Crush TUI to the same live session your ACP editor uses.

## Prerequisites

- `acp-bridge` running in `--shared` mode (recommended), `--managed --listen <host:port>`, or against an external `crush server`.
- Crush `v0.105.0` or later installed on your `PATH`.
- The same provider environment variables exported in your terminal if the TUI may be the first client to open the project directory (see [Configure provider credentials](provider-credentials.md)).

## Attach to a shared-mode session

Every ACP session ID is the Crush session ID.

1. Start a session in your ACP editor and note the session ID, or list sessions in Crush.
2. Open a terminal and launch the Crush TUI with `CRUSH_CLIENT_SERVER=1`:

   ```sh
   CRUSH_CLIENT_SERVER=1 crush --cwd /path/to/project --session <session-id>
   ```

   To open the project without picking a specific session ID, omit `--session <session-id>` and choose the session from Crush's session picker.

The TUI connects to the per-user shared server automatically. Messages you send in the TUI appear in your editor as user message updates, and assistant output streams to both clients simultaneously.

## Attach to a managed or external server

1. Pass `--host` alongside `CRUSH_CLIENT_SERVER=1` matching the address of the running server:

   ```sh
   CRUSH_CLIENT_SERVER=1 crush --host http://127.0.0.1:8484 --cwd /path/to/project --session <session-id>
   ```

   For a custom Unix socket, pass `--host unix:///path/to/crush.sock`.

2. Confirm live sharing by sending a prompt from either client. Both the editor and the TUI display the turn as it streams.

Without `CRUSH_CLIENT_SERVER=1`, `crush` ignores `--host` and runs its own in-process agent against SQLite. Sessions still appear in history, though turns are not shared live between the TUI and the editor until a restart.

## Session clean-up and permissions

- **Empty sessions:** When `acp-bridge` exits cleanly (including on `SIGINT` or `SIGTERM`), it deletes sessions it created that never received a prompt from any client ([ADR 9](../adr/0009-delete-empty-sessions-on-exit.md)). Any session prompted from either the editor or the TUI is kept.
- **Permissions and questions:** Crush delivers permission requests to the client viewing the session and accepts the first answer it receives. Answering a permission or question batch in the TUI resolves it for the editor as well.
- **Modes and models:** Switching models in the editor pins only that session. Switching mode (`coder` or `plan`) changes the main agent for every client open in that directory.
