# Introduction

`acp-bridge` connects [Agent Client Protocol][acp] (ACP) editors to a running [Crush][crush] server so an editor and the Crush TUI work inside the same live sessions.

## How it works

An ACP editor launches `acp-bridge` as a subprocess and communicates with it over `stdin` and `stdout` using JSON-RPC 2.0. The bridge translates those ACP requests into HTTP calls and Server-Sent Events (SSE) against `crush server`. Crush runs the models, executes every tool, manages permissions, and persists conversations in SQLite; the bridge relays updates, diffs, plans, usage, and approvals back to the editor.

```mermaid
architecture-beta
    group local(server)[Developer machine]
        service editor(internet)[ACP editor] in local
        service bridge(server)[acp-bridge] in local
        service tui(internet)[Crush TUI] in local
        service crush(server)[crush server] in local
        junction storage in local
        service db(database)[SQLite sessions] in local
        service fs(disk)[Project files] in local

    service llm(cloud)[Model providers]

    editor:R <--> L:bridge
    bridge:R <--> L:crush
    tui:B <--> T:crush
    crush:B -- T:storage
    storage:L --> R:db
    storage:B --> T:fs
    crush:R <--> L:llm
```

Because ACP session IDs match Crush session IDs, a conversation started in an editor appears in Crush immediately. Attaching a Crush TUI with `CRUSH_CLIENT_SERVER=1` connects to the same server: the TUI streams editor-initiated turns live, and `acp-bridge` forwards TUI-initiated turns to the editor as `session/update` notifications. Whether the editor displays those out-of-turn updates live depends on the client (for example, Paseo renders them live, while clients that only process message and tool updates during an active prompt or `session/load` show them after reloading the session).

## Server modes

Crush locks each project's `.crush/` data directory to one server process at a time. `acp-bridge` supports three server modes depending on whether multiple clients share a project directory or a single editor owns its server.

```mermaid
flowchart LR
    subgraph shared["--shared (recommended)"]
        E1[Editor / Agent 1] -->|ACP/stdio| B1[acp-bridge]
        E2[Editor / Agent 2] -->|ACP/stdio| B2[acp-bridge]
        T1[Crush TUI] -->|Unix socket / pipe| S1[Shared crush server]
        B1 -->|HTTP + SSE| S1
        B2 -->|HTTP + SSE| S1
    end

    subgraph managed["--managed"]
        E3[Editor] -->|ACP/stdio| B3[acp-bridge]
        B3 -->|HTTP + SSE / supervises| S2[Child crush server]
    end

    subgraph external["--crush-url"]
        E4[Editor] -->|ACP/stdio| B4[acp-bridge]
        B4 -->|HTTP + SSE| S3[Your crush server]
    end
```

- **Shared mode (`--shared`)** connects to Crush's per-user shared server and starts it detached in the background when none is running. Multiple bridges and Crush TUIs share one server and can work in the same directory simultaneously ([ADR 1](adr/0001-join-crush-shared-server.md), [ADR 16](adr/0016-launch-shared-server-via-reexec-intermediate.md)).
- **Managed mode (`--managed`)** starts a dedicated `crush server` child process on a free loopback port and stops it when the editor disconnects. Only one `--managed` bridge can open a given project directory at a time.
- **External server (`--crush-url`)** connects to an existing `crush server` over HTTP, a Unix socket, or a Windows named pipe.

See [Server modes](guides/server-modes.md) to choose and configure a mode.

## Anatomy of a turn

During a prompt turn, `acp-bridge` streams incremental assistant text, reasoning, tool calls, diffs, plans, and context usage to the editor while handling permissions, questions, and subagents asynchronously.

```mermaid
sequenceDiagram
    participant Editor as ACP editor
    participant Bridge as acp-bridge
    participant Crush as crush server
    participant TUI as Crush TUI

    Editor->>Bridge: session/prompt
    Bridge->>Crush: POST /agent (with run_id)
    Crush-->>TUI: SSE (user prompt, stream updates)

    Crush-->>Bridge: SSE message + permission_request (edit)
    Bridge->>Editor: session/update (tool_call + diff)
    Bridge->>Editor: session/request_permission
    Editor-->>Bridge: allow_once
    Bridge->>Crush: POST /permissions/grant

    Crush-->>Bridge: SSE tool_call (agent_dispatch)
    Note over Bridge,Crush: Prompt stays held while subagent works
    Crush-->>Bridge: SSE subagent tool calls + sub_agent_report
    Bridge->>Editor: session/update (labelled subagent tools + report)
    Crush-->>Bridge: SSE parent report turn + run_complete

    Bridge-->>Editor: session/prompt result (stopReason: end_turn)
```

When Crush dispatches a subagent or moves `agentic_fetch` to the background, the parent turn returns immediately on the server while the subagent keeps running. `acp-bridge` holds `session/prompt` open until the subagent reports back and the parent's follow-up turn finishes, relaying the subagent's tool calls and permission requests through the root ACP session ([ADR 15](adr/0015-hold-prompt-until-dispatched-subagents-report.md)).

## Models, modes, and credentials

Each ACP session exposes Crush's enabled models as a session config option (`model`) and Crush's two main agents (`coder` and `plan`) as ACP modes. Switching models pins only that session in memory without modifying `.crush/crush.json` ([ADR 17](adr/0017-models-per-session.md)). Switching modes updates the workspace's main agent in Crush and notifies other sessions in that directory attached to the same bridge. The bridge reads the mode from Crush when it opens a session and when Crush accepts a prompt, so a change made by another bridge or Crush client reaches the editor then ([ADR 22](adr/0022-read-mode-from-crush.md)).

When opening a workspace on a local server (Unix socket, named pipe, or loopback HTTP), `acp-bridge` forwards its environment so Crush can resolve provider credentials. Remote servers receive no environment ([ADR 2](adr/0002-environment-only-to-local-servers.md)). The first client to open a directory sets that directory's environment on the server until the server restarts.

## Limitations

- **No editor filesystem or terminal delegation.** Crush reads files directly from disk and runs shell commands in its own environment. Unsaved editor buffers are invisible to the agent, and commands do not run in the editor's integrated terminals ([ADR 12](adr/0012-no-editor-fs-terminal-delegation.md)).
- **Workspace-wide mode.** Crush keeps one main agent (`coder` or `plan`) per project directory. Switching mode in one session changes it for every Crush client in that directory and is refused while a turn is running. Crush does not announce a change, so another editor can still display `plan` after the workspace switches to `coder`, until it sends a prompt or opens a session there ([ADR 22](adr/0022-read-mode-from-crush.md)).
- **Minimum Crush version.** `acp-bridge` requires Crush `v0.105.0` or later and refuses older servers when opening a workspace.
- **Windows `--shared` verification.** Windows binaries are cross-compiled and tested against `fakecrush` in CI, not verified live on Windows. Use `--managed` as the fallback if `--shared` misbehaves on Windows.
- **Unadvertised ACP features.** Audio prompts, binary attachments other than images and PDFs, client-supplied MCP servers, `authenticate`, `session/close`, `session/delete`, and `session/fork` are not implemented. See [ACP support](reference/acp-support.md) for the full matrix.

## Next steps

- Configure an editor with a guide under [harnesses](guides/harnesses/paseo.md) or [other clients](guides/harnesses/other-clients.md).
- Set up [provider credentials](guides/provider-credentials.md) and [server modes](guides/server-modes.md).
- Read [architecture](architecture.md) and [ADRs](adr/README.md) for internal design details.

[acp]: https://agentclientprotocol.com
[crush]: https://github.com/charmbracelet/crush
