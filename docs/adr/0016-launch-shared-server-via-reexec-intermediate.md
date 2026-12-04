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

- On Unix, once the intermediate exits, the shared server is reparented to init/launchd (pid 1). A parent-pid walk from the bridge no longer reaches it.
- On Windows, parent pids are not reassigned when a parent exits, so the server's recorded parent pid points to the exited intermediate rather than the bridge. `taskkill /T` from the bridge no longer reaches it. (Caveat: if Windows later reuses the exited intermediate's pid for a new descendant of the same bridge, `taskkill /T` could traverse it; in practice this is rare and unavoidable without a system service.)
- Starting a shared server incurs one extra short-lived process invocation only when no shared server is already running.
- Because the subcommand is hidden and part of the same binary, no extra executable or platform-specific shell helper is needed.
