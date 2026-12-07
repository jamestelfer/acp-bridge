# 18. Show Crush's compaction as ACP compaction updates, with a chat fallback

- **Status**: Accepted
- **Date**: 2026-12-07

## Context

Crush compacts a session when its context fills, or when a client calls `POST …/agent/sessions/{sid}/summarize`. It never publishes the `summarize` agent event. It streams the summary as an assistant `message` marked `is_summary_message`: `created`, then `updated` with growing text, then a `finish` part (`error` when it failed), or `deleted` when the compaction was cancelled. No `run_complete` follows a manual compaction.

The bridge translated that message like any other reply. The summary's finish ended the editor's turn, so a compaction in the middle of a turn ended the prompt early.

ACP has `compaction_update` and `compaction_summary_chunk` session updates, gated on the client capability `session.compaction`. An editor that does not advertise it can reject them as invalid: Paseo, on `@agentclientprotocol/sdk` 0.17.1, validates every update against its schema. Crush's TUI shows the summary in full as an assistant message, with a "Summarizing" indicator while it streams.

## Decision

A summary message never ends a turn.

To an editor that advertises `session.compaction`, the bridge sends the summary as compaction updates: `in_progress` when it starts, its text as `compaction_summary_chunk`, and `completed`, `failed` (with Crush's error) or `cancelled` when it ends. The compaction ID is the summary message's ID.

To any other editor, the bridge sends the summary as assistant text, as Crush's TUI shows it, followed by a separate assistant message: "Context compacted", "Context compaction failed: <error>" or "Context compaction cancelled".

`session/load` replays a stored summary the same way, as one finished compaction. After the event stream is restored, a compaction the editor saw start whose message is gone is reported cancelled.

## Consequences

- A compaction during a prompt leaves the prompt running until Crush ends its run.
- Every editor sees the summary text, matching Crush's TUI.
- The fallback note is the bridge's own text; it is not stored in Crush, and the TUI does not show it.
