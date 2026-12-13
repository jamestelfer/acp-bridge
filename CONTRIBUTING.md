# Contributing

Development workflow, testing layers, live smoke tests, trace recording, and contribution conventions for `acp-bridge`.

Read [architecture](docs/architecture.md), [ADRs](docs/adr/README.md), and the [Crush server reference](docs/reference/crush-server.md) before making behavioural changes. Code conventions and agent guidelines live in [`AGENTS.md`](AGENTS.md) and [`REVIEW.md`](REVIEW.md).

## Toolchain setup

Tool versions (Go 1.27, `golangci-lint`, `goreleaser`, `just`, `crush`, `gcloud`, and Node.js) are pinned in [`mise.toml`](mise.toml).

1. Install the pinned toolchain with [mise][mise]:

   ```sh
   mise install
   ```

2. Run the full local verification suite:

   ```sh
   just verify
   ```

   `just verify` runs `gofmt`, builds `dist/acp-bridge`, runs `golangci-lint` (with the `live` tag, so the live tests are linted too), and runs `go test ./...`. Run it before every commit.

## Common tasks

| Command | Action |
| --- | --- |
| `just verify` | Format, build, lint, and run all unit tests |
| `just build` | Build `dist/acp-bridge` with `version.txt` plus `+dev.<commit>` metadata |
| `just test` | Run `go test ./...` |
| `just snapshots` | Regenerate `go-snaps` golden files |
| `just lint` | Run `golangci-lint run --build-tags live ./...`, which also lints the live-tagged tests |
| `just xbuild` | Run a GoReleaser snapshot build across the full release matrix |
| `just live` | Build and run live tests under `internal/live/` against a real Crush server |
| `just acpx "<prompt>"` | Send one prompt through the built binary with `acpx` |
| `just record-trace <name> <action> <prompt>...` | Record a Crush SSE trace into `testdata/` |

## Commit and PR conventions

Commit messages and PR titles follow [Conventional Commits][conventional-commits]. CI checks PR titles via `.github/workflows/pr-title.yml`, and `release-please` derives releases from squash-merged PR titles:

| Prefix | Release impact |
| --- | --- |
| `feat:` | Minor version bump |
| `fix:` | Patch version bump |
| `feat!:` / `BREAKING CHANGE` | Major version bump |
| `chore:`, `docs:`, `refactor:`, `test:`, `ci:` | No release |

Key codebase rules enforced by lint and review:

- Use Go 1.27 `encoding/json/v2` (and `encoding/json/jsontext`); importing `encoding/json` is forbidden by `depguard`.
- Use [`github.com/stretchr/testify`][testify] (`assert` and `require`) for all test assertions.
- Use [`github.com/gkampitakis/go-snaps`][go-snaps] for all golden tests (`MatchJSON` for JSON, `MatchSnapshot` otherwise) and call `snaps.Clean` from `TestMain`.
- Log through `log/slog` using `*Context` methods with constant messages via `internal/diag`. Do not write directly to `os.Stdout` or `os.Stderr` outside `cmd/acp-bridge/main.go`.
- Keep Linux, macOS, and Windows (`amd64` and `arm64`) builds working with `CGO_ENABLED=0`.
- Cite PRs, issues, ADRs, tests, or file paths in docs rather than commit hashes.
- Update documentation in the same change when altering user-facing or protocol behaviour.

## Testing layers

| Layer | Package | External requirements |
| --- | --- | --- |
| Translator replay | `internal/translate` | None |
| Bridge replay | `internal/bridge` | None |
| Crush HTTP client | `internal/crush` | None (`httptest` servers) |
| Server lifecycle and CLI | `internal/crushserver`, `cmd/acp-bridge` | None (`fakecrush` stands in for `crush`) |
| Live suite | `internal/live` (`live` build tag) | Crush `v0.105.0`+, configured provider, real model |
| Manual | `just acpx`, Paseo | Same as live |

### Fake Crush server

`internal/fakecrush` implements the subset of the Crush HTTP API used by start-up and lifecycle tests, plus test-only endpoints (`/_fake/env`, `/_fake/pid`, `/_fake/exit`).

