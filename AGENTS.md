# acp-bridge

A Go command line project, shipped as a single static executable.

## Design, status and knowledge

- Design: `docs/architecture.md`; decisions: `docs/adr/` (numbered, never renumbered; a changed decision gets a new record that supersedes the old one, and `docs/adr/README.md` lists them all).
- Guiding principle: surface Crush's underlying capabilities and limits clearly to the user (with actionable errors) rather than hiding them; explicit workarounds remain valid when useful, so this is a default rather than an absolute rule.
- Requirements and status live in GitHub Issues on `jamestelfer/acp-bridge`. When a team of agents (OpenRig `sdlc-v1`) works here, its missions and slices track execution of those issues, and each slice's PR closes or references its issue. `plans/next-steps.md` is the historical spike tracker; don't add new work to it.
- Knowledge graduates into the repository: decisions to `docs/adr/`, Crush API findings to `docs/reference/crush-server.md`, editor findings to `docs/guides/harnesses/`, testing notes to `CONTRIBUTING.md`, and user-facing behaviour to `docs/guides/`, `docs/reference/`, or `README.md`.
- Documentation: read `.agents/skills/docs/SKILL.md` before writing or editing `README.md`, `CONTRIBUTING.md`, or anything in `docs/`.
- Verification: `just verify` before every commit; `just live -run TestSmoke` against a running `crush server` before calling bridge behaviour done.

## Decisions for the owner

Stop and ask before:

- changing the ACP surface the bridge advertises or the Crush API calls it depends on in a way not already covered by an accepted ADR or an issue's approach;
- superseding or rewriting an accepted ADR;
- adding a dependency or changing pinned tool versions in `mise.toml`;
- touching release, CI or repository-configuration workflows;
- pushing, opening or merging a PR.

## Go version

This project uses **Go 1.27**, which was released after the AI knowledge cutoff. Do not rely on training data for Go stdlib or dependency APIs — always fetch current documentation via Context7 before using an unfamiliar API.

All JSON encoding and decoding uses Go 1.27's `encoding/json/v2` (and
`encoding/json/jsontext` where needed). Importing the v1 `encoding/json` package
is categorically forbidden; the repository-wide `depguard` rule enforces this
for production code, tests, and tools.

## Build and test

```
just verify    # fmt + build + lint + test (run before committing)
just build     # produces dist/acp-bridge
just test      # go test ./...
just snapshots # regenerate go-snaps golden files for review
just fmt       # gofmt -w .
just lint      # golangci-lint run --build-tags live ./...  (the live-tagged tests too)
just xbuild    # goreleaser snapshot build across the full release matrix
just live      # drive the built binary against a running crush server (CRUSH_ACP_URL, LIVE_CWD)
just acpx "…"  # send one prompt through the built binary with acpx
just record-trace name action "prompt"…  # record a Crush SSE trace into testdata/ (CONTRIBUTING.md)
```

Tool versions (Go, golangci-lint, goreleaser, just, Crush, gcloud, Node) are pinned in `mise.toml`; run `mise install` to match CI. CI reads the same versions via `mise current`.

## Unit tests

- Use `github.com/stretchr/testify/assert` for independent checks and
  `github.com/stretchr/testify/require` for prerequisites after which the test
  cannot continue. **All assertions use Testify**: do not call `t.Error`,
  `t.Errorf`, `t.Fatal`, `t.Fatalf`, `t.Fail`, or `t.FailNow`, and do not build
  generic hand-written assertion helpers that duplicate Testify.
- Prefer the semantic Testify assertion (`NoError`, `ErrorIs`, `Equal`,
  `Contains`, `Len`, and so on) over asserting a precomputed boolean. Remember
  that `Equal` is type-sensitive; use `EqualValues` only when the production
  comparison intentionally permits equivalent numeric types.
- Use `require` only from the test goroutine. Collect worker-goroutine errors
  and assert them from the test goroutine.
- Every golden test uses `github.com/gkampitakis/go-snaps/snaps`; do not add
  ad-hoc `testdata/*.golden` readers or update flags. Use `MatchJSON` for JSON
  and `MatchSnapshot` for other values. Commit generated `__snapshots__` files,
  regenerate them with `just snapshots`, and review their diffs rather than
  editing them by hand.
- A package containing go-snaps tests must call `snaps.Clean` from its
  `TestMain` so obsolete snapshots fail the normal test run and can be removed
  during regeneration.
- Repeat a test with separate `go test` runs, not `-count=N`: go-snaps names
  snapshots by call order, so a second iteration in one run fails.
- End an SSE replay snapshot at the end of the prompt's run, the later of its
  final message and its `run_complete` (as `firstTurn` cuts): the events after
  it (such as `agent_event`) race the prompt response, so the snapshot flakes
  under `-race`.
- Test a recipe in the diagnose skill only on what the previous recipe printed:
  looking IDs up by prefix once hid a real defect.

## Test doubles for Crush

`internal/fakecrush` serves the part of the Crush API the bridge uses. Packages that start a child
process (`internal/crushserver`, `cmd/acp-bridge`) call `fakecrush.MaybeRunAsServer()` from `TestMain` and
spawn `os.Args[0]` as the `crush` executable, so tests need no external binary and run on every platform.

## Cross-platform rules

Linux, macOS and Windows on `amd64` and `arm64` are equal release targets. CI tests Linux and Windows; macOS is only cross-compiled, so keep its build-tagged code (`internal/crush/peer_bsd.go`) minimal. Use `path/filepath` for paths, keep filenames legal on Windows, build-tag anything POSIX-only, and keep `CGO_ENABLED=0`.

## Project layout

`cmd/acp-bridge/` holds the `main` package, built as the `acp-bridge` binary. Application logic grows into packages alongside it; `main` stays a thin layer over them.

