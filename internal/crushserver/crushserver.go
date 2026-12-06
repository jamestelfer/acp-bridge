// Package crushserver runs `crush server` as a child process.
//
// Crush's server exits when it has been idle for 60 seconds. A bridge that
// owns the server decides how long it lives, so Start raises that limit
// unless the caller chose one.
//
// Crush keeps each server's log in a cache directory named after its
// address. A server on a port Start picked never runs at that address again,
// so Start removes the directory once the server exits.
package crushserver

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// Options configures Start.
type Options struct {
	// Binary is the crush executable. Defaults to "crush" on PATH.
	Binary string
	// Listen is the host:port to bind. Empty picks a free loopback port.
	Listen string
	// DataDir is passed to crush as -D when set.
	DataDir string
	// Env holds extra KEY=value entries for the child, added to this
	// process's environment.
	Env []string
	// StartTimeout bounds the wait for the server to become healthy.
	// Defaults to 30 seconds.
	StartTimeout time.Duration
	// Logger receives the child's output and lifecycle records.
	Logger *slog.Logger
}

const (
	defaultStartTimeout = 30 * time.Second
	stopGrace           = 5 * time.Second
	idleTimeoutVar      = "CRUSH_SERVER_IDLE_TIMEOUT"
	// idleTimeoutSeconds keeps the server up for a day. Zero would shut it
	// down immediately, not disable the limit.
	idleTimeoutSeconds = "86400"
	outputTailLines    = 20
)

// Server is a child `crush server`, and the means to replace it with another at
// the same address when it dies.
type Server struct {
	url string
	log *slog.Logger

	binary  string
	args    []string
	env     []string
	timeout time.Duration
	tidyDir string // the server's cache directory, removed once a child exits
	tidy    func(ctx context.Context, log *slog.Logger, dir string)
	runCtx  context.Context // ends every child, whichever is current: Start's context, or Stop

	mu      sync.Mutex // held while a child is replaced, so replacements are one at a time
	cur     *child
	stopped bool
	stop    context.CancelFunc
}

// child is one `crush server` process.
type child struct {
	cancel context.CancelFunc // asks the process to exit
	exited chan struct{}      // closed once the process has exited
	done   chan struct{}      // closed once it has exited and its cache directory is gone
	read   chan struct{}      // closed once its output has been read to the end

	tailMu sync.Mutex
	tail   []string
}

// URL returns the server's base URL, for example "http://127.0.0.1:41233".
func (s *Server) URL() string { return s.url }

// Start launches the server and returns once it answers health checks. The
// server stops when ctx ends or Stop is called.
func Start(ctx context.Context, opts Options) (*Server, error) {
	return start(ctx, opts, removeServerCache)
}

func start(ctx context.Context, opts Options, tidy func(context.Context, *slog.Logger, string)) (*Server, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	binary := cmp.Or(opts.Binary, "crush")
	timeout := opts.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}

	env := childEnv(opts.Env)
	addr := opts.Listen
	var tidyDir string // the server's cache directory, removed once it exits
	if addr == "" {
		var err error
		if addr, err = freeAddr(); err != nil {
			return nil, fmt.Errorf("pick a port for crush server: %w", err)
		}
		if cache := cacheDir(runtime.GOOS, envLookup(runtime.GOOS, env)); cache != "" {
			tidyDir = serverCacheDir(cache, addr)
		}
	}
	args := []string{"server", "--host", "http://" + addr}
	if opts.DataDir != "" {
		args = append(args, "-D", opts.DataDir)
	}

	// Cancelling runCtx, directly or through ctx, sends SIGTERM to the current
	// child, which is killed if it has not exited after stopGrace.
	runCtx, stop := context.WithCancel(ctx)
	s := &Server{
		url: "http://" + addr, log: log, binary: binary, args: args, env: env, timeout: timeout,
		tidyDir: tidyDir, tidy: tidy, runCtx: runCtx, stop: stop,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.launch(ctx); err != nil {
		stop()
		return nil, err
	}
	return s, nil
}

