package bridge_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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

const (
	invalidParams = -32602
	internalErr   = -32603
)

func deleteSession(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId) error {
	t.Helper()
	_, err := conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: sid})
	return err
}

func listIn(t *testing.T, conn *acp.ClientSideConnection, cwd string) {
	t.Helper()
	_, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd})
	require.NoError(t, err)
}

func requestError(t *testing.T, err error) *acp.RequestError {
	t.Helper()
	reqErr, ok := errors.AsType[*acp.RequestError](err)
	require.True(t, ok, "got %v", err)
	return reqErr
}

func deletedEvent(id string) []byte {
	return fmt.Appendf(nil, `{"type":"session","payload":{"type":"deleted","payload":{"id":%q}}}`, id)
}

// forgetStored removes a session as another client does, without the event.
func (f *fakeCrush) forgetStored(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stored = slices.DeleteFunc(f.stored, func(s crush.Session) bool { return s.ID == id })
}

// The usual case: the person deletes a session they see in the list and never
// opened. A repeat succeeds, as ACP asks.
func TestDeleteRemovesASessionThatWasOnlyListed(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.stored = []crush.Session{{ID: "old", Title: "Old", MessageCount: 1}, {ID: "keep", Title: "Keep", MessageCount: 1}}
	conn := connect(t, backend, &editor{})
	require.NotNil(t, initialize(t, conn).AgentCapabilities.SessionCapabilities.Delete)
	listIn(t, conn, "/work/proj")

	require.NoError(t, deleteSession(t, conn, "old"))
	require.NoError(t, deleteSession(t, conn, "old"), "a session already deleted")

	assert.Equal(t, []string{"old"}, backend.deletedSessions())
}

// inTwoDirectories serves one in /work/proj and two in /work/proj/sub.
func inTwoDirectories(t *testing.T, one, two *fakeCrush, opts ...bridge.Option) *acp.ClientSideConnection {
	t.Helper()
	two.workspace.Store(1) // a workspace of its own
	conn := connectWith(t, func(_ context.Context, cwd string) (bridge.Backend, error) {
		if cwd == "/work/proj" {
			return one.open(), nil
		}
		return two.open(), nil
	}, &editor{}, opts...)
	initialize(t, conn)
	return conn
}

// A session the bridge cannot be sure of is refused with an error that an editor
// does not take for success, which it would for -32002.
func TestDeleteRefusesASessionItCannotPlace(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		id   acp.SessionId
		says string
	}{
		"never shown to the editor": {"unseen", "may still exist"},
		"in a copied project too":   {"copied", "/work/proj, /work/proj/sub"},
		"a subagent's":              {"msg$$call", "is a subagent's"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			one, two := newFakeCrush("s1", nil), newFakeCrush("s2", nil)
			one.stored, two.stored = []crush.Session{{ID: "copied", MessageCount: 1}}, []crush.Session{{ID: "copied", MessageCount: 1}}
			one.dataDir, two.dataDir = "/work/proj/.crush", "/work/proj/sub/.crush"
			conn := inTwoDirectories(t, one, two)
			listIn(t, conn, "/work/proj")
			listIn(t, conn, "/work/proj/sub")
			one.mu.Lock()
			one.stored = append(one.stored, crush.Session{ID: "unseen"})
			one.mu.Unlock()

			err := deleteSession(t, conn, c.id)

			assert.Equal(t, invalidParams, requestError(t, err).Code)
			require.ErrorContains(t, err, c.says)
			assert.Empty(t, append(one.deletedSessions(), two.deletedSessions()...))
		})
	}
}

// Directories of one git repository can share a store. A session is then in both
// without being a copy, and what runs in it through the other one, which Crush
// keeps apart, is stopped as well.
func TestDeleteInDirectoriesThatShareAStore(t *testing.T) {
	t.Parallel()
	one, two := newFakeCrush("s1", nil), newFakeCrush("s2", nil)
	one.stored, two.stored = []crush.Session{{ID: "shared", MessageCount: 1}}, []crush.Session{{ID: "shared", MessageCount: 1}}
	one.dataDir, two.dataDir = "/work/proj/.crush", "/work/proj/.crush"
	two.answerBusy(func() bool { return len(two.cancelled()) < 2 })
	conn := inTwoDirectories(t, one, two)
	listIn(t, conn, "/work/proj")
	listIn(t, conn, "/work/proj/sub")

	require.NoError(t, deleteSession(t, conn, "shared"))

	assert.Equal(t, []string{"shared"}, one.deletedSessions())
	assert.Equal(t, []string{"shared", "shared"}, two.cancelled())
}

