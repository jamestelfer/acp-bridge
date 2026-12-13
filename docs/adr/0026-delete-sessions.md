# 26. Delete sessions, and drop the ones another client deletes

- **Status**: Accepted
- **Date**: 2026-12-13

## Context

ACP has a `session/delete` method, offered through `sessionCapabilities.delete`. Without it, a person can delete a Crush session only from another Crush client ([#145](https://github.com/jamestelfer/acp-bridge/issues/145)). The deletion is permanent.

These ACP rules shape the design:

- The request holds a session ID and no directory.
- Deleting a session that is already gone succeeds.
- An editor takes error `-32002` for a session that is already gone, so it removes the session from its list.
- A subagent's session is refused with `-32602`.
- No notification tells an editor that a session was deleted elsewhere.

These facts were read in Crush v0.105.0:

- `DELETE …/sessions/{id}` removes the session, its subagents' sessions, and their messages in one transaction. It then sends one `session` event, `deleted`, for the session named in the request.
- It does not stop a run. A run in a deleted session goes on until it next stores a message.
- Every read of a missing session answers `500` with the message `sql: no rows in result set` ([#188](https://github.com/jamestelfer/acp-bridge/issues/188)).
- A server knows a session only within a workspace, and opening a workspace starts its agent and MCP servers.
- Cancelling a session leaves its detached subagents running. A subagent that finishes is idle for a moment before its report starts a turn in the session.
- Directories of one git repository can share a store, because Crush looks upwards for an existing `.crush/`. Each directory is still a workspace of its own: its cancel and busy state cover only its own runs, and its `deleted` event reaches only its own clients.

## Decision

The bridge advertises `sessionCapabilities.delete` and implements `session/delete`.

**Finding the session.** The bridge deletes only a session that it has shown the editor, by `session/list`, `session/new`, `session/load`, or `session/resume`. It asks Crush for the session in each directory it has open, to check that no other one has the same ID. It opens no directory to look for one.

| Case | Result |
| --- | --- |
| One store has the session | The session is deleted there |
| Crush no longer has the session | Success |
| The bridge has not shown the session to the editor | `-32602`: the session may still exist, so list its directory first |
| More than one store has, or had, the session, as after copying a project with its `.crush/` | `-32602`: the request does not say which one |
| A directory does not answer | Error; nothing is deleted |

A store is the data directory that Crush reports for a workspace. Directories that share one count once, and the session is stopped and dropped in all of them.

The bridge never answers `-32002`.

**Stopping the session.** The bridge cancels the session first, with the effects of `session/cancel`: a running prompt answers `cancelled`, and open permission requests and questions close. It also cancels the session's subagents, and waits up to 15 seconds for Crush to report all of them idle. When the session has subagents, it has to stay idle for a moment (`HoldQuiet`). Another client's turn is stopped too. New prompts, loads, and resumes of the session are refused meanwhile.

**Reporting the result.** The bridge reports success only when Crush has answered the deletion, or says that the session is missing. When a deletion fails, the bridge asks Crush whether the session is still there. After any failure, the session stays usable. A deletion that has started goes on when the editor cancels the request. A bridge that exits meanwhile leaves the session stopped, or deleted.

**Sessions deleted elsewhere.** On Crush's `deleted` event the bridge drops the session:

- A prompt in it fails with an error that says the session was deleted.
- Open permission requests and questions close.
- Runs the bridge knows of, subagents' included, are cancelled, because nothing they do can be stored.
- A later request for the session fails with the same error.

The event is sent once. After a gap in the event stream, the bridge therefore asks Crush for each open session that its listing lacks. The lost-run check of [ADR 25](0025-fail-a-prompt-whose-run-was-lost.md) does the same.

**Late events.** The bridge records the deleted sessions of each directory, with their subagents, and ignores their events. The record holds the latest 4,096 sessions. A session counts again when a listing that began after its deletion shows it.

Rejected alternatives:

- **Opening the directories Crush has known, to find the session.** That starts agents and MCP servers in projects the person did not ask for.
- **Success for a session found nowhere.** The editor would remove a session that still exists in a directory the bridge has not opened.
- **Deleting any session that an open directory has.** After a restart, the open directory can be a copy of the one the editor remembers.
- **Refusing to delete a busy session.** The person would have to cancel and delete in turn, and could not stop another client's turn from a list.
- **Deleting without stopping the run.** Its tools would go on changing files, with no session to show them in.

## Consequences

- After a restart of the bridge, the editor must list or load a session before it can delete it.
- An idle session that another client deletes stays open in the editor until its next request fails.
- A subagent that the bridge has not seen, such as one of a session that was only listed, is deleted with its session but is not stopped. Crush has no call that lists a session's subagents.
- A run or a deletion through a directory that shares the store, but that this bridge has not opened, is not seen. The bridge neither stops the run, nor hears of the deletion until it next asks Crush for the session.
- While Crush cannot open one of the bridge's directories, the bridge refuses every deletion, because a copy of the session may be there. The error names the directory.
- Directories opened through different symlinks to one project count as two stores, because Crush reports their data directories by different paths. A session in both cannot be deleted from the editor.
- Background shell jobs go on, as they do after `session/cancel`.
- Another client can send a prompt between the last idle check and the deletion. Its run fails when it next stores a message. The same holds for the hooks before an automatic compaction, during which Crush reports the session idle.
- An MCP arguments form that is open when another client deletes the session stays open until it is answered. The prompt then fails.
- The bridge recognises a missing session by Crush's message text. If Crush changes it, deleting a missing session fails with an error, and nothing is reported as deleted that is not.
- A prompt held for its subagents stays open when the session was deleted in a gap and Crush did not answer the catch-up either. The person can cancel it.
- Tests: `internal/bridge/delete_test.go`, and `TestDelete` against a real Crush.
