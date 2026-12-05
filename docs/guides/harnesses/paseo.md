# Configure Paseo

This guide configures [Paseo][paseo] to run `acp-bridge` against Crush's shared server.

Paseo runs any ACP agent directly from `~/.paseo/config.json` and needs no Paseo plugin. Behaviour below was verified live with Paseo 0.17.3 and 0.18.2 (`@agentclientprotocol/sdk` 0.17.1).

## Prerequisites

- `acp-bridge` installed (see [Installation](../../../README.md#installation)).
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

   `paseo provider diagnostic crush` reports `modes=2` and lists the models from your enabled providers. Run `paseo provider models crush` to confirm the default model.

## Refresh cached models

Paseo caches each provider's model and mode catalogue. After adding a provider or changing Crush's model configuration, refresh the cache:

```sh
paseo provider diagnostic crush
```

## Observed behaviour

- **Shared server across agents:** Paseo starts one `acp-bridge` process per agent. With `--shared`, all agents share one `crush server`, allowing multiple agents to work concurrently in the same directory or git worktree.
- **Probe clean-up:** Paseo creates an empty session during each provider probe and catalogue refresh. `acp-bridge` deletes unprompted sessions it created when the probe exits ([ADR 9](../../adr/0009-delete-empty-sessions-on-exit.md)).
- **Modes and models:** Paseo asks for a mode (`coder` or `plan`) when creating a Crush agent and exposes Crush's models as per-session config options.
- **Resume and import:** Resuming an archived agent calls `session/load`. `paseo import` imports stored Crush sessions with their conversation history.
- **Out-of-turn updates:** Paseo renders `session/update` notifications that arrive after `session/prompt` returns and lists out-of-turn `session/request_permission` calls under `paseo permit ls`.
- **Interrupting a running prompt:** Sending a message while a prompt is running causes Paseo to send `session/cancel`, wait for the `cancelled` response, and then send the new prompt. Prompts have no client-side timeout; `paseo stop` sends `session/cancel`.

## ACP method coverage

A traced Paseo session exercises `initialize`, `session/new`, `session/prompt`, `session/set_mode`, `session/set_config_option`, `session/load`, `session/cancel`, `session/update`, and `session/request_permission` with no method-not-found errors.

| Gated Paseo method | Called when | Bridge |
| --- | --- | --- |
| `session/list` | `sessionCapabilities.list` advertised | Implemented |
| `session/resume` | `loadSession` not advertised | Implemented (Paseo prefers `session/load`) |
| `session/close` | `sessionCapabilities.close` advertised | Not advertised ([ADR 5](../../adr/0005-session-close-not-advertised.md)) |
| `session/set_model` | `session/new` returns unstable `models` | Omitted ([ADR 4](../../adr/0004-models-as-config-option.md)) |

## Rendering notes

- **Questions:** Unless Paseo advertises `elicitation.form` in `initialize`, Crush's `question` tool uses the chat fallback so the model asks in plain chat text. Questions are never sent as permission requests ([ADR 13](../../adr/0013-questions-via-elicitation-or-chat-fallback.md)).
- **Edit diffs:** Paseo renders permission requests from the tool call it already holds and treats an edit tool's text content as a unified diff. `acp-bridge` sends a diff `tool_call_update` before `session/request_permission` and omits Crush's confirmation text on successful edits ([ADR 7](../../adr/0007-diff-content-sources.md)).
- **Known issues:** Paseo shows only the first diff entry of a `multiedit` until the whole-file diff arrives ([#14][issue-14]). `paseo run --cwd` has occasionally started in the caller's workspace instead of the given directory ([#13][issue-13]).

## Trace against an isolated daemon

To inspect ACP traffic without disturbing your primary Paseo daemon:

1. Create a temporary Paseo home directory with a `config.json` using a different `daemon.listen` address, the relay disabled, and only the `crush` provider.
2. Start a second daemon with `paseo daemon start --home <dir>` and pass `--home <dir>` to every `paseo` command. When running from inside a Paseo agent, unset `PASEO_HOME`, `PASEO_WORKSPACE_ID`, `PASEO_AGENT_ID`, and `PASEO_AGENT_CWD`.
3. Use `--log-level debug` or the stdio wrapper in [Diagnose a turn](../diagnose-a-turn.md).

[paseo]: https://paseo.sh
[issue-14]: https://github.com/jamestelfer/acp-bridge/issues/14
[issue-13]: https://github.com/jamestelfer/acp-bridge/issues/13
