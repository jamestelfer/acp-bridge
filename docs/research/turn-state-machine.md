# Turn state machine

The [implementation assessment](turn-state-machine-assessment.md) reviews PR #291 against this design and its transition plan.

**Design proposal for contributors.** Start with the decision to answer a prompt. Keep the surrounding request handler sequential and preserve the existing ACP and Crush contracts. This proposal builds on the [concurrency review](concurrency.md) and the [current architecture](../architecture.md#locking-and-ownership). It describes a target design, not an accepted ADR.

An editor sends a prompt. Crush finishes its run, and a subagent still owes a report. The report can start another run. Meanwhile the editor can cancel, send another prompt, or stop reading. Each participant has a perfectly reasonable idea of what “finished” means.

The bridge has to make a narrower decision: **when can this prompt stop accepting work and give the editor its answer?** A contributor should be able to find that decision in one place, explain the evidence behind it, and reproduce it without running a server.

## The mental model

Think of a prompt as a set of obligations. The bridge owes the editor a response. It may also owe final updates for tool calls it showed. A child may owe a report, and Crush may owe a result for a steer already sent. Each obligation has an owner, evidence that discharges it, and a policy for what happens if that evidence never arrives.

The state machine records what the bridge knows about these obligations. An **event** supplies one observation or request. A **transition** decides what changes and which actions become due. An **effect** describes work outside the machine, such as asking Crush whether a session is busy. Its result returns as another event if it can change a decision.

Given the same state and the same ordered inputs, the machine must make the same decisions and request the same effects. The order in which independent inputs arrive can vary. Correctness means every allowed order respects the contract. Some orders legitimately produce different answers.

This distinction sets a limit on the design. A local decision can account for every event the bridge has admitted so far. It cannot prove that Crush has no message in transit. [ADR 15](../adr/0015-hold-prompt-until-dispatched-subagents-report.md) defines which work a prompt waits for. [ADR 25](../adr/0025-fail-a-prompt-whose-run-was-lost.md) explains what the bridge can infer after a gap.

## Design priorities

These preferences break ties between otherwise valid designs. Existing protocol obligations and accepted ADRs take precedence.

**Preserve the editor's intent even over finishing sooner.** If a cancel arrives between two prompts, remember which prompts preceded it. Choosing whichever handler runs first is simpler and can cancel the wrong work. Preserve the input reader's ordering information through validation and dispatch.

**Keep one decision together even over maximising parallelism.** Serialise the short step that admits new work or commits an answer. Allow slow reads and writes to overlap outside it. A little local contention is preferable to reconciling two contradictory decisions after both have taken effect.

**Protect unrelated work even over preserving a global order.** A slow child lookup should let other sessions continue translating events. Where the parent is still unknown, retain the conservative workspace-wide hold. Narrow it only when the bridge has enough evidence to identify every affected root.

**Prefer explicit uncertainty even over a simpler success path.** Preserve the difference between “idle”, “busy”, and “could not check”. A policy may permit progress after a failed read. Keeping the failure visible lets the steering and recovery rules make different decisions from the same evidence.

**Prefer a readable request path even over architectural uniformity.** Keep a straightforward call and return when no competing event can change the outcome. Introduce an event where a decision must survive a wait, a hand-off, or a retry. A contributor should not need to follow a chain of callbacks to find the next ordinary step.

**Prefer a testable rule even over a reusable abstraction.** Name the condition in bridge terms first. `ReportOwed` and `SteerAccepted` tell a reviewer what changed. A generic `Activity` event is sufficient only when every source has the same consequence. Extract a common mechanism after two uses agree on ownership, expiry, and failure behaviour.

## Structure

### The request handler

Keep [runPrompt](../../internal/bridge/bridge.go) as the narrative of a request. Prepare the prompt, arrange hand-off, register its work, post it, wait for a decision, finish the output, and return the answer. Registration precedes the POST because an event can arrive before the HTTP response.

The handler owns its return value and request lifetime. It can wait for a decision without preventing events from reaching the machine. It must still resolve its own request after replacement, even though it has lost authority over the session. Deferred cleanup releases resources the handler owns. It cannot infer that the session still belongs to it.

### The decision core

Start with a small, unexported Go type in `internal/bridge`. Give it typed inputs and explicit outcomes. Its methods may mutate state they exclusively own. Determinism does not require copying an entire conversation for each event.

Keep the [existing phases](../../internal/bridge/turn.go): `idle`, `external`, `running`, `held`, `cancelling`, `answering`, and `closed`. Use a phase for a change in what the session allows. Keep independent facts such as stream freshness, deletion in progress, and pending asks separate. A session can be both held and stale. Encoding every combination as a phase would obscure the rules.

Keep the evidence as small as the decision permits. The [subagent tracker](../../internal/subagent/work.go) already understands report obligations. The [run matcher](../../internal/bridge/run.go) already understands run and message IDs. Give the core the changes it needs from these components. Avoid maintaining a second child tree or replaying raw SSE inside the turn machine.

The core performs no I/O, reads no clock, starts no goroutines, and invokes no caller-supplied callbacks. Timers arrive as identified inputs. Outcomes describe decisions such as waiting for a report, requesting a busy check, or committing an answer. Include a reason when rejecting a stale result or waiting on a condition. Diagnostics can then explain the decision without participating in it.

### The coordinator

The coordinator gives competing transitions a definite order. Start with a short mutex-backed operation. One owner means one route for changing the decision, regardless of which goroutine calls it. A dedicated goroutine is optional.

For the first implementation, use the workspace's existing translation boundary for changes that must stay ordered with visible updates. Keep session-only operations under `session.mu` where possible. Follow the [lock order](../architecture.md#lock-order): enter `trMu` before `session.mu`, never acquire `park.mu` under `trMu`, and never call the tracker while holding the leaf `session.mu`.

That arrangement works only if every relevant change participates. For example, register an unresolved lookup with the coordinator before parking its first event, then retire the registration after the last event has been applied. Keep queue storage under `park.mu`. A failed lookup, a discarded event, and shutdown must also release the registration. Define who owns a registration when more events arrive during the drain.

Before adopting this boundary, trace each producer through live dispatch, replay, catch-up, steering, hand-off, and teardown. A check of several independently locked snapshots leaves a gap between the last read and the decision. If a producer cannot participate without reversing the lock order, change the ownership boundary. A workspace event loop is a reasonable fallback. Adding another lock around the reader alone cannot close that gap.

### The effect runner

Separate reserving an action's place from doing the work. Under the ordering boundary, record the decision and reserve any ordered output. Release the locks before starting HTTP calls, waiting for timers, flushing output, or invoking cancellation functions. Preserve the [sender's FIFO](../../internal/bridge/sender.go) for updates that must reach the editor in order.

