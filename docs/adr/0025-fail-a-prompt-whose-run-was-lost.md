# 25. Fail a prompt whose run was lost in a stream gap

- **Status**: Accepted
- **Date**: 2026-12-13

## Context

[ADR 10](0010-resubscribe-on-event-stream-loss.md) keeps a turn waiting when the event stream drops, and catches it up from Crush's stored messages after the resubscribe. Crush sends `run_complete` once and never stores it. Catch-up can therefore end a prompt only on a stored `finish`, and only when the run's messages stop there.

Two kinds of run escape it when they end during the gap:

- Some leave no `finish` that ends the turn. A cancel from another client drops a queued run, a run fails before it answers, or Crush stops a run after a tool call.
- Others store messages after their `finish`: the results of the tool calls they ended on, or the summary of an automatic compaction.

In both cases the prompt hangs until the person cancels it ([#127](https://github.com/jamestelfer/acp-bridge/issues/127)).

Crush has no call that reports a run's state by `run_id`. It does report whether a session is busy (`is_busy` on `GET …/agent/sessions/{id}`). These facts were read in Crush v0.105.0:

- A session is busy from before Crush answers the prompt request until the run ends, except while some hooks run.
- The exceptions are the `TurnEnd` hooks, and the `PreCompact` hooks of an automatic compaction. Crush reports the session idle while they run, even with a prompt still queued.
- A prompt queues only behind a busy run.

## Decision

This record adds to ADR 10, which stays in force.

After a resubscribe, each prompt still waiting for its own run reads `is_busy` every 5 seconds. A `/compact` prompt is not checked. After 2 unbroken minutes of idle answers, the bridge reads the stored messages and `is_busy` once more. It then does one of two things:

- When the messages hold a `finish` that ends the run, the prompt ends with that result.
- Otherwise the bridge cancels the session and fails the prompt with an error. The cancel stops a prompt left in Crush's queue from running after the editor was told that it failed.

A busy answer, an event of the session, another gap, or a check that fails starts the 2 minutes again.

**Why 2 minutes.** A wait shorter than the hooks would fail prompts that Crush is about to run. With Crush's default timeouts, the hooks keep a session idle for up to 62 seconds. That rises to 92 seconds when the turn also replies to an MCP channel. Two minutes leaves a margin above both.

The limit stays fixed at 2 minutes. Crush has no call or event that distinguishes a running hook from a dropped or failed run, so a longer or configurable wait would delay every genuinely lost prompt. Diagnostic logging separates the cases after the fact instead.

**What the person sees.** The prompt stays in progress for at least 2 minutes after the resubscribe. A lost run then shows this error:

> crush is no longer running this prompt, and how it ended was lost while the connection to crush was down: it may have been cancelled from another client, it may have failed, or a hook may have run for more than 2 minutes. Check the session for any work it did, then send the prompt again.

A dropped run, a failed run, and a hook that outlasted 2 minutes give the same error, because Crush records no outcome for any of them. A dropped run stores no message, and neither does a run that fails before it starts. The diagnostic log separates them by recording when the check starts, when Crush first reports the session idle, what made the session active again (such as Crush becoming busy after a hook), and whether stored messages settled the run or the bridge gave up and cancelled.

Rejected alternatives:

- **Reading the queue with `prompts/list`.** It would add a Crush call that the bridge does not otherwise depend on. A queued prompt is also not proof that Crush will run it: a failed run leaves the prompts behind it queued in an idle session.
- **Answering `cancelled` for a dropped run, as #127 proposed.** The bridge would have to guess, and a wrong guess hides a failure.
- **A run status call or a replayed `run_complete` in Crush.** Either would remove the guesswork, but needs a change to Crush.

## Consequences

- A prompt whose run was lost in a gap ends without the person's help, unless the session was deleted. A prompt that saw no gap is not affected.
- Hooks configured to keep the session idle for more than 2 minutes outlast the wait. The prompt that waits on them then fails, although Crush would have carried on with it.
- The cancel clears the session's queue for the current mode, including prompts from other clients.
- The [architecture](../architecture.md#reconnect) lists the remaining limits.
- The bridge relies on how Crush v0.105.0 reports a busy session. Read the facts above again when the Crush version changes.
- Tests: `internal/bridge/lost_run_test.go`, and `TestLostRun` against a real Crush.
