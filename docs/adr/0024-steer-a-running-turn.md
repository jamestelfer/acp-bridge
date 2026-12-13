# 24. Steer a running turn with a visible message

- **Status**: Accepted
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
- Crush leads a message that joins a turn with a note to the model: "The user sent the following message while you were working. Read it before your next action, decide whether it changes your plan, and address it as you continue." It stores the note apart from the text and sends it to no client.
- `hidden_user_message: true` marks the stored message as hidden. The Crush TUI does not draw it, and Crush leaves the note out.

The response therefore cannot say where a message went, and a late one can start a run no prompt waits for.

## Decision

**Contract.** The bridge advertises `_meta.steering.supported` in the `initialize` response and handles `_session/steering`. The request is the one `codex-acp` documents. The bridge answers with two outcomes:

- `injected`: Crush has the message.
- `promptRequired`, with `reason: "noRunningTurn"`: nothing was sent, and the editor keeps the message.

A message Crush refuses, or does not answer, is a JSON-RPC error. The bridge never starts a turn for a steer, whether or not the editor set `idleBehavior`.

**What is sent.** `Backend.Steer` sends the message as an ordinary prompt without a `run_id`. Its content is checked as a prompt's is. Issue #133 proposed `hidden_user_message: true`, on the premise that hiding marks the message for the model. The reverse is true. The owner chose the visible form, so that the correction stays in the conversation and the model gets Crush's note.

**What is shown.** The editor that sent the steer shows it. The bridge sends that editor no `user_message_chunk` when Crush stores the message, as for a prompt. The bridge recognises the message by its text, whichever prompt is running by then. `session/load` replays it in its place, and every other client shows it as a user message.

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

- **A hidden message (`hidden_user_message: true`), as issue #133 proposed.** The model gets no note that the message came while it was working, although models followed it in live runs. No client shows the message, and `session/load` does not replay it, so a reloaded session changes course with no visible reason.
- **Answering once the model has read the message.** The answer would wait for a tool call that can take minutes. `codex-acp` also answers on acceptance.
- **Starting a turn when none is running (`startedNewTurn`).** `session/prompt` does that already, and reports the turn's result.
- **Crush's `operator_steering` field.** It is not in a release.

## Consequences

- The conversation reads the same in every client and after a reload. As for a prompt, only the text is replayed, not its attachments.
- Crush queues messages for each mode apart. When a failed run leaves a steer in one mode and the editor then completes or cancels a prompt in the other, the bridge forgets it. Back in the first mode, Crush reads it, and the sending editor is shown it again.
- The Crush TUI lists a steer among its queued prompts until the model reads it. Clearing that queue drops the steer, which the bridge is not told.
- When another client sends the same text as a steer that the model has not read, the bridge takes the first of the two for the steer.
- `injected` does not promise that the model has acted on the message. A cancel that follows drops it. After a failed run, the model reads it with the next prompt, and the sending editor is not shown it again.
- The diagnostic file records when the model read each steer.
- A steer sent in the moment before Crush starts the prompt's run answers `promptRequired`.
- Crush does not say which client sent a message, so the bridge knows its prompt by the text. When another client has queued a prompt with the same text ahead of the editor's, a steer can join that client's turn. The same holds for a running turn with that text whose first message the bridge never saw, when the event stream then drops.
- A skill run without arguments has no text to know it by. When it was queued behind another turn, its run takes no steer, and a disconnect does not cancel it. The alternative is to steer or cancel another client's skill.
- A message that Crush has not answered within 3 seconds gets an error that says it may still arrive. If Crush takes it after a cancel, it starts a run that no prompt waits for. Crush has no call that withdraws one message.
- A steer sent while a `PreCompact` hook runs, before Crush shows that it compacts, can run ahead of the turn it was meant for. The prompt still waits for both.
- The bridge relies on how Crush v0.105.0 queues and orders these runs. `TestSmoke`'s `steer_running_turn` check covers the main path. Read the facts above again when the Crush version changes.
