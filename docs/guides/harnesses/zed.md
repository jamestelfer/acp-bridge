# Configure Zed

This guide adds `acp-bridge` as a custom External Agent in [Zed][zed].

> [!NOTE]
> Derived from Zed's [External Agents documentation][zed-external-agents]. Not yet verified live against `acp-bridge`.

## Prerequisites

- `acp-bridge` installed (see [Installation](../../../README.md#installation)).
- Crush `v0.105.0` or later installed.
- Provider credentials ready (see [Configure provider credentials](../provider-credentials.md)).

## Add a custom agent

1. Open your Zed settings file with the `zed: open settings file` command (`~/.config/zed/settings.json` on macOS and Linux).
2. Add a `Crush` entry under `agent_servers`:

   ```json
   {
     "agent_servers": {
       "Crush": {
         "type": "custom",
         "command": "acp-bridge",
         "args": ["--shared"],
         "env": {
           "ANTHROPIC_API_KEY": "<api-key>"
         }
       }
     }
   }
   ```

   Use full paths for `command` and add `"--crush-bin", "/path/to/crush"` to `args` if Zed does not inherit your shell `PATH`. Omit `env` if Crush authenticates via `crush login`, `crush.json`, or host credentials.

3. Save `settings.json`. Zed detects the change automatically without a restart.
4. Open the Agent Panel, open the new-thread menu, and select **Crush**.

The composer displays Crush's model selector and `coder`/`plan` mode selector once the session opens.

## Notes

- **Unsaved buffers:** Crush reads files directly from disk rather than through Zed's filesystem delegation ([ADR 12](../../adr/0012-no-editor-fs-terminal-delegation.md)). Save edited buffers before prompting Crush to inspect or modify them.
- **MCP servers:** Crush uses its own configured MCP servers and ignores MCP servers forwarded by Zed over ACP.
- **Windows:** If `--shared` misbehaves on Windows, change `args` to `["--managed"]`.

[zed]: https://zed.dev
[zed-external-agents]: https://zed.dev/docs/ai/external-agents
