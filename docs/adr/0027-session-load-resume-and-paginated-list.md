# 27. Session load, resume, and paginated cross-directory list semantics

- **Status**: Accepted (supersedes [ADR 6](0006-session-load-and-list.md))
- **Date**: 2026-12-14

## Context

[ADR 6](0006-session-load-and-list.md) established the initial behaviour of `session/load`, `session/resume`, and `session/list`. Three changes have since outgrown its choices:

- **Live content during `session/load`.** A turn can still be running while an editor loads a session. Replaying only stored messages could leave the replay behind the live translator or duplicate chunks once the stream resumed ([#275](https://github.com/jamestelfer/acp-bridge/pull/275)).
- **Bounded `session/list` pages.** Returning every session on one page ignores `cursor` and grows without bound as a workspace accumulates history ([#148](https://github.com/jamestelfer/acp-bridge/issues/148)). ACP recommends bounded pages and `-32602` on invalid cursors.
- **Cross-directory listing without `cwd`.** Returning only directories open in the current bridge leaves a fresh bridge with an empty list on `--shared` or `--crush-url`, even when other bridges or Crush TUIs already have workspaces open on that server. Crush exposes `GET /v1/workspaces` (returning open workspaces in server memory with `id` and `path`) and `GET /v1/workspaces/{id}/sessions`, which can be read without calling `POST /v1/workspaces` and therefore avoid data-directory locks and environment side effects.

## Decision

- The bridge advertises `loadSession`, `sessionCapabilities.list`, and `sessionCapabilities.resume`.
- `session/load` and `session/resume` check that Crush holds the session in that directory; otherwise they return `-32602` (invalid params).
- `session/load` opens a load window before reading stored messages and replays them through a fresh translator merged with any updates that arrived on the live event stream during the load. The directory's live translator records the same messages, so a turn still in progress sends only content after the replay. The live stream waits while the replay queues.
- `session/resume` attaches without replaying message history.
- `session/list` omits subagent sessions (`parent_session_id` set) and sessions with no messages, and sorts deterministically by `(updatedAt DESC, sessionId ASC, cwd ASC)`.
- `session/list` paginates with a stateless base64url-encoded JSON keyset cursor (`50` sessions per page). Malformed, empty, or unrecognised cursors return `-32602` before opening any workspace. Only sessions returned on a page are recorded as shown to the editor for `session/delete` ([ADR 26](0026-delete-sessions.md)).
- `session/list` without `cwd` lists directories already open in this bridge (reconciled against its deleted-session record) and any other workspaces currently open in the Crush server's memory via `GET /v1/workspaces` and `GET /v1/workspaces/{id}/sessions`, deduplicated by directory path and workspace ID. It calls `POST /v1/workspaces` for none of them. When `--cwd` is set, server workspaces are filtered to that directory. If the server does not support `GET /v1/workspaces` (`404`), the bridge falls back to its own open directories; other failures return an error so paginated listings do not silently omit sessions. A workspace that closes between the two calls (`404`) is skipped. Server-only session identities returned to the editor are also retained for `session/delete` ambiguity checks ([ADR 26](0026-delete-sessions.md)).

## Consequences

- Editors can page through large session histories deterministically, even while sessions are added or deleted between pages.
- A fresh bridge attached to a `--shared` or `--crush-url` server discovers sessions across every workspace currently open in that server's memory, without opening new workspaces or taking data-directory locks.
- Crush has no HTTP endpoint for historical projects on disk (`projects.json`), so a fresh `--managed` server or a `--shared` server with no open workspaces still returns an empty list when `cwd` is omitted.
- Sessions discovered only through `GET /v1/workspaces` are not opened in the bridge, so `session/delete` still requires the editor to open or list their directory with `cwd` first ([ADR 26](0026-delete-sessions.md)).
- Empty sessions stay out of `session/list`; the bridge deletes the empty sessions it created on exit ([ADR 9](0009-delete-empty-sessions-on-exit.md)).
