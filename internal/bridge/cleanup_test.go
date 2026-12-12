package bridge_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// serveOne serves the bridge with a single backend for every directory.
func serveOne(t *testing.T, backend bridge.Backend, opts ...bridge.Option) *served {
	t.Helper()
	open := func(context.Context, string) (bridge.Backend, error) { return backend, nil }
	return serveWith(t, open, &editor{}, opts...)
}

func TestUnpromptedSessionIsDeletedWhenTheEditorDisconnects(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	srv := serveOne(t, backend)
	start(t, srv.conn)

	srv.disconnect(t)

	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
}

func TestUnpromptedSessionIsDeletedWhenTheBridgeIsStopped(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	srv := serveOne(t, backend)
	start(t, srv.conn)

	srv.stop(t)

	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
}

func TestSessionTheEditorPromptedIsKept(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, tr.firstTurn(t, "end_turn"))
	backend.stored = []crush.Session{{ID: sid}} // even when Crush has not counted the turn
	srv := serveOne(t, backend)
	prompt(t, srv.conn, start(t, srv.conn), "explain TCP")

	srv.disconnect(t)

	assert.Empty(t, backend.deletedSessions())
}

func TestSessionAnotherClientPromptedIsKept(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1", MessageCount: 2}}
	srv := serveOne(t, backend)
	start(t, srv.conn)

	srv.disconnect(t)

	assert.Empty(t, backend.deletedSessions())
}

func TestBusySessionIsKept(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1", Busy: true}}
	srv := serveOne(t, backend)
	start(t, srv.conn)

	srv.disconnect(t)

	assert.Empty(t, backend.deletedSessions())
}

func TestSessionMissingFromCrushIsNotDeleted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	srv := serveOne(t, backend)
	start(t, srv.conn)
	backend.mu.Lock()
	backend.stored = nil // Crush no longer lists the session the bridge created
	backend.mu.Unlock()

	srv.disconnect(t)

	assert.Empty(t, backend.deletedSessions())
}

func TestLoadedEmptySessionIsKept(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "stored-1"}}
	srv := serveOne(t, backend)
	initialize(t, srv.conn)
	_, err := load(t, srv.conn, "stored-1")
	require.NoError(t, err)

	srv.disconnect(t)

	assert.Empty(t, backend.deletedSessions())
}

func TestOnlyTheEmptySessionsOfSeveralAreDeleted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"empty-1", "used", "empty-2"}
	backend.stored = []crush.Session{{ID: "empty-1"}, {ID: "used", MessageCount: 4}, {ID: "empty-2"}}
	srv := serveOne(t, backend)
	start(t, srv.conn)
	newSession(t, srv.conn, "/work/proj")
	newSession(t, srv.conn, "/work/other")

	srv.disconnect(t)

	assert.ElementsMatch(t, []string{"empty-1", "empty-2"}, backend.deletedSessions())
}

func TestDeletedSessionIsLogged(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	logs := &logCapture{}
	srv := serveOne(t, backend, bridge.WithLogger(logs.logger()))
	start(t, srv.conn)

	srv.disconnect(t)

	rec := logs.await(t, "empty session deleted")
	assert.Equal(t, "INFO", rec["level"])
	assert.Equal(t, "sess-1", rec["session_id"])
	assert.Equal(t, "/work/proj", rec["cwd"])
}

func TestFailedDeletionIsLogged(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	backend.deleteErr = errors.New("database is locked")
	logs := &logCapture{}
	srv := serveOne(t, backend, bridge.WithLogger(logs.logger()))
	start(t, srv.conn)

	srv.disconnect(t)

	rec := logs.await(t, "empty session not deleted")
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, "sess-1", rec["session_id"])
	assert.Contains(t, rec["error"], "database is locked")
}

func TestSessionCrushCreatedForAFailedNewSessionIsDeleted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.currentErr = errors.New("connection reset")
	srv := serveOne(t, backend)
	initialize(t, srv.conn)

	_, err := srv.conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})

	require.Error(t, err)
	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
}

