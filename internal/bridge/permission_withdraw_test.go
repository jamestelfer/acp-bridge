package bridge_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// holdingEditor holds each permission request until its context ends, and
// reports that it did.
func holdingEditor() (*editor, <-chan struct{}) {
	ended := make(chan struct{}, 4)
	return &editor{onPermission: func(ctx context.Context, _ acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		<-ctx.Done()
		ended <- struct{}{}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}}, ended
}

func notificationIndex(t *testing.T, tr trace, after int) int {
	t.Helper()
	for i := after; i < len(tr); i++ {
		if bytes.Contains(tr[i], []byte(`"type":"permission_notification"`)) && bytes.Contains(tr[i], []byte(`"granted":true`)) {
			return i
		}
	}
	require.FailNow(t, "the trace has no granted permission_notification")
	return -1
}

// A request Crush settled while the editor still holds it, such as one another
// client answered, is withdrawn: the request's context ends (the editor sees
// $/cancel_request), nothing goes to Crush, and its span ends abandoned.
func TestPermissionCrushSettledElsewhereIsWithdrawnFromTheEditor(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	granted := notificationIndex(t, tr, ask)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	ed, ended := holdingEditor()
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)
	select {
	case <-ended:
		require.FailNow(t, "the request ended before Crush settled it")
	case <-time.After(100 * time.Millisecond):
	}

	backend.push(tr[ask+1 : granted+1]) // another client allowed it
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor's request context never ended")
	}
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
	backend.mu.Lock()
	assert.Empty(t, backend.grants, "nothing is sent to Crush")
	backend.mu.Unlock()
	backend.push(tr[granted+1:])
	require.NoError(t, awaitPrompt(t, done).err)
}

func hasPermissionSpan(rec *diagtest.Capture) bool {
	for _, r := range rec.Records() {
		if r.Msg() == "span.start" && r.String("op") == "permission" {
			return true
		}
	}
	return false
}

// The same for a request a subagent raised, which the editor holds in the root
// session.
func TestChildPermissionCrushSettledElsewhereIsWithdrawnFromTheEditor(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	ask := permissionAskIndex(t, tr)
	granted := notificationIndex(t, tr, ask)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	ed, ended := holdingEditor()
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "dispatch a writer")
	require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)

	backend.push(tr[ask+1 : granted+1])
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor's request context never ended")
	}
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
	backend.mu.Lock()
	assert.Empty(t, backend.grants)
	backend.mu.Unlock()
	backend.push(tr[granted+1:])
	require.NoError(t, awaitPrompt(t, done).err)
}

// The bridge's own answer, followed by Crush's granted notification, is one
// Grant and the usual span end.
func TestPermissionTheBridgeAnsweredIsNotWithdrawnWhenCrushReportsIt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	conn, rec := diagServe(t, backend, &editor{onPermission: allow})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.push(tr[ask+1:]) // Crush reports that the request was granted
	require.NoError(t, awaitPrompt(t, done).err)

	backend.mu.Lock()
	assert.Len(t, backend.grants, 1)
	backend.mu.Unlock()
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"ok"}, permissionStatuses(rec))
}

// Crush reporting a request settled while the bridge's own answer is on its way
// to Crush is not a reason to withdraw it: the answer lands, the span ends ok,
// and the editor is sent no $/cancel_request.
func TestPermissionBeingAnsweredIsNotWithdrawnByCrushsNotification(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	granted := notificationIndex(t, tr, ask)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	backend.grantRelease = make(chan struct{})
	var events eventCounter
	conn, rec := diagServe(t, backend, &editor{onPermission: allow}, events.option(), withTiming(func(tm *bridge.Timing) { tm.GrantWait = 5 * time.Second }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return backend.grantBlocked.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	handled := events.next(granted - ask)
	backend.push(tr[ask+1 : granted+1]) // Crush reports it granted while the answer is in flight
	handled(t)
	close(backend.grantRelease)

	backend.push(tr[granted+1:])
	require.NoError(t, awaitPrompt(t, done).err)
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"ok"}, permissionStatuses(rec), "the answer landed; the span is not abandoned")
	backend.mu.Lock()
	assert.Len(t, backend.grants, 1)
	backend.mu.Unlock()
	for _, w := range rec.Find("wire") {
		assert.NotContains(t, fmt.Sprint(w), "$/cancel_request", "no dialog is withdrawn")
	}
}

// settledNotice is the trace's granted permission_notification with the other
// outcome Crush reports: "denied" or "cancelled".
func settledNotice(t *testing.T, tr trace, outcome string) []byte {
	t.Helper()
	data := tr[notificationIndex(t, tr, 0)]
	out := bytes.Replace(data, []byte(`"granted":true`), []byte(`"granted":false`), 1)
	out = bytes.Replace(out, []byte(`"`+outcome+`":false`), []byte(`"`+outcome+`":true`), 1)
	require.NotEqual(t, data, out)
	return out
}

