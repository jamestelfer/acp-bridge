//go:build live

package live_test

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// TestDelete checks against a real Crush that a deleted session is stopped and
// gone, whoever deletes it (ADR 26). Like TestLostRun it starts its own Crush
// servers with a scripted model, in temporary directories, and deletes only
// sessions it created there.
func TestDelete(t *testing.T) {
	t.Run("from_the_editor", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.startAhead(t)

		require.NoError(t, l.delete(t, l.sid))

		r := awaitLostRun(t, done)
		require.NoError(t, r.err)
		assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
		l.assertGone(t)
		require.NoError(t, l.delete(t, l.sid), "a session already deleted")

		// One another client made, which the editor sees only in a listing.
		listed, err := l.other.NewSession(t.Context(), "listed")
		require.NoError(t, err)
		require.NoError(t, l.other.Prompt(t.Context(), listed, crush.Prompt{Text: "NEXT", RunID: "next"}))
		require.Eventually(t, func() bool {
			s, err := l.other.Session(t.Context(), listed)
			busy, busyErr := l.other.SessionBusy(t.Context(), listed)
			return err == nil && busyErr == nil && s.MessageCount > 1 && !busy
		}, 30*time.Second, 50*time.Millisecond)
		reqErr, ok := errors.AsType[*acp.RequestError](l.delete(t, listed))
		require.True(t, ok, "a session the editor was not shown")
		assert.Equal(t, -32602, reqErr.Code, reqErr.Message)
		l.list(t, l.cwd)
		require.NoError(t, l.delete(t, listed))
		_, err = l.other.Session(t.Context(), listed)
		require.ErrorIs(t, err, crush.ErrNoSession)
	})

	// Two directories of one git repository share a store, and Crush keeps the runs
	// of each apart. The session runs in one, and the editor has listed the other too.
	t.Run("in_directories_that_share_a_store", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		out, err := exec.CommandContext(t.Context(), "git", "init", "-q", l.cwd).CombinedOutput()
		require.NoError(t, err, "%s", out)
		sub := filepath.Join(l.cwd, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		registerProject(sub)
		done := l.startAhead(t)
		l.list(t, sub)

		require.NoError(t, l.delete(t, l.sid))

		r := awaitLostRun(t, done)
		require.NoError(t, r.err)
		assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
		l.assertGone(t)
	})

	t.Run("by_another_client", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.startAhead(t)

		require.NoError(t, l.other.DeleteSession(t.Context(), l.sid))

		l.assertDeletedElsewhere(t, done)
	})

	t.Run("by_another_client_in_a_stream_gap", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.startAhead(t)

		open := l.proxy.gap()
		require.NoError(t, l.other.DeleteSession(t.Context(), l.sid))
		open()

		l.assertDeletedElsewhere(t, done)
	})
}

// startAhead sends a prompt whose run goes on until it is stopped.
func (l *lostRun) startAhead(t *testing.T) <-chan lostRunResult {
	t.Helper()
	done := l.promptAsync(t, "AHEAD")
	require.Eventually(t, func() bool { return strings.Contains(l.model.asked(), "AHEAD") }, 30*time.Second, 50*time.Millisecond)
	return done
}

func (l *lostRun) delete(t *testing.T, id string) error {
	t.Helper()
	_, err := l.bridge.conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: acp.SessionId(id)})
	return err
}

func (l *lostRun) list(t *testing.T, cwd string) {
	t.Helper()
	resp, err := l.bridge.conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd})
	require.NoError(t, err)
	require.NotEmpty(t, resp.Sessions, "sessions in %s", cwd)
}

func (l *lostRun) assertGone(t *testing.T) {
	t.Helper()
	_, err := l.other.Session(t.Context(), l.sid)
	require.ErrorIs(t, err, crush.ErrNoSession)
}

func (l *lostRun) assertDeletedElsewhere(t *testing.T, done <-chan lostRunResult) {
	t.Helper()
	began := time.Now()
	r := awaitLostRun(t, done)
	require.ErrorContains(t, r.err, "the session was deleted")
	assert.Less(t, time.Since(began), 30*time.Second)
	l.assertGone(t)
	require.NoError(t, l.delete(t, l.sid), "a session already deleted")
	// The run is stopped: the model's request ended, so nothing takes this answer.
	select {
	case l.model.ended <- http.StatusOK:
	default:
		assert.Fail(t, "the model already had an answer waiting")
	}
	time.Sleep(time.Second)
	select {
	case <-l.model.ended:
	default:
		assert.Fail(t, "the deleted session's run still waits for the model")
	}
}
