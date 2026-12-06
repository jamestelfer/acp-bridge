package bridge_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// titleEvent is a Crush session event, as Crush publishes one on every step
// of a turn.
func titleEvent(t *testing.T, op, id, parent, title string, updatedAt int64) []byte {
	t.Helper()
	out, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{"type": op, "payload": map[string]any{
		"id": id, "parent_session_id": parent, "title": title, "message_count": 2, "updated_at": updatedAt,
	}}})
	require.NoError(t, err)
	return out
}

// titlesSent waits for the editor to receive a session_info_update titled
// last, then returns every session_info_update it received, by session.
// Crush's events are forwarded in order, so nothing sent before last is
// still on its way.
func titlesSent(t *testing.T, ed *editor, last string) map[acp.SessionId][]*acp.SessionSessionInfoUpdate {
	t.Helper()
	got := func() map[acp.SessionId][]*acp.SessionSessionInfoUpdate {
		ed.mu.Lock()
		defer ed.mu.Unlock()
		out := map[acp.SessionId][]*acp.SessionSessionInfoUpdate{}
		for i, u := range ed.updates {
			if u.SessionInfoUpdate != nil {
				out[ed.sessions[i]] = append(out[ed.sessions[i]], u.SessionInfoUpdate)
			}
		}
		return out
	}
	require.Eventually(t, func() bool {
		for _, infos := range got() {
			for _, info := range infos {
				if title, _ := info.Title.Value(); title == last {
					return true
				}
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	return got()
}

func titlesOf(infos []*acp.SessionSessionInfoUpdate) []string {
	out := make([]string, 0, len(infos))
	for _, info := range infos {
		title, _ := info.Title.Value()
		out = append(out, title)
	}
	return out
}

// A new session carries the bridge's placeholder title until Crush names it
// after the first prompt. The editor gets the name once, with the time of the
// session's last activity, however often Crush resends the session.
func TestNewSessionReportsCrushsTitleOnce(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	sid := start(t, connect(t, backend, ed))

	backend.push(trace{
		titleEvent(t, "created", "s1", "", "ACP", 1795436863),
		titleEvent(t, "updated", "s1", "", "ACP", 1795436864),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436865),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436895),
		titleEvent(t, "updated", "s1", "", "Fix the tests", 0),
	})

	infos := titlesSent(t, ed, "Fix the tests")[sid]
	assert.Equal(t, []string{"Fix the build", "Fix the tests"}, titlesOf(infos))
	updated, ok := infos[0].UpdatedAt.Value()
	assert.True(t, ok)
	assert.Equal(t, "2026-11-23T12:27:45Z", updated)
	assert.True(t, infos[1].UpdatedAt.IsUnset(), "updated_at 0 is no time")
}

// Crush may resend a new session before it sends the session's created event,
// or without one after the stream reconnects.
func TestNewSessionPlaceholderIsNeverReported(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	sid := start(t, connect(t, backend, ed))

	backend.push(trace{
		titleEvent(t, "updated", "s1", "", "ACP", 1795436864),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436865),
	})

	assert.Equal(t, []string{"Fix the build"}, titlesOf(titlesSent(t, ed, "Fix the build")[sid]))
}

// The editor lists a stored session's title before it loads or resumes it,
// so only a later rename is sent.
func TestReopenedSessionReportsOnlyARename(t *testing.T) {
	t.Parallel()
	reopen := map[string]func(*testing.T, *acp.ClientSideConnection, acp.SessionId){
		"load": func(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId) {
			_, err := load(t, conn, sid)
			require.NoError(t, err)
		},
		"resume": func(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId) {
			_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: sid, Cwd: "/work/proj"})
			require.NoError(t, err)
		},
	}
	for name, open := range reopen {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("s1", nil)
			backend.stored = []crush.Session{{ID: "s1", Title: "Fix the build", MessageCount: 4}}
			ed := &editor{}
			conn := connect(t, backend, ed)
			initialize(t, conn)
			open(t, conn, "s1")

			backend.push(trace{
				titleEvent(t, "updated", "s1", "", "Fix the build", 1795436895),
				titleEvent(t, "updated", "s1", "", "Fix the tests", 1795436900),
			})

			assert.Equal(t, []string{"Fix the tests"}, titlesOf(titlesSent(t, ed, "Fix the tests")["s1"]))
		})
	}
}

// A subagent's session is not an ACP session, so its title goes nowhere: not
// to the editor under its own ID, nor to the session that started it.
func TestSubagentSessionTitleIsNotReported(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	sid := start(t, connect(t, backend, ed))

	backend.push(trace{
		titleEvent(t, "created", "m1$$call_1", "s1", "Subagent: notes", 1795436863),
		titleEvent(t, "updated", "m1$$call_1", "s1", "Create notes.txt", 1795436864),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436865),
	})

	assert.Equal(t, map[acp.SessionId][]string{sid: {"Fix the build"}}, titlesBySession(titlesSent(t, ed, "Fix the build")))
}

func titlesBySession(infos map[acp.SessionId][]*acp.SessionSessionInfoUpdate) map[acp.SessionId][]string {
	out := map[acp.SessionId][]string{}
	for sid, i := range infos {
		out[sid] = titlesOf(i)
	}
	return out
}

// A title Crush gave while the stream was down is read from the session list
// once the stream is back; the title the editor already has is not resent.
func TestResubscribeCatchesUpATitleThatChangedWhileTheStreamWasDown(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	sid := start(t, connect(t, backend, ed))
	backend.push(trace{titleEvent(t, "updated", "s1", "", "Fix the build", 1795436865)})
	titlesSent(t, ed, "Fix the build")

	backend.mu.Lock()
	backend.stored = []crush.Session{
		{ID: "s1", Title: "Fix the tests", UpdatedAt: time.Unix(1795436900, 0)},
		{ID: "other", Title: "Not viewed here"},
	}
	backend.mu.Unlock()
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	infos := titlesSent(t, ed, "Fix the tests")
	assert.Equal(t, map[acp.SessionId][]string{sid: {"Fix the build", "Fix the tests"}}, titlesBySession(infos))
	updated, _ := infos[sid][1].UpdatedAt.Value()
	assert.Equal(t, "2026-11-23T12:28:20Z", updated)

	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 3 }, 5*time.Second, 10*time.Millisecond)
	backend.push(trace{titleEvent(t, "updated", "s1", "", "Fix the docs", 1795436910)})
	assert.Equal(t, []string{"Fix the build", "Fix the tests", "Fix the docs"}, titlesOf(titlesSent(t, ed, "Fix the docs")[sid]),
		"an unchanged stored title is not sent again")
}

// A rename Crush publishes while the bridge reopens a session, before it is
// attached, reaches the editor once the session is attached.
func TestRenameBeforeAReopenedSessionIsAttachedIsSent(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.ids = []string{"s0"}
	backend.stored = []crush.Session{{ID: "s1", Title: "Fix the build", MessageCount: 4}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)
	backend.onCurrent = func(id string) {
		if id != "s1" {
			return
		}
		// s0 is attached, so its title arriving means the rename before it
		// has been translated.
		backend.push(trace{
			titleEvent(t, "updated", "s1", "", "Fix the tests", 1795436900),
			titleEvent(t, "updated", "s0", "", "Marker", 1795436901),
		})
		titlesSent(t, ed, "Marker")
	}

	_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "s1", Cwd: "/work/proj"})
	require.NoError(t, err)

	assert.Equal(t, []string{"Fix the tests"}, titlesOf(titlesSent(t, ed, "Fix the tests")["s1"]))
}
