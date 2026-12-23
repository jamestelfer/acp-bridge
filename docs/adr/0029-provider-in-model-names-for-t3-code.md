# 29. Put the provider in model names for T3 Code

- **Status**: Accepted
- **Date**: 2026-12-23

## Context

Crush can offer the same model from several providers, such as Claude from Anthropic, AWS Bedrock, and Vertex AI. The bridge sends the provider's name as the `description` of each `model` config option choice and each `models.availableModels` entry.

T3 Code's model picker has a separate label for a model's provider (`subProvider`), but its ACP integration never fills it. The integration keeps each model's ID, name, and reasoning options. It drops `description`, flattens option groups, and reads only reasoning settings from `_meta`. Models with the same name from different providers therefore look identical. The name is the only text the bridge controls that reaches the picker.

## Decision

When the editor is T3 Code, the bridge appends the provider to each model's name: `Claude Sonnet 4.6 (Anthropic)`. This applies to `model` config option choices and to `models.availableModels`. The provider's ID stands in when Crush gives no provider name, or no longer lists the session's model.

The bridge recognises T3 Code by the `clientInfo.name` of the first `initialize`: `t3-code`, or a name that starts with `t3-code-`. T3 Code builds its model catalogue from probes that use the longer names.

Model IDs, descriptions, and `_meta` do not change. Other editors receive the same names as before.

Rejected alternatives:

- **The provider in the name for every editor.** An editor that shows `description` would show the provider twice.
- **Option groups by provider.** T3 Code flattens them, so they would not help, and they would change what other editors display.

## Consequences

- The picker tells apart models with the same name, and its search matches the provider's name.
- The provider appears as part of the name, not in T3 Code's separate label, and a long name can be cut off.
- The bridge has behaviour that depends on an editor's name. Remove it once T3 Code reads a model's provider from an ACP agent.
- Tests: `TestModelNamesIncludeTheProviderForT3Code` in `internal/bridge/models_test.go`.
