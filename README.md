<h1>
  <picture>
    <source srcset="docs/assets/header@2x.jpg 2x, docs/assets/header.jpg 1x" type="image/jpeg">
    <img src="docs/assets/header.jpg" srcset="docs/assets/header.jpg 1x, docs/assets/header@2x.jpg 2x" alt="ACP Bridge" width="800">
  </picture>
</h1>

> [!NOTE]
> **Working, but experimental.** The bridge can already self-host, though it
> needs more real-world traffic against a wide variety of models to harden.

An [Agent Client Protocol](https://agentclientprotocol.com) (ACP) bridge for
[Crush](https://github.com/charmbracelet/crush). The bridge speaks ACP over stdio and talks to a
running `crush server`, so an ACP editor and the Crush TUI work in the same sessions.

Requires Crush 0.105.0 or later; the bridge refuses an older server when a session opens.

## Installation

Pre-built binaries for Linux, macOS, and Windows (amd64 and arm64) are published to
[GitHub Releases](https://github.com/jamestelfer/acp-bridge/releases). Every artifact
carries a build provenance attestation; see [Verifying releases](#verifying-releases).

<details>
<summary><strong>mise (recommended)</strong></summary>

[mise](https://mise.jdx.dev/) installs from GitHub Releases and verifies the
artifact's checksum and build provenance attestation:

```sh
mise use -g github:jamestelfer/acp-bridge
```

</details>

<details>
<summary><strong>Install script</strong></summary>

Each release includes an installer that detects your platform and checks the
download against the checksums embedded in the script:

```sh
curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh | sh
```

It installs to `~/.local/bin`. Pass `-b` for another directory. To pin a
version, fetch the script from that release, so its embedded checksums match:

```sh
curl -fsSL https://github.com/jamestelfer/acp-bridge/releases/download/v1.2.3/install.sh \
  | sh -s -- -b /usr/local/bin v1.2.3
```

The script has its own attestation. A verified script holds the genuine checksums
for its release and enforces them on the binary, so verifying the script covers
the binary for that release:

```sh
curl -fsSL -O https://github.com/jamestelfer/acp-bridge/releases/latest/download/install.sh
gh attestation verify install.sh --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
sh install.sh
```

</details>

<details>
<summary><strong>Homebrew</strong></summary>

```sh
brew install jamestelfer/tap/acp-bridge
```

</details>

<details>
<summary><strong>Nix</strong></summary>

```sh
nix profile install github:jamestelfer/nixpkgs#acp-bridge
```

</details>

<details>
<summary><strong>Manual download</strong></summary>

Download the archive for your platform, verify its provenance, and put the binary on your `PATH`:

```sh
OS=linux ARCH=amd64   # or darwin/windows, arm64
curl -fsSLO "https://github.com/jamestelfer/acp-bridge/releases/latest/download/acp-bridge_${OS}_${ARCH}.tar.gz"
gh attestation verify "acp-bridge_${OS}_${ARCH}.tar.gz" --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
tar -xzf "acp-bridge_${OS}_${ARCH}.tar.gz" acp-bridge
install -m 0755 acp-bridge ~/.local/bin/
```

Windows archives are `.zip`.

</details>

<details>
<summary><strong>go install</strong></summary>

Builds from source report the module version, such as `v0.1.0`, instead of the
release build metadata.

```sh
go install github.com/jamestelfer/acp-bridge/cmd/acp-bridge@latest
```

</details>

## Verifying releases

Release archives and `install.sh` carry a
[build provenance attestation](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations/using-artifact-attestations-to-establish-provenance-for-builds)
created with [Sigstore](https://www.sigstore.dev/) keyless signing. Each artifact
is bound, by digest, to the source commit and the workflow run that built it.
No long-lived signing key exists.

Verify a downloaded artifact with the [GitHub CLI](https://cli.github.com/) (2.49.0 or later):

```sh
gh attestation verify acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge \
  --signer-workflow chinmina/.github/.github/workflows/goreleaser-release.yml
```

`--repo` checks the source repository. `--signer-workflow` is required because
the artifacts are signed by the shared release workflow in `chinmina/.github`,
not by a workflow in this repository.

`checksums.txt` lists every archive. After downloading it alongside an archive, check with
`sha256sum --check --ignore-missing checksums.txt`, or `shasum -a 256 --check --ignore-missing checksums.txt` on macOS.

Releases are immutable: once published, their assets cannot be changed and
their tag cannot be moved. GitHub records a release attestation of the tag,
commit, and every asset. Check a downloaded file against it with GitHub CLI
2.81.0 or later:

```sh
gh release verify-asset v1.2.3 acp-bridge_linux_amd64.tar.gz --repo jamestelfer/acp-bridge
```

## Usage

### Recommended: share Crush's own server

`--shared` connects to Crush's per-user shared server, the one `crush` uses when run with
`CRUSH_CLIENT_SERVER=1`. If no server answers, the bridge starts one in the background.

```sh
acp-bridge --shared
```

- The server outlives the bridge that started it. It exits on Crush's idle timeout, 60 seconds after its
  last client leaves.
- Any number of bridges, and Crush TUIs, use the one server. Several agents can work in the same directory.
- The server listens on a Unix socket: `crush-<uid>.sock` in `$XDG_RUNTIME_DIR`, or in the temporary
  directory. `--crush-socket` overrides it.
- On Windows the server listens on a named pipe instead: `\\.\pipe\crush-<sid>.sock`, where `<sid>` is the
  user's SID. `--crush-socket` takes a pipe name there, such as `\\.\pipe\my-crush`. The bridge refuses a pipe
  whose server runs as another user, as Crush does.
- A server the bridge starts logs to `acp-bridge/shared-server.log` in the user cache directory.
- If the server goes away, the bridge reconnects and starts a new one. A turn in flight ends with an error;
  prompts sent while it reconnects wait for it.
- `crush` must be on `PATH`, or pass `--crush-bin`.
- Windows support is not verified live on Windows. It is cross-compiled, and its tests run against a fake
  Crush in the Windows CI job. `--managed` remains the fallback there.

Set provider credentials on the bridge. See [Provider credentials](#provider-credentials).

### Self-contained: one server per bridge

`--managed` starts `crush server` as a child process on a free local port, connects to it, and stops it
when the editor disconnects. The bridge raises `CRUSH_SERVER_IDLE_TIMEOUT` to 86400 seconds (24 hours)
unless it is already set, and removes the server's temporary cache directory when it exits.

```sh
acp-bridge --managed
```

Crush allows one server per project. A second `--managed` bridge in the same directory fails to open
it: "data directory already in use by another crush process". Use `--shared` to run several agents in one
directory.

### Or: connect to a server you run

#### 1. Start a Crush server

```sh
crush server --host http://127.0.0.1:8484
```

The server needs a provider with credentials. See [Provider credentials](#provider-credentials).

The server exits 60 seconds after its last workspace is released, or 60 seconds after it starts if no
client opens one. Start the bridge's first session within that window, or raise the limit with
`CRUSH_SERVER_IDLE_TIMEOUT` (seconds):

```sh
CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
```

`0` shuts the server down immediately when it goes idle. It does not disable the shutdown.

#### 2. Point the editor at the bridge

Configure the editor to run `acp-bridge` as an ACP agent over stdio. For an editor with a
`command` and `args` agent entry:

```json
{
  "command": "acp-bridge",
  "args": ["--crush-url", "http://127.0.0.1:8484"]
}
```

`--crush-url` also accepts a Unix socket (`unix:///path/to/crush.sock`) or, on Windows, a named pipe
(`npipe:////./pipe/my-crush`).

### Provider credentials

Crush reads provider credentials from environment variables, such as `ANTHROPIC_API_KEY`, or
`VERTEXAI_PROJECT` and `VERTEXAI_LOCATION` for Vertex AI. It resolves them when a client first opens a
directory, and drops every provider whose variables are missing. A directory with no usable provider
refuses every prompt. When another provider still has credentials, Crush replaces a model whose provider
it dropped with that provider's default model and saves the replacement as your preferred model. The
bridge cannot detect this case: check the model the editor shows after changing credentials.

The bridge sends its environment when it opens a directory on a local server, as Crush clients do: a Unix
socket, a named pipe, or a `--crush-url` whose host is `localhost` or a loopback address. A server on another
machine receives no environment. The bridge refuses a socket or pipe whose server runs as another user.

The first client to open a directory sets its environment for every later client. A later bridge with
different variables changes nothing until the server restarts.

| Mode | Where to set the credentials |
|---|---|
| `--shared` | The bridge's environment, such as Paseo's provider `env`. The bridge sends it to the shared server, whichever client started it. Every Crush TUI on the same server needs the same variables: if a TUI opens the directory first, its environment wins. To change them, stop every client of the server and wait for its idle timeout. |
| `--managed` | The bridge's environment. The child `crush server` inherits it, and the bridge also sends it on open. Restart the bridge to change them. |
| External server on this machine | The bridge's environment, as for `--shared`, or the shell that starts `crush server`. Restart the server to change them. |
| External server on another machine | The environment of the process that starts `crush server` on that machine. The bridge sends nothing. |

Credentials that are not environment variables live on the machine that runs the server: an `api_key` in
Crush's `crush.json`, Google Application Default Credentials for Vertex AI
(`gcloud auth application-default login`), AWS profiles for Bedrock, or a `crush login` sign-in.

When a prompt fails for want of credentials, the editor receives an error naming the provider of the current
model and the variables it reads. The error's `data` carries the same as `provider` and `variables`. A turn
that a provider rejects, for example for an invalid key, fails with Crush's account of the error. At
`session/new`, the bridge logs a warning when Crush cannot run the current model.

### Flags

Every flag has a `CRUSH_ACP_*` environment variable override; CLI flags take precedence over environment variables. Boolean variables accept `true`/`false` or `1`/`0`.

| Flag | Environment | Description |
|---|---|---|
| `--shared` | `CRUSH_ACP_SHARED` | Use Crush's per-user shared server, starting it if needed. Conflicts with `--managed` and an explicit `--crush-url`. |
| `--crush-socket` | `CRUSH_ACP_CRUSH_SOCKET` | The `--shared` server's Unix socket, or named pipe on Windows. Defaults to Crush's own. Rejected without `--shared`. |
| `--managed` | `CRUSH_ACP_MANAGED` | Run `crush server` as a child process. Conflicts with `--shared` and an explicit `--crush-url`. |
| `--listen` | `CRUSH_ACP_LISTEN` | `host:port` for the `--managed` server. Defaults to a free local port. Rejected without `--managed`. |
| `--crush-bin` | `CRUSH_ACP_CRUSH_BIN` | The `crush` executable for `--shared` and `--managed`. Defaults to `crush`. |
| `--crush-url` | `CRUSH_ACP_URL` | Base URL of the Crush server: `http://`, `unix://`, or `npipe://` on Windows. Defaults to `http://127.0.0.1:8484`. |
| `--cwd` | `CRUSH_ACP_CWD` | Open this directory in Crush for every session, ignoring the directory the editor sends. |
| `--subagent-hold-limit` | `CRUSH_ACP_SUBAGENT_HOLD_LIMIT` | How long a prompt, after its own reply, waits for the subagents it started before answering anyway, such as `10m`. Their later work then reaches the editor outside the prompt, where some editors drop it. Defaults to `0`: wait until they finish. |
| `--log-level` | `CRUSH_ACP_LOG_LEVEL` | Level of the diagnostic file: `debug`, `info`, `warn`, `error` or `off`. `off` writes no file. Defaults to `info`. |
| `--log-dir` | `CRUSH_ACP_LOG_DIR` | Directory for this run's diagnostic file, one new file per run. Defaults to `acp-bridge/diagnostics` in the user cache directory; `--help` shows the resolved path. |

Diagnostics are structured records ([`log/slog`](https://pkg.go.dev/log/slog), JSON lines) written to
a per-run file, never to stdout or stderr. Stdout carries ACP messages only. Stderr carries only usage
errors, one warning if the diagnostic file cannot be created, and one line if the bridge exits on a
fatal error. The file can hold your environment at `debug`, so treat it as private.

Each ACP session opens Crush in the directory the editor sends in `session/new`. The bridge fails at
startup with a clear message if the server is unreachable.

### Share the session with the Crush TUI

Run Crush with `CRUSH_CLIENT_SERVER=1`. With `--shared`, no address is needed. Otherwise pass the server's
`--host`. The ACP session ID is the Crush session ID: `session/new` creates the Crush session at once and
returns its ID, and `session/load` and `session/resume` take any Crush session ID from that directory.

```sh
CRUSH_CLIENT_SERVER=1 crush --cwd /path/to/project --session <session-id>
```

When the bridge exits, it deletes the sessions it created that nobody prompted, so editor probes leave no
empty `ACP` sessions in Crush's history. A session that received a prompt from any client is kept. Clean-up
also runs on `SIGINT` and `SIGTERM`, and a `--managed` server stays up until it finishes. A bridge that is
killed outright (`SIGKILL`) cannot clean up, and its empty sessions remain. So can a `--managed` bridge
stopped with Ctrl-C in a terminal, which interrupts its `crush server` child too.

Without `CRUSH_CLIENT_SERVER=1`, Crush 0.102.0 ignores `--host` and runs its own agent against the same
database. Sessions then appear in history, but turns are not shared live: the TUI and the editor do not
see each other's output until a restart. Clients also send their own environment to the server, so a
TUI that needs a provider must have the same provider variables set.

### Models and modes

Each session offers Crush's models, from every enabled provider, and two modes: `coder` and `plan`. Plan
analyses and prepares plans without modifying files.

Each session has its own model. Changing it switches only that session, from its next turn, including
mid-conversation; other sessions, new sessions and Crush's configuration keep the default, so nothing is
written to the project's `.crush/crush.json`.

Crush keeps one mode per directory, not per session. Changing it affects every Crush client in that
directory, and is refused while a turn runs.

### Use with Paseo

[Paseo](https://paseo.sh) runs any ACP agent from `~/.paseo/config.json`, so no plugin is needed. Add a
provider that runs the bridge in shared mode, then run `paseo reload`:

```json
{
  "agents": {
    "providers": {
      "crush": {
        "extends": "acp",
        "label": "Crush",
        "command": ["/path/to/acp-bridge", "--shared", "--crush-bin", "/path/to/crush"],
        "env": { "VERTEXAI_PROJECT": "my-project", "VERTEXAI_LOCATION": "global" }
      }
    }
  }
}
```

Paseo starts one bridge per agent. The bridges share one Crush server, so several agents can work in
the same directory. Each agent works in its own directory, including a git worktree. Paseo lists Crush's
models and modes, and asks for a mode when it creates a Crush agent. Permission requests appear in Paseo
with the command to be run, or the diff of a file edit. Crush's questions are never permission requests:
Paseo gets them as a form if it advertises form elicitation, and otherwise Crush asks in plain chat text.

Paseo caches each provider's model list. Run `paseo provider diagnostic crush` to refresh it after
changing Crush's providers.

### Try it without an editor

[acpx](https://github.com/openclaw/acpx) is a headless ACP client. With a server running and `LIVE_CWD`
set to a project directory:

```sh
just acpx "Run the shell command 'echo hello > hello.txt' and reply with one word"
```

## ACP support

Supported:

- `initialize`, `session/new` and `session/prompt`, with streamed text and reasoning.
- Tool calls with kind, title, input, output and file locations.
- Diffs for Crush's `edit`, `multiedit` and `write` tools, in tool calls and in permission requests. The
  diff covers the whole file, from Crush's permission request or edit result. Until one arrives, an edit
  shows each replaced fragment. A write Crush does not ask about, such as one already allowed for the
  session, records only a unified diff, which is shown as text.
- Permission requests: allow once, allow for the session, and reject. A subagent's requests are asked in
  the session that dispatched it, with the subagent's tool call, so a subagent that writes a file does not
  stall waiting for an answer no editor sees.
- Questions from Crush's `question` tool. An editor that advertises form elicitation (`elicitation.form`)
  gets each batch as one form, with every question optional and a free-text box beside each single- or
  multi-choice question; submitting answers the batch, declining skips every question and lets the turn continue, and
  cancelling cancels the batch and ends Crush's turn. Any other editor gets no question UI: the bridge
  answers the batch at once with empty answers and a note telling the model to ask in plain text, so the
  model asks in chat. A batch that looks like it asks for a password, key, token or other credential is
  never shown as a form; it goes to chat even for a form-capable editor. Questions are never sent as
  permission requests, so an editor that auto-approves permissions cannot answer them by accident.
- Plans. The todo list Crush's `todos` tool keeps is sent as the session's plan each time it changes,
  including when it is cleared. `session/load` sends the stored plan after the history, and
  `session/resume` sends it on its own. A subagent's todo list is not shown.
- Subagents. A prompt that dispatches subagents, or whose `agentic_fetch` moves to the background, stays
  open until they have reported and the turns their reports start have replied, so everything they do,
  their permission requests included, arrives inside the prompt
  ([ADR 15](docs/adr/0015-hold-prompt-until-dispatched-subagents-report.md)). The prompt stays busy for as
  long as they work; `--subagent-hold-limit` bounds the wait. Cancelling the prompt stops its subagents
  too. A prompt sent while one is held answers the held prompt at once; the subagents carry on.
  A subagent's tool calls are shown in the prompt's session, titled with the subagent's label, and each
  report as a finished tool call; the subagent's own text and reasoning are not shown. The subagent tools
  have titles such as `Dispatch create-notes (write)`.
- `session/cancel`. The prompt returns the `cancelled` stop reason.
- Turn failures. A turn Crush ends with an error fails the prompt with Crush's account of it. A prompt that
  fails for want of provider credentials names the provider and its variables.
- Image and embedded-resource prompts, sent to Crush as attachments. Text resources are inlined into the
  prompt; an image is refused when the session's model cannot see it. Resource links appear in the prompt
  text for Crush to read itself. A prompt needs text or a text attachment.
- User messages typed in other Crush clients, shown in the editor as they arrive.
- Context usage and cost (`usage_update`): how many tokens the context window holds, out of the session's
  model's window, and the session's cost in USD, subagents' included. Sent as they change, and on
  `session/load` and `session/resume`. Nothing is sent for a model whose context window Crush does not
  know, and the cost is left out where Crush records none, such as flat-rate providers.
- Model selection (`session/set_config_option`) and the `coder` and `plan` modes (`session/set_mode`).
- Re-subscribing when the event stream drops (keeping turns in flight alive while the server stays up),
  and reconnecting if the server restarts.
- Session titles: when Crush names a session after its first prompt, or another client renames it, the editor receives a `session_info_update` with the new title and the time of the session's last activity. The bridge's placeholder title, `ACP`, is never sent, and subagent sessions' titles are not.
- `session/load`, `session/resume` and `session/list`. Loading replays the stored conversation: user messages, reasoning, tool calls and replies, then the plan. The list covers one directory's conversations, newest first, and leaves out sub-agent and empty sessions. Without a `cwd`, it covers only the directories the bridge already has open.

Not supported:

- Editor file system and terminal delegation. Crush reads files from disk, so unsaved buffers are invisible,
  and commands do not appear in the editor's terminals. Crush has no way to hand a tool to a client
  ([ADR 12](docs/adr/0012-no-editor-fs-terminal-delegation.md)).
- Audio prompts, and embedded binary resources other than images and text.
- `authenticate`, `logout`, `session/close`, `session/delete` and the unstable `session/set_model`. The bridge
  advertises none of them, and offers models as a config option instead.

## Development

Run `mise install` for the pinned toolchain, then `just verify` before committing.
See `AGENTS.md` for conventions, and `docs/` for design and reference:

- [Architecture](docs/architecture.md)
- [Architecture decision records](docs/adr/README.md)
- [Crush server reference](docs/crush-server.md)
- [Paseo](docs/paseo.md)
- [Testing](docs/testing.md)

Tests replay SSE traces recorded from Crush 0.102.0 (`testdata/*.sse`) through the translator and the
bridge, with go-snaps snapshots of the output. `just live` drives the built binary against Crush and a
real model: `TestSmoke` starts its own temporary `crush server` when `CRUSH_ACP_URL` is unset, while
`TestLiveSession` and `TestLiveModelSwitch` need `CRUSH_ACP_URL`, `LIVE_CWD`, and a configured provider.

## Licence

Apache 2.0. See `LICENSE`.
