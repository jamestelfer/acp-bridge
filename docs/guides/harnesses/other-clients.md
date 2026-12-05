# Configure other ACP clients

This guide wires `acp-bridge` into any [Agent Client Protocol][acp] client that launches stdio agents from a `command`, `args`, and `env` configuration.

## Prerequisites

- `acp-bridge` installed (see [Installation](../../../README.md#installation)).
- Crush `v0.105.0` or later installed.
- Provider credentials ready (see [Configure provider credentials](../provider-credentials.md)).

## Configure the agent entry

1. Add an agent entry to your client's configuration using `--shared`:

   ```json
   {
     "command": "acp-bridge",
     "args": ["--shared"],
     "env": {
       "ANTHROPIC_API_KEY": "<api-key>"
     }
   }
   ```

   Pass absolute paths for `command` and add `"--crush-bin", "/path/to/crush"` to `args` if your client runs with a minimal `PATH`.

2. To connect to an already-running `crush server` instead of `--shared`, swap `args`:

   ```json
   {
     "command": "acp-bridge",
     "args": ["--crush-url", "http://127.0.0.1:8484"]
   }
   ```

3. Restart or reload your client and open a new session in a project directory.

The client completes `initialize` and `session/new`, then displays Crush's models as a `model` session config option and `coder`/`plan` as session modes.

## Compatibility checklist

- **Transport:** `acp-bridge` communicates strictly over JSON-RPC 2.0 on `stdin` and `stdout`. Diagnostics go to `--log-dir`, never to `stdout`.
- **Authentication:** `acp-bridge` does not implement `authenticate` or `logout`. Supply credentials via `env` or local Crush auth.
- **Models:** Models are exposed via `session/set_config_option` (`configId: "model"`), not the unstable `session/set_model` method.
- **Questions:** Clients advertising `elicitation.form` receive Crush's `question` tool batches as forms; all other clients receive questions in plain chat text.
- **Subagents:** Prompts stay open until dispatched subagents report back. Clients with short prompt timeouts may need a longer timeout or `--subagent-hold-limit`.

See [ACP support](../../reference/acp-support.md) for the complete protocol matrix and [Configuration](../../reference/configuration.md) for all flags.

[acp]: https://agentclientprotocol.com
