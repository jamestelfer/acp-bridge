# 17. Switch models per session

- **Status**: Accepted
- **Date**: 2026-12-05

## Context

[ADR 4](0004-models-as-config-option.md) offered Crush's models as a session config option whose value was the workspace's large model, and switched it by writing that model at workspace scope (`POST …/config/model`, `.crush/crush.json`) and reloading the agent. [ADR 3](0003-bridge-tracks-mode.md) applied that change to the whole directory and told its other sessions.

Crush v0.105.0 ([charmbracelet/crush#4345](https://github.com/charmbracelet/crush/pull/4345)) runs each session on its own model. A session's next turn runs on the model `POST …/agent/sessions/{sid}/model` pinned it to; else on its last reply's model while Crush still offers it; else on the workspace's large model, which a session with no replies follows until its first turn pins it (`sessionSelection` in `internal/agent/shared_models.go`). `GET …/agent/sessions/{sid}` reports that model as `model_cfg`, with its `catwalk.Model` as `model`. On v0.105.0, changing the workspace's large model no longer changes the model of a session that has replied, so the bridge's model switch stopped working mid-conversation.

Crush's TUI pins the session's model, then also saves the pick as the global preferred model (`saveModelPick` in `internal/ui/model/model_selection.go`).

## Decision

The config option keeps ADR 4's shape: one select option, ID `model`, category `model`, values `provider/model`, every model of every enabled provider, no `models` field. Its current value is now the session's model as `GET …/agent/sessions/{sid}` reports it, else the workspace's large model, else the first model offered. A model Crush does not offer is still appended.

Selecting a model pins that session to it, and nothing else. The bridge does not write the workspace or global preferred model and does not reload the agent, so it writes no configuration file, and changes no other session's model. Other sessions get no `config_option_update`. This replaces ADR 4, and ADR 3's model decision and consequence; ADR 3's mode decisions stand.

The bridge reads each session's context window and vision capability from that session's model.

The bridge supports Crush v0.105.0 and later, and refuses an older server when it opens a workspace.

## Consequences

- A model change applies to the session's next turn, mid-conversation included, and every session in a directory keeps its own model.
- A new session starts on the workspace default, not the model last picked in another session. An editor that remembers a pick has to apply it to each new session.
- No file in the user's project or Crush configuration changes when the editor switches models, unlike `crush run --model`.
- Crush holds a pin in memory with the workspace, so a restarted server, or one that closed the workspace once its clients left, runs a session on its last reply's model, else the default.
  **Amended:** the bridge records the selection each session was last seen pinned to, reasoning included, and pins the session to it again after a reconnect to a server that forgot the workspace ([#159](https://github.com/jamestelfer/acp-bridge/issues/159)). The record is the bridge's own pin, replaced by another client's pin on the same session once the bridge has read it. A pin the reconnect cannot restore within its bound is restored before the session's next prompt. A recorded model Crush no longer offers, or a pin Crush refuses, is dropped: the session keeps Crush's model, and the editor receives a `config_option_update` when the session's options changed. Crush emits no event when another client pins a session, so a pin set elsewhere that the bridge has not read since is replaced by the bridge's record.
- A session's model changed by another client, such as a Crush TUI viewing the same session, is seen at the next `session/new`, `session/load`, `session/resume` or model change, as before.
- Crush before v0.105.0 cannot be used. A version that is not a release number, such as a Crush built with plain `go build`, is accepted.
