# Architecture decision records

Each record states one decision, its context and its consequences. Records are numbered in order and not renumbered. A changed decision gets a new record that supersedes the old one.

| No. | Decision | Status |
|---|---|---|
| [0001](0001-join-crush-shared-server.md) | Join Crush's per-user shared server | Accepted |
| [0002](0002-environment-only-to-local-servers.md) | Send the environment only to local servers | Accepted; the `--managed` server's port is checked since [0023](0023-check-the-managed-server-owns-its-port.md) |
| [0003](0003-bridge-tracks-mode.md) | The bridge tracks the mode it set | Superseded by [0022](0022-read-mode-from-crush.md); model decision by [0017](0017-models-per-session.md) |
| [0004](0004-models-as-config-option.md) | Offer models as a session config option | Superseded by [0017](0017-models-per-session.md) |
| [0005](0005-session-close-not-advertised.md) | Do not advertise `session/close` | Accepted |
| [0006](0006-session-load-and-list.md) | Session load, resume and list semantics | Superseded by [0027](0027-session-load-resume-and-paginated-list.md) |
| [0007](0007-diff-content-sources.md) | Diff content sources for edit tools | Accepted |
| [0008](0008-turn-failure-on-event-stream-loss.md) | Fail the turn when the event stream drops | Superseded by [0010](0010-resubscribe-on-event-stream-loss.md) |
| [0009](0009-delete-empty-sessions-on-exit.md) | Delete empty sessions when the bridge exits | Accepted |
| [0010](0010-resubscribe-on-event-stream-loss.md) | Re-subscribe when the event stream drops | Accepted; a prompt whose run was lost in the gap fails since [0025](0025-fail-a-prompt-whose-run-was-lost.md) |
| [0011](0011-questions-as-permission-requests.md) | Ask Crush's questions as permission requests | Superseded by [0013](0013-questions-via-elicitation-or-chat-fallback.md) |
| [0012](0012-no-editor-fs-terminal-delegation.md) | Do not delegate file system or terminal access to the editor | Accepted |
| [0013](0013-questions-via-elicitation-or-chat-fallback.md) | Ask Crush's questions via form elicitation, with a chat fallback | Accepted |
| [0014](0014-diagnostic-traces-through-meta-traceparent.md) | Record diagnostics as traces, carried through `_meta.traceparent` | Accepted |
| [0015](0015-hold-prompt-until-dispatched-subagents-report.md) | Hold the prompt until the subagent work it started has reported | Accepted |
| [0016](0016-launch-shared-server-via-reexec-intermediate.md) | Launch the shared server through a re-exec'd intermediate | Accepted |
| [0017](0017-models-per-session.md) | Switch models per session | Accepted; "no `models` field" rule amended by [0020](0020-models-and-per-model-reasoning-metadata.md); pin-restart consequence amended for [#159](https://github.com/jamestelfer/acp-bridge/issues/159) |
| [0018](0018-compaction-as-acp-compaction-updates.md) | Show Crush's compaction as ACP compaction updates, with a chat fallback | Accepted; summary text refined by [0021](0021-compaction-summary-without-crush-footer.md) |
| [0019](0019-slash-commands-from-crush.md) | Advertise and run Crush's commands as ACP slash commands | Accepted |
| [0020](0020-models-and-per-model-reasoning-metadata.md) | Expose per-model reasoning metadata and `session/set_model` | Accepted |
| [0021](0021-compaction-summary-without-crush-footer.md) | Show a compaction's summary without Crush's footer | Accepted |
| [0022](0022-read-mode-from-crush.md) | Read the mode from Crush | Accepted |
| [0023](0023-check-the-managed-server-owns-its-port.md) | Check that the managed server owns its port | Accepted |
| [0024](0024-steer-a-running-turn.md) | Steer a running turn with a visible message | Accepted |
| [0025](0025-fail-a-prompt-whose-run-was-lost.md) | Fail a prompt whose run was lost in a stream gap | Accepted |
| [0026](0026-delete-sessions.md) | Delete sessions, and drop the ones another client deletes | Accepted |
| [0027](0027-session-load-resume-and-paginated-list.md) | Session load, resume, and paginated cross-directory list semantics | Accepted |
| [0028](0028-pure-turn-state-machine.md) | Pure turn state machine | Accepted |
| [0029](0029-provider-in-model-names-for-t3-code.md) | Put the provider in model names for T3 Code | Accepted |

Template:

```markdown
# N. Title

- **Status**: Proposed | Accepted | Superseded by [ADR M](…)
- **Date**: YYYY-MM-DD

## Context

## Decision

## Consequences
```