Packages that spawn a `crush` process (`internal/crushserver` and `cmd/acp-bridge`) call `fakecrush.MaybeRunAsServer()` first in `TestMain`, then spawn `os.Args[0]` with `CRUSH_FAKE_SERVER` set to `serve`, `exit`, `silent`, or `wrapped` (a server run by a wrapper process). No external `crush` binary is needed for unit tests on any CI platform.

### Timing

Every wait and deadline in `internal/bridge` (13 settings behind 14 sites, listed on `timing` in `internal/bridge/timing.go`) is one duration in a `timing` value on the agent. Production runs with `defaultTiming`. Tests shorten them:

- `serveIn` and `startRawWith` apply `shortTiming` (`bridge_test.go`), so a test that never reaches a wait does not slow down.
- A test about one wait sets it with `bridge.WithTiming(func(tm *bridge.Timing) { tm.CancelGrace = 150 * time.Millisecond })`. Options apply in order, so this goes after the default. Prove the wait is what ended the call with a bound well under the production default, as the tests in `timing_test.go` do.
- Keep every test under 1 s. A test that needs a real delay, such as a server that restarts, uses the shortest one that still shows the ordering.
- A wait is a duration, not a fake clock: six of the sites are `context.WithTimeout` deadlines, five of them on Crush calls, which a fake clock would not reach (`awaitReplies` waits on the editor). To make a call outlast its deadline, wrap the backend so the call returns when its context ends (`stallingCrush` in `timing_test.go`).

### Editor double

`editor` in `internal/bridge/bridge_test.go` stands in for the editor.

- `onPermission` answers permission requests and receives the request's context, so a test can answer when the request ends.
- `holdUpdates` makes `SessionUpdate` block until the returned release is called or the update's context ends, and signals each update that reaches the gate. A held update delays the editor's handling of every later update, which the ACP library queues in order; the bridge's sends do not block. The client SDK closes the connection past 1024 queued notifications (`errNotificationQueueOverflow`), so a long replay under a held gate fails with a disconnect.

### Waiting for the bridge in a test

Do not sleep to show that something did not happen. Wait for something that happens after it, in order:

- `eventCounter` (`bridge_test.go`) counts the Crush events the bridge has translated and forwarded. Call `next(k)` before pushing k events and the function it returns after: once it returns, everything the bridge did synchronously for those events has happened; work it started in a goroutine, such as a permission or question handler, may still be running. So an absence can be asserted only for what the bridge does while it forwards an event.
- `awaitSpanEnd` and `awaitSpanStart` (`event_routing_test.go`) wait for a diagnostic span, such as the end of a question's ask, which follows the bridge's last act on the batch.
- Only latency sleeps remain in the tests, where a double stands in for a slow server.

### Snapshots

Golden tests use `go-snaps` and store snapshots in `__snapshots__/` directories beside the test files.

- Regenerate snapshots with `just snapshots` and inspect every diff before committing.
- Do not edit snapshot files by hand.
- Repeat snapshot tests with separate `go test` invocations instead of `-count=N`, because `go-snaps` indexes snapshots by call order within one run.
- End SSE replay snapshots at the end of the prompt's run (the later of its final message and its `run_complete`, as `firstTurn` cuts) so trailing events do not race under `-race`.

### Race detector

CI runs `go test -race ./...` on Linux. Run `go test -race ./...` locally on supported platforms before opening a PR.

## SSE trace replay

`testdata/*.sse` contains event streams recorded from Crush `v0.102.0` on Vertex AI unless noted otherwise:

| Trace | Covers |
| --- | --- |
| `bash-permission.sse` | `bash` call requesting permission, followed by a reply |
| `long-text-cancel.sse` | Streamed reply, followed by a cancelled turn |
| `edit-permission.sse` | `edit` and `multiedit` calls requesting permission |
| `write-permission.sse` | `write` creating a file (prompted) and overwriting it (unprompted) |
| `http-bash-allow.sse` | Allowed `bash` call recorded over `http://` |
| `unix-bash-deny.sse` | Denied `bash` call followed by a second prompt over `unix://` |
| `question-batch.sse` | `question` call asking `single_choice`, `yes_no`, and `free_text` questions over `unix://` |
| `todos-plan.sse` | Crush `v0.104.0`: `todos` planning three steps, advancing them, and clearing the list on a second prompt |
| `bash-progress.sse` | Crush `v0.105.0`: foreground `bash` call that prints as it runs, with `tool_progress` events |
| `background-shells.sse` | Crush `v0.105.0`: background shells started, waited on, listed, read, and stopped, and a foreground command moved to the background |
| `collide-report-turn-runid.sse` | Crush `v0.103.0`: prompt with `run_id` sent 0.3 s into a single-step subagent report turn |
| `collide-report-fold-runid.sse` | Crush `v0.103.0`: prompt with `run_id` sent during a multi-step report turn without folding into it |

