# 15. Hold the prompt until the subagents it dispatched have reported

- **Status**: Proposed
- **Date**: 2026-12-02

## Context

Crush's `agent_dispatch` starts a subagent in a child session and returns at once, so the parent's turn ends before the child works. When the child finishes, Crush posts its report into the parent as a `user` message with a `sub_agent_report` part, and that starts a parent turn no client prompted. Cancelling the parent leaves its children running. On Crush after v0.104.0 a finished background shell reports the same way.

The bridge ends a `session/prompt` on the first assistant `finish` it sees, and forwards later parent events to the editor out of turn. The spike in [`docs/research/acp-subagents-background/08-turn-policy-spike.md`](../research/acp-subagents-background/08-turn-policy-spike.md) (issue #113) recorded what follows:

- acpx stops listening at the prompt response, so it loses the child's work and the report turn; a held prompt fixes it.
- Paseo 0.18.2 renders out-of-turn updates and lets the user answer an out-of-turn permission, but shows the agent idle meanwhile. It holds a prompt for minutes without a timeout, and cancels the running turn when the user sends another message.
- A user prompt that arrives during a one-step report turn is queued behind it, and the bridge ends the user's prompt on the report turn's `finish`. Crush's `run_id` on `POST /agent` prevents this: a prompt with one is never folded into another turn, and its `run_complete` carries the ID.
- ACP v1 sanctions parent updates after the prompt response only for clients that advertise `clientCapabilities.subagents`. Paseo and acpx do not; Zed does only behind a staff flag.
- Crush v0.103.0 offers no way to keep subagents synchronous in a server session short of disabling them. Crush after v0.104.0 lets the first client to call `/agent/init` choose a headless coordinator with the blocking `agent` tool, for every client of the workspace and without the `question` tool.
- The stream carries what is needed to tell when the session tree is idle: each detached child ends with one `run_complete`, and each such end is followed by one `sub_agent_report` on the parent, whether or not it starts a turn.

## Decision

The bridge sends a fresh `run_id` with every prompt and treats the matching `run_complete` as the end of the prompt's own run.

For a client that does not advertise `clientCapabilities.subagents`, the bridge holds `session/prompt` open until the session tree is idle:

- the prompt's own run has completed;
- the parent has no run in flight;
- no child dispatched from the parent (or moved to the background by `agentic_fetch`) is running;
- every finished child's report has arrived;
- and this has held for a short quiet period.

The prompt then answers with the stop reason of the last parent turn, or `cancelled` if the user cancelled.

- The bridge learns of children from `session` events with `parent_session_id`, and tells dispatched children from inline ones by the `<messageID>$$<toolCallID>` session ID and the tool that call ran.
- `session/cancel` on the parent also cancels each running child (`POST …/agent/sessions/{childID}/cancel`).
- A child's permission requests go to the editor through the parent session (#63). Without this a held prompt deadlocks.
- A child's tool calls are shown in the parent session and finish with their real status before the prompt ends (#64).
- After a resubscribe (ADR 10), the bridge rebuilds the tree from Crush's REST `is_busy` and the parent's stored messages, since stored messages carry no `run_complete`.
- The hold may be bounded by a setting, off by default. At the bound the prompt ends and later work is forwarded as below.
- Background-shell reports are not held for.

Work that still arrives after a prompt ends is forwarded to the editor as today: a background-shell report, a report that races a cancel, or work after the bound.

For a client that advertises `clientCapabilities.subagents`, a later decision will answer the prompt at the parent's own end and report children with `subagent_update`.

## Consequences

- acpx and other clients that stop listening at the response see the whole of a dispatching turn. All of a turn's content and permission requests arrive inside a prompt, so `TestSmoke`'s "outside a prompt" rules stay as they are.
- A turn that dispatches subagents stays busy until they all report, which may be long. In Paseo, sending a message meanwhile cancels the turn and so the subagents, which departs from Crush's own model, where children outlive a cancel.
- A prompt sent during a report turn ends with its own reply, not the report turn's.
- The bridge depends on Crush behaviour that is observed, not documented: `run_complete` only at the end of a session's queue, one report per child, the child ID form, `cancelled` on a stopped child's `run_complete`. A Crush change to any of these breaks the hold. Replay tests over the recorded traces guard it.
- Test traces must be cut at `run_complete`, not at the first `finish`.
- Background-shell reports on Crush after v0.104.0, and reports that race a cancel, still reach the editor out of turn.
- Clients that advertise `subagents` keep today's behaviour until the later decision.
- Alternatives considered:
  - Forwarding out of turn for every client: smaller, and Paseo copes, but acpx loses the work, and ACP v1 does not sanction it.
  - Making Crush delegation synchronous: not available on v0.103.0, and on later versions it costs the `question` tool and applies to every client of the workspace. A Crush feature to choose blocking delegation per session would revisit this.