// slowWriter is an editor's stdout that takes a while to accept each write,
// as a pipe does when the scheduler is busy.
type slowWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(50 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *slowWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// An editor may send its requests and close stdin straight away, as a pipe
// does. Serve still answers every request it read before it returns.
func TestRequestsReadBeforeTheEditorDisconnectsAreAnswered(t *testing.T) {
	t.Parallel()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}` + "\n")
	out := &slowWriter{}
	open := func(context.Context, string) (bridge.Backend, error) { return newFakeCrush("sess-1", nil), nil }

	err := bridge.Serve(t.Context(), open, in, out)

	require.NoError(t, err)
	assert.Contains(t, out.String(), `"id":1,"result":`)
}

// gatedCrush holds Sessions or SetCurrentSession until the test releases
// them, and reports when a call arrives.
type gatedCrush struct {
	*fakeCrush
	listing  chan struct{} // receives when Sessions is called
	listed   chan struct{} // Sessions returns once closed
	setting  chan struct{} // receives when SetCurrentSession is called
	settable chan struct{} // SetCurrentSession returns once closed
	// withContext makes a held call return when its context ends, as a real
	// call does; without it a held call stays held, as a hung server's would.
	withContext bool
}

// endsWith is ctx's end for a gate that follows its context, and never fires
// otherwise.
func (g *gatedCrush) endsWith(ctx context.Context) <-chan struct{} {
	if g.withContext {
		return ctx.Done()
	}
	return nil
}

func newGatedCrush(f *fakeCrush) *gatedCrush {
	return &gatedCrush{
		fakeCrush: f,
		listing:   make(chan struct{}, 1), listed: make(chan struct{}),
		setting: make(chan struct{}, 1), settable: make(chan struct{}),
	}
}

func (g *gatedCrush) Sessions(ctx context.Context) ([]crush.Session, error) {
	g.listing <- struct{}{}
	select {
	case <-g.listed:
	case <-g.endsWith(ctx):
		return nil, ctx.Err()
	}
	return g.fakeCrush.Sessions(ctx)
}

func (g *gatedCrush) SetCurrentSession(ctx context.Context, id string) error {
	g.setting <- struct{}{}
	select {
	case <-g.settable:
	case <-g.endsWith(ctx):
		return ctx.Err()
	}
	return g.fakeCrush.SetCurrentSession(ctx, id)
}

func receive[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		require.FailNow(t, what)
		panic("unreachable")
	}
}

// After a signal the editor is still connected while clean-up asks Crush
// which sessions are empty. A prompt then must not reach a session that
// clean-up is about to delete.
func TestPromptDuringCleanUpIsRefused(t *testing.T) {
	t.Parallel()
	backend := newGatedCrush(newFakeCrush("sess-1", nil))
	backend.stored = []crush.Session{{ID: "sess-1"}}
	close(backend.settable)
	srv := serveOne(t, backend)
	sid := start(t, srv.conn)

	srv.cancel()
	receive(t, backend.listing, "clean-up never listed the sessions")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second) // a prompt that got through never ends
	defer cancel()
	_, err := srv.conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("hi")}})
	close(backend.listed)
	srv.wait(t)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shutting down")
	assert.Empty(t, backend.prompts, "Crush never received the prompt")
	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
}

// A probe that disconnects while its session/new is still in flight leaves
// a session the editor never learns of.
func TestSessionCreatedDuringCleanUpIsDeleted(t *testing.T) {
	t.Parallel()
	backend := newGatedCrush(newFakeCrush("sess-1", nil))
	backend.stored = []crush.Session{{ID: "sess-1"}}
	close(backend.listed)
	base, rec := diagtest.NewUnchecked(t)
	srv := serveIn(t, base, func(context.Context, string) (bridge.Backend, error) { return backend, nil }, &editor{}, nil)
	initialize(t, srv.conn)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		// Whether it succeeds depends on when the signal lands.
		_, _ = srv.conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	}()
	receive(t, backend.setting, "session/new never reached Crush")

	srv.cancel()
	awaitSpanStart(t, rec, "cleanup") // clean-up has started, before session/new completes
	close(backend.settable)
	srv.wait(t)

	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
	receive(t, answered, "session/new never answered")
}

// A signal drops the sessions while a session/new still waits to read the mode.
// The bridge goes on, and deletes the session the editor never learns of.
func TestSessionDroppedWhileItsModeIsReadIsDeleted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1"}}
	reading, release := make(chan struct{}), make(chan struct{})
	backend.answerReads(func(context.Context) (string, error) {
		close(reading)
		<-release
		return "coder", nil
	})
	base, rec := diagtest.NewUnchecked(t)
	srv := serveIn(t, base, func(context.Context, string) (bridge.Backend, error) { return backend, nil }, &editor{}, nil)
	initialize(t, srv.conn)
	go func() {
		_, _ = srv.conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	}()
	receive(t, reading, "session/new never read the mode")

	srv.cancel()
	awaitSpanStart(t, rec, "cleanup") // the sessions are dropped
	close(release)
	srv.wait(t)

	assert.Equal(t, []string{"sess-1"}, backend.deletedSessions())
}