// A request is withdrawn by whichever outcome Crush reports: a client
// answered it (granted or denied), or its run was cancelled.
func TestPermissionCrushDeniedOrCancelledIsWithdrawnFromTheEditor(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"denied", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "bash-permission.sse")
			ask := permissionAskIndex(t, tr)
			backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
			ed, ended := holdingEditor()
			conn, rec := diagServe(t, backend, ed)
			sid := start(t, conn)

			_ = promptAsync(t, conn, sid, "run it")
			require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)
			backend.push(trace{settledNotice(t, tr, outcome)})

			select {
			case <-ended:
			case <-time.After(2 * time.Second):
				require.FailNow(t, "the editor's request context never ended")
			}
			awaitSpanEnd(t, rec, "permission")
			assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
			backend.mu.Lock()
			assert.Empty(t, backend.grants)
			backend.mu.Unlock()
		})
	}
}

// A request asked again, after a re-delivery the first answer's failure made
// necessary, can be withdrawn like any other: the handler is not settling
// while it waits for the editor the second time.
func TestPermissionAskedAgainAfterARedeliveryCanBeWithdrawn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	granted := notificationIndex(t, tr, ask)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	var asks atomic.Int32
	ended := make(chan struct{}, 1)
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		if asks.Add(1) == 1 {
			return allow(ctx, r)
		}
		<-ctx.Done() // the second ask waits for the editor
		ended <- struct{}{}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}}
	conn, rec := diagServe(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 50 * time.Millisecond }))
	sid := start(t, conn)

	_ = promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return backend.grantBlocked.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	backend.push(tr[ask : ask+1]) // a duplicate while the grant is in flight
	require.Eventually(t, func() bool { return asks.Load() == 2 }, 2*time.Second, 10*time.Millisecond, "asked again")

	backend.push(tr[ask+1 : granted+1]) // Crush settled it meanwhile
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the second ask was not withdrawn")
	}
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
}

func (f *fakeCrush) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.callOrder)
}

// session/cancel closes the editor's open permission dialogs (their context
// ends) and, once Crush has been told to cancel, denies each request.
func TestSessionCancelWithdrawsAHeldPermissionAndDeniesIt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	ed, ended := holdingEditor()
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor's request context never ended")
	}
	require.Eventually(t, func() bool { return len(backend.order()) == 2 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"cancel", "grant:deny"}, backend.order(), "Crush is told to cancel, then the request is denied")
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
	assert.Equal(t, []string{"cancelled by session/cancel"}, permissionReasons(rec))
	var sent struct {
		Payload struct {
			Payload jsontext.Value `json:"payload"`
		} `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(tr[ask], &sent))
	grants := backend.grantsMade()
	require.Len(t, grants, 1)
	assert.JSONEq(t, string(sent.Payload.Payload), string(grants[0].Permission), "Crush needs its request echoed exactly")
	_ = done
}

// permissionReasons returns the reason each permission span was abandoned for.
func permissionReasons(rec *diagtest.Capture) []string {
	ops := map[string]bool{}
	for _, r := range rec.Records() {
		if r.Msg() == "span.start" && r.String("op") == "permission" {
			ops[r.String("span_id")] = true
		}
	}
	var out []string
	for _, r := range rec.Records() {
		if r.Msg() == "span.end" && ops[r.String("span_id")] {
			out = append(out, r.String("reason"))
		}
	}
	return out
}

// A request whose answer is already on its way to Crush is not withdrawn, and
// is not denied over the answer.
func TestSessionCancelDoesNotWithdrawAPermissionBeingAnswered(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	conn, rec := diagServe(t, backend, &editor{onPermission: allow}, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 300 * time.Millisecond }))
	sid := start(t, conn)

	_ = promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return backend.grantBlocked.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	spanOf(t, rec, "acp.in", "session/cancel") // a notification's span ends with its handler
	for _, a := range backend.attempts() {
		assert.Equal(t, crush.Allow, a, "only the editor's answer goes to Crush")
	}
}

// The same for a request a held subagent raised, which the editor holds in the
// root session.
func TestSessionCancelWithdrawsAChildsPermissionToo(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	ed, ended := holdingEditor()
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	_ = promptAsync(t, conn, sid, "dispatch a writer")
	require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor's request context never ended")
	}
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.mu.Lock()
	assert.Equal(t, crush.Deny, backend.grants[0].Action)
	backend.mu.Unlock()
}

// A session that is dropped withdraws the requests the editor holds, closes the
// editor's dialogs, and sends Crush nothing: the cause is the session's end, not
// anyone's answer.
func TestDroppedSessionWithdrawsItsHeldPermissionAndSendsNothing(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	ed, ended := holdingEditor()
	var agent atomic.Pointer[bridge.Agent]
	conn, rec := diagServe(t, backend, ed, bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	sid := start(t, conn)
	_ = promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return hasPermissionSpan(rec) && ed.requested.Load() > 0 }, 2*time.Second, 10*time.Millisecond)

	agent.Load().DropSession(string(sid), "session closed")

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor's request context never ended")
	}
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, []string{"abandoned"}, permissionStatuses(rec))
	assert.Equal(t, []string{"session closed"}, permissionReasons(rec))
	assert.EqualValues(t, 0, backend.grantCalls.Load(), "nothing is sent to Crush")
}
