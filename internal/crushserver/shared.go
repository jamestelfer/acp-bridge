package crushserver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// SharedOptions configures EnsureShared.
type SharedOptions struct {
	// Binary is the crush executable. Defaults to "crush" on PATH.
	Binary string
	// Socket is the server's address: a Unix socket path, or a named pipe
	// such as \\.\pipe\name on Windows. Defaults to DefaultSocket, where a
	// Crush TUI run with CRUSH_CLIENT_SERVER=1 looks.
	Socket string
	// LogFile receives a started server's output. Defaults to
	// acp-bridge/shared-server.log in the user cache directory.
	LogFile string
	// StartTimeout bounds the wait for a started server to answer. Defaults
	// to 30 seconds.
	StartTimeout time.Duration
	// Spawner is the executable invoked with the spawn-detached subcommand to
	// start the server outside this process's tree. Defaults to os.Executable().
	Spawner string
	// Logger receives lifecycle records.
	Logger *slog.Logger
}

// ErrSharedUnsupported is returned when the current user's ID cannot be read,
// so Crush's shared server has no address. Crush refuses the same case rather
// than fall back to an address every user would share.
var ErrSharedUnsupported = errors.New("the current user's ID is unknown, so Crush's shared server has no address; pass --crush-socket or use --managed")

// maxSocketPath is the macOS sun_path limit, which Crush also applies.
const maxSocketPath = 104

// spawnedServerVar marks a `crush server` as started on a client's behalf.
// Crush (internal/cmd/root.go, spawnedServerEnv, since 0.103.0) sets it when
// its own client spawns a server. Without it, `crush server` disables its idle
// shutdown and keeps every workspace it has hosted until it is killed.
const spawnedServerVar = "CRUSH_SPAWNED_SERVER"

// DefaultSocket returns the address of Crush's per-user shared server,
// without its URL scheme. It mirrors Crush's own rule (Crush 0.102.0,
// internal/server.DefaultHost).
//
// On Windows it is the named pipe //./pipe/crush-<sid>.sock, where <sid> is
// the current user's SID. Elsewhere it is the Unix socket crush-<uid>.sock in
// $XDG_RUNTIME_DIR, else in the temporary directory, or in /tmp when that path
// is too long to bind. It returns "" when the user's ID cannot be read.
func DefaultSocket() string {
	if runtime.GOOS == "windows" {
		return defaultPipe(currentSID())
	}
	uid := os.Getuid()
	if uid < 0 {
		return ""
	}
	name := "crush-" + strconv.Itoa(uid) + ".sock"
	dir := cmp.Or(os.Getenv("XDG_RUNTIME_DIR"), os.TempDir())
	path := filepath.Join(dir, name)
	if len(path) > maxSocketPath {
		path = filepath.Join("/tmp", name)
	}
	return path
}

// defaultPipe returns Crush's named pipe for the user with the given SID, or
// "" for an unknown user. Crush writes it with forward slashes, which Windows
// accepts in a pipe path.
func defaultPipe(sid string) string {
	if sid == "" {
		return ""
	}
	return "//./pipe/crush-" + sid + ".sock"
}

// SharedURL returns the client URL for the shared server at socket, in
// Crush's own form: npipe:// for a named pipe on Windows, unix:// elsewhere.
func SharedURL(socket string) string {
	if runtime.GOOS == "windows" {
		return "npipe://" + socket
	}
	return "unix://" + socket
}

// EnsureShared makes sure a Crush server answers on the shared address,
// starting a detached one when none does. A started server is launched through
// a short-lived intermediate (`spawn-detached`) so that once the intermediate
// exits it is no longer a descendant of this process; it survives both the
// bridge exiting and a supervisor killing the bridge's process tree by parent
// pid (except where a PID namespace or non-breakaway Windows job constrains it).
// It carries CRUSH_SPAWNED_SERVER=1, as a server Crush's own client spawns
// does, so it closes each workspace once its clients leave and exits on Crush's
// idle timeout once the last one does.
// Several bridges may call it at once. Each may start a server; Crush lets one
// bind the address and the rest exit, so EnsureShared waits for the address to
// answer rather than for its own server. On Unix, Crush's <socket>.lock guards
// the bind. On Windows, go-winio creates a pipe's first instance only if the
// name is free, so a second server's bind fails.
func EnsureShared(ctx context.Context, opts SharedOptions) error {
	log := cmp.Or(opts.Logger, slog.New(slog.DiscardHandler))
	socket := cmp.Or(opts.Socket, DefaultSocket())
	if socket == "" {
		return ErrSharedUnsupported
	}
	client := crush.New(SharedURL(socket))
	if ping(ctx, client) {
		log.DebugContext(ctx, "shared crush server found", "socket", socket)
		return nil
	}

	logFile, err := sharedLogFile(opts.LogFile)
	if err != nil {
		return err
	}
	binary := cmp.Or(opts.Binary, "crush")
	args := []string{"server"}
	if socket != DefaultSocket() {
		args = append(args, "--host", SharedURL(socket))
	}
	env := []string{spawnedServerVar + "=1"}
	pid, err := startDetached(ctx, opts.Spawner, binary, args, env, logFile)
	if err != nil {
		return err
	}
	log.InfoContext(ctx, "shared crush server started", "binary", binary, "socket", socket, "pid", pid, "log", logFile)

	timeout := cmp.Or(opts.StartTimeout, defaultStartTimeout)
	// The started server may exit when another bridge's server binds the
	// address first, so only the address is watched.
	answers := func(ctx context.Context) bool { return ping(ctx, client) }
	if err := pollHealthy(ctx, answers, timeout, nil); err != nil {
		return fmt.Errorf("shared crush server not ready on %s after %s; see %s", socket, timeout, logFile)
	}
	return nil
}

