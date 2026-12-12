package crushserver_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// squatter is another process's server, as far as the bridge can tell: it
// listens in the test process, which is no child of the bridge's server.
type squatter struct {
	addr string
	stop func()
}

// squatOn serves handler at addr until the test or stop ends it.
func squatOn(t *testing.T, addr string, handler http.Handler) squatter {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	require.NoError(t, err)
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	stop := func() { _ = srv.Close() }
	t.Cleanup(stop)
	return squatter{addr: ln.Addr().String(), stop: stop}
}

// otherCrush is a Crush server that is not the bridge's.
func otherCrush() http.Handler { return fakecrush.Handler(fakecrush.Hooks{}) }

// notCrush answers no health check.
func notCrush() http.Handler { return http.NotFoundHandler() }

// picks returns a port picker that gives addrs in order and then free ports,
// and a count of the picks made.
func picks(addrs ...string) (pick func() (string, error), count func() int) {
	var mu sync.Mutex
	n := 0
	pick = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n <= len(addrs) {
			return addrs[n-1], nil
		}
		return crushserver.FreeAddr()
	}
	return pick, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// cacheDirOf is the directory Crush names after addr.
func cacheDirOf(cache, addr string) string {
	return filepath.Join(cache, "server-tcp___"+regexp.MustCompile(`[^a-zA-Z0-9._-]`).ReplaceAllString(addr, "_"))
}

// logTo gives opts a logger and returns what it wrote.
func logTo(opts *crushserver.Options) *syncBuffer {
	logs := &syncBuffer{}
	opts.Logger = diag.NewLogger(logs, slog.LevelDebug)
	return logs
}

// A process that takes the picked port before the child binds it costs one
// attempt, which leaves nothing behind.
func TestStartPicksAnotherPortWhenThePickedOneIsTaken(t *testing.T) {
	opts, cache := cacheOptions(t)
	logs := logTo(&opts)
	taken := squatOn(t, "127.0.0.1:0", notCrush())
	pick, count := picks(taken.addr)

	srv, err := crushserver.StartWithPick(t.Context(), opts, pick)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.Equal(t, 2, count())
	assert.NotEqual(t, "http://"+taken.addr, srv.URL())
	assert.NotEmpty(t, fakeGet(t, srv.URL(), "/_fake/pid"), "the server is the child")
	assert.NoDirExists(t, cacheDirOf(cache, taken.addr), "the failed attempt's cache directory is gone")
	assert.Len(t, entries(t, cache), 1)
	assert.Equal(t, 1, strings.Count(logs.String(), "crush server port taken"), "the retry is logged")
}

// Another Crush server on the picked port answers health checks before the
// child has tried to bind. It is not the bridge's server.
func TestStartDoesNotAcceptAnotherCrushServerOnThePickedPort(t *testing.T) {
	opts, cache := cacheOptions(t)
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	dir := cacheDirOf(cache, other.addr)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "crush.log"), []byte("{}\n"), 0o600))
	pick, _ := picks(other.addr)

	srv, err := crushserver.StartWithPick(t.Context(), opts, pick)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.NotEqual(t, "http://"+other.addr, srv.URL(), "the bridge took another process's server as its own")
	assert.NotEmpty(t, fakeGet(t, srv.URL(), "/_fake/pid"), "the server is the child")
	assert.FileExists(t, filepath.Join(dir, "crush.log"), "the other server's cache directory is its own")
}

// A child that neither binds nor exits has not started, whoever answers at
// its address.
func TestStartTimesOutWhenOnlyAnotherServerAnswers(t *testing.T) {
	opts := fakeOptions("silent")
	opts.StartTimeout = time.Second
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	pick, count := picks(other.addr)

	_, err := crushserver.StartWithPick(t.Context(), opts, pick)

	require.ErrorContains(t, err, "not ready after 1s")
	require.ErrorContains(t, err, "another process answers at "+other.addr)
	assert.Equal(t, 1, count(), "a start timeout is not retried")
}

// The system cannot say who is listening while the child is exiting, for one.
// That does not make the server that answered the child's.
func TestStartDoesNotTakeAPassingFailureToTellWhoListensAsProof(t *testing.T) {
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	pick, _ := picks(other.addr)
	var asked atomic.Int32
	ask := func(ctx context.Context, pid int, addr string) (bool, error) {
		if asked.Add(1) == 1 {
			return false, errors.New("permission denied")
		}
		return crushserver.Listening(ctx, pid, addr)
	}

	srv, err := crushserver.StartWithPickAndAsk(t.Context(), fakeOptions("serve"), pick, ask)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.NotEqual(t, "http://"+other.addr, srv.URL())
}

