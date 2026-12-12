# 23. Check that the managed server owns its port

- **Status**: Accepted
- **Date**: 2026-12-13

## Context

`--managed` without `--listen` runs `crush server` on a free loopback port. The bridge finds one by binding port 0 and releasing it, and the child binds it later. Another process can take the port in between.

Two failures followed:

- The child exited with `address already in use`, and the bridge did not start.
- When the other process was a Crush server, it answered the bridge's health check before the child had tried to bind. The bridge used that server as its own: it opened workspaces and sent its environment there, and lost the server when its owner stopped it. A fixed `--listen` address and a restart after the server died had the same fault.

Crush 0.105.0 offers no way round the gap. It binds port 0 when asked, but does not report the port it got. It does not accept a listener from its parent. No response tells one server from another: `GET /v1/health` is empty, `GET /v1/version` describes the build, and `GET /v1/config` returns `{}`.

## Decision

**Ownership.** A child is ready once the health check answers and the operating system reports that the child, or a process it started, is listening on the port. Descendants count because wrappers, such as the one npm installs, run the server as their own child. The bridge reads `/proc` on Linux, `GetExtendedTcpTable` on Windows, and `lsof` on macOS, where the system calls need cgo.

The system can fail to say, such as when `lsof` fails. One failure proves nothing: on Linux it is also what a child that is exiting looks like. The bridge accepts the answer after 10 such failures in a row, about half a second, with the child still running. A child that cannot bind usually exits sooner.

**Retry.** When the child could not bind a picked port, the bridge tries another, up to three in all. One start timeout covers every attempt. The bridge knows the port was the problem when it cannot bind the port itself after the child exits, or when the child's output says so. No other failure is retried.

**Fixed addresses.** A `--listen` address is never swapped for another. Neither is the address of a server that died, because clients hold its URL. When `--listen` names a host such as `localhost`, the bridge connects to the IP address the server binds, because the name can also stand for an address where another server listens. The bridge reports `<host:port> is in use by another process`. A later restart tries the address again.

**Cache directory.** Crush names a server's cache directory after its address, so a child that lost its port shares it with a Crush server that won. The bridge leaves the directory alone when a Crush server answers at the address after the child has exited.

Rejected alternatives:

- **A private Unix socket or named pipe.** Nothing else can take one, so it needs neither the retry nor the check. `--listen` would still need the check, and `--managed` over TCP is the fallback for Windows, where the pipe is not verified live.
- **Waiting after the health check to see whether the child exits.** No wait is long enough on a loaded machine.

## Consequences

- A lost port costs one more server start.
- The bridge no longer sends its environment to another process's server on the `--managed` port, which [ADR 2](0002-environment-only-to-local-servers.md) listed as a limitation. It still can when the system never says who is listening and the child takes longer than half a second to bind.
- The check compares ports, not addresses. On macOS and Windows, a server on a wildcard address (`--listen 0.0.0.0:<port>`) can share its port with another process on `127.0.0.1`, and the bridge can then reach that process.
- The bridge signals only the process it started. A wrapper that does not pass `SIGTERM` on, or any wrapper on Windows, can leave the server running after the bridge exits or a start times out, as before.
- A `--crush-bin` wrapper that hands the server to a process outside its own tree, such as a container daemon, does not start. Run that server separately and use `--crush-url`.
- The macOS check is cross-compiled and not tested, because CI has no macOS runner.
