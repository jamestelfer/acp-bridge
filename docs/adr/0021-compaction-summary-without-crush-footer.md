# 21. Show a compaction's summary without Crush's footer

- **Status**: Accepted
- **Date**: 2026-12-12

## Context

[ADR 18](0018-compaction-as-acp-compaction-updates.md) sends a compaction's summary to the editor as Crush stores it, so that every editor sees what Crush's TUI shows.

Crush 1.0.0 appends text to the summary after the model finishes writing it. First come the session memories Crush has recorded, when `option compaction observe-memory true` is set: "Durable conclusions" and "What happened", one entry per line. Last comes a footer written for the model: a `<compaction_info …>` tag carrying the replaced and kept message counts and the replaced messages' transcript path, then lines telling the model how to use them, and a closing `</compaction_info>`.

Crush's TUI shows the memories as part of the summary. It hides the footer and shows its counts as a note under the summary. Crush 1.0.0 also keeps the recent messages verbatim and summarises only the older ones, and undo deletes the latest summary, so a stored session can hold several summaries.

## Decision

The bridge removes the footer from a summary before an editor sees it, in every form ADR 18 sends: `compaction_summary_chunk`, the `summary` of `compaction_update`, the fallback agent text, and the replay on `session/load`.

The footer is recognised only when the summary ends with it: the last `<compaction_info` in the text, through a closing `</compaction_info>` and trailing whitespace. Any other text passes through unchanged, so a summary from Crush 0.105.0, which has no footer, or one quoting the tag, keeps its text.

The recorded session memories stay part of the summary.

An undone compaction sends nothing: ACP has no update that withdraws a finished compaction. `session/load` replays each stored summary once, as ADR 18 states.

## Consequences

- Editors see the summary and the memories, as in Crush's TUI, without instructions addressed to the model.
- The editor does not see the counts or the transcript path. The ADR 18 fallback note stays "Context compacted".
- A compaction the user undoes stays shown in an editor that saw it live. A later `session/load` no longer replays it.