// Ensure starts a new child at the server's address when the current one has
// exited and its cache directory is gone, and returns once the server answers health checks. When a child is
// running it does nothing. Calls are one at a time, so several callers that
// find the child gone start one replacement between them. The replacement
// lives as long as Start's context, not ctx, which only bounds the wait for it.
func (s *Server) Ensure(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("crush server stopped")
	}
	select {
	case <-s.cur.exited:
	default:
		return nil
	}
	select { // the replacement uses the same cache directory, which the dead child's cleanup removes
	case <-s.cur.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.log.InfoContext(ctx, "crush server restarting", "url", s.url)
	return s.launch(ctx)
}

// launch starts a child and makes it the current one. The caller holds mu.
func (s *Server) launch(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(s.runCtx)
	cmd := exec.CommandContext(runCtx, s.binary, s.args...) //nolint:gosec // the crush binary is chosen by the operator
	cmd.Env = s.env
	cmd.Cancel = func() error {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return cmd.Process.Kill() // no SIGTERM on this platform
		}
		return nil
	}
	cmd.WaitDelay = stopGrace
	c := &child{cancel: cancel, exited: make(chan struct{}), done: make(chan struct{}), read: make(chan struct{})}

	// Never let the child inherit this process's stdout: it carries ACP.
	outR, outW := io.Pipe()
	cmd.Stdout, cmd.Stderr = outW, outW
	detached := diag.WithoutSpan(ctx) // the child outlives the operation that started it
	go c.consume(detached, s.log, outR)

	if err := cmd.Start(); err != nil {
		cancel()
		_ = outW.Close()
		return fmt.Errorf("start %s: %w", s.binary, err)
	}
	s.log.InfoContext(ctx, "crush server started", "binary", s.binary, "url", s.url, "pid", cmd.Process.Pid)
	s.cur = c
	go func() {
		err := cmd.Wait()
		close(c.exited)
		_ = outW.Close()
		<-c.read // the tail below has its last lines
		if runCtx.Err() == nil {
			// Nobody asked it to exit: the server died.
			s.log.WarnContext(detached, "crush server exited unexpectedly", "error", err, "output", c.outputTail())
		} else {
			s.log.InfoContext(detached, "crush server exited", "error", err)
		}
		if s.tidyDir != "" {
			s.tidy(detached, s.log, s.tidyDir)
		}
		close(c.done)
	}()

	switch err := pollHealthy(ctx, crush.New(s.url), s.timeout, c.done); {
	case errors.Is(err, errExited):
		cancel()
		<-c.done
		return fmt.Errorf("crush server exited before it was ready: %s", c.outputTail())
	case err != nil:
		cancel()
		<-c.done
		return fmt.Errorf("crush server not ready after %s: %s", s.timeout, c.outputTail())
	}
	return nil
}

// Stop asks the current child to exit and waits for it, killing it after a
// grace period. Once it returns, the cache directory of a server on a picked
// port is gone, and Ensure starts no more children. It is safe to call more
// than once.
func (s *Server) Stop() error {
	s.stop() // first: a replacement that is starting holds mu until it is ready or gone
	s.mu.Lock()
	s.stopped = true
	cur := s.cur
	s.mu.Unlock()
	if cur != nil {
		<-cur.done
	}
	return nil
}

// errExited reports that a server being polled exited.
var errExited = errors.New("crush server exited")

// pollInterval is how often pollHealthy asks a starting server for its health.
const pollInterval = 50 * time.Millisecond

// pollHealthy asks c for its health until it answers, timeout passes, ctx
// ends, or exited is closed (errExited). A nil exited is never closed.
func pollHealthy(ctx context.Context, c *crush.Client, timeout time.Duration, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for !ping(ctx, c) {
		select {
		case <-exited:
			return errExited
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
	return nil
}

// ping reports whether c's server answers a health check within a second.
func ping(ctx context.Context, c *crush.Client) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return c.Ping(ctx) == nil
}

// consume logs the child's output and keeps the last lines for errors.
func (c *child) consume(ctx context.Context, log *slog.Logger, r io.Reader) {
	defer close(c.read)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		log.DebugContext(ctx, "crush server output", "line", line)
		c.tailMu.Lock()
		c.tail = append(c.tail, line)
		if len(c.tail) > outputTailLines {
			c.tail = c.tail[1:]
		}
		c.tailMu.Unlock()
	}
}

