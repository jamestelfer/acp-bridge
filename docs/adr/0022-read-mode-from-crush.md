# 22. Read the mode from Crush

- **Status**: Accepted
- **Date**: 2026-12-12
- **Supersedes**: [ADR 3](0003-bridge-tracks-mode.md)

## Context

[ADR 3](0003-bridge-tracks-mode.md) had the bridge report the mode (Crush's main agent, `coder` or `plan`) it last set, because Crush 0.102.0 offered no way to read it. A bridge that joined a running server reported `coder` even when another client had switched the directory to `plan`, and its sessions kept a mode that another client had replaced.

Crush 0.103.0 added `main_agent` to `GET /workspaces/{id}/agent`. The field is empty when no agent is ready. Every version the bridge supports (0.105.0 and later) has it. In Crush 0.105.0:

- A mode change publishes no event ([#12](https://github.com/jamestelfer/acp-bridge/issues/12)). Crush's TUI polls the endpoint.
- The workspace holds the mode in memory. A workspace that Crush opens afresh gets a new ID and starts on `coder`, or on `plan` when the `default_mode` option is `plan` and an interactive client opens it. Reopening a workspace that Crush still holds returns the same ID and keeps its mode.
- Crush refuses a mode change with 409 from the moment it accepts a prompt until the run ends. Subagents a run dispatched do not count.

## Decision

Crush's answer is the mode. The bridge's record, one per directory, holds the last mode it set or read, and stands in when Crush cannot answer.

**When the bridge reads.** It reads the mode:

- in `session/new`, `session/load` and `session/resume`, whose responses report it;
- each time Crush accepts a prompt. No client can change the mode during the run, so this is the mode the run is in. The read runs apart from the prompt, which neither waits for it nor fails with it. A read before the prompt would delay it and could miss a later change. A read when the run ends would find the same mode;
- when it reconnects to a workspace Crush still holds.

**What a read does.** When the mode read differs from the record, the bridge records it and sends `current_mode_update` and `config_option_update` to every session the editor has in that directory. A session whose own response carries the mode is left out. A read that finds the recorded mode sends nothing.

**Order.** A read takes a turn in the directory's line of mode changes, so an answer never replaces a change made after it.

**Fallback.** The recorded mode stands, or `coder` when there is none, when the read fails, Crush has no agent ready, or Crush names an agent the bridge does not offer. One 2-second limit covers the wait for the turn and the read, so a slow mode change does not hold up `session/new`.

**After a reconnect.** When Crush kept the workspace, its mode is current: the bridge records it and sets nothing. When Crush opened the workspace afresh, it has lost the mode. No session reads the mode before the bridge has restored it:

- The bridge sets the recorded mode again when it set that mode itself.
- It also sets a `plan` that it only read. The editor last showed `plan`, and `plan` changes no files. When Crush refuses it, the bridge records Crush's mode instead and the reconnect goes on. Crush refuses while another client's turn runs (409) and when it has no provider.
- It does not set a `coder` that it only read. The client that chose the mode there may have reconnected first and restored a newer `plan`. The bridge records the mode it finds.
- It sets nothing when Crush is already in the recorded mode.

These decisions of ADR 3 still hold:

- A mode change applies to the directory. Other ACP sessions there are sent the new mode.
- A mode change while a turn runs is refused: Crush answers 409, and the bridge returns "crush is busy; change mode when the turn ends".

## Consequences

- A bridge that joins a server another client uses reports the directory's real mode, as does one whose project sets `default_mode` to `plan`.
- A change another client makes reaches the editor at the next prompt or the next session opened in that directory, not at once. Until then, the editor shows the old mode. An immediate update needs a Crush event ([#12](https://github.com/jamestelfer/acp-bridge/issues/12)).
- `crush run` switches a directory in `plan` to `coder` while it runs. A read during the run shows `coder`, and a later read shows `plan` once `crush run` has switched back.
- A mode change whose answer was lost, so that the bridge cannot tell whether Crush applied it, is settled by the next read.
- After a server restart, a mode the bridge set, or a `plan` it read, replaces a change that another client made and the bridge had not yet read.
- Once the prompt's own run has ended, a change made while the prompt waits for its subagents ([ADR 15](0015-hold-prompt-until-dispatched-subagents-report.md)) is shown at the next read.
- `/compact` starts the compaction and the read together, so a change made in between is shown at the next read.
- `session/new`, `session/load` and `session/resume` make one more Crush call, and wait up to 2 seconds when Crush does not answer it. Each prompt causes one more call.