`TestEveryTraceReplays` replays every `testdata/*.sse` file through `internal/translate`.

`testdata/subagents/` contains Crush `v0.103.0` and `main` traces promoted from the turn-policy spike (`docs/research/acp-subagents-background/08-turn-policy-spike.md`), covering dispatched, backgrounded, reopened, denied, stopped, and cancelled subagents. Most files include a `.sse.times` sidecar recording receive timestamps, prompts (`run_id`), and REST `is_busy` polls, replayed by `internal/subagent` (`TestReplayedTracesSettleAtTheEndOfTheirWork`) and `internal/bridge/hold_test.go`. Bridge tests shorten the hold quiet period from 400 ms to 20 ms (`testHoldQuiet`).

## Live tests

`just live` builds `dist/acp-bridge` and runs `go test -tags live -count=1 -timeout 120m -v ./internal/live/`. Pass additional `go test` arguments through `just live`, such as `just live -run TestSmoke`. Live tests require Crush `v0.105.0` or later.

### `TestLiveSession` and `TestLiveModelSwitch`

1. Start a Crush server with a long idle timeout:

   ```sh
   CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
   ```

2. Export `CRUSH_ACP_URL=http://127.0.0.1:8484` and `LIVE_CWD=/path/to/empty-dir`, with provider credentials in the environment.
3. Run the tests:

   ```sh
   just live -run TestLive
   ```

   `TestLiveModelSwitch` requires a second model from the default provider.

### `TestSmoke`

`TestSmoke` (`internal/live/smoke_test.go`) runs bridge-level checks once (session lifecycle, probe clean-up, SSE resubscription, `--managed` cache clean-up, missing-credential errors, and `--shared` isolation), then runs per-model checks in parallel across `SMOKE_MODELS`:

- **Replies:** multi-byte replies, 300 ordered lines, needle in a 40 KB prompt, and multi-turn memory.
- **Tools and permissions:** edits with diffs, multi-file turns, permission allow/deny/allow-session, failed tool recovery, 1,500-line output, quoted/Unicode output, parallel reads, and background shells started, waited on, and stopped.
- **Prompts, modes, and questions:** `plan` mode read-only check, image and PDF attachments and vision checks, resource links, chat fallback questions, form elicitation, and declined forms.
- **Cancellation, subagents, and sessions:** mid-stream, mid-permission, and mid-question cancellation; dispatched write subagents held until report with root permission relay and cancellation during hold; concurrent sessions on one bridge, `session/load` replay, and mid-conversation model switching.

