# 16. Launch the shared server through a re-exec'd intermediate

- **Status**: Accepted
- **Date**: 2026-12-04

## Context

[ADR 1](0001-join-crush-shared-server.md) chose to start Crush's per-user shared server detached from the bridge so it outlives any single bridge. Originally `crushserver.EnsureShared` started `crush server` directly as a child process with `Setsid: true` on Unix and `CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW | CREATE_BREAKAWAY_FROM_JOB` (with an `ERROR_ACCESS_DENIED` fallback) on Windows.

That isolates the child from terminal signals and process-group kills, but leaves the bridge as the server's parent pid. Supervisors such as Paseo stop an ACP agent with the npm `tree-kill` package: on Unix it walks the process table by parent pid and sends `SIGTERM` to every descendant; on Windows it runs `taskkill /pid <pid> /T /F`. Neither stops at a session boundary. When a supervisor closed whichever bridge happened to start the shared server, `crush server` received `SIGTERM` and shut down within milliseconds, dropping every other bridge's SSE stream mid-turn and failing their in-flight prompts.

Go programs cannot safely `fork()` without `exec()` because the Go runtime is multi-threaded, so a classic Unix double-fork cannot be written in-process.

## Decision

Launch the shared server through a short-lived intermediate process that re-executes `acp-bridge` itself:

- Add a hidden CLI subcommand, `acp-bridge spawn-detached --log-file <path> --dir <dir> -- <binary> [args...]`. It opens the log file for append, starts the binary with the per-OS detached process attributes (`Setsid: true` on Unix; new process group, no window, and job breakaway with fallback on Windows), writes the child's pid to stdout, and exits `0` without waiting for the child.
- `EnsureShared` re-executes `os.Executable()` with `spawn-detached`, waits for the intermediate to exit (reaping it), parses the child's pid from its stdout for the `shared crush server started` diagnostic record, and polls the shared address as before.
- The bridge no longer spawns a `cmd.Wait()` reaper goroutine for the shared server because the server is no longer its child.

## Consequences

- On Unix, once the intermediate exits, the shared server is reparented to init/launchd (PID 1), or on Linux to the nearest enclosing subreaper (`PR_SET_CHILD_SUBREAPER`). In the ordinary case where the bridge is neither a subreaper nor PID 1 of its PID namespace, a parent-PID walk from the bridge no longer reaches the server. If the bridge is PID 1 inside a PID namespace, it adopts the server itself (so a parent-PID walk can still reach it) and the server cannot outlive that namespace's PID 1.
- On Windows, parent PIDs are not reassigned when a parent exits, so once the intermediate exits the server's recorded parent PID points to the exited intermediate rather than the bridge, breaking the chain `taskkill /T` walks. Two limits remain: a Windows job object that forbids `CREATE_BREAKAWAY_FROM_JOB` can still terminate the server when the job closes, and if Windows later reuses the exited intermediate's PID for a new descendant of the same bridge, `taskkill /T` could traverse it. Both are inherent to Windows without a system service.
- Cancellation during the brief handoff while the intermediate is starting the server can still abort the helper before it prints the child's PID; `EnsureShared` treats that as a start failure, and a subsequent call joins the server if it bound the address.
- Starting a shared server incurs one extra short-lived process invocation only when no shared server is already running.
- Because the helper is dispatched to a standalone `urfave/cli` command inside the same binary, it does not parse bridge environment flags (such as `CRUSH_ACP_*`) and requires no extra executable or platform-specific shell helper.
