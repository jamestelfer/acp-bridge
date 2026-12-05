# Content types and file organisation

Templates for each content type, and where files go. The high-level structure is in the parent `SKILL.md`.

## How-to guides

How-to guides help a reader finish one task. They assume the reader knows what they want to achieve.

**Structure:**

- Title: verb-first, such as "Install acp-bridge", "Configure Paseo", or "Record a trace".
- Open with one sentence stating what the guide accomplishes.
- List prerequisites before the steps.
- Use a numbered list for the steps.
- State the expected outcome after key steps.
- End when the task is complete. No summary.

**Include:**

- Prerequisites, including the minimum Crush version (`v0.105.0`), provider credentials, and required tools.
- Concrete actions, with copyable commands and snippets.
- The visible result that confirms success.

**Exclude:**

- Extended explanation of why the bridge works this way. Link to `architecture.md`, `introduction.md`, or the relevant ADR.
- Alternative approaches. Link to their guides.
- Exhaustive option lists. Link to the reference page.

**Example opening:**

> This guide configures Paseo to run `acp-bridge` against Crush's shared server.

**Example outcome:**

> `paseo provider diagnostic crush` reports `modes=2` and lists the models from your enabled providers.

When one task differs by platform or mode (Linux, macOS, Windows; `--shared`, `--managed`, external server), keep it in one guide with a section per variant. Each section is complete on its own.

## Reference pages

Reference pages provide facts for lookup during active work.

**Structure:**

- Organise by the structure of the thing described: one entry per CLI flag, environment variable, ACP method, Crush endpoint, or diagnostic record kind.
- Use H6 headings for individual entries, and tables for sets of values.
- Be exhaustive. List every flag, environment variable, exit code, endpoint, and capability.

**Include:**

- Every option, with its type and default.
- The backing `CRUSH_ACP_*` environment variable for each CLI flag.
- Conflicts, constraints, and error conditions.
- A brief example.

**Exclude:**

- Procedures. Link to the guide.
- Extended rationale. Link to `architecture.md`, `introduction.md`, or an ADR.
- Recommendations. State facts.

**Example flag entry:**

> ###### `--log-level`
>
> _(env: `CRUSH_ACP_LOG_LEVEL`, default: `info`)_
> Diagnostic file verbosity: `debug`, `info`, `warn`, `error`, or `off`. Setting `off` writes no file.

**Example endpoint entry:**

> ###### `POST /v1/workspaces`
>
> Opens a project directory on the Crush server. Accepts `path`, `client_id` (a version 4 UUID), and `env`. Returns the workspace `id` and the server's Crush `version`.

## Explanation pages

`docs/introduction.md` and `docs/architecture.md` explain how `acp-bridge` works and why. Use explanation sparingly, and link to it from guides rather than repeating it.

**Covers:**

- How ACP over stdio maps onto Crush's HTTP and SSE server.
- Server modes (`--shared`, `--managed`, external) and environment forwarding boundaries.
- Session sharing, subagent turn holding, permissions, and question handling.
- A Drawbacks or Limitations section stating what the bridge cannot do without apology.

**Structure:**

- Use paragraphs, not lists, for explanation.
- Introduce each concept as Definition → Purpose → Mechanics.
- Admit trade-offs and link to ADRs for settled decisions.

**Example:**

> The bridge forwards its environment only when opening a workspace on a local server: a Unix socket, a named pipe, or a loopback HTTP URL. Remote servers receive no environment, so credentials on the developer's machine never leave the host without explicit configuration on the server.

**Limitations example:**

> ## Limitations
>
> Crush reads files directly from disk and runs commands in its own environment. Unsaved editor buffers are invisible to the agent, and commands do not appear in the editor's terminals.
>
> Crush keeps one mode (`coder` or `plan`) per workspace directory. Switching mode in one session changes it for every Crush client open in that directory.

## Architecture decision records

ADRs live in `docs/adr/` and follow the template in `docs/adr/README.md`.

- Number records sequentially (`0001-...`, `0017-...`) and never renumber them.
- A changed decision gets a new record that supersedes the old one, and updates `docs/adr/README.md`.
- Keep each record to one decision: Context, Decision, and Consequences.

## File organisation

### File naming

- Lowercase kebab-case: `configure-paseo.md`, `cli-flags.md`.
- `.md` for every page.

### Directory structure

```text
README.md                         # Landing page, quick start, and direct doc links
CONTRIBUTING.md                   # Contributor toolchain, tests, live smoke suite, and trace recording
docs/
├── introduction.md               # Overview, Mermaid diagrams, mental model, and limitations
├── architecture.md               # Internal components, Mermaid diagrams, event flow, locking, and reconnect
├── guides/                       # Task-oriented how-to guides
│   ├── harnesses/                # ACP client configuration guides
│   │   ├── paseo.md
│   │   ├── acpx.md
│   │   ├── zed.md
│   │   ├── jetbrains.md
│   │   ├── neovim.md
│   │   └── other-clients.md
│   ├── install.md
│   ├── verify-releases.md
│   ├── server-modes.md
│   ├── provider-credentials.md
│   ├── share-with-crush-tui.md
│   └── diagnose-a-turn.md
├── reference/                    # Exhaustive lookup pages
│   ├── configuration.md
│   ├── acp-support.md
│   ├── crush-server.md
│   ├── diagnostics.md
│   └── paseo.md
├── adr/                          # Architecture decision records (point-in-time)
│   └── README.md
└── research/                     # Historical spikes and raw traces (point-in-time)
```

`docs/research/` is archival. New user-facing or contributor documentation belongs in `docs/guides/`, `docs/reference/`, `docs/architecture.md`, `docs/introduction.md`, or `docs/adr/`.
