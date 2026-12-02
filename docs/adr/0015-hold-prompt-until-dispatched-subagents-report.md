# 15. Hold the prompt until the subagent work it started has reported

- **Status**: Proposed
- **Date**: 2026-12-02

## Context

Detail and evidence for every point below are in the turn-policy spike, [`docs/research/acp-subagents-background/08-turn-policy-spike.md`](../research/acp-subagents-background/08-turn-policy-spike.md) (issue #113), cited here as "08".

**Crush starts parent turns on its own.** In Crush v0.103.0, `agent_dispatch` starts a subagent in a child session and returns at once, so the parent's turn ends before the child works. When the child finishes, Crush posts a `user` message with a `sub_agent_report` part into the parent, and that starts a parent turn no client prompted (08 Q1, Q2; 07 finding 4). An `agentic_fetch` still running after 60 s moves to the background and reports the same way, to whichever session called it, the root or a write-access child (08 Q2). A denied, erroring, stopped or cancelled child still reports; of these four, only a denied or erroring child's report starts a turn (08 Q3). Cancelling the parent leaves its children running (Crush `coordinator.go` L1670–1681; 08 Q4). A child waiting on a permission waits indefinitely (08 Q5). In the first Crush release after v0.104.0 (the change is on `main`), a finished background shell reports the same way, as a `sub_agent_report` with a `job` field (Crush #4387; 08 Q7).

**The bridge ends a prompt too early.** It answers `session/prompt` on the first assistant `finish` it sees and forwards later parent events to the editor out of turn. When the user prompts during a one-step report turn, Crush queues the prompt and the bridge ends it on the report turn's `finish`; the reply then arrives out of turn and Paseo shows the user's message twice (08 Q6, recorded live). Crush's `run_id` on `POST /agent` prevents this: a prompt with one is never folded into another turn, and its `run_complete` carries the ID (Crush `proto.go` L105–118; 08 Q6). That fix is #119.

**Clients differ.** acpx stops listening at the prompt response and closes the bridge, so the child's work and the report turn are lost and a child waiting on a permission is orphaned; a held prompt fixes it (08 Q10). Paseo 0.18.2 renders out-of-turn updates and lets the user answer an out-of-turn permission, but shows the agent idle meanwhile (08 Q8). Under a held prompt Paseo shows `running`, has no prompt timeout, and cancels the turn before sending a new message (08 Q9). Zed 1.30.2 has no prompt timeout and queues a message sent while a prompt is pending until the response; its "Send Now" cancels (Zed `crates/agent_servers/src/acp/v1.rs` L1676–1690, `docs/src/ai/agent-panel.md` L63–70; read, not run: 08 Q9).

**ACP v1 allows updates, not requests, outside a turn.** "Session updates are not limited to active prompt turns" (`docs/protocol/v1/prompt-turn.mdx` L38 at `schema-v1.35.0`, added by spec PR #2214). Sending the parent's requests, such as `session/request_permission`, after the prompt response is sanctioned only for a client that advertises `clientCapabilities.subagents` (`subagents.mdx` L404–411). Updates sent because of a `session/cancel` must precede the `cancelled` response (`prompt-turn.mdx` L663). The spec neither endorses nor discourages holding a prompt for background work (08 "The ACP spec"). Paseo and acpx do not advertise `subagents`; Zed does only behind a staff flag (04).

**Prior art splits by runtime** (08 "Prior art"):

- claude-agent-acp v0.114.0, whose runtime wakes the parent like Crush's, **holds** `session/prompt` for clients without `subagents`, so that a subagent's permission requests and the follow-up summary land inside the turn (issue #866: a subagent deadlocked on a permission request sent after the response). The hold covers only subagents the turn itself spawned or resumed, never background shells, has no time bound and no quiet period, ends on `session/cancel` (whose interrupt kills the subagents) or when the next prompt arrives (after which the subagent continues out of turn), and does not apply to clients that advertise `subagents` (PRs #870, #1262, #1603; `src/v1/acp-agent.ts` L757–825, L1815–1828, L7062–7071). It still sends some traffic out of turn: background-shell follow-ups, and a `tool_call_update` just after a `cancelled` response (recorded: 08 "Prior art").
- opencode v2.4.3, whose runtime also wakes the parent, **answers first** and streams woken turns and child permission requests afterwards, citing the v1 sentence above; children outlive a cancel (`packages/cli-rs/crates/acp/src/turn.rs` L518–540; PR #63395; recorded: 08 "Prior art"). Qwen Code and sudocode also forward woken turns out of turn, but Qwen Code denies a background agent's permission requests rather than send them (recorded: 08 "Other ACP agents").
- codex-acp v2.12.1 holds only for one vendor's legacy contract, for at most 10 minutes. With Codex's defaults a finished child starts no parent turn (an under-development Codex feature, off by default, would change that), so the case does not arise; without a subagents contract its children outlive `session/cancel` (08 "Prior art").
- goose, Gemini CLI, Cline, Mistral Vibe and fast-agent run subagents inside the turn by design (08 "Other ACP agents").

**Crush cannot make delegation synchronous for the bridge alone.** v0.103.0 offers no such option short of disabling subagents; after v0.104.0 only the first client to call `/agent/init` chooses, for every client of the workspace, and a headless coordinator has no `question` tool (08 Q7).

**The stream says when the work has finished, with care.** Each dispatched child ends each run with one `run_complete`, followed by one `sub_agent_report` on the parent: 8–27 ms later when the report starts a turn (16 reports), or queued 1.9–3.9 s behind a busy parent (4 reports). The timings come from the 23 subagent reports in the 18 traces that carry recorder timings; the pairing itself holds in all 20 traces in which a dispatched or backgrounded child's run ended, on three models (08 Q1). No event says a report is pending. The tool result that starts the work and the report that ends it carry the same `label` (08 Q1). An `agent_send` to a finished child reopens it for a new run that reports again, and its tool result says so with `"reopened": true` (08 Q1, recorded). A backgrounded `agentic_fetch` sub-session ends with its assistant `finish` and publishes no `run_complete` (Crush `agentic_fetch_tool.go` L176–187). A child woken by a report owes no report upward, and a grandchild's result stops at the child (08 Q2). REST `GET …/agent/sessions/{id}` `is_busy` is true while any of these runs, and false in the 8–27 ms gap (08 Q1). A first prototype that held on these signals kept acpx and Paseo whole and passed `TestSmoke` unchanged, but replaying the second-pass traces showed two defects in its rules. A second prototype built on the rules in the Decision below settled each of the 23 replayed traces at the end of the work its prompt started, and ran live through acpx and Paseo (dispatch, backgrounded fetch, `agent_send`, cancel, a second prompt) and `TestSmoke` (08 Q11).

## Decision

**Every prompt carries a fresh `run_id`** (#119). The prompt's own run has ended when the `run_complete` with that `run_id` arrives; its stop reason is that of the run's last assistant `finish`, or `cancelled` if the `run_complete` says so.

**For a client that does not advertise `clientCapabilities.subagents`, the bridge holds `session/prompt` until the work the prompt started has finished.** For now this is every client, since the bridge does not yet emit `subagent_update` (see the last paragraph).

*Held work.* While a prompt is held, the bridge tracks, from the SSE stream:

- the root: the ACP session's Crush session;
- held children: every session whose `parent_session_id` chain leads to the root and that was started or reopened during the hold, namely
  - an `agent_dispatch` child, recognised by its `<messageID>$$<toolCallID>` session ID naming an `agent_dispatch` call;
  - an `agentic_fetch` child whose tool result carries `"backgrounded":true`, called by the root or by a held child;
  - a child that an `agent_send` reopened during the hold (tool result `metadata` `"reopened":true`), found by its `label`. An `agent_send` folded into a child's running run (no `reopened`) adds nothing: that run's report covers it.

Children started before the prompt are not held for, as claude-agent-acp holds only for a turn's own spawns. Their reports still wake the root, and the root's own runs are held for.

*Idle.* The bridge ends the hold when all of these are true and have stayed true for 400 ms:

1. the prompt's own run has ended;
2. the root has no run in flight: an assistant message `created` on the root starts one, the root's `run_complete` ends it;
3. no held child has a run in flight: its assistant message `created` starts one; its `run_complete` ends it, or, for an `agentic_fetch` sub-session, its assistant `finish` with reason `end_turn`, `canceled` or `error`;
4. no report is owed. A debt is keyed by the calling session and the `label` in the tool result's `metadata`. Each `agent_dispatch` result, backgrounded `agentic_fetch` result and reopening `agent_send` result seen during the hold adds one; a `sub_agent_report` without a `job` field, landing in that session with that `label`, pays it. A report with no matching debt (from a child of an earlier prompt) pays nothing, and a run woken by a report adds nothing;
5. REST `GET …/agent/sessions/{id}` reports `is_busy: false` for the root and every held child. The bridge checks this once 1–4 hold, and re-arms the 400 ms period if any is busy.

It then answers with the stop reason of the root's last turn, or `cancelled`.

*Cancel.* On `session/cancel` the bridge cancels the root, as today, and sends `POST …/agent/sessions/{childID}/cancel` for every held child with a run in flight. It answers `cancelled` once the root has no run in flight (a root run ends with a `run_complete` marked `cancelled`) and each cancelled child's run has ended, or when the bridge's existing 2 s cancel grace (`cancelGrace`) expires, whichever comes first. It does not wait for the children's reports: a cancelled child reports `Stopped:` without starting a turn (08 Q3, Q4). In the second prototype's recorded cancels, with the root idle and only the child busy, the bridge answered 3.0 ms (acpx) and 8.0 ms (Paseo) after `session/cancel`, when the cancelled child's `run_complete` arrived; the child's `Stopped` report followed the answer without a turn (08 Q11). A report that raced the cancel and starts a turn afterwards is forwarded out of turn.

*A second prompt.* If a client sends `session/prompt` while one is held, the bridge answers the held prompt at once with the stop reason recorded so far, then runs and holds the new prompt. Work the first prompt started carries on, and the new prompt does not wait for it. This is claude-agent-acp's hand-off. The ACP Go SDK cancels the older prompt's context when the newer prompt registers (acp-go-sdk v0.20.0 `agent.go` L101–104), so the held prompt must answer with its recorded stop reason, not `cancelled`, when its context ends that way (08 Q11, recorded). Paseo cancels before sending and Zed queues, so neither takes this path (08 Q9).

*Children's requests and tool calls.* A held child's (and a grandchild's) permission requests go to the editor through the root session (#63); without this a held prompt deadlocks. Its tool calls are shown in the root session and reach a terminal status before the prompt is answered (#64). The bridge finds a child's root from `session` events; for an event from a session it has not seen, because the session was created before this connection subscribed (after `session/load`, say), it reads the parent from `GET …/sessions/{id}` and walks up. `GET …/agent/sessions/{id}` cannot serve: it leaves `parent_session_id` empty. Without this, a loading client drops the child's requests until a later `session` event names the parent (08 Q11, recorded).

*Lost stream.* After a resubscribe (ADR 10), the bridge rebuilds the held work before applying the idle rule, since stored messages carry no `run_complete` or `session` events:

- runs in flight, from REST `is_busy` for the root and each known held child;
- children dispatched, backgrounded or reopened in the gap, from `agent_dispatch`, `agentic_fetch` and `agent_send` tool results in stored messages, by the `$$` rule and the `label`;
- reports owed, from the `agent_dispatch`, `agentic_fetch` and `agent_send` tool results and the `sub_agent_report` parts in stored messages since the hold began, matched by label.

*Bound.* A setting bounds the hold; it is off by default. It bounds the wait after the prompt's own run has ended (as built, `--subagent-hold-limit`), so a slow reply of the prompt's own is not cut short. At the bound the prompt is answered with the stop reason so far, and later work is forwarded out of turn.

*Not held for.* Background-job reports (`job` set), a result reported into a child after that child reported (08 Q2), and reports from children started before the prompt. When they arrive outside a prompt, they are forwarded to the editor as today.

*Clients that advertise `subagents`.* A later decision will answer their prompt at the root's own end and report children with `subagent_update`, as claude-agent-acp and codex-acp do. Until then they get the hold.

## Consequences

- acpx, and any client that stops listening at the response, sees the whole of a dispatching turn, child permission requests included. For the client that prompted, every update and request arrives inside a prompt, so `TestSmoke`'s "outside a prompt" rules stay; both prototypes pass `TestSmoke` unchanged (08 Q11).
- A prompt sent during a report turn ends with its own reply, not the report turn's (#119).
- **A turn that dispatches subagents stays busy until they report, however long they work** (a recorded Paseo hold lasted 355 s until the user stopped it, 08 Q9). In Paseo, sending a message meanwhile cancels the turn and so the subagents; in Zed the message waits in the queue unless the user chooses "Send Now", which cancels. This departs from Crush's own model, where children outlive a cancel and the user talks to the parent while they work. claude-agent-acp's users raised this cost in Zed (#773) and in another client (#1262), and that adapter dropped the hold for clients that can take work after the response.
- Out-of-turn traffic does not disappear; it becomes rare:
  - another client viewing the session (after `session/load`, say) receives the held turn's later work out of turn, and also gets the child's permission requests (08 Q11);
  - background-job reports, races with a cancel, results that stop at a child, and work after the bound reach the editor out of turn. claude-agent-acp likewise sends background-shell follow-ups and work after a cancel out of turn (08 "Prior art").
- **When two clients answer the same child permission request, the first answer decides and the other is dropped without notice.** Crush resolves a request once and returns `{"resolved": false}` to every later answer (`internal/permission/permission.go` L236–266 at v0.103.0); both outcomes were recorded with two bridges on one session (08 Q11). Crush's state stays consistent, but a user who denied in one client can find the tool ran because another client allowed it first. The bridge ignores the grant response today; it should at least log a lost answer (drafted for #63 in 08).
- With no bound by default, a child waiting on an unanswered permission, or a long task, keeps the prompt busy until it is answered, finishes or is cancelled.
- A grandchild's result never reaches the root's turn: Crush delivers it to the child and relays nothing (08 Q2). The user sees it only if child sessions are shown (#64).
- **The bridge depends on Crush behaviour that is observed, not documented:**
  - `run_complete` comes only at the end of a session's queue, and once per dispatch generation;
  - one report per dispatch generation or background fetch, delivered to the caller;
  - no `run_complete` from fetch sub-sessions;
  - the `$$` child ID form;
  - the `label` (and `backgrounded`, `reopened`) in tool-result `metadata`, repeated on the report;
  - `cancelled` on a stopped child's `run_complete`;
  - REST `is_busy` covering detached children.

  A Crush change to any of these breaks the hold. Replay tests over the recorded traces guard it, `fetch-background`, `grandchild-fetch` and `agent-send` among them. The REST check turns a missed event into a delay rather than a hang. Drafts in 08 ask Crush to signal pending reports and publish `run_complete` for fetch sub-sessions.
- The work is medium-sized: the corrected tracking, the REST check, catch-up rebuild, #63, #64, and replay tests cut at `run_complete` instead of the first `finish`. With the hold on, 33 existing bridge tests that replay traces cut at `finish` must change (08 Q11).
- Clients that advertise `subagents` keep the hold until the later decision, which claude-agent-acp's users found unwelcome for such clients (#1527).
- **Alternatives**, against the evidence in 08:
  - **H, the hold alone, for every client and for good.** This Decision is H for now. As the end state it would keep the hold for clients that advertise `subagents`, which claude-agent-acp's users rejected for such clients (#1527, PR #1603). claude-agent-acp chose H for clients without `subagents` because such a client "stops listening at the prompt response" and a subagent deadlocked on a permission request sent after it (#866, `docs/air-extensions.md`); acpx is that client here (08 Q10).
  - **F, answer first and forward out of turn, for every client.** Smaller: `run_id`, #63 and relaxed `TestSmoke` rules. It keeps Crush's model, and Paseo copes apart from showing idle. v1 allows the updates, but not the child permission requests sent after the response, and acpx loses everything after the response. opencode, Qwen Code and sudocode chose it; opencode because, once every subagent ran in the background, "every subagent result was lost for ACP users", and it relies on the v1 sentence on updates outside a turn (PR #63395). Rejected because acpx is a supported client and the permission requests would rely on behaviour v1 does not sanction. It is the better choice if Paseo and Zed UX outweigh acpx.
  - **G, this hold by default, plus F with `subagent_update` for clients that advertise `subagents`.** This is the target. claude-agent-acp (PR #1603) and codex-acp both gate the out-of-turn form on the capability. Its second half is deferred because the subagents contract adds normative rules the bridge must map onto Crush (03, 05).
  - **S, synchronous delegation in Crush.** No conflict with any client, but unavailable on v0.103.0. On later versions it costs the `question` tool and applies to every client of the workspace. goose, Gemini CLI, Cline, Mistral Vibe and fast-agent are synchronous by design, not per client; goose removed its background subagents as part of retiring its legacy agent loop, not for an ACP reason (PR #12729). A Crush option to choose blocking delegation per session would reopen this (drafted in 08).
  - **B, a bound on by default.** codex-acp bounds its legacy hold at 10 minutes and then marks the children `failed`, giving no reason in its source, docs or PR #419; claude-agent-acp has no bound and relies on cancel and the next prompt to end a stuck hold. A default bound would turn long subagent work into out-of-turn traffic that acpx loses, so it is available but off.
  - **Holding for the whole session tree**, as the prototype did, rather than for the prompt's own work. Simpler, but a child from an earlier prompt would stall every later prompt. claude-agent-acp rejected it for that reason.
  - **Denying child permission requests that arrive outside a prompt**, as #866 suggested and codex-acp does before any prompt has run. The child's work would fail without the user ever being asked. Qwen Code does this for every background agent, and Kimi CLI leaves such a request waiting until the next prompt rejects it; in both recorded runs the user was never asked and the subagent's model was left to work around the refusal (08 "Other ACP agents").
