// Command acp-bridge is the command line entry point.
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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/buildinfo"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushserver"
	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// Exit codes. Anything a supervisor might branch on lives here rather than
// being scattered as literals.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// envPrefix is prepended to each flag's uppercase snake-case name to form its
// environment variable override.
const envPrefix = "CRUSH_ACP_"

// rootHelpTemplate formats --help for both humans and coding agents configuring
// acp-bridge as an ACP server.
const rootHelpTemplate = `NAME:
   {{template "helpNameTemplate" .}}

USAGE:
   {{if .UsageText}}{{wrap .UsageText 3}}{{else}}{{.FullName}}{{if .VisibleFlags}} [options]{{end}}{{end}}{{if .Version}}{{if not .HideVersion}}

VERSION:
   {{.Version}}{{end}}{{end}}{{if .Description}}

DESCRIPTION:
   {{template "descriptionTemplate" .}}{{end}}{{if .VisibleFlags}}

OPTIONS:{{template "visibleFlagTemplate" .}}{{end}}

SERVER MODES:
   Choose one mode. --shared and --managed are mutually exclusive, and neither
   may be combined with an explicit --crush-url flag (CRUSH_ACP_URL in the
   environment is ignored when --shared or --managed is active).

   --shared (recommended)  Joins Crush's per-user shared server (same as
                           CRUSH_CLIENT_SERVER=1 crush), starting it in the
                           background if needed. Supports multiple concurrent
                           agents and Crush TUIs in one directory.
   --managed               Spawns a dedicated child "crush server" and stops it
                           on exit. Crush allows only one server per directory.
   --crush-url (default)   Connects to an already-running "crush server".

ENVIRONMENT AND CREDENTIALS:
   Every option has a CRUSH_ACP_* environment variable override shown in
   [brackets] above. CLI flags take precedence over environment variables.
   Boolean variables accept true/false or 1/0 (override on CLI with
   --shared=false or --managed=false).

   Crush reads LLM provider credentials from environment variables (such as
   ANTHROPIC_API_KEY, OPENAI_API_KEY, or VERTEXAI_PROJECT and VERTEXAI_LOCATION)
   or local auth (crush login, Google ADC, AWS profiles, crush.json). The bridge
   forwards its environment when opening a workspace on a local server
   (--shared, --managed, Unix socket, named pipe, or localhost/loopback
   --crush-url), never to a remote server. On a shared server, the first client
   to open a directory sets that directory's environment until the server
   restarts.

EXAMPLES:
   # Recommended: shared Crush server (multi-agent, editor/Paseo config)
   acp-bridge --shared

   # Self-contained: dedicated child Crush server
   acp-bridge --managed

   # Connect to an existing Crush server
   acp-bridge --crush-url http://127.0.0.1:8484

   # Generic ACP client config (command/args/env):
   {"command": "acp-bridge", "args": ["--shared"], "env": {"ANTHROPIC_API_KEY": "..."}}

EXIT CODES:
   0  Clean exit (editor disconnected, --help, or --version)
   1  Runtime failure (Crush server unreachable or failed, or bridge error)
   2  Usage or configuration error (unknown flag, invalid value, or conflict)

DIAGNOSTICS:
   Each run writes one JSONL trace file to --log-dir at --log-level. Set
   --log-level debug (or CRUSH_ACP_LOG_LEVEL=debug) to include full ACP and
   Crush payloads. To diagnose a stuck, failed or wrong turn, give your agent
   this skill:
   {{.Metadata.skillURL}}
`

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// run is the whole program, parameterised on its arguments and standard
// streams so it can be exercised from tests without a process boundary.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// os.Interrupt and syscall.SIGTERM are both defined on Windows, so no
	// build-tagged signal handling is needed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) > 1 && args[1] == "spawn-detached" {
		return finishRun(crushserver.SpawnDetachedCommand(stdout, stderr, exitUsage).Run(ctx, args[1:]), true, stderr)
	}

	ignoreSIGPIPE()
	b := build()
	ranAction := false
	cmd := newCommand(b, stdin, stdout, stderr, func() { ranAction = true })
	return finishRun(cmd.Run(ctx, args), ranAction, stderr)
}