func (c *child) outputTail() string {
	c.tailMu.Lock()
	defer c.tailMu.Unlock()
	if len(c.tail) == 0 {
		return "no output"
	}
	return strings.Join(c.tail, "; ")
}

// childEnv returns this process's environment plus extra, with the idle
// timeout raised unless either already sets it.
func childEnv(extra []string) []string {
	env := append(os.Environ(), extra...)
	for _, kv := range env {
		if strings.HasPrefix(kv, idleTimeoutVar+"=") {
			return env
		}
	}
	return append(env, idleTimeoutVar+"="+idleTimeoutSeconds)
}

// freeAddr returns a loopback address with a currently unused port.
func freeAddr() (string, error) {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

// cacheDir returns the cache directory Crush uses on goos with the
// environment getenv reads, or "" when no home directory is known. It mirrors
// Crush's own rule (Crush 0.102.0, internal/config.GlobalCacheDir).
func cacheDir(goos string, getenv func(string) string) string {
	if dir := getenv("CRUSH_CACHE_DIR"); dir != "" {
		return dir
	}
	if dir := getenv("XDG_CACHE_HOME"); dir != "" {
		return filepath.Join(dir, "crush")
	}
	if goos == "windows" {
		if dir := getenv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, "crush", "cache")
		}
		if home := getenv("USERPROFILE"); home != "" {
			return filepath.Join(home, "AppData", "Local", "crush", "cache")
		}
		return ""
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".cache", "crush")
	}
	return ""
}

// unsafeHostChars matches the characters Crush replaces with "_" to name a
// server's cache directory (Crush 0.102.0, internal/cmd/root.go).
var unsafeHostChars = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// serverCacheDir returns the directory in cache where Crush keeps the state
// of a server listening on the TCP address addr. Crush treats an http:// host
// as tcp://, so the name is server-tcp___<host>_<port>.
func serverCacheDir(cache, addr string) string {
	return filepath.Join(cache, "server-"+unsafeHostChars.ReplaceAllString("tcp://"+addr, "_"))
}

// envLookup returns a getenv over env, a list of KEY=value entries, as a child
// on goos sees it. The last entry for a key wins. Windows matches keys
// without regard to case.
func envLookup(goos string, env []string) func(string) string {
	return func(key string) string {
		for _, kv := range slices.Backward(env) {
			k, v, ok := strings.Cut(kv, "=")
			if ok && (k == key || goos == "windows" && strings.EqualFold(k, key)) {
				return v
			}
		}
		return ""
	}
}

// serverLogs matches a server's log and its rotated backups, the only files
// Crush keeps in a server's cache directory (Crush 0.102.0, internal/log:
// lumberjack names a backup crush-<timestamp>.log).
var serverLogs = []string{"crush.log", "crush-*.log"}

// removeRetry bounds how long removeServerCache retries a removal. On Windows
// a handle on crush.log can outlive the killed server briefly, held by the
// virus scanner or the indexer, and removal fails until it is released.
const removeRetry = time.Second

// removeServerCache removes a stopped server's logs and then its cache
// directory. Anything else in the directory is not known to be disposable, so
// it and the directory are kept.
func removeServerCache(ctx context.Context, log *slog.Logger, dir string) {
	for _, pattern := range serverLogs {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern)) // only a malformed pattern errors
		for _, f := range matches {
			if err := removeWithRetry(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.WarnContext(ctx, "could not remove crush server log", "path", f, "error", err)
			}
		}
	}
	if rest, err := os.ReadDir(dir); err == nil && len(rest) > 0 {
		log.WarnContext(ctx, "kept crush server cache directory", "path", dir, "reason", "holds files other than logs")
		return
	}
	switch err := removeWithRetry(dir); {
	case err == nil:
		log.DebugContext(ctx, "removed crush server cache directory", "path", dir)
	case errors.Is(err, os.ErrNotExist):
	default:
		log.WarnContext(ctx, "kept crush server cache directory", "path", dir, "error", err)
	}
}

// removeWithRetry removes path, retrying with backoff for up to removeRetry
// while removal fails for any reason other than path not existing.
func removeWithRetry(path string) error {
	deadline := time.Now().Add(removeRetry)
	delay := 10 * time.Millisecond
	for {
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
		delay = min(2*delay, 200*time.Millisecond)
	}
}