Every check also asserts ACP protocol invariants (no turn content or permissions outside a prompt or load, no unannounced tool updates, non-empty tool titles, no status changes after completion, no pending tool calls at normal turn end, and streamed assistant text matching Crush's stored text). When `CRUSH_ACP_URL` is unset, `TestSmoke` starts and tears down its own temporary `crush server --debug`; server logs and each bridge's diagnostic file are kept in `dist/smoke-logs/<time>/`. Treat that directory as private (it is created owner-only): the diagnostic files hold the prompts and replies in full, and at debug level the bridge's environment, including any tokens in it. Do not share or attach them.

### Configure `TestSmoke`

`TestSmoke` reads your global Crush config plus three optional settings kept in `.envrc.private` (gitignored; copy from `.envrc.private.example`):

- Provider credential variables (such as `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`, or `AWS_PROFILE`).
- `SMOKE_MODELS`: comma- or whitespace-separated `provider/model` IDs. When unset, tests Crush's default model. The first two models act as each other's switch target. Run a single model by replacing `/` with `:` in `-run`, for example `just live -run 'TestSmoke/models/bedrock:us.anthropic.claude-haiku-5-5'`.
- `SMOKE_CRUSH_CONFIG_DIR`: directory whose `crush.json` and `crushrc` are copied into each test project (`testdata/smoke/local/` is gitignored; start from `testdata/smoke/crush.example.json` and `testdata/smoke/crushrc.example`). Both `.envrc.private` and `testdata/smoke/local/` are listed in `.worktreeinclude`.

### `TestDelete`

`TestDelete` checks that a session is stopped and gone once it is deleted: from the editor, through one of two directories that share a store, by another client, and by another client while the event stream is down. It starts its own Crush servers as `TestLostRun` does, and deletes only sessions it created there. It takes a few seconds.

### `TestLostRun`

`TestLostRun` checks how a prompt ends when its run ends while the event stream is down, and that a prompt Crush still has queued is not ended. It starts its own Crush servers with a scripted local model, so it needs no credentials and uses no tokens. It takes about 2.5 minutes.

### `TestHold`

`TestHold` keeps an ACP session open so you can attach a Crush TUI to it manually. Set `LIVE_HOLD` to a directory: the test writes `session-id` and `editor.log` there, sends `prompt.txt` whenever that file appears, and exits when a file named `stop` appears.

## `acpx`

`just acpx "<prompt>"` drives `dist/acp-bridge` with `acpx` (`--approve-all`), reading `CRUSH_ACP_URL` (default `http://127.0.0.1:8484`) and `LIVE_CWD`.

## Record a trace

`scripts/record-trace` records Crush SSE streams into `testdata/<name>.sse`.

1. Start a `crush server` with provider credentials:

   ```sh
   CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
   ```

2. Create a short, disposable working directory and run `just record-trace` with `RECORD_INIT=interactive`:

   ```sh
   mkdir -p /tmp/crushtrace/edit
   export CRUSH_ACP_URL=http://127.0.0.1:8484 LIVE_CWD=/tmp/crushtrace/edit
   RECORD_INIT=interactive just record-trace edit-permission allow "Edit hello.txt to say goodbye"
   ```

   Crush `v0.105.0` and later (after `v0.104.0`) build no agent on a fresh workspace until a client calls `POST …/agent/init`, so `RECORD_INIT=interactive` (or `RECORD_INIT=headless` to record a headless agent) is required on fresh workspaces. The action argument is `allow`, `allow_session`, or `deny`. Pass multiple prompt arguments for a multi-turn trace. A prompt argument of `/compact` (optionally followed by instructions) compacts the session, `/undo-compact` undoes the latest compaction, and `/wait SECS` pauses, such as for Crush to record session memory before a compaction. Set `option compaction tail-tokens` to a small number in the project's `crushrc` to make Crush keep a tail in a short session: `compact-tail.sse` and `compact-memory.sse` use `300`, and `compact-memory.sse` also sets `option compaction observe-memory true`. `CRUSH_ACP_URL` also accepts `unix://` URLs; keep Unix socket paths under 100 bytes.

   The first line of the trace is `: crush-version <version>`, the version Crush reports when the workspace opens (for example `v0.105.0`), so every trace says which Crush recorded it. It is an SSE comment: readers that take only `data:` lines skip it. The script stops without writing a trace when Crush reports no version.

3. For subagent, headless, or timed scenarios, set additional environment variables (full syntax in `scripts/record-trace`):

   | Variable | Effect |
   | --- | --- |
   | `RECORD_INIT` | Call `POST …/agent/init` as `interactive` or `headless` after workspace open (required on fresh workspaces with Crush after `v0.104.0`) |
   | `RECORD_SETTLE=1` | Keep recording until all descendant sessions are idle and quiet for `RECORD_QUIET` seconds (default `10`) |
   | `RECORD_TIMES=1` | Write `<out>.times` with per-event timestamps, prompts, and poll rows |
   | `RECORD_POLL=SECS` | Poll `is_busy` and queued counts across the session tree every `SECS` seconds |
   | `RECORD_CHILD_ACTION` | Permission answer for subagent requests (`none` leaves them unanswered) |
   | `RECORD_ON` | Event-triggered actions such as `report+0.3=prompt:Say hi` or `child_tool+4=cancel_child` |
   | `RECORD_RUN_ID=1` | Send each prompt with a fresh `run_id` |

4. Review the recorded file to remove any secrets or personal paths, add a replay or snapshot test, and run `just snapshots`.

[mise]: https://mise.jdx.dev/
[conventional-commits]: https://www.conventionalcommits.org/
[testify]: https://github.com/stretchr/testify
[go-snaps]: https://github.com/gkampitakis/go-snaps