## Commits and PR titles

Use Conventional Commits for all commit messages and PR titles. `pr-title.yml` enforces the format on PRs (the squash-merge commit is taken from the PR title). **Commit types carry version-bump semantics**: release-please is wired up, so `feat:` drives a minor bump and `fix:` a patch bump, and a `!`/`BREAKING CHANGE` drives a major.

| Type | When to use |
|---|---|
| `feat: <description>` | new user-visible feature (minor bump) |
| `fix: <description>` | bug fix (patch bump) |
| `chore:`, `docs:`, `refactor:`, `test:`, `ci:` | maintenance, no release |

## References in docs

Cite PRs, issues, ADRs, tests or file paths, never commit hashes. Branches are squash-merged and may be rewritten, so hashes go stale.

## Key conventions

- Every setting is a CLI flag backed by an environment variable through urfave/cli v3 `Sources`; the flag takes precedence. Diagnostics settings keep the `--log-*` names.
- Logging and diagnostics: log with `log/slog` through the logger from `internal/diag`, always the `*Context` methods and a constant message. Lint rejects the standard `log` package, `os.Stdout`/`os.Stderr` and `fmt.Print*` outside `cmd/acp-bridge/main.go`, and direct SDK sends to the editor. `REVIEW.md` holds the rules lint cannot check.
- `http.Server` always gets an explicit `ReadHeaderTimeout` and `IdleTimeout`.

### Turn state machine

- **Decide in `internal/turn`, act in `internal/bridge`.** Turn lifecycle decisions (run matching, steer admission, busy-check commit, open child-call ownership, cancellation, and lost-run policy) live in `internal/turn`. Goroutines, timers, HTTP calls, and editor flushes live in `drivePrompt` and never make policy decisions.
- **No silent authority.** Every async effect (timer, REST check, cancel worker) carries `(promptGen, workRev)` or an attempt ID. Results return as typed events; `internal/turn` decides whether to accept or discard them.
- **One linearisation point per commitment.** Never read two independently locked snapshots and act on their combination. Any event that can invalidate a commit passes through the same coordinator boundary as the commit itself.
- **No `time.AfterFunc` or bare channels for turn state.** Turn timers are effects owned by `drivePrompt`, tested with `testing/synctest`.
- **Bug fixes start as pure event replays.** Reproduce a stuck or premature turn as a sequence of `turn.Event` values in `internal/turn` before touching `fakeCrush` or live tests.

## Releases

release-please opens a release PR from Conventional Commits on `main`. Merging it creates a draft release and pushes the `v*` tag; `release.yml` then runs the shared chinmina GoReleaser workflow, which builds the matrix, generates `install.sh` via binstaller, attests provenance, publishes the draft, and commits the Homebrew cask to `jamestelfer/homebrew-tap` and the Nix recipe to `jamestelfer/nixpkgs`. The workflows mint keyless tokens through octo-sts, against the `release-please-acp-bridge`, `release-acp-bridge` and `release-tap` trust policies in `jamestelfer/.github`. Repository configuration follows `docs/reference/repository-configuration.md` in `chinmina/.github`.

## Versioning

`version.txt` is the committed version. release-please (`release-type: simple`) rewrites it, alongside `.release-please-manifest.json`, in every release PR. Every build injects the version through ldflags into `cmd/acp-bridge/version.go`:

- `just build` and `just xbuild` (GoReleaser snapshot) build an unreleased build: `version.txt` plus semver build metadata, such as `0.1.0+dev.3a54b2e`. Build metadata, unlike a prerelease suffix, never sorts before the release it follows.
- The GoReleaser release build reports the tag's version and sets `main.release=true`.
- Plain `go build`/`go install` falls back to Go's embedded build info. It is a release only when the module version is a release tag (`vX.Y.Z`, as `go install …@v0.1.0` records), never for a pseudo-version or `(devel)`.

`main` passes the result to `bridge` as `buildinfo.Info`, which `--version` and the ACP `initialize` response's `agentInfo.version` both report. `Info.Release` distinguishes release from unreleased builds.

## Major dependencies

Use Context7 for up-to-date documentation — do not guess at APIs. Query the Context7 ID before using any unfamiliar or version-sensitive API (Go 1.27 and several of these post-date the knowledge cutoff). Every ID below has been resolved and confirmed to exist; do not invent one.

| Library / source | Context7 ID | Notes |
|---|---|---|
| `github.com/urfave/cli/v3` | `/urfave/cli` | **The CLI framework. All command line argument handling uses urfave/cli v3** — never `flag`, never a hand-rolled parser. Note v3 is `cli.Command`, not v2's `cli.App`, so most v2 answers do not transfer |
| GoReleaser | `/goreleaser/goreleaser` | Release/snapshot builds; ldflags inject `main.version`/`release`/`commit`/`date` (see Versioning) |
| `github.com/stretchr/testify` | `/stretchr/testify` | All unit-test assertions; use `assert` for independent checks and `require` for prerequisites |
| `github.com/gkampitakis/go-snaps` | `/gkampitakis/go-snaps` | All golden/snapshot tests; JSON uses `snaps.MatchJSON` |

The Go stdlib is not on Context7: use upstream docs directly. Watch for Go 1.27 idioms the linter enforces, such as `errors.AsType[T](err)` over `errors.As(err, &target)`.

### CLI conventions

`run(args, stdout, stderr) int` stays a pure function of its arguments so it is
testable without a process boundary. urfave/cli's default `ExitErrHandler`
writes to a package global and calls `os.Exit`, so it is replaced with a no-op
and exit-code mapping is done in `run`. Exit codes: `0` success, `1` runtime
failure, `2` usage error.
