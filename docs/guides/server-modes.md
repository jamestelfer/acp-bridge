# Choose a server mode

This guide helps you select and run `acp-bridge` in shared, managed, or external server mode.

## Prerequisites

- `acp-bridge` installed on your `PATH` (see [Install acp-bridge](install.md)).
- Crush `v0.105.0` or later installed on your `PATH`, or its path ready for `--crush-bin`.
- Provider credentials configured (see [Configure provider credentials](provider-credentials.md)).

## Pick a mode

| Mode | Flag | Best for | Multiple agents in one directory |
| --- | --- | --- | --- |
| Shared (recommended) | `--shared` | Daily editor use, Paseo, and live TUI sharing | Yes |
| Managed | `--managed` | Self-contained single-editor setups and Windows fallback | No |
| External | `--crush-url` | Connecting to a server you manage yourself, including remote hosts | Yes (all clients point at the same server) |

## Shared mode

Shared mode joins Crush's per-user shared server, the same server `CRUSH_CLIENT_SERVER=1 crush` uses, and starts it detached in the background when none is running ([ADR 1](../adr/0001-join-crush-shared-server.md)).

1. Verify `crush` is on your `PATH` and meets the minimum version:

   ```sh
   crush --version
   ```

2. Configure your editor to launch `acp-bridge` with `--shared`:

   ```sh
   acp-bridge --shared
   ```

   If `crush` is outside the editor's `PATH`, pass `--crush-bin /path/to/crush`.

3. To use a custom Unix socket or Windows named pipe instead of Crush's default, add `--crush-socket`:

   ```sh
   acp-bridge --shared --crush-socket /tmp/my-crush.sock
   ```

The started server outlives the bridge. It closes a workspace 10 seconds after its last client's event stream drops, and exits after Crush's idle timeout, 60 seconds after that. Its logs go to `acp-bridge/shared-server.log` in the user cache directory. If the server restarts, the bridge reconnects automatically and starts a replacement server when needed.

Windows `--shared` support is cross-compiled and tested against `fakecrush`, not verified live on Windows. Use `--managed` if `--shared` fails on Windows.

## Managed mode

Managed mode starts `crush server` as a child process on a free loopback port with `CRUSH_SPAWNED_SERVER=1`. The bridge stops the server and cleans up its temporary cache directory on exit. If the bridge dies without stopping it, Crush closes its workspaces 10 seconds after the event stream drops. The server then exits after Crush's idle timeout, 60 seconds later. When another process takes the port before the server does, the bridge tries another, up to three in all.

1. Configure your editor to launch `acp-bridge` with `--managed`:

   ```sh
   acp-bridge --managed
   ```

2. To allow a Crush TUI or `crush logs` to attach to the managed server, bind a fixed address with `--listen`:

   ```sh
   acp-bridge --managed --listen 127.0.0.1:8484
   ```

   Setting `--listen` preserves the server's cache directory on exit. The bridge never swaps a fixed address for another. When another process is using it, the bridge exits with `127.0.0.1:8484 is in use by another process`, even when that process is also a Crush server. Stop that process or choose another address.

If the managed `crush server` dies, the bridge starts another at the same address the next time it needs one: when it reconnects a directory whose event stream was lost, or when you open a new directory. Several directories that need it at once share one restart. The turn that was running when the server died fails, because its stream was lost; send the prompt again. The bridge logs the death as a warning with the last lines of the server's output, so a server that keeps dying shows its reason in the diagnostic file. When another process has taken the address, the restart fails with `<host:port> is in use by another process`, and the bridge tries again the next time it needs the server. Sessions are stored by Crush and survive; model pins and the chosen mode are held in memory, and the bridge restores the mode.

Crush locks each project's `.crush/` data directory to one server. A second `--managed` bridge opening the same directory fails with `data directory already in use by another crush process`. Switch to `--shared` to run multiple agents in one directory.

## External server

External mode connects `acp-bridge` to a `crush server` process you start yourself.

1. Start `crush server` with provider credentials in its shell and an extended idle timeout:

   ```sh
   CRUSH_SERVER_IDLE_TIMEOUT=86400 crush server --host http://127.0.0.1:8484
   ```

   A value of `0` shuts the server down immediately when idle.

2. Point your editor's `acp-bridge` command at the server with `--crush-url`:

   ```sh
   acp-bridge --crush-url http://127.0.0.1:8484
   ```

   `--crush-url` also accepts Unix sockets (`unix:///path/to/crush.sock`) and Windows named pipes (`npipe:////./pipe/my-crush`).

3. Confirm connectivity. `acp-bridge` pings `/v1/health` at start-up and exits with code `1` and an explicit error if the server is unreachable.

See [Configuration](../reference/configuration.md) for all flags, environment overrides, and flag conflict rules.
