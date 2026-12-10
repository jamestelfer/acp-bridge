# 20. Expose per-model reasoning metadata and session/set_model

- **Status**: Accepted
- **Date**: 2026-12-09

## Context

[ADR 17](0017-models-per-session.md) exposes Crush's models through the `model` session config option and omits the unstable `models` field and `session/set_model` handler.

Standard ACP `session/new` reports `thought_level` only for the session's active model. Editors that build a pre-launch model catalogue from a single probe session (such as Paseo and T3 Code) read per-model reasoning capabilities from `_meta` (`supportsReasoningEffort`, `reasoningEffort`, and `reasoningEfforts`, a convention introduced by Grok's ACP agent) on `models.availableModels`. Without it, those editors copy the startup model's `thought_level` options onto every model in the catalogue, offering invalid controls for models with different effort levels or no reasoning support.

`github.com/coder/acp-go-sdk` v0.20.0 omits `models` from `NewSessionResponse`, `LoadSessionResponse`, and `ResumeSessionResponse`, and does not dispatch `session/set_model` through `AgentSideConnection`. Its exported `acp.NewConnection` accepts a custom `MethodHandler` that can decode `session/set_model` and return typed response structs directly without rewriting wire JSON.

## Decision

The bridge uses `acp.NewConnection` directly in `internal/bridge`, retaining the SDK's JSON-RPC framing, request correlation, and notification barriers while owning inbound method dispatch and per-session prompt cancellation.

`session/new`, `session/load`, and `session/resume` include the unstable `models` object (`currentModelId` and `availableModels`) alongside `configOptions` whenever Crush lists models. Each entry in `availableModels` and each choice in the `model` config option carries `_meta` describing that model's reasoning capabilities:

- Effort-level models: `supportsReasoningEffort: true`, `reasoningEffort` set to the model's default effort level, and `reasoningEfforts` listing `{id, value, label, default?}` in Crush's order.
- Toggleable-only models (`thinking: "toggleable"` with no `effort_levels`): `supportsReasoningEffort: true`, `reasoningEffort: "off"`, and `reasoningEfforts` for `off` (default) and `on`.
- Non-reasoning models and always-on models with no selectable effort levels: `supportsReasoningEffort: false`.

The bridge handles `session/set_model` (`{sessionId, modelId}`) using the same per-session pinning logic as `session/set_config_option` for `model`. When the target differs from the session's current model, it resets reasoning to the target model's default; re-selecting the current model keeps its reasoning settings, as `session/set_config_option` does. It ignores any `_meta.reasoningEffort` on the request, answers `{}`, and sends a `config_option_update` so editors tracking `configOptions` stay synchronised.

This amends [ADR 17](0017-models-per-session.md)'s "no `models` field" rule; per-session pinning and `configOptions` semantics remain unchanged.

## Consequences

- Paseo and T3 Code populate each model's real reasoning options during discovery instead of copying the startup model's `thought_level` across the catalogue.
- Editors that prefer `session/set_model` when `models` is advertised switch models without hitting `-32601 Method not found`.
- Attaching the same `_meta` to `configOptions` model choices makes the bridge ready when editors read per-model metadata from `configOptions`.
- `internal/bridge` maintains its own ACP method dispatch table and per-session prompt cancellation over `acp.Connection` instead of relying on `acp.AgentSideConnection`. The SDK's ordering of a `session/cancel` against the prompt it follows is not available to it, so the bridge orders them itself from the order the ACP tap reads lines (`promptCancels` in `internal/bridge/conn.go`).
