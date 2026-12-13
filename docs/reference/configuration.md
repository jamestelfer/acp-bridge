# Configuration

Command-line flags, environment variables, exit codes, and filesystem paths for `acp-bridge`.

`acp-bridge` takes no positional arguments. Passing any positional argument exits with code `2`.

Every flag has a backing `CRUSH_ACP_*` environment variable. Command-line flags take precedence over environment variables. Boolean variables accept `true`, `false`, `1`, or `0`, and can be overridden on the command line with `--shared=false` or `--managed=false`.

## Server mode flags

Select one server mode. `--shared` and `--managed` are mutually exclusive, and neither accepts an explicit `--crush-url` flag on the command line. When `--shared` or `--managed` is active, `CRUSH_ACP_URL` in the environment is ignored.

###### `--shared`

_(env: `CRUSH_ACP_SHARED`, type: bool, default: `false`)_

Connects to Crush's per-user shared server and starts it detached in the background if none answers. Supports multiple concurrent bridges and Crush TUIs in the same directory. Conflicts with `--managed` and an explicit `--crush-url`.

```sh
acp-bridge --shared
```

###### `--crush-socket`

_(env: `CRUSH_ACP_CRUSH_SOCKET`, type: string, default: Crush's per-user socket or pipe)_

Overrides the shared server address: a Unix socket path on Linux and macOS, or a Windows named pipe such as `\\.\pipe\my-crush`. Rejected unless `--shared` is set.

```sh
acp-bridge --shared --crush-socket /tmp/my-crush.sock
```

###### `--managed`

_(env: `CRUSH_ACP_MANAGED`, type: bool, default: `false`)_

Starts `crush server` as a supervised child process with `CRUSH_SPAWNED_SERVER=1` and stops it when the editor disconnects. If the bridge dies without stopping it, Crush closes its workspaces after its detach grace and exits on its idle timeout. Crush locks `.crush/` to one server per project directory, so a second `--managed` bridge in the same directory fails to open it. Conflicts with `--shared` and an explicit `--crush-url`.

```sh
acp-bridge --managed
```

###### `--listen`

_(env: `CRUSH_ACP_LISTEN`, type: string, default: free loopback port)_

Sets `host:port` for the `--managed` server so other Crush clients can attach to it. Preserves the server's cache directory on exit so `crush logs --host` can still read its logs. Start-up fails when another process is using the address. Rejected unless `--managed` is set.

```sh
acp-bridge --managed --listen 127.0.0.1:8484
```

###### `--crush-bin`

_(env: `CRUSH_ACP_CRUSH_BIN`, type: string, default: `crush`)_

Path or executable name of the `crush` binary used by `--shared` and `--managed`. With `--managed`, a wrapper script must `exec` the server, or run it as a child and pass `SIGTERM` on. Otherwise the server outlives the bridge until Crush's detach grace and idle timeout expire. On Windows, any wrapper can leave the server running until then.

```sh
acp-bridge --shared --crush-bin /path/to/crush
```

###### `--crush-url`

_(env: `CRUSH_ACP_URL`, type: string, default: `http://127.0.0.1:8484`)_

Base URL of an already-running `crush server`. Accepts `http://`, `unix://`, or `npipe://` on Windows (for example, `unix:///path/to/crush.sock` or `npipe:////./pipe/my-crush`). Conflicts with `--shared` and `--managed` when passed on the command line.

```sh
acp-bridge --crush-url http://127.0.0.1:8484
```

## Session and turn flags

###### `--cwd`

_(env: `CRUSH_ACP_CWD`, type: string, default: empty)_

Opens this directory in Crush for every session, ignoring the `cwd` sent by the editor in `session/new`, `session/load`, or `session/resume`.

```sh
acp-bridge --shared --cwd /path/to/project
```

###### `--subagent-hold-limit`

_(env: `CRUSH_ACP_SUBAGENT_HOLD_LIMIT`, type: Go duration, default: `0`)_

Maximum duration a prompt waits after its own reply for dispatched subagents and backgrounded `agentic_fetch` calls to report before answering anyway (see [ADR 15](../adr/0015-hold-prompt-until-dispatched-subagents-report.md)). Accepts Go duration strings such as `10m`. A value of `0` waits until all held subagent work finishes. Negative values exit with code `2`.

```sh
acp-bridge --shared --subagent-hold-limit 10m
```

## Diagnostics flags

###### `--log-level`

_(env: `CRUSH_ACP_LOG_LEVEL`, type: string, default: `info`)_

Verbosity of the per-run diagnostic JSON Lines file. Accepted values (case-insensitive): `debug`, `info`, `warn` (or `warning`), `error`, and `off`. Setting `off` writes no file. Unknown values exit with code `2`.

At `debug`, the diagnostic file records **unredacted** ACP messages, Crush HTTP bodies, SSE events, and forwarded environment variables. Treat `debug` files as private.

```sh
acp-bridge --shared --log-level debug
```

###### `--log-dir`

_(env: `CRUSH_ACP_LOG_DIR`, type: string, default: `<user cache dir>/acp-bridge/diagnostics`)_

Directory where `acp-bridge` writes one new diagnostic file per run. Run `acp-bridge --help` to see the resolved default path for the current platform. If no user cache directory is available and `--log-dir` is unset, diagnostics are disabled with a one-line warning on stderr.

```sh
acp-bridge --shared --log-dir /tmp/acp-bridge-logs
```

## Standard flags

###### `--help`, `-h`

Prints usage, flags, server modes, examples, exit codes, and the resolved `--log-dir` default to stdout, then exits with code `0`.

###### `--version`, `-v`

Prints the build version to stdout and exits with code `0`.

## Flag conflicts

| Combination | Result |
| --- | --- |
| `--shared` with `--managed` | Exits with code `2` |
| `--shared` with explicit `--crush-url` | Exits with code `2` |
| `--managed` with explicit `--crush-url` | Exits with code `2` |
| `--crush-socket` without `--shared` | Exits with code `2` |
| `--listen` without `--managed` | Exits with code `2` |
| Negative `--subagent-hold-limit` | Exits with code `2` |
| Positional arguments | Exits with code `2` |

## Standard streams

| Stream | Contents |
| --- | --- |
| `stdin` | Inbound ACP JSON-RPC 2.0 messages from the editor |
| `stdout` | Outbound ACP JSON-RPC 2.0 messages only |
| `stderr` | Usage errors, one warning if the diagnostic file cannot be opened, and one fatal error line on exit |

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Clean exit after the editor disconnects, `--help`, or `--version` |
| `1` | Runtime failure, such as an unreachable Crush server or a bridge error |
| `2` | Usage or configuration error, such as an unknown flag, an invalid value, a flag conflict, or a positional argument |

Version checks run when opening a workspace. A server older than `v0.105.0` fails the ACP request (such as `session/new`) and releases the workspace hold while the bridge continues serving ACP.

## Default paths

| Artifact | Linux | macOS | Windows |
| --- | --- | --- | --- |
| Diagnostic files | `${XDG_CACHE_HOME:-~/.cache}/acp-bridge/diagnostics` | `~/Library/Caches/acp-bridge/diagnostics` | `%LocalAppData%\acp-bridge\diagnostics` |
| Shared server log | `${XDG_CACHE_HOME:-~/.cache}/acp-bridge/shared-server.log` | `~/Library/Caches/acp-bridge/shared-server.log` | `%LocalAppData%\acp-bridge\shared-server.log` |

Default shared server address:

- **Linux and macOS:** `crush-<uid>.sock` in `$XDG_RUNTIME_DIR`, otherwise in `os.TempDir()` (`$TMPDIR`, or `/tmp` when unset), falling back to `/tmp/crush-<uid>.sock` when the full path exceeds 104 bytes.
- **Windows:** Named pipe `\\.\pipe\crush-<sid>.sock` (written as `//./pipe/crush-<sid>.sock` in `npipe://` URLs).

## Related environment variables

Crush reads its own environment variables when `acp-bridge` starts or opens a workspace.

| Variable | Effect |
| --- | --- |
| `CRUSH_SERVER_IDLE_TIMEOUT` | Seconds a spawned `crush server` (one with `CRUSH_SPAWNED_SERVER` set, as `--shared` and `--managed` servers have) stays up with no workspace held before exiting (default `60`). A value of `0` exits immediately on idle. External `--crush-url` servers without `CRUSH_SPAWNED_SERVER` ignore it. |
| `CRUSH_CLIENT_SERVER` | Set to `1` on the Crush TUI so it attaches to the shared server instead of opening the SQLite database directly. |
| Provider variables | Provider credentials such as `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`. See [provider credentials](../guides/provider-credentials.md). |
