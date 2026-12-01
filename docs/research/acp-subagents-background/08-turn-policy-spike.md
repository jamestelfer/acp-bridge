# Spike: evidence for a subagent turn policy (#113)

Status: findings for the owner's decision on [#62](https://github.com/jamestelfer/crush-acp-bridge/issues/62). Recorded 2026-12-02. The draft decision is [ADR 15](../../adr/0015-hold-prompt-until-dispatched-subagents-report.md), status Proposed.

Marks, as in 03 and 07: **Confirmed** means a recorded trace or wire log shows it, backed by the pinned source where cited. **Inferred** means it follows from confirmed behaviour or source, but no run showed it. **Unverified** means it was not checked, or only read in code.

## Versions and set-up

| Component | Version | Notes |
|---|---|---|
| Crush | v0.103.0 (`mise.toml`), `crush server --debug` on `http://127.0.0.1:8494` | All v0.103.0 traces |
| Crush `main` | [`19a00228`](https://github.com/charmbracelet/crush/tree/19a00228767e5a9a52b242100e2d3de1fe5ea0cc) (2026-12-01), built locally, separate `CRUSH_GLOBAL_DATA`/`CRUSH_GLOBAL_CONFIG` | Traces prefixed `main-` |
| Model | `vertexai/gemini-3.1-pro-preview`, Crush's default for these projects | Subagents ran on the same model |
| Bridge | `0.1.1+dev.4a4ec52` (`origin/main`), and the hold prototype on [`spike/113-hold-prototype`](#q11-the-hold-prototype) | |
| Paseo | 0.18.2 daemon and CLI (provider SDK `@agentclientprotocol/sdk` 0.17.1), run as a second daemon with `--home /tmp/spk/paseo-home`, so the owner's daemon was untouched | Wire logs through the `docs/paseo.md` wrapper |
| acpx | 0.22.0 (`justfile`) | |
| Zed | not run | The spike host is a headless Raspberry Pi; see Q9 |

Traces are in [`traces/`](traces/). Each `NAME.sse` was recorded with `scripts/record-trace`, `RECORD_SETTLE=1`, and the new instrumentation (`RECORD_TIMES=1`, `RECORD_POLL=0.5`), so each has a `NAME.sse.times` file: seconds since start, the 1-based `data:` line number used below as "event N", the event type, session and a summary, plus rows for REST polls of `is_busy` and queued prompts, and for triggered actions. Client wire logs are in `traces/paseo/` and `traces/acpx/`: one JSON line per message, `{"t": unix seconds, "msg": …}`, `.in` from the client and `.out` from the bridge.

`scripts/record-trace` gained, for this spike: `RECORD_TIMES`, `RECORD_POLL`, `RECORD_CHILD_ACTION` (including `none`, which leaves a request unanswered), `RECORD_ON` triggers (`child_start`, `child_tool`, `child_finish`, `report`, `root_finish`, each with a delay, firing `prompt:…`, `cancel_root`, `cancel_child` or `cancel_children`), `RECORD_RUN_ID` and `RECORD_INIT`. `docs/testing.md` documents them.

## Answers

### Crush

#### Q1. Gap between a child's end and its report: **Confirmed, a window of 8–27 ms; no "report pending" event**

- Between a child's `run_complete` and the parent `user` message carrying `sub_agent_report`, every known session looks idle on the stream. Measured from `.times` (recorder receive times) across 12 traces: **8–27 ms** when the report starts a turn, **1 ms** when it is recorded without one. For example `two-children.sse`: child b `run_complete` event 65 at 20.869 s, report event 67 at 20.888 s.
- In that window the parent emits a `session` `updated` event (event 66 above; also `child-denied.sse` 38, `nested.sse` 46, `child-cancelled.sse` 39). It comes from `rollUpDispatchCost` saving the parent's cost ([agent_dispatch.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/agent_dispatch.go) `runDispatched`, which runs `untrack()`, the roll-up, `settle` and then the report). It appears only when the child cost something, so it is a hint, not a signal (Inferred).
- No event says "a report is pending". The REST `GET …/agent/sessions/{id}/prompts/queued` count shows a report queued behind a busy parent (`two-children.sse.times`, poll at 21.268 s: `queued 1`), but nothing shows a report about to start on an idle parent.
- `is_busy` on `session` events was `false` in every event of every trace, as 07 finding 5 found. REST `GET …/agent/sessions/{id}` `is_busy` does track runs: true for a child from its first message, true for the parent during each run, and false in the 8–27 ms gap (the 500 ms poll never caught the gap, and the source releases the child before the report: `untrack()` precedes `reportDispatchResult`).
- **What the bridge can use instead (Confirmed in 12 traces):** each detached child ends with exactly one `run_complete` for its session, and each such end is followed by exactly one `sub_agent_report` message on the parent, with or without a turn. A bridge that counts "children finished" against "reports seen" knows a report is owed, with no timing assumption. A child's `run_complete` with `"cancelled": true` (stopped or cancelled) is followed by a report that starts no turn (`agent-stop.sse` 29→31, `child-cancelled.sse` 38→40, `parent-then-child-cancelled.sse` 47→49).
- `agent_finished` and `run_complete` differ. `agent_finished` is sent at the end of every parent turn; `run_complete` only when the session's queue is empty, so one parent "run" can span several turns (`two-children.sse`: report turn 1 ends with `finish` event 80 and `agent_finished` 81, the queued report starts at 82, and the only `run_complete` is 90). Children send `run_complete` but no `agent_finished` (all traces). Source: `sessionAgent.Run` in [agent.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/agent.go) L1430–1530 sets `skipRunComplete` when it hands off to a queued call.
- A parent cancel produces `run_complete` with `"cancelled": true` and a `canceled` finish, but **no `agent_finished`** (`parent-cancelled.sse` events 40–41).

#### Q2. Several and nested children: **Confirmed: one report and one turn each; no grandchildren through dispatch**

- Two children dispatched in one message (`two-children.sse`) each sent their own report. The first (event 67) started a report turn. The second child finished 0.37 s later (event 73), while that turn ran; its report was queued (`queued 1` at 21.268 s) and ran as a **separate** report turn after the first ended (event 82), not folded into it, because the first turn had no further step to fold into. Reports fold only into a step boundary of a turn in progress (`drainQueueForStep`, agent.go L483–520). So reports are not batched, but can fold into a multi-step turn (see Q6).
- A child cannot dispatch a grandchild. Asked to, the child replied `NO_DISPATCH_TOOL` and listed its tools (`nested.sse` event 45, report event 47): no `agent`, `agent_dispatch` or `agent_*` tool, matching `effectiveToolNames` (`isSubAgent ||` for every delegation tool, [coordinator.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/coordinator.go) L1070–1088).
- **But a child has `agentic_fetch`** (same list). `agentic_fetch` creates its own sub-session and, in an interactive coordinator, moves to the background after 60 s and reports later (`runSubAgentMaybeBackground`). Where a grandchild's report goes (the child, presumably, as `params.SessionID` is the caller's session) and its session ID form were **not recorded** (Unverified): a child would have to run a fetch longer than 60 s.

#### Q3. A child that fails, is denied or is stopped: **Confirmed for denied, stopped and cancelled; Inferred for an erroring child**

| Case | Trace | Report | Report turn |
|---|---|---|---|
| Child's permission denied | `child-denied.sse` | Yes, event 39: `{"output":"Subagent completed but produced no text output.","failed":true}`. The child ended its run straight after the denial (events 33–37, `run_complete` text `""`) | **Yes** (events 40–76). The parent then wrote the file itself, asking the root's permission (event 62) |
| `agent_stop` | `agent-stop.sse` | Yes, event 31: `{"output":"Stopped: User requested to stop the subagent immediately..","failed":true}`, recorded during the parent's own turn, before the `agent_stop` tool result (32) | **No** |
| `POST …/agent/sessions/{childID}/cancel` from outside | `child-cancelled.sse` | Yes, event 40: `"Stopped: cancelled by the user."` | **No**: the trace ends at the report |
| Child errors (provider failure) | not recorded | — | — |

- External cancel is treated as a stop: `runDispatched` settles with a stop reason, and a stopped child's outcome is recorded with `recordDispatchReport`, "without starting a turn over it" (agent_dispatch.go L482–515).
- **Erroring child: Inferred** from source. `reportDispatchResult` reports `Subagent failed: <err>` with `failed: true` through `runReport`, which starts a turn, as for a denied child. Two attempts to make a child fail did not produce a failure: a model override to `gemini-4-argon` ran normally, and a project `crush.json` provider pointing at a failing local endpoint was refused as "not available" (`child-error.sse`, a refused dispatch).

#### Q4. Cancelling the parent while a child runs: **Confirmed**

- `parent-cancelled.sse`: the parent was cancelled (action at 15.18 s; `run_complete` `cancelled: true`, event 40; `canceled` finish, 41) while its child slept in `bash`. The child carried on, finished its write (events 42–62) and reported at 42.09 s (event 65). The report started a parent turn (events 66–88), 27 s after the cancel. This confirms `coordinator.go` L1670–1681.
- `parent-then-child-cancelled.sse`: cancelling the child 5 s after the parent stopped it at once (`canceled` finish event 46, `run_complete` `cancelled: true` 47). It still reported, `Stopped: cancelled by the user.` (49), and **no turn** followed.
- A cancelled child therefore reports, but its report starts no turn.

#### Q5. A child waiting on a permission: **Confirmed: no timeout seen in 12 minutes; the request itself marks the wait**

- `child-permission-unanswered.sse` (`RECORD_CHILD_ACTION=none`): the child's `permission_request` arrived at 9.86 s (event 34). Nothing followed for the next 600 s, when the recorder's settle deadline expired; REST `is_busy` for the child stayed `true` throughout.
- About 2 minutes later the child was cancelled from outside (`child-permission-unanswered-cancel.sse`): the request resolved with `permission_notification` `"cancelled": true`, then `run_complete` `cancelled: true` and a `Stopped:` report with no turn.
- Source agrees: `permissionService.Request` blocks on the answer or the context, with no timer ([permission.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/permission/permission.go) L384–410).
- **`requires_action` can be derived:** a child is waiting from its `permission_request` until a `permission_notification` for the same tool call with `granted`, `denied` or `cancelled` set (every permission in the traces follows that pattern). Question batches have the same shape but are interactive-only, and children have no `question` tool (Q2's tool list).

#### Q6. Turn collision: **Confirmed; `run_id` separates the turns**

| Trace | When the user prompted | What Crush did | Finishes |
|---|---|---|---|
| `collide-report-turn.sse` | 0.3 s into a one-step report turn | Queued it (`queued 1`), then ran it as its own turn after the report turn | Report turn: `finish` 56 + `agent_finished` 57, **no `run_complete`**. User's turn: `run_complete` `BANANA` 64 |
| `collide-report-fold.sse` | 3 s into a report turn that ran `bash` | **Folded** it into the report turn at the next step: the user message (event 60) lands after the tool result | One `run_complete`, text `reported\nBANANA` (64) |
| `collide-child-running.sse` | While the child slept, before any report | Started a normal turn at once (40–48); the child's report later started its own turn (72–81) | Two separate runs |
| `collide-report-turn-runid.sse` | As the first row, with `run_id` | As the first row | User's turn: `run_complete` with `run_id` (59) |
| `collide-report-fold-runid.sse` | As the second row, with `run_id` | **Not folded**: the report turn finished (65, 66) and the prompt ran as its own turn | `run_complete` with `run_id` and text `BANANA` (71) |

- Through the bridge today the first row is a bug, **Confirmed live with Paseo** (`traces/paseo/collide-single-step.*`): the user's `session/prompt` (id 3, sent at 19.25 s) returned `end_turn` at 20.67 s on the report turn's finish; then the bridge sent the user's own text back as a `user_message_chunk` (the echo check had been cleared when the prompt returned) and the reply `BANANA` out of turn, at 25.01 s. Paseo's timeline shows the user message twice.
- The second row is handled by today's bridge, by luck: one finish ends both (`traces/paseo/collide-fold.*`, prompt id 3 returned with `reported\nBANANA`).
- **Crush already offers the fix.** `POST …/agent` takes `run_id` ([proto.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/proto/proto.go) L105–118: "the only safe correlator when the caller's prompt was queued behind a busy session"). A prompt with a `run_id` is never folded into another turn (`drainQueueForStep` keeps RunID-bearing calls) and its `run_complete` carries the ID. The bridge sends no `run_id` today (`internal/crush/client.go` `agentMessage`). Whatever the policy, the bridge should send one and end its prompt on the matching `run_complete`.

#### Q7. Making subagents synchronous (S): **Confirmed: not possible on v0.103.0 without losing subagents; possible on `main` at a cost**

- **v0.103.0.** The workspace's coordinator is interactive whenever the server builds it (`app.New` → `InitCoderAgent`, [app.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/app/app.go) L266). `default-tools.sse` lists `agent_dispatch`, `agent_send`, `agent_status`, `agent_stop`, `agentic_fetch` and `question`, and no `agent`. `POST …/agent/init` cannot replace an existing coordinator ([backend/agent.go](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/backend/agent.go) `initAgent`). The only lever is config: `options.disabled_tools` in the project's `crush.json` removes the dispatch tools (`disabled-dispatch.sse`: no `agent_*` tools, still no `agent`), which removes subagents altogether. `agentic_fetch` stays and can still detach after 60 s and report. The list comes from the model's own answer, backed by the source of `effectiveToolNames` and `resolveAllowedTools`.
- **Crush `main` (unreleased).** Two changes matter.
  - [#4390](https://github.com/charmbracelet/crush/pull/4390) stops building the coordinator when a workspace opens. A client must `POST …/agent/init`; until one does, `POST …/agent` fails `400 agent coordinator not initialized` (seen when recording against `main`). **The bridge never calls `/agent/init`, so it will fail on the first Crush release that includes #4390.** The first client to init decides interactivity for every client of the workspace, and the coordinator is never replaced ([backend/agent.go at main](https://github.com/charmbracelet/crush/blob/19a00228767e5a9a52b242100e2d3de1fe5ea0cc/internal/backend/agent.go) L182–227).
  - With `interactive: false` the coordinator offers the blocking `agent` tool and no dispatch tools (`main-headless-tools.sse`), and `agent` and `agentic_fetch` run inline with no 60 s hand-off (`agent_background.go`: `if !c.interactive { return c.runSubAgent(ctx, params) }`). `main-headless-agent.sse`: the child ran, asked a permission (event 20), and returned as a tool result (event 34) inside the one parent run (`run_complete` 42). No report turn.
  - [#4453](https://github.com/charmbracelet/crush/pull/4453) adds `options.disable_subagents`, which removes `agent`, the `agent_*` tools and `agentic_fetch` (`main-disable-subagents.sse`).
- **What S loses**, on `main` with a headless init: `agent_send` follow-ups, `agent_status` and `agent_stop` (gone); the parent cannot work while children run, though several `agent` calls in one message still run in parallel (tool description); the `question` tool (interactive-only), so the bridge's elicitation and chat-fallback paths go unused; and background-job reports (below). It also changes the coordinator for every client of the workspace, the TUI included, and it only works if the bridge is first to init a workspace.
- **Background jobs wake turns on `main`.** [#4387](https://github.com/charmbracelet/crush/pull/4387) reports a finished background shell to its session as a `sub_agent_report` with a `job` field, which starts a turn, for interactive coordinators only. `main-background-bash-report.sse`: the parent ended (`run_complete` `started`, event 20); 12 s later a `sub_agent_report` with `"job":"001"` (event 24) started a turn (`run_complete` event 32). So any policy that holds turns must decide what to do about jobs: a job can be a server that never exits.
- A Crush change that would make S clean is drafted under [Draft upstream issues](#draft-upstream-crush-issues).

### Clients

#### Q8. Paseo, observed: **Confirmed: out-of-turn updates render, the permission can be answered; status shows idle; collisions misbehave**

`traces/paseo/out-of-turn-permission.*` (Paseo 0.18.2, today's bridge): the prompt returned `end_turn` at 15.66 s. The report turn's `tool_call` arrived at 25.45 s and `session/request_permission` at 25.58 s, both out of turn.

- **Rendered.** `paseo logs` shows the report turn's thought, the `[Shell] echo reported > reported.txt` tool call and the final text `reported` (`out-of-turn-permission.timeline.txt`).
- **The permission was answerable.** It appeared in `paseo permit ls` and `paseo permit allow` answered it 51 s later (`allow_once`, response at 76.52 s); the command ran and `reported.txt` was created.
- **But Paseo showed the agent `idle` throughout**, so nothing tells the user work is running, and `paseo wait` or a "done" notification fires at the first response.
- **A new prompt during out-of-turn work** behaves as Q6: a prompt during a multi-step report turn folded correctly (`collide-fold.*`); one during a one-step report turn returned early, duplicated the user message and delivered the answer out of turn (`collide-single-step.*`).
- **Child permissions never reach Paseo** with today's bridge (07 finding 7, #63), so a write subagent still stalls under F.

#### Q9. Paseo and Zed under a long held prompt: **Confirmed for Paseo; Unverified for Zed**

With the hold prototype:

- **No timeout.** `traces/paseo/hold-long-stop.*`: the prompt was held 355 s, and Paseo reported `running` at every 15 s check (`hold-long-stop.status.txt`). Paseo's ACP provider has timeouts only for initialize, probes, import and close, none for `session/prompt` (`acp-agent.js` in the installed 0.18.2, L175–184).
- **Cancel, end to end.** `paseo stop` sent `session/cancel` at 355.60 s; the bridge cancelled the parent and the busy child, and answered `cancelled` at 356.00 s. The child's `bash` never finished and `notes.txt` was never written.
- **The composer is not blocked, but sending interrupts.** `traces/paseo/hold-send-while-running.*`: `paseo send` during a held prompt made Paseo send `session/cancel` (89.05 s), wait for `cancelled` (89.45 s) and then send the new prompt. With the prototype that cancel also stopped the child, whose `Stopped` report the model then saw ("child reported … BANANA"). **Under H a Paseo user cannot talk to the parent while its subagents run without stopping them.**
- **Zed: Unverified.** The spike host is a headless Raspberry Pi; Zed was not run. 04 found no turn gate in Zed's update path (Inferred), and nothing about a prompt timeout was checked.

#### Q10. acpx: **Confirmed: a held prompt keeps acpx attached and fixes 07 finding 8**

- Hold (`traces/acpx/hold.*`): acpx stayed attached for 41 s, answered both child permission requests through the root session (11.90 s and 34.66 s), received the report turn's text `child reported`, and printed `[done] end_turn`; `notes.txt` was written.
- Without hold (`traces/acpx/forward.*`, today's bridge): `[done] end_turn` after 19.5 s at `dispatched`; acpx exited, which closed the bridge, and `notes.txt` was never written. The child was left in Crush waiting on a permission no client could answer (Q5).
- Cancel (`traces/acpx/hold-cancel.*`): SIGINT made acpx send `session/cancel` at 23.99 s; the prototype answered `cancelled` at 24.39 s, the child's session ended `canceled` and its `Stopped` report was recorded without a turn.

### Bridge

#### Q11. The hold prototype: **Confirmed against 8 traces, acpx and Paseo**

Branch [`spike/113-hold-prototype`](https://github.com/jamestelfer/crush-acp-bridge/tree/spike/113-hold-prototype), one commit on `origin/main`, **local only and never to be merged** (pushing it needs the owner's go-ahead). It adds `internal/bridge/hold.go` (about 300 lines), about 40 lines in `bridge.go` and `crush/client.go`, and `internal/bridge/spike_hold_test.go`. `CRUSH_ACP_HOLD=0` turns the hold off; `CRUSH_ACP_HOLD_MAX` bounds it (option B).

**Where `session.end` has to change.** `forward`'s `TurnEnded` case calls `s.end(turnEndOf(u))` on the first `finish`. The prototype records the stop reason there and does not end the turn; a quiet timer ends it instead once the tree is idle. Turn failures (`turnEndOf` returning an error) still end at once. `Prompt` generates a `run_id`, sends it with the prompt, and starts holding; `Cancel` also cancels the root's busy detached children.

**When the tree is idle**, all of:

1. the prompt's own `run_complete` (matched by `run_id`) has arrived;
2. the root has no run in flight: an `assistant` message `created` sets it busy, the root's `run_complete` clears it;
3. no detached child is busy: a child's `assistant` `created` sets it busy, its `run_complete` clears it;
4. no report is owed: a detached child's `run_complete` adds one, a `sub_agent_report` on the root (without `job`) removes one;
5. all of the above have held for 400 ms (`holdQuiet`; the gap in Q1 is under 30 ms).

**Child discovery.** From `session` events with `parent_session_id`, walked up to the ACP session. A child is *detached* when its ID's `$$<toolCallID>` suffix names an `agent_dispatch` call seen in the root, or when the root's tool result for that call carries `"backgrounded":true` (`agentic_fetch`). An inline `agentic_fetch` child is not detached and owes no report. `GET …/sessions` cannot be used (07 finding 6).

**Child permissions** go to the editor through the root session, with the tool-call ID prefixed by the child session ID. Without that the hold deadlocks: a child waiting on a request nobody can answer never ends (Q5). So **H depends on #63**.

**Results.**

- Replays (`TestSpikeHeldTurnIncludesReportTurns`): for `dispatch-write`, `two-children`, `child-denied`, `agent-stop`, `child-cancelled`, `nested`, `collide-report-turn` and `parent-cancelled`, the prompt answered only after the last report turn's text reached the editor, with `end_turn` (or `cancelled` for `parent-cancelled`). With the hold off, the report turn of `dispatch-write` reached the editor after the response. With `CRUSH_ACP_HOLD_MAX=1s`, the unanswered child permission held the prompt for the bound and then ended it.
- Live: acpx and Paseo as in Q9 and Q10.

**Races that remain.**

- **Catch-up after a lost stream (ADR 10).** Catch-up feeds stored messages, which hold `finish` parts but never `run_complete` or `session` events. A held turn whose decisive events fall in the gap never settles. Confirmed by the prototype: `TestDroppedEventStreamKeepsTheTurnAndResubscribes`, `TestTurnThatEndsWhileTheStreamIsDownStillCompletes` and the other resubscribe tests time out with the hold on. A real implementation must rebuild the tree after resubscribing: REST `is_busy` for the root and each known child, and the root's stored messages for reports owed. Children dispatched during the gap can be found from `agent_dispatch` tool results in stored messages, by the `<messageID>$$<toolCallID>` rule.
- **Reconnect to a restarted server** fails the turn, as today (ADR 10), but the children Crush restored may still report later, out of turn.
- **Cancel races a report.** A child that finishes just before `session/cancel` can still start a report turn after the bridge answered `cancelled`. Crush's cancel mark covers queued calls only (`cancelMark`, agent.go L1450–1470), so the bridge would see an out-of-turn report turn.
- **Reports owed are counted from events.** A missed event, an `agent_send` follow-up (which reopens a child and sends a new report), or a child of an earlier prompt still running when a new prompt starts all shift the count. The prototype handles `agent_send` correctly only because the reopened child's `run_complete` adds the report it then owes.
- **Unbounded holds.** A child waiting on a permission, or a long task, holds the prompt indefinitely (Q5); only B bounds it.
- **Background-job reports on Crush `main`** start turns too, with no child session to count. The prototype ignores them (`job` set), so a job that finishes after the prompt ends wakes an out-of-turn turn; holding for jobs would hold forever for a server process.
- **Stop reason.** The prototype reports the last turn's reason, but sticks at `cancelled` once any root run was cancelled.
- **`session/load` during a held turn** was not tested. Load replays stored history through the translator (ADR 6) while the live stream keeps feeding the tree; the tree is keyed by session ID, so it would survive, but a load from another bridge instance would see an unfinished run (Unverified).

**Cost to the existing suite.** With the hold on, 33 bridge tests time out: they replay traces cut at the first `finish` (`firstTurn`), before `run_complete`, or end turns by catch-up. `just verify` on the branch also fails `gocyclo` for `forward` and `observe`. The prototype commit records both. A real implementation would cut test traces at `run_complete` instead.

#### Q12. Cost to `TestSmoke`, by option: **Inferred from `internal/live/smoke_test.go`**

`TestSmoke` fails a run for: turn content outside a prompt or load (L1113); a permission request outside a prompt (L1276); an elicitation outside a prompt (L1303); an update for an unannounced tool call (L1145, L1279); a tool call without a title (L1133); a finished tool call changing status (L1153); a tool call still pending when a turn ends normally (L1216); and streamed text differing from the text Crush stored for the session.

| Option | Invariants kept | Invariants that must change | New checks |
|---|---|---|---|
| **H** | All three "outside a prompt" rules. Stored-text comparison, if child text is not forwarded | "Still pending when the turn ends": forwarded child tool calls must be completed (#64), or the prototype's pending child calls fail it. Cut-at-`finish` assumptions in tests | A dispatch check: prompt returns after the report turn; `session/cancel` stops the children |
| **F** | Tool-call rules | Drop or scope the "outside a prompt" rules for parent sessions; the stored-text comparison must accept text after the response; "still pending" must allow child calls that outlive the turn | A check that out-of-turn content arrives and is attributed to its session |
| **G** | As H for clients without `subagents`, as F for clients with it | The smoke editor would need to run twice, once advertising `subagents` | `subagent_update` state checks |
| **S** | All, with no change: every subagent runs inside the turn | None | Needs Crush `main` and a headless init; the question checks would have to be skipped, since a headless coordinator has no `question` tool |
| **B** | As H until the bound | After the bound, as F, or the report turn is dropped | A short-bound check |

## Options matrix

| | H: hold | F: forward | G: H, or F + `subagent_update` | S: synchronous | B: bounded hold |
|---|---|---|---|---|---|
| **Paseo 0.18.2** | Works (Q9). Shows `running`; no timeout in 6 min; stop cancels children. A new message interrupts the turn and so stops children | Renders out-of-turn updates and permissions (Q8). Shows `idle` while work runs. Needs `run_id` to avoid the collision bug | As H (Paseo does not advertise `subagents`) | Works on `main` only; loses `question` | As H until the bound, then as F |
| **acpx 0.22.0** | Works (Q10) | Broken: exits at the response; children orphaned (Q10) | As H | Works on `main` only | Works until the bound; loses what follows |
| **Zed 1.30.2** | Unverified | Unverified (Inferred to render) | Unverified; F path only behind `acp-beta` | Unverified | Unverified |
| **ACP v1 conformance** | Conformant: all work inside the prompt | Out-of-turn work is sanctioned only for clients advertising `subagents` (03, V6); the base text has no rule either way | Conformant | Conformant | Conformant until the bound; F after |
| **`TestSmoke` invariants** | Kept (Q12) | Three rules relaxed | Kept for the default client | Kept | Kept until the bound |
| **UX of long subagents** | Prompt busy until all report; user cannot steer the parent without stopping children (Paseo) | User keeps chatting; results arrive unannounced; no running indicator in Paseo | As H by default | Parent blocks on each child; no steering (`agent_send` gone) | Bounded wait, then as F |
| **Cancel semantics** | `session/cancel` stops parent and children (bridge cancels each child) | Cancel stops the parent only; children keep reporting (Crush's own model, and the v1 subagents text) | As H by default | Cancelling the parent should cancel inline children, which run on the tool call's context (Inferred) | As H |
| **Implementation size** | Medium: prototype ~330 lines; real one adds catch-up reconciliation, #63, #64 and tests | Small: `run_id` plus out-of-turn tests; #63 still needed | Large: H plus `subagent_update`, state mapping and the normative rules (V10) | Small in the bridge (`/agent/init` with `interactive:false`), but needs the next Crush release, and the bridge must win the init race | H plus a timer and a fallback path |
| **Dependence on Crush behaviour that may change** | High: `run_complete` vs `agent_finished` semantics, report-per-child, `$$` ID form, `cancelled` flag, job reports | Low: forwards what arrives | Highest | Medium: headless mode semantics and first-init-wins | As H |

Every option needs, independently: `run_id` on prompts (Q6), child permission forwarding (#63), and a call to `/agent/init` before the next Crush release (Q7).

## Recommendation

**Adopt G, built as H first, with a bound available (B) and `run_id` everywhere.** Concretely:

1. **Now, for every client:** send `run_id` with each prompt and end the ACP prompt on the matching `run_complete`, not the first `finish`. This fixes the collision bug Q6 confirmed, whatever else is chosen.
2. **For clients without `clientCapabilities.subagents`** (Paseo, acpx, Zed by default): hold the prompt until the tree is idle as Q11 defines it, forward child permissions (#63), cancel children on `session/cancel`, and project child tool calls (#64) so none is left pending. Offer an optional bound (B, off by default) for users whose subagents run long.
3. **Residual out-of-turn work** (a background-job report on the next Crush release, a report that races a cancel, a report after the bound): forward it as today. Paseo renders it (Q8); acpx loses it, as it would anyway.
4. **For clients that advertise `subagents`**: answer at the parent's `finish` and use `subagent_update` (F + G), in a later issue.
5. **Not S, for now.** It is not available on v0.103.0 without removing subagents; on `main` it costs the `question` tool, changes the coordinator for every client of the workspace, and depends on winning the init race. Ask Crush for a per-session option (drafted below) and revisit.

Why: H is the only option that works for both clients that were run (acpx needs it; Paseo copes with it), keeps the bridge conformant to ACP v1 and keeps `TestSmoke` intact, and the prototype shows the signals exist on the stream (Q1, Q2) and survive cancel and stop (Q3, Q4). Its weak points are known and bounded: catch-up reconciliation, the dependency on #63, and Paseo's interrupt-on-send.

The strongest case against: Paseo, the bridge's main client, already handles F well apart from the idle status and the collision, which `run_id` fixes. F is much smaller and keeps Crush's own model, where the user talks to the parent while children work and cancel leaves them running. If the owner weighs Paseo UX above acpx and conformance, choose F plus `run_id` plus #63, and relax the three `TestSmoke` rules for parent sessions.

## Proposed updates to issues (not applied)

Per `AGENTS.md`, these are drafts for the owner.

**#62 (Hold a prompt turn open…)**

- Approach: add "send a `run_id` with each prompt (Crush `AgentMessage.RunID`) and end the turn on the matching `run_complete`, not the first `finish`; this alone fixes the collision".
- Approach, take turn state from events: replace "`finish`, `agent_finished` and `run_complete`" with: "the root's `run_complete` ends a run (`agent_finished` ends each turn, and is absent on cancel); a child is busy from its first `assistant` message to its `run_complete`; each detached child's `run_complete` owes one `sub_agent_report` on the root; the tree is idle when nothing is busy or owed for a short quiet period".
- Approach: add "rebuild the tree after a resubscribe (ADR 10) from REST `is_busy` and stored messages; stored messages carry no `run_complete`".
- Approach: add "background-job reports (Crush after v0.104.0) are not held for".
- Dependencies: **depends on #63**, which the hold needs to avoid deadlock; and on #64, so forwarded child tool calls complete before `end_turn`.
- Acceptance criteria: replace "A replay test uses a dispatch trace recorded with `RECORD_SETTLE=1`" with "replay tests use `two-children`, `child-denied`, `agent-stop`, `child-cancelled` and `collide-report-turn` from `docs/research/acp-subagents-background/traces/`"; add "a prompt sent during a one-step report turn returns only after its own reply (`collide-report-turn`)".
- Point to ADR 15 (Proposed) and to this document.

**#63 (Subagent permission requests…)**

- Change "Depends on the turn policy in #62" to "Blocks #62: a held turn deadlocks while a child waits on a permission the editor never sees (08, Q5, Q11)". The forwarding itself is policy-independent; only "delivered inside a prompt turn" depends on #62.
- Add: "a child's wait is visible: from `permission_request` to the `permission_notification` with `granted`, `denied` or `cancelled` (08 Q5); Crush has no timeout".
- Add to acceptance: "a denied child still reports (`failed: true`) and starts a report turn (`child-denied.sse`)".

**#64 (Show a subagent's tool calls…)**

- Add: "under the hold (ADR 15), forwarded child tool calls must reach a terminal status before `end_turn`; `TestSmoke` fails a pending tool call at a normal turn end".
- Add: "a `Stopped:` report (`agent_stop` or cancel) arrives without a report turn; show it too".
- Add: "on Crush after v0.104.0 a `sub_agent_report` with a `job` field reports a background shell, not a subagent; label it as such".

**New issue (draft), bug: "Call `/agent/init` before prompting; Crush after v0.104.0 builds no agent until a client asks"**

- Problem: Crush `main` (#4390) no longer builds a coordinator on workspace open; `POST …/agent` answers `400 agent coordinator not initialized` (08 Q7). The bridge never calls `/agent/init`.
- Approach: call `POST …/agent/init` with `interactive: true` after opening a workspace; the first client to init decides for the workspace.

## Draft upstream Crush issues

Not filed.

**1. Let a server client choose blocking delegation for its own sessions**

> Clients of `crush server` that cannot receive a turn they did not start (ACP editors, through crush-acp-bridge) have no way to keep subagent work inside the turn that started it. In an interactive coordinator, `agent` is removed and `agent_dispatch` detaches; on `main`, the only alternative is `POST /agent/init` with `interactive: false`, which applies to every client of the workspace, drops `question` and background-job reports, and only works for the first client to init.
>
> Proposal: a per-session (or per-prompt) delegation mode, for example `"delegation": "blocking"` on `POST /agent` or on the session, under which the coordinator offers `agent` instead of `agent_dispatch`, keeps `question`, and runs `agentic_fetch` inline. Sessions viewed by the TUI keep detached delegation.

**2. Signal a pending report**

> A finished dispatched subagent's report reaches its parent 8–27 ms after the subagent's `run_complete`, and nothing on the event stream says a report is coming, so a client cannot tell an idle session tree from one about to wake. Proposal: include the report's disposition on the child's `run_complete` (`"report": "turn" | "recorded" | "none"`), or publish the parent's queued-report count on its `session` event.

**3. `is_busy` on `session` events is always false**

> `session` events carry `is_busy: false` even while the session runs (all 180 `session` events in 23 traces, while REST `is_busy` was true for the same sessions). Either compute it as `GET …/agent/sessions/{id}` does, or drop the field from events.

## Left open

- Zed (Q9) was not run.
- An erroring child (Q3) was not recorded; Inferred from source.
- A grandchild through a child's backgrounded `agentic_fetch` (Q2) was not recorded.
- `session/load` during a held turn (Q11) was not tested.
- `TestSmoke` was not run against the prototype; Q12 is from reading the test.
- Traces were recorded on one model; tool use varies by model (`docs/testing.md`).

## References

- Crush v0.103.0: [`internal/agent/agent_dispatch.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/agent_dispatch.go), [`agent.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/agent.go), [`coordinator.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/agent/coordinator.go), [`internal/permission/permission.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/permission/permission.go), [`internal/proto/proto.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/proto/proto.go), [`internal/backend/agent.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/backend/agent.go), [`internal/app/app.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/app/app.go), [`internal/config/config.go`](https://github.com/charmbracelet/crush/blob/v0.103.0/internal/config/config.go)
- Crush `main` at `19a00228`: [`internal/agent/agent_background.go`](https://github.com/charmbracelet/crush/blob/19a00228767e5a9a52b242100e2d3de1fe5ea0cc/internal/agent/agent_background.go), [`internal/agent/job_report.go`](https://github.com/charmbracelet/crush/blob/19a00228767e5a9a52b242100e2d3de1fe5ea0cc/internal/agent/job_report.go), [`internal/backend/agent.go`](https://github.com/charmbracelet/crush/blob/19a00228767e5a9a52b242100e2d3de1fe5ea0cc/internal/backend/agent.go); PRs [#4387](https://github.com/charmbracelet/crush/pull/4387), [#4390](https://github.com/charmbracelet/crush/pull/4390), [#4453](https://github.com/charmbracelet/crush/pull/4453)
- Bridge: `internal/bridge/bridge.go` (`forward`, `session.end`, `catchUp`), `internal/crush/client.go` (`agentMessage`), `internal/live/smoke_test.go`, [ADR 6](../../adr/0006-session-load-and-list.md), [ADR 10](../../adr/0010-resubscribe-on-event-stream-loss.md)
- Paseo 0.18.2: installed `@getpaseo/server/dist/server/server/agent/providers/acp-agent.js`
- Issues: [#62](https://github.com/jamestelfer/crush-acp-bridge/issues/62), [#63](https://github.com/jamestelfer/crush-acp-bridge/issues/63), [#64](https://github.com/jamestelfer/crush-acp-bridge/issues/64), [#113](https://github.com/jamestelfer/crush-acp-bridge/issues/113)