func finishRun(err error, ranAction bool, stderr io.Writer) int {
	if err == nil {
		return exitOK
	}

	if exit, ok := errors.AsType[cli.ExitCoder](err); ok {
		if msg := exit.Error(); msg != "" {
			fmt.Fprintln(stderr, msg) //nolint:errcheck // nothing useful to do if stderr is gone
		}
		return exit.ExitCode()
	}
	// Errors before Action runs come from flag or environment-variable parsing.
	if !ranAction {
		fmt.Fprintln(stderr, err) //nolint:errcheck // nothing useful to do if stderr is gone
		return exitUsage
	}
	fmt.Fprintf(stderr, "acp-bridge: %v\n", err) //nolint:errcheck // nothing useful to do if stderr is gone
	return exitFailure
}

func newCommand(b buildinfo.Info, stdin io.Reader, stdout, stderr io.Writer, onAction func()) *cli.Command {
	fromEnv := make(map[string]bool)
	return &cli.Command{
		Name:                          "acp-bridge",
		Usage:                         "Agent Client Protocol (ACP) stdio bridge for Crush",
		UsageText:                     "acp-bridge [options]",
		Version:                       versionText(b),
		CustomRootCommandHelpTemplate: rootHelpTemplate,
		Metadata: map[string]any{
			"skillURL": skillURL(b),
		},
		Description: "Speaks ACP (JSON-RPC 2.0) on stdin/stdout and relays sessions to a Crush\n" +
			"server. Takes no positional arguments.\n\n" +
			"stdout carries ACP JSON-RPC messages only; stderr carries only CLI usage\n" +
			"errors, a one-line diagnostics warning, and a one-line fatal error on exit.",
		Writer:    stdout,
		ErrWriter: stderr,
		Flags: withEnvSources([]cli.Flag{
			&cli.BoolFlag{
				Name:  "shared",
				Usage: "use Crush's per-user shared server (recommended), starting it if needed; outlives the bridge and allows multiple agents per directory",
			},
			&cli.StringFlag{
				Name:  "crush-socket",
				Usage: "Unix socket `PATH`, or Windows named pipe (\\\\.\\pipe\\...), for --shared (default: Crush's own); requires --shared",
			},
			&cli.BoolFlag{
				Name:  "managed",
				Usage: "start a child \"crush server\" process and stop it on exit (one server per directory)",
			},
			&cli.StringFlag{
				Name:  "listen",
				Usage: "`ADDR` (host:port) for the --managed server so other Crush clients can attach (default: free local port); requires --managed",
			},
			&cli.StringFlag{
				Name:  "crush-bin",
				Usage: "`PATH` or name of the crush executable for --shared and --managed",
				Value: "crush",
			},
			&cli.StringFlag{
				Name:  "crush-url",
				Usage: "base `URL` of an existing crush server: http://, unix://, or npipe:// on Windows",
				Value: "http://127.0.0.1:8484",
				// Keeps the established CRUSH_ACP_URL name instead of CRUSH_ACP_CRUSH_URL.
				Sources: cli.EnvVars("CRUSH_ACP_URL"),
			},
			&cli.StringFlag{
				Name:  "cwd",
				Usage: "always open `DIR` in Crush for every session, ignoring the cwd sent by the editor",
			},
			&cli.DurationFlag{
				Name: "subagent-hold-limit",
				Usage: "max `DURATION` a prompt waits after its reply for its subagents to report before answering anyway " +
					"(Go duration, e.g. 10m; 0 waits until finished)",
			},
			&cli.StringFlag{
				Name:  "log-level",
				Usage: "diagnostic file `LEVEL`: debug, info, warn, error, or off (debug records full payloads; off writes no file)",
				Value: "info",
			},
			&cli.StringFlag{
				Name:  "log-dir",
				Usage: "`DIR` for per-run diagnostic JSONL files",
				Value: defaultLogDir(),
				// Shown as it is: the usual rendering quotes a string default, which
				// doubles the backslashes of a Windows path.
				DefaultText: defaultLogDir(),
			},
		}, fromEnv),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if onAction != nil {
				onAction()
			}
			if err := validateFlags(cmd, fromEnv); err != nil {
				return err
			}
			logger, closeLog, err := openDiagnostics(cmd.String("log-dir"), cmd.String("log-level"))
			if err != nil {
				fmt.Fprintf(stderr, "acp-bridge: diagnostics disabled: %v\n", err) //nolint:errcheck // nothing useful to do if stderr is gone
			}
			defer func() { _ = closeLog.Close() }()
			ctx = diag.WithLogger(ctx, logger)

			return serve(ctx, logger, serveOptions{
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
}

func envVarName(flagName string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// trackedEnvSource wraps a cli.EnvVar source so validation can tell whether a
// flag was populated from the environment or passed explicitly on the command
// line. urfave/cli v3 only calls Lookup during PostParse when the flag was not
// set on the command line.
type trackedEnvSource struct {
	inner   cli.ValueSource
	key     string
	flag    string
	fromEnv map[string]bool
}

func (s *trackedEnvSource) Lookup() (string, bool) {
	v, ok := s.inner.Lookup()
	if ok {
		s.fromEnv[s.flag] = true
	}
	return v, ok
}

func (s *trackedEnvSource) IsFromEnv() bool  { return true }
func (s *trackedEnvSource) Key() string      { return s.key }
func (s *trackedEnvSource) String() string   { return s.inner.String() }
func (s *trackedEnvSource) GoString() string { return s.inner.GoString() }

func trackedEnvChain(flagName string, existing cli.ValueSourceChain, fromEnv map[string]bool) cli.ValueSourceChain {
	keys := existing.EnvKeys()
	if len(keys) == 0 {
		keys = []string{envVarName(flagName)}
	}
	sources := make([]cli.ValueSource, 0, len(keys))
	for _, key := range keys {
		sources = append(sources, &trackedEnvSource{
			inner:   cli.EnvVar(key),
			key:     key,
			flag:    flagName,
			fromEnv: fromEnv,
		})
	}
	return cli.NewValueSourceChain(sources...)
}

// withEnvSources attaches a tracked CRUSH_ACP_<FLAG> environment variable
// source to every flag (preserving any custom env key already declared), so no
// flag can be added without an environment override and validation knows which
// flags came from the environment.
func withEnvSources(flags []cli.Flag, fromEnv map[string]bool) []cli.Flag {
	for _, f := range flags {
		name := f.Names()[0]
		switch fl := f.(type) {
		case *cli.StringFlag:
			fl.Sources = trackedEnvChain(name, fl.Sources, fromEnv)
		case *cli.BoolFlag:
			fl.Sources = trackedEnvChain(name, fl.Sources, fromEnv)
		case *cli.DurationFlag:
			fl.Sources = trackedEnvChain(name, fl.Sources, fromEnv)
		default:
			panic(fmt.Sprintf("withEnvSources: unsupported flag type %T for %q", f, name))
		}
	}
	return flags
}

func validateFlags(cmd *cli.Command, fromEnv map[string]bool) error {
	if cmd.Args().Present() {
		return cli.Exit(
			fmt.Sprintf("acp-bridge takes no arguments, got %q", cmd.Args().Slice()),
			exitUsage)
	}
	if _, _, err := diag.ParseLevel(cmd.String("log-level")); err != nil {
		return cli.Exit("--log-level: "+err.Error(), exitUsage)
	}
	if cmd.Duration("subagent-hold-limit") < 0 {
		return cli.Exit("--subagent-hold-limit must not be negative", exitUsage)
	}
	return validateServerFlags(cmd, fromEnv)
}

func validateServerFlags(cmd *cli.Command, fromEnv map[string]bool) error {
	shared := cmd.Bool("shared")
	managed := cmd.Bool("managed")
	if shared && managed {
		return cli.Exit("--shared (CRUSH_ACP_SHARED) and --managed (CRUSH_ACP_MANAGED) cannot both be set", exitUsage)
	}
	// Only an explicit --crush-url flag conflicts: CRUSH_ACP_URL may be set
	// in the shell for unmanaged runs.
	if managed && setOnCLI(cmd, fromEnv, "crush-url") {
		return cli.Exit("--managed (CRUSH_ACP_MANAGED) starts its own server; remove --crush-url", exitUsage)
	}
	if shared && setOnCLI(cmd, fromEnv, "crush-url") {
		return cli.Exit("--shared (CRUSH_ACP_SHARED) uses Crush's shared server; remove --crush-url", exitUsage)
	}
	if flagActive(cmd, fromEnv, "crush-socket") && !shared {
		return cli.Exit("--crush-socket and CRUSH_ACP_CRUSH_SOCKET apply only to --shared", exitUsage)
	}
	if flagActive(cmd, fromEnv, "listen") && !managed {
		return cli.Exit("--listen and CRUSH_ACP_LISTEN apply only to --managed", exitUsage)
	}
	return nil
}

func setOnCLI(cmd *cli.Command, fromEnv map[string]bool, name string) bool {
	return cmd.IsSet(name) && !fromEnv[name]
}

func flagActive(cmd *cli.Command, fromEnv map[string]bool, name string) bool {
	return cmd.String(name) != "" || setOnCLI(cmd, fromEnv, name)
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
	// ensure brings the server up; it runs again before every reopen, so a
	// reconnect replaces a server that has gone.
	ensure := func(context.Context) error { return nil }
	if opts.managed {
		managed, stop, err := startManaged(ctx, log, opts)
		if err != nil {
			return err
		}
		defer stop()
		crushURL, ensure = managed.URL(), managedEnsure(managed)
	}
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
	lister := serverLister{client: client, ensure: ensure, forceCwd: opts.forceCwd}
	if err := bridge.Serve(serveCtx, open, stdin, stdout, bridge.WithLogger(log), bridge.WithBuild(opts.build),
		bridge.WithHoldLimit(opts.holdMax), bridge.WithWorkspaceLister(lister)); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// serverLister lists workspaces currently open on the Crush server for
// session/list calls without a directory, respecting --cwd when set.
type serverLister struct {
	client   *crush.Client
	ensure   func(context.Context) error
	forceCwd string
}

func (l serverLister) ListWorkspaces(ctx context.Context) ([]crush.WorkspaceInfo, error) {
	if err := l.ensure(ctx); err != nil {
		return nil, err
	}
	all, err := l.client.ListWorkspaces(ctx)
	if err != nil || l.forceCwd == "" {
		return all, err
	}
	want := resolvePath(l.forceCwd)
	return slices.DeleteFunc(all, func(w crush.WorkspaceInfo) bool {
		return resolvePath(w.Path) != want
	}), nil
}

func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return realPath
	}
	return abs
}

func (l serverLister) WorkspaceSessions(ctx context.Context, workspaceID string) ([]crush.Session, error) {
	return l.client.WorkspaceSessions(ctx, workspaceID)
}

// startManaged starts the child `crush server` the --managed mode owns. A
// signal ends ctx, and bridge.Serve then deletes empty sessions through this
// server, so once it is up only the returned stop, deferred until after Serve
// returns, ends it. A signal during start-up still aborts it.
func startManaged(ctx context.Context, log *slog.Logger, opts serveOptions) (*crushserver.Server, func(), error) {
	srvCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	abortOnSignal := context.AfterFunc(ctx, abort)
	srv, err := crushserver.Start(srvCtx, crushserver.Options{
		Binary: opts.crushBin,
		Listen: opts.listen,
		Logger: log,
	})
	if err != nil {
		abort()
		return nil, nil, fmt.Errorf("start crush server: %w", err)
	}
	abortOnSignal()
	return srv, func() { _ = srv.Stop(); abort() }, nil
}

// managedEnsure replaces the managed child at the same URL when it has died,
// before the next reopen.
func managedEnsure(srv *crushserver.Server) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := srv.Ensure(ctx); err != nil {
			return fmt.Errorf("managed crush server: %w", err)
		}
		return nil
	}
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
	return filepath.Join(dir, "acp-bridge", "diagnostics")
}