// Crush sends the deleted event only in the workspace the session was deleted
// through, which can be another one than the session is open in, or runs in.
func TestDeletionThroughADirectoryThatSharesTheStoreEndsThePrompt(t *testing.T) {
	t.Parallel()
	one, two := newFakeCrush("s1", nil), newFakeCrush("s2", nil)
	one.dataDir, two.dataDir = "/work/proj/.crush", "/work/proj/.crush"
	conn := inTwoDirectories(t, one, two)
	sid := newSession(t, conn, "/work/proj")
	listIn(t, conn, "/work/proj/sub")
	done := promptAsync(t, conn, sid, "hi")
	require.Eventually(t, func() bool { return one.promptCount() == 1 }, 2*time.Second, time.Millisecond)

	two.push(trace{deletedEvent(string(sid))})

	require.ErrorContains(t, awaitPrompt(t, done).err, "was deleted")
	for where, f := range map[string]*fakeCrush{"/work/proj": one, "/work/proj/sub": two} {
		require.Eventually(t, func() bool { return slices.Contains(f.cancelled(), string(sid)) }, 2*time.Second, time.Millisecond,
			"a run in %s goes on", where)
	}
}

var childIDPattern = regexp.MustCompile(`[0-9a-f-]{36}\$\$\w+`)

// heldForAChild is a prompt held for a subagent that waits for a permission.
type heldForAChild struct {
	*fakeCrush
	conn  *acp.ClientSideConnection
	ed    *editor
	sid   acp.SessionId
	child string
	ended <-chan struct{} // receives when the permission's dialog closes
	done  <-chan promptResult
}

func holdForAChild(t *testing.T, opts ...bridge.Option) *heldForAChild {
	t.Helper()
	tr := loadTrace(t, "subagents/child-permission-unanswered.sse")
	h := &heldForAChild{fakeCrush: newFakeCrush(tr.sessionID(t), tr), child: string(childIDPattern.Find(slices.Concat(tr...)))}
	require.NotEmpty(t, h.child)
	h.ed, h.ended = holdingEditor()
	h.conn = connect(t, h.fakeCrush, h.ed, opts...)
	h.sid = start(t, h.conn)
	h.done = promptAsync(t, h.conn, h.sid, "go")
	require.Eventually(t, func() bool { return h.ed.requested.Load() > 0 }, 2*time.Second, time.Millisecond)
	return h
}

// Crush does not stop what a deleted session runs, so the bridge does first, the
// subagents that outlive their turn included, and waits for it.
func TestDeleteStopsTheRunAndItsSubagentsFirst(t *testing.T) {
	t.Parallel()
	h := holdForAChild(t)
	h.answerBusy(func() bool { return !slices.Contains(h.cancelled(), h.child) })

	require.NoError(t, deleteSession(t, h.conn, h.sid))

	r := awaitPrompt(t, h.done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
	receive(t, h.ended, "the permission dialog stayed open")
	assert.Contains(t, h.cancelled(), h.child)
	h.mu.Lock()
	assert.Equal(t, "delete", h.callOrder[len(h.callOrder)-1], "everything else comes first: %v", h.callOrder)
	h.mu.Unlock()
	require.ErrorContains(t, awaitPrompt(t, promptAsync(t, h.conn, h.sid, "more")).err, "was deleted")
}

// A subagent that has just finished is idle before its report starts a turn in the
// session, so one idle answer does not show that the session has stopped.
func TestDeleteWaitsOutAFinishedSubagentsReport(t *testing.T) {
	t.Parallel()
	events := &eventCounter{}
	backend := newFakeCrush("s1", nil)
	conn := connect(t, backend, &editor{}, events.option())
	sid := start(t, conn)
	known := events.next(1)
	backend.push(trace{[]byte(`{"type":"session","payload":{"type":"created","payload":{"id":"msg$$call","parent_session_id":"s1"}}}`)})
	known(t)
	var reads atomic.Int32
	backend.answerBusy(func() bool { return reads.Add(1) == 3 }) // the first check reads the session and its subagent

	require.NoError(t, deleteSession(t, conn, sid))

	assert.Greater(t, reads.Load(), int32(3), "the session was deleted on one idle answer")
}

// Crush has lost the session and the bridge has not heard yet. The runs still go on
// there, so they are stopped although there is nothing to delete.
func TestDeleteOfASessionAlreadyGoneStopsItsRuns(t *testing.T) {
	t.Parallel()
	h := holdForAChild(t)
	h.forgetStored(string(h.sid))

	require.NoError(t, deleteSession(t, h.conn, h.sid))

	require.ErrorContains(t, awaitPrompt(t, h.done).err, "was deleted")
	require.Eventually(t, func() bool { return slices.Contains(h.cancelled(), h.child) }, 2*time.Second, time.Millisecond)
}

// While a deletion waits for the session to stop, nothing starts in the session or
// attaches to it, and the deletion goes on though the editor gave up on the
// request. Another request for the session succeeds too.
func TestDeletionUnderWayKeepsTheSessionToItself(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	var stopped atomic.Bool
	backend.answerBusy(func() bool { return !stopped.Load() })
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)
	ctx, giveUp := context.WithCancel(t.Context())
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := conn.DeleteSession(ctx, acp.DeleteSessionRequest{SessionId: sid})
		first <- err
	}()
	require.Eventually(t, func() bool { return len(backend.cancelled()) > 1 }, 2*time.Second, time.Millisecond)

	require.ErrorContains(t, awaitPrompt(t, promptAsync(t, conn, sid, "hi")).err, "is being deleted")
	_, err := load(t, conn, sid)
	require.ErrorContains(t, err, "is being deleted")
	giveUp()
	require.Error(t, receiveErr(t, first, "the request the editor gave up on never returned"))
	go func() {
		_, err := conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: sid})
		second <- err
	}()
	stopped.Store(true)

	require.NoError(t, receiveErr(t, second, "the second request never returned"))
	assert.Equal(t, []string{string(sid)}, backend.deletedSessions())
}

