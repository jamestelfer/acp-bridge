// Command crush-acp-bridge is the command line entry point.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/jamestelfer/crush-acp-bridge/internal/bridge"
	"github.com/jamestelfer/crush-acp-bridge/internal/buildinfo"
	"github.com/jamestelfer/crush-acp-bridge/internal/crush"
	"github.com/jamestelfer/crush-acp-bridge/internal/crushserver"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
)

// Exit codes. Anything a supervisor might branch on lives here rather than
// being scattered as literals.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// run is the whole program, parameterised on its arguments and standard
// streams so it can be exercised from tests without a process boundary.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	b := build()

	cmd := &cli.Command{
		Name:      "crush-acp-bridge",
		Usage:     "Serve a Crush server session to an editor over ACP on stdio",
		Version:   versionText(b),
		ArgsUsage: " ",
		Description: "Each run writes a diagnostic file (see --log-dir and --log-level). To find out why a turn\n" +
			"was stuck, failed or wrong, give your agent this skill:\n" + skillURL(b),
		Writer:    stdout,
		ErrWriter: stderr,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "crush-url",
				Usage:   "base URL of a running `crush server --host http://...`",
				Value:   "http://127.0.0.1:8484",
				Sources: cli.EnvVars("CRUSH_ACP_URL"),
			},
			&cli.BoolFlag{
				Name:  "managed",
				Usage: "start `crush server` as a child process and stop it on exit (no separate server needed)",
			},
			&cli.BoolFlag{
				Name:  "shared",
				Usage: "use Crush's per-user shared server, the one `CRUSH_CLIENT_SERVER=1 crush` uses, starting it if needed; it outlives the bridge",
			},
			&cli.StringFlag{
				Name:    "crush-socket",
				Usage:   "Unix socket, or named pipe on Windows, of the --shared server (default: Crush's own)",
				Sources: cli.EnvVars("CRUSH_ACP_CRUSH_SOCKET"),
			},
			&cli.StringFlag{
				Name:    "crush-bin",
				Usage:   "crush executable for --managed and --shared",
				Value:   "crush",
				Sources: cli.EnvVars("CRUSH_ACP_CRUSH_BIN"),
			},
			&cli.StringFlag{
				Name:  "listen",
				Usage: "host:port for the --managed server, so other Crush clients can attach (default: a free local port)",
			},
			&cli.StringFlag{
				Name:    "log-level",
				Usage:   "diagnostic file level: debug, info, warn, error or off (off writes no file)",
				Value:   "info",
				Sources: cli.EnvVars("CRUSH_ACP_LOG_LEVEL"),
			},
			&cli.StringFlag{
				Name:  "log-dir",
				Usage: "directory for this run's diagnostic file",
				Value: defaultLogDir(),
				// Shown as it is: the usual rendering quotes a string default, which
				// doubles the backslashes of a Windows path.
				DefaultText: defaultLogDir(),
				Sources:     cli.EnvVars("CRUSH_ACP_LOG_DIR"),
			},
			&cli.StringFlag{
				Name:  "cwd",
				Usage: "always open this project directory in Crush, ignoring the directory the editor sends",
			},
			&cli.DurationFlag{
				Name: "subagent-hold-limit",
				Usage: "how long a prompt waits, after its own reply, for the subagents it started before it answers " +
					"anyway (0 waits until they finish); later subagent work then reaches the editor outside the prompt",
				Sources: cli.EnvVars("CRUSH_ACP_SUBAGENT_HOLD_LIMIT"),
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Present() {
				return cli.Exit(
					fmt.Sprintf("crush-acp-bridge takes no arguments, got %q", cmd.Args().Slice()),
					exitUsage)
			}
			if _, _, err := diag.ParseLevel(cmd.String("log-level")); err != nil {
				return cli.Exit("--log-level: "+err.Error(), exitUsage)
			}
			// Only an explicit flag conflicts: CRUSH_ACP_URL may be set for
			// unmanaged runs in the same shell.
			if cmd.Bool("managed") && flagGiven(args, "crush-url") {
				return cli.Exit("--managed starts its own server; remove --crush-url", exitUsage)
			}
			if cmd.Bool("shared") && (cmd.Bool("managed") || flagGiven(args, "crush-url")) {
				return cli.Exit("--shared uses Crush's shared server; remove --managed and --crush-url", exitUsage)
			}
			if cmd.IsSet("crush-socket") && !cmd.Bool("shared") {
				return cli.Exit("--crush-socket and CRUSH_ACP_CRUSH_SOCKET apply only to --shared", exitUsage)
			}
			logger, closeLog, err := openDiagnostics(cmd.String("log-dir"), cmd.String("log-level"))
			if err != nil {
				fmt.Fprintf(stderr, "crush-acp-bridge: diagnostics disabled: %v\n", err) //nolint:errcheck // nothing useful to do if stderr is gone
			}
			defer func() { _ = closeLog.Close() }()
			ctx = diag.WithLogger(ctx, logger)

			err = serve(ctx, logger, serveOptions{
				crushURL: cmd.String("crush-url"),
				forceCwd: cmd.String("cwd"),
				managed:  cmd.Bool("managed"),
				shared:   cmd.Bool("shared"),
				socket:   cmd.String("crush-socket"),
				crushBin: cmd.String("crush-bin"),
				listen:   cmd.String("listen"),
				holdMax:  cmd.Duration("subagent-hold-limit"),
				build:    b,
				flags:    flagAttrs(cmd),
			}, stdin, stdout)
			return err
		},
		// A usage error is the operator's mistake, not a runtime failure, and
		// gets its own exit code.
		OnUsageError: func(_ context.Context, _ *cli.Command, err error, _ bool) error {
			return cli.Exit(err.Error(), exitUsage)
		},
		// The default handler writes to a package-global writer and calls
		// os.Exit, which would make run untestable without a process boundary.
		// Reporting and exit-code mapping happen below instead.
		ExitErrHandler: func(_ context.Context, _ *cli.Command, _ error) {},
	}

	// os.Interrupt and syscall.SIGTERM are both defined on Windows, so no
	// build-tagged signal handling is needed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := cmd.Run(ctx, args)
	if err == nil {
		return exitOK
	}

	if exit, ok := errors.AsType[cli.ExitCoder](err); ok {
		if msg := exit.Error(); msg != "" {
			fmt.Fprintln(stderr, msg) //nolint:errcheck // nothing useful to do if stderr is gone
		}
		return exit.ExitCode()
	}
	fmt.Fprintf(stderr, "crush-acp-bridge: %v\n", err) //nolint:errcheck // nothing useful to do if stderr is gone
	return exitFailure
}

