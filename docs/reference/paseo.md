# Paseo reference

ACP method coverage, lifecycle behaviour, rendering details, and known issues observed with [Paseo][paseo] and `acp-bridge`.

Verified live with Paseo `0.17.3` and `0.18.2` (`@agentclientprotocol/sdk` `0.17.1`). For configuration steps, see [Configure Paseo](../guides/harnesses/paseo.md).

## ACP method coverage

A traced Paseo session exercises `initialize`, `session/new`, `session/prompt`, `session/set_mode`, `session/set_config_option`, `session/load`, `session/cancel`, `session/update`, and `session/request_permission` with no method-not-found errors.

| Gated Paseo method | Called when | Bridge |
| --- | --- | --- |
| `session/list` | `sessionCapabilities.list` advertised | Implemented |
| `session/resume` | `loadSession` not advertised | Implemented (Paseo prefers `session/load`) |
| `session/close` | `sessionCapabilities.close` advertised | Not advertised ([ADR 5](../adr/0005-session-close-not-advertised.md)) |
| `session/set_model` | `session/new` returns unstable `models` | Omitted ([ADR 4](../adr/0004-models-as-config-option.md)) |

## Observed behaviour

- **Process and server model:** Paseo starts one `acp-bridge` process per agent. With `--shared`, all agents connect to one `crush server`, allowing concurrent agents in the same directory or git worktree.
- **Probe clean-up:** Paseo creates an empty session during each provider probe and catalogue refresh. `acp-bridge` deletes unprompted sessions it created when the probe exits ([ADR 9](../adr/0009-delete-empty-sessions-on-exit.md)).
- **Modes and models:** Paseo requests a mode (`coder` or `plan`) when creating a Crush agent and exposes Crush's models as per-session config options. Paseo caches the provider's mode and model catalogue until refreshed with `paseo provider diagnostic crush`.
- **Resume and import:** Resuming an archived agent calls `session/load`. `paseo import` imports stored Crush sessions with their conversation history.
- **Out-of-turn updates:** Paseo renders `session/update` notifications that arrive after `session/prompt` returns and lists out-of-turn `session/request_permission` calls under `paseo permit ls`.
- **Prompt interruption:** Sending a message while a prompt is running causes Paseo to send `session/cancel`, wait for the pending `session/prompt` request to return `cancelled`, and then send the new prompt. Prompts have no client-side timeout; `paseo stop` sends `session/cancel`.

## Rendering behaviour

- **Questions:** Unless Paseo advertises `elicitation.form` in `initialize`, Crush's `question` tool uses the chat fallback so the model asks in plain chat text. Questions are never sent as permission requests ([ADR 13](../adr/0013-questions-via-elicitation-or-chat-fallback.md)).
- **Edit diffs:** Paseo renders permission requests from the tool call it already holds and treats an edit tool's text content as a unified diff. `acp-bridge` sends a diff `tool_call_update` before `session/request_permission` and omits Crush's confirmation text on successful edits ([ADR 7](../adr/0007-diff-content-sources.md)).

## Known issues

- Paseo renders only the first diff entry of a `multiedit` until the whole-file diff arrives ([#14][issue-14]).
- `paseo run --cwd` has occasionally started in the caller's workspace instead of the requested directory ([#13][issue-13]).

[paseo]: https://paseo.sh
[issue-14]: https://github.com/jamestelfer/acp-bridge/issues/14
[issue-13]: https://github.com/jamestelfer/acp-bridge/issues/13
