// Package crushserver runs `crush server` as a child process.
//
// Crush's server exits when it has been idle for 60 seconds. A bridge that
// owns the server decides how long it lives, so Start raises that limit
// unless the caller chose one.
//
// Crush keeps each server's log in a cache directory named after its
// address. A server on a port Start picked never runs at that address again,
// so Start removes the directory once the server exits.
//
// Crush neither reports the port it bound nor takes a listener from its
// parent, so a port is picked by binding and releasing it, and another process
// can take it before the child binds it. Start then tries another port. A
// health check does not say whose server answered, so the child counts as
// ready once the system says that it, or a process it started, is listening on
// the port. See maxUnsure for a system that does not say.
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
	// maxPorts is how many ports Start tries before it gives up.
	maxPorts = 3
	// maxUnsure is how many times in a row a health check must succeed, with
	// the child running and the system not saying who is listening, for the
	// child to be taken to be. One such failure proves nothing: on Linux it is
	// also what a child that is exiting looks like. It comes to about half a
	// second, and a child that cannot bind usually exits sooner.
	maxUnsure      = 10
	stopGrace      = 5 * time.Second
	idleTimeoutVar = "CRUSH_SERVER_IDLE_TIMEOUT"
	// idleTimeoutSeconds keeps the server up for a day. Zero would shut it
	// down immediately, not disable the limit.
	idleTimeoutSeconds = "86400"
	outputTailLines    = 20
)

// Server is a child `crush server`, and the means to replace it with another at
// the same address when it dies.
type Server struct {
	addr string // host:port
	url  string
	log  *slog.Logger

	binary  string
	args    []string
	env     []string
	timeout time.Duration
	tidyDir string // the server's cache directory, removed once a child exits
	hooks   hooks
	runCtx  context.Context // ends every child, whichever is current: Start's context, or Stop

	mu      sync.Mutex // held while a child is replaced, so replacements are one at a time
	cur     *child
	stopped bool
	stop    context.CancelFunc
}

// child is one `crush server` process.
type child struct {
	pid    int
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
//
// When another process takes the port Start picked, it tries again on another,
// up to maxPorts in all and within the one StartTimeout. No other failure is
// retried, and an address the caller chose is never swapped for another.
func Start(ctx context.Context, opts Options) (*Server, error) {
	return start(ctx, opts, hooks{pick: freeAddr, tidy: removeServerCache, listening: listening})
}

// hooks are the parts of Start that tests replace.
type hooks struct {
	// pick returns a free loopback address for a server without a chosen one.
	pick func() (string, error)
	// tidy removes an exited server's cache directory.
	tidy func(ctx context.Context, log *slog.Logger, dir string)
	// listening reports whether a process, or one it started, listens on addr.
	listening func(ctx context.Context, pid int, addr string) (bool, error)
}

func start(ctx context.Context, opts Options, h hooks) (*Server, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	binary := cmp.Or(opts.Binary, "crush")
	timeout := opts.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}

	// Cancelling runCtx, directly or through ctx, sends SIGTERM to the current
	// child, which is killed if it has not exited after stopGrace.
	runCtx, stop := context.WithCancel(ctx)
	s := &Server{
		log: log, binary: binary, env: childEnv(opts.Env), timeout: timeout,
		hooks: h, runCtx: runCtx, stop: stop,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.launchAnywhere(ctx, opts); err != nil {
		stop()
		return nil, err
	}
	return s, nil
}

// launchAnywhere launches the first child, at the address opts names or else
// at a picked one, which it replaces when another process takes it first. The
// caller holds mu.
func (s *Server) launchAnywhere(ctx context.Context, opts Options) error {
	deadline := time.Now().Add(s.timeout)
	if opts.Listen != "" {
		s.setAddr(opts.Listen, opts.DataDir)
		return s.launch(ctx, deadline)
	}
	cache := cacheDir(runtime.GOOS, envLookup(runtime.GOOS, s.env))
	for attempt := 1; ; attempt++ {
		addr, err := s.hooks.pick()
		if err != nil {
			return fmt.Errorf("pick a port for crush server: %w", err)
		}
		s.setAddr(addr, opts.DataDir)
		if cache != "" {
			s.tidyDir = serverCacheDir(cache, addr)
		}
		err = s.launch(ctx, deadline)
		if !errors.Is(err, errListen) || ctx.Err() != nil || !time.Now().Before(deadline) {
			return err
		}
		if attempt == maxPorts {
			return fmt.Errorf("crush server got no port after %d attempts: %w", attempt, err)
		}
		s.log.WarnContext(ctx, "crush server port taken; trying another", "addr", addr, "attempt", attempt, "error", err)
	}
}

// setAddr makes addr the address of the children launched from now on.
func (s *Server) setAddr(addr, dataDir string) {
	s.addr, s.url = addr, "http://"+boundAddr(addr)
	s.args = []string{"server", "--host", "http://" + addr}
	if dataDir != "" {
		s.args = append(s.args, "-D", dataDir)
	}
}

// Ensure starts a new child at the server's address when the current one has
// exited and its cache directory is gone, and returns once the server answers
// health checks. When a child is running it does nothing. Clients hold the
// server's URL, so the address does not change: while another process has it,
// Ensure fails, and a later call tries again. Calls are one at a time, so
// several callers that find the child gone start one replacement between them.
// The replacement lives as long as Start's context, not ctx, which only bounds
// the wait for it.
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
	return s.launch(ctx, time.Now().Add(s.timeout))
}

