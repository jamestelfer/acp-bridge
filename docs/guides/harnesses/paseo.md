# Configure Paseo

This guide configures [Paseo][paseo] to run `acp-bridge` against Crush's shared server.

Paseo runs any ACP agent directly from `~/.paseo/config.json` and needs no Paseo plugin. Verified live with Paseo `0.17.3` and `0.18.2`.

## Prerequisites

- `acp-bridge` installed (see [Install acp-bridge](../install.md)).
- Crush `v0.105.0` or later installed.
- Provider credentials ready (see [Configure provider credentials](../provider-credentials.md)).

## Add the provider

1. Add a `crush` provider extending `acp` to `~/.paseo/config.json`:

   ```json
   {
     "agents": {
       "providers": {
         "crush": {
           "extends": "acp",
           "label": "Crush",
           "command": ["/path/to/acp-bridge", "--shared", "--crush-bin", "/path/to/crush"],
           "env": {
             "VERTEXAI_PROJECT": "my-project",
             "VERTEXAI_LOCATION": "global"
           }
         }
       }
     }
   }
   ```

   Replace the `env` block with the environment variables your provider requires (for example, `ANTHROPIC_API_KEY`). Pass full paths for `acp-bridge` and `--crush-bin` if the Paseo daemon's `PATH` does not include them.

2. Reload the Paseo daemon to apply the configuration:

   ```sh
   paseo reload
   ```

3. Verify the provider and populate Paseo's model catalogue:

   ```sh
   paseo provider diagnostic crush
   ```

   `paseo provider diagnostic crush` reports `modes=2` and lists the models from your enabled providers. Run `paseo provider models crush --json` to confirm the default model and each model's per-model `thinkingOptionIds` populated from `models.availableModels` `_meta` ([ADR 20](../../adr/0020-models-and-per-model-reasoning-metadata.md)).

## Refresh cached models

Paseo caches each provider's model and mode catalogue. After adding a provider or changing Crush's model configuration, refresh the cache:

```sh
paseo provider diagnostic crush
```

## Notes

- **Shared server:** Paseo spawns one `acp-bridge` process per agent. Keep `--shared` so multiple agents can work in the same directory or git worktree concurrently.
- **Questions:** Until Paseo advertises `elicitation.form`, Crush's `question` tool falls back to asking in plain chat text ([ADR 13](../../adr/0013-questions-via-elicitation-or-chat-fallback.md)).
- **Working directory:** `paseo run --cwd` has occasionally started in the caller's workspace instead of the requested directory ([#13][issue-13]).

See [Paseo reference](../../reference/paseo.md) for ACP method coverage, rendering details, and known issues.

## Trace an isolated daemon

To inspect ACP traffic without disturbing your primary Paseo daemon:

1. Create a temporary Paseo home directory with a `config.json` using a different `daemon.listen` address, the relay disabled, and only the `crush` provider.
2. Start a second daemon with `paseo daemon start --home <dir>` and pass `--home <dir>` to every `paseo` command. When running from inside a Paseo agent, unset `PASEO_HOME`, `PASEO_WORKSPACE_ID`, `PASEO_AGENT_ID`, and `PASEO_AGENT_CWD`.
3. Use `--log-level debug` or the stdio wrapper in [Diagnose a turn](../diagnose-a-turn.md).

[paseo]: https://paseo.sh
[issue-13]: https://github.com/jamestelfer/acp-bridge/issues/13