func sharedLogFile(path string) (string, error) {
	if path == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("find a directory for the shared server log: %w", err)
		}
		path = filepath.Join(dir, "acp-bridge", "shared-server.log")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create the shared server log directory: %w", err)
	}
	return path, nil
}

// SpawnDetached starts binary detached from this process, with stdout and
// stderr appended to logFile and dir as its working directory, returning the
// child's pid without waiting for it to exit. It is meant to be run from a
// short-lived intermediate process (`acp-bridge spawn-detached`) that exits
// immediately after, breaking the parent-pid chain from the caller.
func SpawnDetached(ctx context.Context, binary string, args []string, logFile, dir string) (int, error) {
	out, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // path chosen by the operator or the user cache dir
	if err != nil {
		return 0, fmt.Errorf("open the shared server log: %w", err)
	}
	defer func() { _ = out.Close() }()

	cmd, err := startProcess(func() *exec.Cmd {
		// The server must not stop with this process, so its context is detached.
		cmd := exec.CommandContext(context.WithoutCancel(ctx), binary, args...) //nolint:gosec // the crush binary is chosen by the operator
		cmd.Stdout, cmd.Stderr = out, out
		cmd.Dir = dir
		return cmd
	})
	if err != nil {
		return 0, fmt.Errorf("start %s: %w", binary, err)
	}
	return cmd.Process.Pid, nil
}

// SpawnDetachedCommand builds the standalone urfave/cli command for the hidden
// `spawn-detached` helper. Keeping it separate from the root bridge command
// prevents bridge environment flags (such as CRUSH_ACP_*) from being parsed
// during re-exec.
func SpawnDetachedCommand(stdout, stderr io.Writer, exitUsage int) *cli.Command {
	return &cli.Command{
		Name:            "spawn-detached",
		Hidden:          true,
		HideHelpCommand: true,
		Usage:           "Start a process detached from the caller and print its pid",
		ArgsUsage:       "-- <binary> [args...]",
		Writer:          stdout,
		ErrWriter:       stderr,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     "log-file",
				Usage:    "file to append the child's stdout and stderr to",
				Required: true,
			},
			&cli.StringFlag{
				Name:     "dir",
				Usage:    "working directory for the child process",
				Required: true,
			},
		},
		OnUsageError: func(_ context.Context, _ *cli.Command, err error, _ bool) error {
			return cli.Exit(err.Error(), exitUsage)
		},
		ExitErrHandler: func(_ context.Context, _ *cli.Command, _ error) {},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			logFile := cmd.String("log-file")
			if logFile == "" {
				return cli.Exit("--log-file must not be empty", exitUsage)
			}
			dir := cmd.String("dir")
			if dir == "" {
				return cli.Exit("--dir must not be empty", exitUsage)
			}
			rest := cmd.Args().Slice()
			if len(rest) == 0 || rest[0] == "" {
				return cli.Exit("spawn-detached requires a binary to run", exitUsage)
			}
			pid, err := SpawnDetached(ctx, rest[0], rest[1:], logFile, dir)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(stdout, "%d\n", pid); err != nil {
				return fmt.Errorf("write pid: %w", err)
			}
			return nil
		},
	}
}

// startDetached re-executes spawner (or the current executable when empty) as
// a short-lived `spawn-detached` intermediate, waits for it to exit, and
// returns the started child's pid. The intermediate, and so the child, gets
// this process's environment with env's KEY=value entries added; an entry in
// env overrides an inherited one with the same key.
func startDetached(ctx context.Context, spawner, binary string, args, env []string, logFile string) (int, error) {
	if spawner == "" {
		var err error
		spawner, err = os.Executable()
		if err != nil {
			return 0, fmt.Errorf("locate acp-bridge executable: %w", err)
		}
	}
	cmdArgs := make([]string, 0, 7+len(args))
	cmdArgs = append(cmdArgs, "spawn-detached", "--log-file", logFile, "--dir", filepath.Dir(logFile), "--", binary)
	cmdArgs = append(cmdArgs, args...)

	var stdout, stderr bytes.Buffer
	err := runIntermediate(func() *exec.Cmd {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, spawner, cmdArgs...) //nolint:gosec // spawner is this executable (or a test double)
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd
	})
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return 0, fmt.Errorf("start %s via spawn-detached: %s: %w", binary, msg, err)
		}
		return 0, fmt.Errorf("start %s via spawn-detached: %w", binary, err)
	}
	rawPID := strings.TrimSpace(stdout.String())
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		return 0, fmt.Errorf("parse pid from spawn-detached (%q): %w", rawPID, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("spawn-detached returned non-positive pid %d", pid)
	}
	return pid, nil
}
