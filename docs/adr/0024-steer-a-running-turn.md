# 24. Steer a running turn with a hidden Crush message

- **Status**: Proposed
- **Date**: 2026-12-13

## Context

An editor cannot correct a running turn with standard ACP. `session/cancel` and a second `session/prompt` both give up the work in progress. `codex-acp` and `claude-agent-acp` close the gap with an extension method, `_session/steering`. The standard proposal, agent-client-protocol#1261, is open (issue #133).

Crush has no request that only steers. `POST …/agent` answers `202` before it decides what becomes of the message. These facts were read in Crush v0.105.0 and checked live, except where noted:

- A prompt without a `run_id` that arrives during a turn joins it. The model reads it at the turn's next step, after the tool calls under way. A prompt with a `run_id` never joins a turn.
- When the turn has no step left, the message gets a turn of its own straight after it. Crush sends the first run's `run_complete` only after that turn.
- In an idle session, the message starts a run whose `run_complete` has no run ID.
- When the turn fails, the message stays queued and joins the session's next run (read in the source).
- A cancel drops the message, or cancels the run it has started.
- When Crush compacts a long session during a run, it ends the run, then carries it on from a new user message that quotes the prompt (read in the source). A message queued by then runs first.
- `hidden_user_message: true` marks the stored message as hidden. The Crush TUI does not draw it.

The response therefore cannot say where a message went, and a late one can start a run no prompt waits for.

## Decision

**Contract.** The bridge advertises `_meta.steering.supported` in the `initialize` response and handles `_session/steering`. The request is the one `codex-acp` documents. The bridge answers with two outcomes:

- `injected`: Crush has the message.
- `promptRequired`, with `reason: "noRunningTurn"`: nothing was sent, and the editor keeps the message.

A message Crush refuses, or does not answer, is a JSON-RPC error. The bridge never starts a turn for a steer, whether or not the editor set `idleBehavior`.

**What is sent.** `Backend.Steer` sends the message with `hidden_user_message: true` and no `run_id`. Its content is checked as a prompt's is.

**When a turn can take a steer.** The turn must be one the editor's prompt owns: the prompt's own run, a turn that a subagent's report started, or a turn that an earlier steer started. The bridge reads the owner from the user message that starts each turn, and the event stream must show the turn running. Every other state answers `promptRequired` and leaves the turn alone:

- no turn, or the gap between a turn's last reply and the next turn;
- another client's turn, including one the editor's prompt is queued behind;
- a turn of the editor's that another client has added a message to, because the stream does not always tell that apart from the start of a new turn;
- a permission request or a question that waits on the editor;
- a cancel under way, or a prompt that is being answered;
- a compaction, whether the editor or Crush started it;
- a session that missed events and has not caught up;
- a message that invokes a slash command, because the model would read the command as text.

**The end of the turn.** A steer is recorded under the same lock that checks the turn. The prompt then accounts for it:

- It does not answer while a steer is on its way to Crush, nor on a busy check that was made before Crush had the steer.
- Once Crush has the message, the prompt waits for any run that the message starts, as it does for other work ([ADR 15](0015-hold-prompt-until-dispatched-subagents-report.md)). That run's updates and stop reason belong to the prompt.
- A prompt whose own run failed still answers with that error, after a run that a late steer started.
- A cancel, a disconnect, and every other end of the prompt first stop new steers and wait for the one on its way, for at most 3 seconds. No steer that Crush answers in that time starts a run after the cancel.

**Order.** A session's steers reach Crush one at a time, in the order the editor sent them. Crush answers before it queues a message, so it can still swap two that arrive within moments of each other.

Rejected alternatives:

- **A prompt without a `run_id`, not hidden.** Crush then adds a note for the model: "The user sent the following message while you were working". It adds none to a hidden message, so the issue's premise that hiding marks the text is the wrong way round. The TUI and `session/load` would also show the message. The hidden form is the one approved in issue #133. In live runs, models followed it without the note.
- **Answering once the model has read the message.** The answer would wait for a tool call that can take minutes. `codex-acp` also answers on acceptance.
- **Starting a turn when none is running (`startedNewTurn`).** `session/prompt` does that already, and reports the turn's result.
- **Crush's `operator_steering` field.** It is not in a release.

## Consequences

- The editor shows its own steer. The bridge sends no `user_message_chunk` for it, as for a prompt.
- Other clients do not show the steer, and `session/load` does not replay it. A reloaded session shows the turn changing course with no visible reason. The bridge cannot tell a stored steer from a hidden message that another client sent.
- `injected` does not promise that the model has acted on the message. A cancel that follows drops it. After a failed run, the model reads it with the next prompt.
- The diagnostic file records when the model read each steer.
- A steer sent in the moment before Crush starts the prompt's run answers `promptRequired`.
- Crush does not say which client sent a message, so the bridge knows its prompt by the text. When another client has queued a prompt with the same text ahead of the editor's, a steer can join that client's turn. The same holds for a running turn with that text whose first message the bridge never saw, when the event stream then drops.
- A skill run without arguments has no text to know it by. When it was queued behind another turn, its run takes no steer, and a disconnect does not cancel it. The alternative is to steer or cancel another client's skill.
- A message that Crush has not answered within 3 seconds gets an error that says it may still arrive. If Crush takes it after a cancel, it starts a run that no prompt waits for. Crush has no call that withdraws one message.
- A steer sent while a `PreCompact` hook runs, before Crush shows that it compacts, can run ahead of the turn it was meant for. The prompt still waits for both.
- The bridge relies on how Crush v0.105.0 queues and orders these runs. `TestSmoke`'s `steer_running_turn` check covers the main path. Read the facts above again when the Crush version changes.
