# Configure JetBrains IDEs

This guide adds `acp-bridge` as a custom ACP agent in [JetBrains IDEs][jetbrains-acp] (IntelliJ IDEA, GoLand, PyCharm, WebStorm, and other JetBrains IDEs with AI Assistant or [Air][jetbrains-air]).

> [!NOTE]
> Derived from JetBrains' [AI Assistant ACP][jetbrains-acp] and [Air][jetbrains-air] documentation. Not yet verified live against `acp-bridge`.

## Prerequisites

- `acp-bridge` installed (see [Install acp-bridge](../install.md)).
- Crush `v0.105.0` or later installed.
- Provider credentials ready (see [Configure provider credentials](../provider-credentials.md)).

## Agent configuration

Both AI Assistant and Air read custom ACP agents from `~/.jetbrains/acp.json` (`%USERPROFILE%\.jetbrains\acp.json` on Windows). Add a `Crush` entry under `agent_servers` using full executable paths:

```json
{
  "agent_servers": {
    "Crush": {
      "command": "/path/to/acp-bridge",
      "args": ["--shared", "--crush-bin", "/path/to/crush"],
      "env": {
        "ANTHROPIC_API_KEY": "<api-key>"
      }
    }
  }
}
```

If `acp.json` already contains other agents, merge the `"Crush"` block into the existing `agent_servers` object. Omit `env` if Crush uses `crush login`, `crush.json`, or host credentials.

## AI Assistant

1. Open the AI Chat tool window, click the menu in the upper-right corner, and choose **Add Custom Agent**. This creates and opens `~/.jetbrains/acp.json`.
2. Paste or merge the `Crush` entry from [Agent configuration](#agent-configuration) and save the file.
3. Restart the IDE if the new agent does not appear immediately.
4. Select **Crush** in the AI Chat agent picker and send a prompt.

## Air

1. Open **Manage Agents** in Air and choose **Edit acp.json** to open `~/.jetbrains/acp.json`.
2. Paste or merge the `Crush` entry from [Agent configuration](#agent-configuration) and save the file.
3. Restart the IDE.
4. Select **Crush** in the agent widget and send a prompt.

## Notes

- **Unsaved buffers:** Crush reads files directly from disk rather than through IDE filesystem delegation ([ADR 12](../../adr/0012-no-editor-fs-terminal-delegation.md)). Save open files before asking Crush to read or edit them.
- **MCP servers:** `acp-bridge` ignores MCP servers forwarded by the IDE (`use_idea_mcp` and `use_custom_mcp` have no effect). Configure MCP servers in Crush instead.
- **Windows:** If running natively on Windows and `--shared` misbehaves, use `"args": ["--managed", "--crush-bin", "C:\\path\\to\\crush.exe"]`.
- **WSL:** JetBrains AI Assistant does not support custom ACP agents in WSL. In [JetBrains Air][jetbrains-air-wsl], install `acp-bridge` and `crush` inside WSL, set `command` to the Linux path, and add `"execution_environment": { "type": "wsl" }`.

[jetbrains-acp]: https://www.jetbrains.com/help/ai-assistant/acp.html
[jetbrains-air]: https://www.jetbrains.com/help/air/air-in-ides-manage-agents.html
[jetbrains-air-wsl]: https://www.jetbrains.com/help/air/air-in-ides-manage-agents.html#custom-acp-agent-wsl