// A child that is slow to bind can be running while the system fails to say
// who is listening several times.
func TestStartDoesNotTakeAFewFailuresToTellWhoListensAsProof(t *testing.T) {
	opts := fakeOptions("silent")
	opts.StartTimeout = 2 * time.Second
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	pick, _ := picks(other.addr)
	var asked atomic.Int32
	ask := func(ctx context.Context, pid int, addr string) (bool, error) {
		if asked.Add(1) < crushserver.MaxUnsure {
			return false, errors.New("permission denied")
		}
		return crushserver.Listening(ctx, pid, addr)
	}

	_, err := crushserver.StartWithPickAndAsk(t.Context(), opts, pick, ask)

	require.ErrorContains(t, err, "another process answers at "+other.addr)
}

// A chosen host name can stand for several addresses, of which the server
// binds one. The URL names that one, so no client reaches a server on another.
func TestAChosenHostNameBecomesTheAddressTheServerBinds(t *testing.T) {
	for attempt := 1; ; attempt++ {
		addr, err := crushserver.FreeAddr()
		require.NoError(t, err)
		_, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		opts := fakeOptions("serve")
		opts.Listen = "localhost:" + port
		srv, err := crushserver.Start(t.Context(), opts)
		if err != nil && attempt < 3 && strings.Contains(err.Error(), "in use by another process") {
			continue
		}
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Stop() })
		bound, err := net.ResolveTCPAddr("tcp", opts.Listen)
		require.NoError(t, err)

		assert.Equal(t, "http://"+bound.String(), srv.URL())
		assert.NotEmpty(t, fakeGet(t, srv.URL(), "/_fake/pid"), "the server is the child")
		return
	}
}

// Asking can outlast the start timeout, which ends it with an error.
func TestStartTimesOutWhileAskingWhoListens(t *testing.T) {
	opts := fakeOptions("silent")
	opts.StartTimeout = 200 * time.Millisecond
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	pick, _ := picks(other.addr)
	ask := func(ctx context.Context, _ int, _ string) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}

	_, err := crushserver.StartWithPickAndAsk(t.Context(), opts, pick, ask)

	require.ErrorContains(t, err, "not ready")
}

// Where the system never says who is listening, a child that goes on running
// is taken to be.
func TestStartWorksWhereTheSystemNeverSaysWhoListens(t *testing.T) {
	pick, _ := picks()
	ask := func(context.Context, int, string) (bool, error) { return false, errors.ErrUnsupported }

	srv, err := crushserver.StartWithPickAndAsk(t.Context(), fakeOptions("serve"), pick, ask)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	assert.NotEmpty(t, fakeGet(t, srv.URL(), "/_fake/pid"))
}

func TestStartGivesUpAfterThreeTakenPorts(t *testing.T) {
	opts, cache := cacheOptions(t)
	logs := logTo(&opts)
	taken := squatOn(t, "127.0.0.1:0", notCrush())
	pick, count := picks(taken.addr, taken.addr, taken.addr)

	_, err := crushserver.StartWithPick(t.Context(), opts, pick)

	require.ErrorContains(t, err, "no port after 3 attempts")
	require.ErrorContains(t, err, taken.addr)
	require.ErrorContains(t, err, "in use by another process")
	assert.Equal(t, 3, count())
	assert.Empty(t, entries(t, cache))
	assert.Equal(t, 3, strings.Count(logs.String(), "crush server started"))
}

// A failure another port would not fix is reported at once.
func TestStartDoesNotRetryOtherFailures(t *testing.T) {
	t.Run("the server exits", func(t *testing.T) {
		pick, count := picks()
		_, err := crushserver.StartWithPick(t.Context(), fakeOptions("exit"), pick)
		require.ErrorContains(t, err, "refusing to start")
		assert.Equal(t, 1, count())
	})
	t.Run("the binary is missing", func(t *testing.T) {
		opts := fakeOptions("serve")
		opts.Binary = "/no/such/crush"
		pick, count := picks()
		_, err := crushserver.StartWithPick(t.Context(), opts, pick)
		require.ErrorContains(t, err, "/no/such/crush")
		assert.Equal(t, 1, count())
	})
}