// boundAddr returns the address a server told to listen on addr binds. A host
// name can stand for several, such as 127.0.0.1 and ::1 for localhost. The
// server binds one, by the rule ResolveTCPAddr follows, but a client given the
// name may reach another server on a different one. An IP address is returned
// as it is, and so is a name that does not resolve, which the server reports.
func boundAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" || net.ParseIP(host) != nil {
		return addr
	}
	bound, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return addr
	}
	return bound.String()
}

// launch starts a child, makes it the current one and waits until deadline for
// it to be ready. It leaves no child running when it fails, and fails with
// errListen when the child could not bind its address. The caller holds mu.
func (s *Server) launch(ctx context.Context, deadline time.Time) error {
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
	c.pid = cmd.Process.Pid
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
		if s.tidyDir != "" && !s.otherCrushHasAddr(detached) {
			s.hooks.tidy(detached, s.log, s.tidyDir)
		}
		close(c.done)
	}()

	client := crush.New(s.url)
	other := false // whether another process answered in the child's place
	unsure := 0    // how many times in a row the system has not said who answered
	ready := func(ctx context.Context) bool {
		if !ping(ctx, client) {
			unsure = 0
			return false
		}
		mine, err := s.hooks.listening(ctx, c.pid, s.addr)
		if err != nil {
			s.log.DebugContext(ctx, "could not tell which process is listening", "addr", s.addr, "pid", c.pid, "error", err)
			unsure++
			return unsure >= maxUnsure && ctx.Err() == nil && c.running()
		}
		other, unsure = !mine, 0
		return mine && c.running()
	}
	switch err := pollHealthy(ctx, ready, time.Until(deadline), c.done); {
	case errors.Is(err, errExited):
		cancel()
		<-c.done
		return s.exitError(ctx, c)
	case err != nil:
		cancel()
		<-c.done
		if other {
			return fmt.Errorf("crush server not ready after %s, and another process answers at %s: %s", s.timeout, s.addr, c.outputTail())
		}
		return fmt.Errorf("crush server not ready after %s: %s", s.timeout, c.outputTail())
	}
	return nil
}

// running reports whether the process has yet to exit.
func (c *child) running() bool {
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

// errListen is in the chain of the error for a child that exited because it
// could not bind its address.
var errListen = errors.New("could not listen")

// bindFailures are what a server prints when its address is in use: the system's
// words on Linux and macOS, and on Windows. inUse finds the same out from the
// system, but not when the other process has gone again.
var bindFailures = []string{"address already in use", "Only one usage of each socket address"}

// exitError explains why c exited before it was ready.
func (s *Server) exitError(ctx context.Context, c *child) error {
	out := c.outputTail()
	if inUse(ctx, s.addr) || slices.ContainsFunc(bindFailures, func(f string) bool { return strings.Contains(out, f) }) {
		return fmt.Errorf("crush server %w: %s is in use by another process: %s", errListen, s.addr, out)
	}
	if strings.Contains(out, "failed to listen on "+s.addr) { // Crush's own words (Crush 0.105.0, internal/server/server.go)
		return fmt.Errorf("crush server %w on %s: %s", errListen, s.addr, out)
	}
	return fmt.Errorf("crush server exited before it was ready: %s", out)
}

// inUse reports whether a process has addr, by trying to bind it.
func inUse(ctx context.Context, addr string) bool {
	const wsaeaddrinuse = syscall.Errno(10048) // Windows; syscall.EADDRINUSE there is Go's own invention
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return errors.Is(err, syscall.EADDRINUSE) || runtime.GOOS == "windows" && errors.Is(err, wsaeaddrinuse)
	}
	_ = l.Close()
	return false
}

// otherCrushHasAddr reports whether a Crush server answers at the address of a
// child that has exited. The cache directory named after the address is then
// that server's.
func (s *Server) otherCrushHasAddr(ctx context.Context) bool {
	ctx = context.WithoutCancel(ctx) // the server's context may have ended, which is why the child exited
	return inUse(ctx, s.addr) && ping(ctx, crush.New(s.url))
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

// pollHealthy calls ready until it returns true, timeout passes, ctx ends, or
// exited is closed (errExited). A nil exited is never closed.
func pollHealthy(ctx context.Context, ready func(context.Context) bool, timeout time.Duration, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for !ready(ctx) {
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
		if line = strings.TrimSpace(line); line == "" {
			continue // Crush sets its errors out with blank lines and padding
		}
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

// freeAddr returns a loopback address with a currently unused port, which
// another process can take once it returns.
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