// A deletion that fails says so, and leaves a session that works.
func TestFailedDeleteLeavesTheSessionUsable(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		breakIt, heal func(*fakeCrush)
		says          string
	}{
		"crush does not say where it is": {
			func(f *fakeCrush) { f.fail("session", errCrush) }, func(f *fakeCrush) { f.heal("session") }, "did not say",
		},
		"the cancel fails": {
			func(f *fakeCrush) { f.fail("cancel", errCrush) }, func(f *fakeCrush) { f.heal("cancel") }, "did not stop it",
		},
		"the run does not end": {
			func(f *fakeCrush) { f.answerBusy(func() bool { return true }) }, func(f *fakeCrush) { f.answerBusy(nil) }, "did not report it stopped",
		},
		"the deletion fails": {
			func(f *fakeCrush) { f.setDeleteErr(errCrush) }, func(f *fakeCrush) { f.setDeleteErr(nil) }, "did not delete the session",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("s1", trace{assistantText("s1", "a-1", "hello", "end_turn"), runCompleteEvent("s1", "a-1", "")})
			conn := connect(t, backend, &editor{}, withTiming(func(tm *bridge.Timing) { tm.DeleteWait = 100 * time.Millisecond }))
			sid := start(t, conn)
			c.breakIt(backend)

			err := deleteSession(t, conn, sid)

			assert.Equal(t, internalErr, requestError(t, err).Code)
			require.ErrorContains(t, err, c.says)
			assert.Empty(t, backend.deletedSessions())
			c.heal(backend)
			assert.Equal(t, acp.StopReasonEndTurn, prompt(t, conn, sid, "hi").StopReason)
			require.NoError(t, deleteSession(t, conn, sid))
		})
	}
}

func (f *fakeCrush) setDeleteErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErr = err
}

// A delete whose answer was lost may have landed: Crush is asked before the person
// is told either way.
func TestDeleteWhoseAnswerWasLostIsChecked(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	conn := connect(t, &lostDelete{backend}, &editor{})
	sid := start(t, conn)

	require.NoError(t, deleteSession(t, conn, sid))
}

// lostDelete is a Crush whose answer to a deletion never arrives.
type lostDelete struct{ *fakeCrush }

func (l *lostDelete) DeleteSession(_ context.Context, id string) error {
	l.forgetStored(id)
	return errCrush
}

