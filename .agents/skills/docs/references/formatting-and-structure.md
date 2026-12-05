# Formatting and structure

Prose-level decisions: lists or paragraphs, sentence structure, and inline formatting.

## Prose or lists

### Paragraphs

Use paragraphs for:

1. Conceptual explanation: what something is or why it matters.
2. Context before a procedure.
3. "How it works" sections describing system behaviour.

Keep paragraphs to one to three sentences. A run of one-sentence paragraphs reads as badly as one long paragraph. Fuse a claim with the mechanism that justifies it.

**Bad:**

> The bridge opens one workspace per directory.
>
> All sessions in that directory reuse it.
>
> Each workspace has one event stream.

**Good:**

> The bridge opens one Crush workspace per directory and reuses it across every session in that directory. All sessions there share a single SSE event stream and client ID.

### Numbered lists

Use numbered lists for sequential procedures and for ordered prerequisites.

```markdown
1. Start a Crush server with an extended idle timeout:

   ```sh
   CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
   ```

2. Point the editor at `acp-bridge` with `--crush-url http://127.0.0.1:8484`.
```

### Bullet lists

Use bullet lists for parallel options, feature lists, and sets of fields.

> `acp-bridge` supports three server modes:
>
> - `--shared`, which connects to Crush's per-user shared server and starts it detached if needed.
> - `--managed`, which supervises a dedicated child `crush server` and stops it on exit.
> - `--crush-url`, which connects to an already-running `crush server`.

## Sentence structure

### Length

Aim for sentences under 20 words. Medium-length sentences are acceptable when clarity requires.

**Good:**

- "Each session has its own model." (6 words)
- "The bridge exits with code 2 on unknown or conflicting flags." (11 words)

**Bad:**

- "In order to make sure that your Paseo provider picks up any changes you have made to your Crush configuration, you will want to run the diagnostic command so the cached list of models is refreshed." (36 words)

### Instructions

Start instructions with the action verb. Add context after the command.

**Good:**

- "Set `CRUSH_CLIENT_SERVER=1` so the Crush TUI connects to the shared server."
- "Run `paseo provider diagnostic crush` to refresh Paseo's cached model list."

**Bad:**

- "You should set `CRUSH_CLIENT_SERVER=1` when running the Crush TUI."
- "In order to refresh Paseo's cached model list, run `paseo provider diagnostic crush`."

### Parentheses

Use parentheses for brief clarifications or examples: "(for example, `coder` or `plan`)".

## "As you go" collection

Guides that collect values across steps mark each value where it is produced, named after the variable or field it fills.

**Example introduction:**

```markdown
## As you go

Values to save are marked like this: **Save as `SESSION_ID`**.
```

**Example step:**

```markdown
2. Copy the session ID returned by `session/new`. **Save as `SESSION_ID`**.
```

The reader finishes the guide holding every value they need.

## Formatting conventions

### Headings

Headings are sentence case, one to four words, and name what the section covers or state its rule.

**Good:**

- `## Server modes`
- `## Provider credentials`
- `## Diagnostic files`

**Bad:**

- `## Why you should use shared mode instead of managed mode` (long; the claim belongs in the body)
- `## Sessions, not workspaces` ("X, not Y" shape)
- `## Details` (a bare category that describes nothing)

Other pages link to heading anchors. Renaming a heading breaks those links, so search for the anchor first.

### Bold

Use bold for critical warnings, values the reader must collect, and keywords in prose.

- "Diagnostic files at `debug` level hold **unredacted** payloads and environment variables."
- "Copy the returned ID. **Save as `SESSION_ID`**."

### Inline code

Use inline code for:

- Flags and environment variables: `--shared`, `CRUSH_ACP_LOG_LEVEL`
- Commands: `acp-bridge --shared`, `just verify`
- File paths, sockets, and pipes: `~/.paseo/config.json`, `crush-<uid>.sock`, `\\.\pipe\crush-<sid>.sock`
- ACP methods and update kinds: `session/prompt`, `elicitation/create`, `usage_update`
- Crush routes and JSON fields: `POST /v1/workspaces`, `run_id`, `parent_session_id`
- Mode and status values: `coder`, `plan`, `end_turn`

### Code blocks

- Always set a language: `sh`, `json`, `go`, `yaml`, `text`.
- Leave out shell prompts (`$`) so commands copy cleanly.
- Show the minimum configuration for the task, not a whole file.
- Use placeholders such as `<api-key>` or `<session-id>` for secrets and instance values.

### Links

#### Internal links

Use relative paths with the `.md` extension. GitHub resolves these, and they keep working in a local clone.

```markdown
[architecture](../architecture.md)
[ADR 15](../adr/0015-hold-prompt-until-dispatched-subagents-report.md)
[provider credentials](./provider-credentials.md#shared-mode)
```

Link source code by repository path: [`main.go`](../../cmd/acp-bridge/main.go). Never link to a commit hash or a line number on `main`, because both go stale.

#### External links

Use reference-style definitions at the end of the document.

```markdown
Release artifacts carry [Sigstore][sigstore] build provenance attestations.

[sigstore]: https://www.sigstore.dev/
```

Write local addresses as inline code: `http://127.0.0.1:8484`, `unix:///tmp/crush.sock`.

### Diagrams

GitHub renders ` ```mermaid ` blocks. Use a diagram only when it shows a mechanism the prose cannot, such as the message flow across editor, `acp-bridge`, and `crush server`.

Use a `text` code block for simple topologies, directory trees, and trace layouts. Text diagrams are easier to diff and keep accurate.