// Two bridges that pick the same port each end up with a server of their own.
func TestBridgesThatPickTheSamePortGetTheirOwnServers(t *testing.T) {
	opts, _ := cacheOptions(t)
	addr, err := crushserver.FreeAddr()
	require.NoError(t, err)
	srvs, errs := make([]*crushserver.Server, 2), make([]error, 2)
	var wg sync.WaitGroup
	for i := range srvs {
		pick, _ := picks(addr)
		wg.Go(func() { srvs[i], errs[i] = crushserver.StartWithPick(t.Context(), opts, pick) })
	}
	wg.Wait()
	for i := range srvs {
		require.NoError(t, errs[i])
		t.Cleanup(func() { _ = srvs[i].Stop() })
	}

	assert.NotEqual(t, srvs[0].URL(), srvs[1].URL())
	require.NoError(t, srvs[0].Stop())
	assert.True(t, healthy(srvs[1].URL()), "one bridge's exit does not stop the other's server")
}

// A chosen address is not swapped for another, even when the server there is
// a Crush server.
func TestStartFailsWhenTheChosenAddressIsTaken(t *testing.T) {
	opts, _ := cacheOptions(t)
	other := squatOn(t, "127.0.0.1:0", otherCrush())
	opts.Listen = other.addr
	pick, count := picks()

	_, err := crushserver.StartWithPick(t.Context(), opts, pick)

	require.ErrorContains(t, err, other.addr+" is in use by another process: ERROR; Server error: failed to listen")
	assert.Zero(t, count())
	assert.True(t, healthy("http://"+other.addr))
}

// A wrapper, such as the one npm installs, runs the server as its own child.
func TestStartAcceptsAServerThatAWrapperRuns(t *testing.T) {
	srv, err := crushserver.Start(t.Context(), fakeOptions("wrapped"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })

	killChild(t, srv) // the server, whose exit ends the wrapper
}

// The address of a server that died belongs to clients that hold its URL, so
// Ensure fails while another process has it and works again afterwards.
func TestEnsureFailsWhileAnotherServerHasTheAddressAndRecovers(t *testing.T) {
	srv, cache, _ := startLogged(t)
	url := srv.URL()
	addr := strings.TrimPrefix(url, "http://")
	killChild(t, srv)
	other := squatOn(t, addr, otherCrush())
	dir := cacheDirOf(cache, addr)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "crush.log"), []byte("{}\n"), 0o600))

	for range 2 {
		require.ErrorContains(t, srv.Ensure(t.Context()), addr+" is in use by another process")
	}
	assert.FileExists(t, filepath.Join(dir, "crush.log"), "the other server's cache directory is its own")

	other.stop()
	require.NoError(t, srv.Ensure(t.Context()))
	assert.Equal(t, url, srv.URL())
	assert.NotEmpty(t, fakeGet(t, url, "/_fake/pid"), "the server is the child")
}

// startAtFreeAddr starts opts at an address it picks first and returns both.
// Another process can take the address in between, so it tries again when one
// does.
func startAtFreeAddr(t *testing.T, opts crushserver.Options) (*crushserver.Server, string) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		addr, err := crushserver.FreeAddr()
		require.NoError(t, err)
		opts.Listen = addr
		srv, err := crushserver.Start(t.Context(), opts)
		if err != nil && attempt < 3 && strings.Contains(err.Error(), "in use by another process") {
			continue
		}
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Stop() })
		return srv, addr
	}
}

// The system can say which process listens on a port on every release target.
func TestListeningTellsWhoseServerItIs(t *testing.T) {
	other := squatOn(t, "127.0.0.1:0", notCrush())
	srv, err := crushserver.Start(t.Context(), fakeOptions("serve"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Stop() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	mine, err := crushserver.Listening(ctx, os.Getpid(), other.addr)
	require.NoError(t, err)
	assert.True(t, mine, "this process listens there")

	childs, err := crushserver.Listening(ctx, os.Getpid(), strings.TrimPrefix(srv.URL(), "http://"))
	require.NoError(t, err)
	assert.True(t, childs, "a process this one started listens there")

	parents, err := crushserver.Listening(ctx, srv.PID(), other.addr)
	require.NoError(t, err)
	assert.False(t, parents, "the child does not listen where its parent does")
}
