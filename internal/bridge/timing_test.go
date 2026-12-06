package bridge_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// stallingCrush hangs chosen calls until their context ends, as a Crush that
// stops answering does, and reports the error each returned.
type stallingCrush struct {
	*fakeCrush
	stallPing, stallBusy, stallSession atomic.Bool
	stalled                            chan error
	release                            chan struct{} // ends the stalled Session calls without an error
	releaseOnce                        sync.Once
	sessionCalls                       atomic.Int32 // Session calls, stalled or not
}

func newStallingCrush(f *fakeCrush) *stallingCrush {
	return &stallingCrush{fakeCrush: f, stalled: make(chan error, 8), release: make(chan struct{})}
}

// releaseStalledSessions lets the Session calls that wait go on to the answer.
func (s *stallingCrush) releaseStalledSessions() { s.releaseOnce.Do(func() { close(s.release) }) }

func (s *stallingCrush) stall(ctx context.Context) error {
	<-ctx.Done()
	s.stalled <- ctx.Err()
	return ctx.Err()
}

func (s *stallingCrush) Ping(ctx context.Context) error {
	if s.stallPing.Load() {
		return s.stall(ctx)
	}
	return s.fakeCrush.Ping(ctx)
}

func (s *stallingCrush) SessionBusy(ctx context.Context, id string) (bool, error) {
	if s.stallBusy.Load() {
		return false, s.stall(ctx)
	}
	return s.fakeCrush.SessionBusy(ctx, id)
}

func (s *stallingCrush) Session(ctx context.Context, id string) (crush.Session, error) {
	s.sessionCalls.Add(1)
	if s.stallSession.Load() {
		select {
		case <-s.release:
		case <-ctx.Done():
			s.stalled <- ctx.Err()
			return crush.Session{}, ctx.Err()
		}
	}
	return s.fakeCrush.Session(ctx, id)
}

func withTiming(set func(*bridge.Timing)) bridge.Option { return bridge.WithTiming(set) }

func receiveErr(t *testing.T, c <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(5 * time.Second):
		require.FailNow(t, what)
		return nil
	}
}

// A resubscribe whose health check gets no answer ends at ResubscribeWait,
// and the bridge goes on to reconnect.
func TestResubscribeEndsAtItsWait(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newStallingCrush(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()),
		withTiming(func(tm *bridge.Timing) { tm.ResubscribeWait = 50 * time.Millisecond }))
	start(t, conn)
	backend.stallPing.Store(true)

	began := time.Now()
	backend.drop()

	require.ErrorIs(t, receiveErr(t, backend.stalled, "the health check was never made"), context.DeadlineExceeded)
	assert.Less(t, time.Since(began), 500*time.Millisecond, "ended at ResubscribeWait, not at the 1 s of shortTiming")
	backend.stallPing.Store(false)
	rec := logs.await(t, "crush unreachable after the event stream closed")
	assert.Equal(t, "WARN", rec["level"])
}

// A REST check that gets no answer ends at RestCheckWait; the prompt then
// answers on the stream's account, which showed its work finished.
func TestRestCheckOfAHeldPromptEndsAtItsWait(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newStallingCrush(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	backend.stallBusy.Store(true)
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()),
		withTiming(func(tm *bridge.Timing) { tm.RestCheckWait = 50 * time.Millisecond }))
	sid := start(t, conn)

	began := time.Now()
	resp := promptFor(t, conn, sid, 5*time.Second)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	require.ErrorIs(t, receiveErr(t, backend.stalled, "Crush was never asked"), context.DeadlineExceeded)
	assert.Less(t, time.Since(began), 500*time.Millisecond, "ended at the wait set here, not at the 1 s of shortTiming")
	logs.await(t, "held session's state not read from crush")
}

// The walk up from a child whose parent no event named ends at LearnTreeWait.
func TestLearningAChildsParentEndsAtItsWait(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newStallingCrush(newFakeCrush(root, withoutChildStart(tr, dispatchChild)))
	backend.parents = map[string]string{dispatchChild: root}
	backend.stallSession.Store(true)
	conn := connect(t, backend, &editor{onPermission: allow},
		withTiming(func(tm *bridge.Timing) { tm.LearnTreeWait = 50 * time.Millisecond }))
	sid := start(t, conn)

	began := time.Now()
	done := promptAsync(t, conn, sid, "dispatch a writer")

	require.ErrorIs(t, receiveErr(t, backend.stalled, "Crush was never asked for the child"), context.DeadlineExceeded)
	assert.Less(t, time.Since(began), 500*time.Millisecond, "ended at the wait set here, not at the 1 s of shortTiming")
	backend.stallSession.Store(false)
	awaitPrompt(t, done)
}

// A prompt sent while its directory reconnects gives up at ReconnectWait when
// the server does not come back.
func TestPromptDuringAReconnectGivesUpAtItsWait(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(ctx context.Context, _ string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			<-ctx.Done() // the server never comes back
			return nil, ctx.Err()
		}
		return backend.open(), nil
	}
	ed := &editor{}
	conn := connectWith(t, open, ed,
		withTiming(func(tm *bridge.Timing) { tm.ReconnectWait = 100 * time.Millisecond }))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart()
	require.ErrorContains(t, awaitPrompt(t, done).err, "lost")

	began := time.Now()
	r := awaitPrompt(t, promptAsync(t, conn, sid, "go on"))

	require.ErrorContains(t, r.err, "still reconnecting")
	assert.GreaterOrEqual(t, time.Since(began), 100*time.Millisecond)
	assert.Less(t, time.Since(began), time.Second)
}

// A cancelled prompt whose run Crush never ends answers cancelled at
// CancelGrace.
func TestCancelledPromptAnswersAtTheCancelGrace(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	ed := &editor{}
	logs := &logCapture{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()),
		withTiming(func(tm *bridge.Timing) { tm.CancelGrace = 150 * time.Millisecond }))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)

	cancelled := time.Now()
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	r := awaitPrompt(t, done)

	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
	assert.GreaterOrEqual(t, time.Since(cancelled), 150*time.Millisecond)
	assert.Less(t, time.Since(cancelled), time.Second)
	logs.await(t, "crush did not confirm the cancelled turn")
}

// The editor double stalls updates while held, and takes them in order once
// released.
func TestHeldEditorTakesUpdatesOnlyOnRelease(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	ed := &editor{}
	release, arrived := ed.holdUpdates()
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "go")
	receive(t, arrived, "no update reached the editor")
	assert.Empty(t, agentText(ed), "the held editor took nothing")
	release()

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.NotEmpty(t, agentText(ed))
}

// The permission handler of the editor double gets the context of the request,
// live while the request is pending. Nothing withdraws a permission request
// yet (#184 does, on cancel and on resolution), so a test cannot see it end;
// it can end it by letting the handler go.
func TestPermissionHandlerGetsTheRequestsContext(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	live := make(chan error, 1)
	answer := make(chan struct{})
	t.Cleanup(func() { close(answer) })
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		live <- ctx.Err()
		<-answer
		return allow(ctx, r)
	}}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	promptAsync(t, conn, sid, "run it")

	require.NoError(t, receiveErr(t, live, "the permission request never reached the editor"), "context live while pending")
}
