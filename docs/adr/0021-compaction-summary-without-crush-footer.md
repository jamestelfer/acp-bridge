# 21. Show a compaction's summary without Crush's footer

- **Status**: Accepted
- **Date**: 2026-12-12

## Context

[ADR 18](0018-compaction-as-acp-compaction-updates.md) sends a compaction's summary to the editor as Crush stores it, so that every editor sees what Crush's TUI shows.

Crush 1.0.0 appends text to the summary after the model finishes writing it. First come the session memories Crush has recorded, when `option compaction observe-memory true` is set: "Durable conclusions" and "What happened", one entry per line, and a count of any entries left out. Last comes a footer written for the model: a `<compaction_info …>` tag carrying the replaced and kept message counts and the replaced messages' transcript path, then lines telling the model how to use them, and a closing `</compaction_info>`.

Crush's TUI shows the memories as part of the summary. It hides the footer and shows its counts as a note under the summary. Crush 1.0.0 also changes what a summary stands for:

- It keeps the recent messages verbatim and summarises only the older ones, unless the whole session is smaller than the part it would keep.
- Undo deletes the active summary. Earlier summaries stay stored, so a session can hold several.
- A client can preview a compaction, then accept or discard it. The preview streams and is stored as a finished summary message, and the message does not say that it is a preview.
- Every compaction publishes the `summarize` agent event, which ADR 18 describes as never published. The summary message still carries everything the bridge needs.

## Decision

The bridge removes the footer from a summary before an editor sees it, in every form ADR 18 sends: `compaction_summary_chunk`, the `summary` of `compaction_update`, the fallback agent text, and the replay on `session/load`.

The footer is recognised only when the summary ends with it in the form Crush writes: a blank line, `<compaction_info replaced_messages="`, and everything through a closing `</compaction_info>`. Any other text passes through unchanged, so a summary from Crush 0.105.0, which has no footer, or one mentioning the tag, keeps its text.

The recorded session memories stay part of the summary.

An undone compaction sends nothing: ACP has no update that withdraws a finished compaction. `session/load` replays each stored summary once, as ADR 18 states.

The bridge does not distinguish a previewed compaction from an adopted one.

## Consequences

- Editors see the summary and the memories, as in Crush's TUI, without instructions addressed to the model.
- The editor does not see the counts or the transcript path. The ADR 18 fallback note stays "Context compacted".
- A compaction the user undoes stays shown in an editor that saw it live. A later `session/load` no longer replays it.
- A compaction previewed in the Crush TUI shows as completed in an editor that has the session open, whether or not the user accepts it. `session/load` replays the preview too, until it is discarded.
