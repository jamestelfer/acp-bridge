# Configure acpx

This guide runs `acp-bridge` from the command line with [acpx][acpx], a headless ACP client useful for scripting and smoke-testing your setup without an editor.

Verified live with `acpx` `0.22.0`.

## Prerequisites

- `acp-bridge` installed on your `PATH` (see [Installation](../../../README.md#installation)).
- Crush `v0.105.0` or later installed on your `PATH`.
- Node.js installed (for `npx`).
- Provider credentials exported in your shell (see [Configure provider credentials](../provider-credentials.md)).

## Send a one-shot prompt

1. Run `acpx` against `acp-bridge --shared` in your project directory:

   ```sh
   npx -y acpx@0.22.0 \
     --cwd /path/to/project \
     --agent "acp-bridge --shared" \
     --approve-all exec "Summarise this repository in three bullets."
   ```

   Replace `--approve-all` with your preferred approval flag if you want to review tool calls interactively.

2. Wait for the command to finish. `acpx` streams Crush's tool calls and reply to your terminal and exits once `session/prompt` returns.

Because `acp-bridge` holds `session/prompt` open until dispatched subagents and backgrounded fetches finish reporting ([ADR 15](../../adr/0015-hold-prompt-until-dispatched-subagents-report.md)), `acpx` receives the full final answer before disconnecting.

## Run against an external server

To target a `crush server` you started yourself instead of `--shared`:

1. Start `crush server`:

   ```sh
   CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
   ```

2. Point `--agent` at `--crush-url`:

   ```sh
   npx -y acpx@0.22.0 \
     --cwd /path/to/project \
     --agent "acp-bridge --crush-url http://127.0.0.1:8484" \
     --approve-all exec "Run 'echo hello > hello.txt' and reply with one word."
   ```

Contributors working inside this repository can also run `just acpx "<prompt>"`; see [`CONTRIBUTING.md`](../../../CONTRIBUTING.md#acpx).

[acpx]: https://github.com/openclaw/acpx