// A load or a resume that a deletion overlaps fails, whether it has attached to the
// session yet or not, instead of reporting a session that is gone as open.
func TestAttachOverlappedByADeletionFails(t *testing.T) {
	t.Parallel()
	loading := func(conn *acp.ClientSideConnection) error {
		_, err := load(t, conn, "old")
		return err
	}
	resuming := func(conn *acp.ClientSideConnection) error {
		_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "old", Cwd: "/work/proj"})
		return err
	}
	for name, c := range map[string]struct {
		hook   func(*fakeCrush, func())
		attach func(*acp.ClientSideConnection) error
	}{
		"a load that reads the history": {func(f *fakeCrush, during func()) { f.onMessagesRead = during }, loading},
		"a load that has attached":      {func(f *fakeCrush, during func()) { f.onSessionModel = during }, loading},
		"a resume that has attached":    {func(f *fakeCrush, during func()) { f.onSessionModel = during }, resuming},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("s1", nil)
			backend.stored = []crush.Session{{ID: "old", MessageCount: 1}}
			reading, release := make(chan struct{}), make(chan struct{})
			c.hook(backend, sync.OnceFunc(func() {
				close(reading)
				<-release
			}))
			conn := connect(t, backend, &editor{})
			initialize(t, conn)
			listIn(t, conn, "/work/proj")
			attached := make(chan error, 1)
			go func() { attached <- c.attach(conn) }()
			receive(t, reading, "the request never got there")

			require.NoError(t, deleteSession(t, conn, "old"))
			close(release)

			require.ErrorContains(t, receiveErr(t, attached, "the request never returned"), "was deleted")
		})
	}
	for name, attach := range map[string]func(*acp.ClientSideConnection) error{
		"a load while delete stops the session":   loading,
		"a resume while delete stops the session": resuming,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("s1", nil)
			backend.stored = []crush.Session{{ID: "old", MessageCount: 1}}
			reading, release := make(chan struct{}), make(chan struct{})
			backend.onSessionModel = sync.OnceFunc(func() {
				close(reading)
				<-release
			})
			stopping, finishStop := make(chan struct{}), make(chan struct{})
			var markStopping sync.Once
			backend.answerBusy(func() bool {
				markStopping.Do(func() { close(stopping) })
				select {
				case <-finishStop:
					return false
				default:
					return true
				}
			})
			conn := connect(t, backend, &editor{})
			initialize(t, conn)
			listIn(t, conn, "/work/proj")
			attached := make(chan error, 1)
			go func() { attached <- attach(conn) }()
			receive(t, reading, "the request never got there")

			deleted := make(chan error, 1)
			go func() { deleted <- deleteSession(t, conn, "old") }()
			receive(t, stopping, "delete never reached stopSession")
			close(release)

			require.ErrorContains(t, receiveErr(t, attached, "the request never returned"), "is being deleted")
			close(finishStop)
			require.NoError(t, receiveErr(t, deleted, "delete never returned"))
		})
	}
}

// Another client deletes a session while a prompt runs in it: the prompt ends, what
// the session runs is stopped, and the events Crush still sends show nothing.
func TestSessionDeletedByAnotherClientEndsItsPrompt(t *testing.T) {
	t.Parallel()
	events := &eventCounter{}
	h := holdForAChild(t, events.option())

	h.push(trace{deletedEvent(string(h.sid))})

	require.ErrorContains(t, awaitPrompt(t, h.done).err, "was deleted")
	receive(t, h.ended, "the permission dialog stayed open")
	require.Eventually(t, func() bool { return slices.Contains(h.cancelled(), h.child) }, 2*time.Second, time.Millisecond)
	shown, asked := len(h.ed.snapshot()), h.ed.requested.Load()
	late := events.next(2)
	h.push(trace{
		assistantText(string(h.sid), "late", "late text", "end_turn"),
		fmt.Appendf(nil, `{"type":"permission_request","payload":{"type":"created","payload":{"id":"p-9","session_id":%q,"tool_call_id":"c-9","tool_name":"bash","description":"ls","params":{"command":"ls"}}}}`, h.child),
	})
	late(t)
	assert.Len(t, h.ed.snapshot(), shown)
	assert.Equal(t, asked, h.ed.requested.Load())
	assert.NotContains(t, h.sessionReadIDs(), h.child, "a late event has Crush asked about a subagent that is gone")
	require.ErrorContains(t, awaitPrompt(t, promptAsync(t, h.conn, h.sid, "more")).err, "was deleted")
}

// The deleted event is sent once. A deletion during a gap in the stream is noticed
// when the stream resumes, and when that cannot read the sessions, by the check for
// a lost run. The prompt would wait for ever otherwise.
func TestSessionDeletedInAStreamGapEndsItsPrompt(t *testing.T) {
	t.Parallel()
	for name, unlisted := range map[string]bool{"found at the resubscribe": false, "found by the lost run check": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := promptThroughAGap(t, nil, nil, func(f *fakeCrush) {
				f.forgetStored(gapSession)
				if unlisted {
					f.fail("sessions", errCrush)
					f.fail("busy", crush.ErrNoSession)
				}
			}, withTiming(func(tm *bridge.Timing) { tm.LostRunQuiet = time.Minute }))

			require.ErrorContains(t, awaitPrompt(t, g.done).err, "was deleted")
			if unlisted {
				assert.Equal(t, "deleted", promptSpanEnd(t, g.logs)["lost_run_outcome"])
				assert.Zero(t, g.logs.count(t, "session active again; lost run check reset"))
			}
		})
	}
}