// serveOptions selects where Crush runs and how the bridge reaches it.
type serveOptions struct {
	crushURL string
	forceCwd string // open this directory for every session when set
	managed  bool   // run `crush server` as a child instead of connecting
	shared   bool   // use, or start, Crush's per-user shared server
	socket   string // the shared server's socket or pipe when not Crush's default
	crushBin string
	listen   string
	holdMax  time.Duration  // bounds a prompt held for its subagents; 0 for none
	build    buildinfo.Info // advertised to the editor
	flags    []slog.Attr    // the flags in effect, for the start-up record
}

// serve relays ACP traffic until the editor disconnects. Crush is opened in
// the directory each ACP session names, or in forceCwd when set. stdout
// carries ACP messages only; diagnostics go to the diagnostic file.
func serve(ctx context.Context, log *slog.Logger, opts serveOptions, stdin io.Reader, stdout io.Writer) (err error) {
	// The start-up trace ends when the bridge begins serving ACP. Crush
	// start-up calls will hang under it once they are spans.
	serveCtx := ctx
	ctx, start := diag.Start(ctx, diag.OpStartup, diag.Attrs(append(opts.flags,
		slog.String("crush.mode", crushMode(opts)),
		slog.String("version", opts.build.Version),
		slog.Bool("release", opts.build.Release),
	)...))
	serving := false
	defer func() {
		if err != nil {
			// A failure before serving belongs to the start-up trace; a later
			// one has no enclosing operation and is its own record.
			failCtx := serveCtx
			if !serving {
				failCtx = ctx
			}
			log.ErrorContext(failCtx, "command failed", slog.Any("error", err))
		}
		if serving {
			return
		}
		if err != nil {
			start.Fail(err)
		} else {
			start.Abandon("exited before serving")
		}
	}()

	crushURL := opts.crushURL
	if opts.managed {
		// A signal ends ctx, and bridge.Serve then deletes empty sessions
		// through this server. So once it is up, only the deferred Stop ends
		// it, after Serve returns. A signal during start-up still aborts it.
		srvCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
		defer abort()
		abortOnSignal := context.AfterFunc(ctx, abort)
		srv, err := crushserver.Start(srvCtx, crushserver.Options{
			Binary: opts.crushBin,
			Listen: opts.listen,
			Logger: log,
		})
		if err != nil {
			return fmt.Errorf("start crush server: %w", err)
		}
		defer func() { _ = srv.Stop() }()
		abortOnSignal()
		crushURL = srv.URL()
	}
	// ensure brings the shared server up; it runs again before every reopen,
	// so a reconnect replaces a server that has gone.
	ensure := func(context.Context) error { return nil }
	if opts.shared {
		shared := crushserver.SharedOptions{
			Binary: opts.crushBin,
			Socket: cmp.Or(opts.socket, crushserver.DefaultSocket()),
			Logger: log,
		}
		ensure = func(ctx context.Context) error {
			if err := crushserver.EnsureShared(ctx, shared); err != nil {
				return fmt.Errorf("shared crush server: %w", err)
			}
			return nil
		}
		if err := ensure(ctx); err != nil {
			return err
		}
		crushURL = crushserver.SharedURL(shared.Socket)
	}

	client := crush.New(crushURL)
	if err := client.Ping(ctx); err != nil {
		return fmt.Errorf("%w (is `crush server` running at %s?)", err, crushURL)
	}

	open := func(ctx context.Context, cwd string) (bridge.Backend, error) {
		if opts.forceCwd != "" {
			cwd = opts.forceCwd
		}
		if err := ensure(ctx); err != nil {
			return nil, err
		}
		return client.OpenWorkspace(ctx, cwd)
	}
	// Crush reports its version only in responses the bridge gets for other
	// reasons (opening a workspace), never to the health check, so it is
	// unknown here; the "workspace opened" record carries it once known.
	start.End(slog.String("crush.url", crushURL), slog.String("crush.version", "unknown"))
	serving = true
	if err := bridge.Serve(serveCtx, open, stdin, stdout, bridge.WithLogger(log), bridge.WithBuild(opts.build),
		bridge.WithHoldLimit(opts.holdMax)); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func crushMode(opts serveOptions) string {
	switch {
	case opts.managed:
		return "managed"
	case opts.shared:
		return "shared"
	default:
		return "external"
	}
}

// flagAttrs records every flag in effect, whether given, from the environment
// or defaulted, as flat flags.<name> keys with hyphens turned to underscores.
func flagAttrs(cmd *cli.Command) []slog.Attr {
	attrs := make([]slog.Attr, 0, len(cmd.Flags))
	for _, f := range cmd.Flags {
		name := f.Names()[0]
		if name == "help" || name == "version" {
			continue
		}
		attrs = append(attrs, slog.Any("flags."+strings.ReplaceAll(name, "-", "_"), cmd.Value(name)))
	}
	return attrs
}

// openDiagnostics opens the diagnostic file, naming the real problem when
// there is no directory to put it in.
func openDiagnostics(dir, level string) (*slog.Logger, io.Closer, error) {
	if _, on, err := diag.ParseLevel(level); err == nil && on && dir == "" {
		logger, closer, _ := diag.Open("", diag.LevelOff)
		return logger, closer, errors.New("no user cache directory; set --log-dir")
	}
	return diag.Open(dir, level)
}

// defaultLogDir is where the diagnostic file goes unless --log-dir says
// otherwise. It is empty when the user has no cache directory, which makes the
// file unopenable and so reported once.
func defaultLogDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "crush-acp-bridge", "diagnostics")
}

// flagGiven reports whether args contains --name or --name=value.
func flagGiven(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name || strings.HasPrefix(a, "--"+name+"=") {
			return true
		}
	}
	return false
}
