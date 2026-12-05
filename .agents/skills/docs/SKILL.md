---
name: docs
description: Writing guide for acp-bridge documentation (README.md and docs/). Covers audience, content types, voice, terminology, and Markdown conventions. Use when writing, editing, restructuring, or reviewing any documentation in this repository, including README changes and setup snippets.
---

# Documentation writing guide

`acp-bridge` is a Go command-line tool that bridges Agent Client Protocol (ACP) editors over stdio to a running `crush server` over HTTP and SSE. Its documentation is plain Markdown, read on GitHub.

The readers are software engineers. They know their editor, terminal, and CLI tools, and may know Crush or ACP, but not this bridge.

| Reader | Needs |
| ------ | ----- |
| **Editor user** | Install `acp-bridge`, pick a server mode, configure an editor and provider credentials, and share sessions with the Crush TUI |
| **Operator** | Verify release provenance, configure diagnostic logging, trace ACP traffic, and diagnose stuck or failed turns |
| **Contributor** | Understand the architecture and ADRs, the Crush server API the bridge relies on, and how to test and record traces |

## Content architecture

The docs use two sections from the Diátaxis framework, plus explanation pages and architecture decision records.

| Location | Contains | Reader is thinking |
| -------- | -------- | ------------------ |
| `docs/guides/` | How-to guides and setup procedures | "I need to do X" |
| `docs/reference/` | CLI flags, environment variables, ACP support, Crush server API, diagnostics, and test harnesses | "What is X?" / "What are the options for Y?" |
| `docs/architecture.md` and `docs/introduction.md` | How the bridge works, design choices, and drawbacks | "Why does it work this way?" |
| `docs/adr/` | Numbered architecture decision records (immutable once accepted; superseding decisions get new records) | "Why was this decided?" |

`README.md` is a landing page. It states what `acp-bridge` is, gives a minimal install and quick start, and links into `docs/`. Keep detailed procedures and exhaustive reference tables out of it.

`docs/research/` holds time-bound spikes and recorded traces. Leave research notes there; graduate durable conclusions into `docs/adr/`, `docs/reference/`, or `docs/architecture.md`.

Quick decision:

- Does the content teach a **process**? → Guide
- Does the content describe a **thing** (flag, environment variable, ACP method, Crush endpoint, record format)? → Reference
- Does the content explain **why**? → Introduction, architecture, ADR, or a short paragraph at the start of a guide

## Voice rules

- **Register:** Technical-professional. Use terms directly without over-explanation.
- **Guides:** Second person ("you") and imperative mood. Start instructions with the action verb.
- **Reference:** Third person and declarative mood. Describe what things are and do.
- **No first person:** Never use "I" or "we".
- **Directness:** State facts plainly. Make confident recommendations. State limitations without apologising.
- **No filler, hedging, rhetorical questions, or apologies.** See `references/voice-and-anti-patterns.md`.
- **No staged facts:** Never introduce a fact with a count and a negative reveal, an "X, not Y" interpolation, or an inverted contrast.
- **Sentences:** Aim for under 20 words. Single-sentence paragraphs are acceptable.
- **Spelling:** British/Australian English ("behaviour", "initialise", "organise", "normalise", "cancelled", "licence" as a noun).
- **Punctuation:** Oxford comma in serial lists of three or more items.

## Terminology

ACP and Crush both use "session", "client", "agent", "mode", and "turn" for related but distinct things. Use these terms consistently.

| Term | Means |
| ---- | ----- |
| **bridge** (`acp-bridge`) | The ACP-over-stdio executable that translates between an editor and a Crush server |
| **editor** (or **ACP client**) | The tool running `acp-bridge` over stdio, such as Paseo or `acpx` |
| **Crush server** (`crush server`) | The HTTP and SSE backend that runs models, tools, and SQLite storage |
| **Crush TUI** | The interactive `crush` terminal client, attached to the server when `CRUSH_CLIENT_SERVER=1` |
| **workspace** | A project directory opened on a Crush server (`POST /v1/workspaces`) |
| **session** | A conversation; the bridge uses the Crush session ID as the ACP session ID |
| **subagent** (or **child session**) | A Crush child session (`<messageID>$$<toolCallID>`) started by `agent_dispatch` or a backgrounded `agentic_fetch`, relayed through its root ACP session |
| **mode** | The workspace's main agent in Crush (`coder` or `plan`), exposed through ACP `session/set_mode` |
| **shared mode** (`--shared`) | Connecting to Crush's per-user shared server, starting it detached if needed |
| **managed mode** (`--managed`) | Starting and supervising a dedicated child `crush server` for one bridge |
| **external server** (`--crush-url`) | A `crush server` started and managed separately by the user |
| **diagnostic file** | The per-run JSON Lines trace file written to `--log-dir` |

Write protocol and CLI elements in the form their context uses:

- `acp-bridge` for the binary and project name.
- JSON-RPC slash form for ACP methods: `session/new`, `session/prompt`, `session/update`, `elicitation/create`.
- HTTP method and path for Crush server endpoints: `POST /v1/workspaces`, `GET /v1/workspaces/{id}/events`.
- CLI flag and backing environment variable together when documenting settings: `--shared` (`CRUSH_ACP_SHARED`), `--log-level` (`CRUSH_ACP_LOG_LEVEL`).

## Accuracy

The docs describe behaviour that lives in `cmd/acp-bridge/` and `internal/`. Check every factual statement against the Go source, `justfile`, `mise.toml`, or recorded traces in `testdata/` before writing it.

- Check Crush server behaviour against `docs/crush-server.md` (or `docs/reference/crush-server.md`) and live runs. State the minimum supported Crush version (`v0.105.0`, `crush.MinVersion`) and note version-specific behaviour explicitly.
- Use placeholders for credentials, project IDs, and personal paths: `<api-key>`, `my-project`, `/path/to/project`. Never paste a real key, token, or private path.
- Warn readers that diagnostic files at `debug` level contain unredacted payloads and environment variables, so they must be treated as private.
- Test every command and snippet before committing it. Where a platform (such as Windows) is not verified live, say so plainly.
- Cite PRs, issues, ADRs, tests, or repository file paths. Never cite commit hashes or line numbers on `main`, because they go stale.
- Update the docs in the same change that alters the behaviour they describe.

## Summary checklist

1. **Mode:** Guide (action), Reference (facts), or Explanation (why)?
2. **Perspective:** Guides use "you" and the imperative. Reference uses third person and the declarative.
3. **Structure:** Concepts follow Definition → Purpose → Mechanics.
4. **Format:** Headings in sentence case, one to four words. Relative links to `.md` files.
5. **Terminology:** Consistent names for bridge, editor, Crush server, workspace, session, and subagent.
6. **Accuracy:** Every claim checked against `cmd/acp-bridge/`, `internal/`, or a live run. Every snippet verified.
7. **Style:** Direct and concise, with no filler, hedging, rhetorical questions, or staged facts.

When in doubt, read the existing pages in `docs/` and match them.

## References

| Reference | When to consult |
| --------- | --------------- |
| `references/voice-and-anti-patterns.md` | Writing new content or substantial rewrites. Good and bad example pairs for tone, perspective, and anti-patterns. |
| `references/content-types.md` | Creating or restructuring pages. Templates for guides, reference pages, and explanation pages, plus file organisation. |
| `references/formatting-and-structure.md` | Choosing prose or lists, formatting inline elements, writing headings, links, code blocks, and diagrams. |