This is the useful part of the [etcd Raft design](https://github.com/etcd-io/raft/blob/main/README.md): a deterministic core tells its caller what work is due, and the integration contract says which work must precede other work. The bridge needs neither consensus nor a durable event log.

An effect carries the identity of its owner and the values it needs. Copy mutable collections before handing them to a worker. For an update that intentionally renders the latest value at write time, make that choice explicit. A late-bound mode update and a final tool result have different meanings.

Every worker needs an owner, a stopping condition, and a rule for late completion. A timeout ends the caller's wait. It does not prove that a remote operation failed or that a worker stopped. Retry a read when policy allows it. Never repeat a side effect solely because its acknowledgement was lost.

## A worked decision

Consider the normal path after a prompt's own run has ended. The root and held children appear idle, no report is owed, and no unresolved lookup could hide relevant work. The quiet interval expires, and every steer already submitted has an answer. The coordinator can now request a busy check.

### Identify the observation

The check belongs to one session instance, one prompt, and one version of its work. If two attempts can overlap at the same version, distinguish the attempts too. Reuse an existing identity where its lifetime matches. A session ID alone can survive a detach and reattach, and a prompt generation alone survives a change in its work.

Suppose prompt 7 starts a check at work revision 12. A child starts and finishes before the reply returns. The work can look idle again, yet the quiet interval was interrupted. Recording that change lets the machine reject the old result even when the visible counts return to their original values.

Advance the revision for changes that invalidate the observation: relevant runs, reports, steer admission, and the start or end of a lookup that could hide work. Invalidate outstanding observations on a stream gap. Leave unrelated title changes and duplicate snapshots alone. Otherwise a busy workspace could prevent an idle prompt from ever answering.

### Commit the answer

The **commit point** is the step at which the bridge stops admitting ordinary work to this prompt. The machine validates the observation and commits under the same coordination that admits competing work. No HTTP call occurs during this step.

| Evidence at the decision | Outcome |
| --- | --- |
| Session closed or prompt replaced | Discard the result. Leave the current session and its child calls alone. |
| Cancellation already won | Continue cancellation under its own policy. |
| Attempt superseded or work changed | Discard the observation. Re-evaluate the current obligations and quiet interval. |
| Crush reports busy | Keep waiting and arrange another check after the quiet interval. |
| A read failed | Apply the existing [failed-read and steering rules](../../internal/bridge/hold.go). Preserve the uncertainty in the outcome. |
| Current observation permits completion | Close steering, enter `answering`, freeze the result, and claim the child calls this prompt must finish. |

A committed decision authorises one finalisation. Reserve the final updates before allowing later events to overtake them. Then let the handler wait for the sender's barrier outside the locks. A failed write, disconnect, or expired wait can prevent delivery. The barrier establishes local ordering; it cannot certify what the editor displayed.

The boundary has observable consequences. A child admitted before the commit must affect the decision. Ordinary child output admitted afterwards cannot extend the answer. A permission request that still needs an answer follows the existing exception in the [turn policy](../architecture.md). The state machine must preserve that distinction.

### Handle other endings

Cancellation, replacement, a rejected POST, stream loss, and a configured hold limit have different evidence and cleanup rules. Share the mechanics of finalisation only after deciding which actions the ending permits. For example, a refused POST gives the prompt no authority to fail an earlier turn's open child calls.

A cancellation must stop new steers and allow the existing bounded wait for submissions in flight before starting the cancellation grace period. A replacement can end the old request while its subagents continue. A closed session cannot reopen because a timer fired. Keep these cases explicit beside the normal decision. The [steering](../adr/0024-steer-a-running-turn.md) and [deletion](../adr/0026-delete-sessions.md) decisions remain authoritative.

## Reasoning about changes

For each change, write down the editor-visible promise and a short history that could break it. Identify the last component that knows the required order. Then name the decision that consumes that evidence, the event that could invalidate it, and the work that can safely happen afterwards.

For example, “an old prompt cannot fail a new prompt's tool call” leads to a concrete history. Pause the old handler, let the replacement open a call, then resume the old handler. Checking identity only when changing phase leaves the collection of open calls unprotected. Make claiming those calls part of the same ownership decision, or record their owner when they open. The right choice depends on whether calls legitimately survive hand-off.

Review **safety** and **progress** separately. Safety asks what must never happen, such as a second finalisation or a stale result changing the current turn. Progress asks what can wake a waiting prompt, who supplies that signal, and what happens if it never arrives. A deliberate wait for an editor's answer differs from a missing wake-up. The default subagent hold has no overall deadline, so a blanket promise of bounded completion would be misleading.

## Implementation sequence

1. **Characterise the boundaries.** Add controlled tests for late child cleanup and new work during a busy check. Force both event orders. Record which behaviours already hold and distinguish any defect fix from a behaviour-preserving refactor.
2. **Extract one decision.** Move normal hold completion behind a typed transition. Keep the existing tracker, input sequencers, sender, and request handler. Test the transition with values and inspect the requested effects directly.
3. **Connect every producer.** Route invalidation and admission through the chosen owner. Demonstrate that no accepted event can slip between validation and commit. Remove the superseded checks so there is one authoritative path.
4. **Exercise exceptional paths.** Add cancellation, replacement, reconnect, deletion, and shutdown one at a time. Preserve their distinct policies. Stop expanding the machine when the remaining logic has no competing decision to coordinate.

## Completion criteria

A contributor can read the normal prompt path from top to bottom. The transition that authorises an answer fits in one reviewable operation. A search for writers of the phase, completion evidence, and finalisation claim leads to that owner. The core can be exercised without an editor, a server, a goroutine, or elapsed wall time.

A test can replay a sequence of observations and compare the decisions and effects after each step. Include duplicate events, a late timer, a failed check, and work that starts and ends during a check. Verify that unrelated activity cannot postpone an eligible answer indefinitely. Use explicit gates in integration tests to control which side of the commit an event reaches.

The existing [hand-off](../../internal/bridge/turn_internal_test.go), [answer ordering](../../internal/bridge/answer_test.go), [steering](../../internal/bridge/steer_test.go), and [reconnect](../../internal/bridge/reconnect_test.go) suites remain the behavioural baseline. Run the race detector alongside those tests. Verify the implementation against a running Crush server before treating the protocol behaviour as preserved.

The final review should be able to explain a disputed answer from its evidence: which prompt owned the decision, what work was outstanding, which observation was accepted or rejected, and what the bridge owed the editor next. If the explanation depends on one goroutine usually running faster than another, the design is unfinished.
