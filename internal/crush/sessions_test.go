package crush_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

func TestSessionsListsTheWorkspaceSessions(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{
				{
					"id": "s1", "parent_session_id": "", "title": "Fix the build", "message_count": 4, "updated_at": 1795436863, "api_key": "x",
					"prompt_tokens":     20061,
					"completion_tokens": 135,
					"cost":              0.041841,
					"todos": []map[string]string{
						{"content": "Run tests", "status": "in_progress", "active_form": "Running tests"},
						{"content": "Fix lint", "status": "pending", "active_form": "Fixing lint"},
					},
				},
				{"id": "s2", "parent_session_id": "s1", "title": "sub", "message_count": 2, "updated_at": 1795436900, "is_busy": true},
			})
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	got, err := ws.Sessions(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []crush.Session{
		{
			ID: "s1", Title: "Fix the build", MessageCount: 4, UpdatedAt: time.Unix(1795436863, 0),
			PromptTokens:     20061,
			CompletionTokens: 135,
			Cost:             0.041841,
			Todos: []crush.Todo{
				{Content: "Run tests", Status: "in_progress", ActiveForm: "Running tests"},
				{Content: "Fix lint", Status: "pending", ActiveForm: "Fixing lint"},
			},
		},
		{ID: "s2", ParentID: "s1", Title: "sub", MessageCount: 2, UpdatedAt: time.Unix(1795436900, 0), Busy: true},
	}, got)
}

// A subagent's session names its parent; the bridge reads it for a child it
// first meets after the child's session events went by.
func TestSessionReadsOneSessionWithItsParent(t *testing.T) {
	child := "m1$$call_1"
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("sid") != child {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, map[string]any{"id": child, "parent_session_id": "s1", "title": "Subagent: notes", "is_busy": true})
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	got, err := ws.Session(t.Context(), child)
	require.NoError(t, err)
	assert.Equal(t, crush.Session{ID: child, ParentID: "s1", Title: "Subagent: notes", Busy: true}, got)

	_, err = ws.Session(t.Context(), "nope")
	require.ErrorIs(t, err, crush.ErrNotFound)
}

// A held prompt confirms with Crush that its work has finished before it
// answers; GET …/agent/sessions/{id} tracks runs, a subagent's included.
func TestSessionBusyReadsTheAgentSession(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/agent/sessions/{sid}": func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"id": r.PathValue("sid"), "is_busy": r.PathValue("sid") == "m1$$call_1"})
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	busy, err := ws.SessionBusy(t.Context(), "m1$$call_1")
	require.NoError(t, err)
	assert.True(t, busy)
	busy, err = ws.SessionBusy(t.Context(), "s1")
	require.NoError(t, err)
	assert.False(t, busy)
}

func TestMessagesReturnsTheSessionMessagesAsSent(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/sessions/s1/messages": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"id":"m1","role":"user"},{"id":"m2","role":"assistant"}]`))
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	got, err := ws.Messages(t.Context(), "s1")

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.JSONEq(t, `{"id":"m1","role":"user"}`, string(got[0]))
	assert.JSONEq(t, `{"id":"m2","role":"assistant"}`, string(got[1]))
}

func TestMessagesReportsAMissingSession(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/sessions/nope/messages": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	_, err = ws.Messages(t.Context(), "nope")

	require.ErrorIs(t, err, crush.ErrNotFound)
}

func TestSessionWithoutAnUpdateTimeHasZeroTime(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"GET /v1/workspaces/ws1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{{"id": "s1", "message_count": 1, "updated_at": 0}})
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	got, err := ws.Sessions(t.Context())

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.True(t, got[0].UpdatedAt.IsZero(), "not 1970: %v", got[0].UpdatedAt)
}

func TestDeleteSessionRemovesTheSession(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces":                   func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"DELETE /v1/workspaces/ws1/sessions/s1": func(http.ResponseWriter, *http.Request) {},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	err = ws.DeleteSession(t.Context(), "s1")

	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, srv.last().Method)
	assert.Equal(t, "/v1/workspaces/ws1/sessions/s1", srv.last().Path)
}

func TestDeleteSessionReportsAMissingSession(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) },
		"DELETE /v1/workspaces/ws1/sessions/nope": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	err = ws.DeleteSession(t.Context(), "nope")

	require.ErrorIs(t, err, crush.ErrNotFound)
}

func TestListWorkspacesAndWorkspaceSessions(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{
				{"id": "ws-a", "path": "/work/a", "extra": true},
				{"id": "ws-b", "path": "/work/b"},
			})
		},
		"GET /v1/workspaces/ws-a/sessions": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{
				{"id": "s1", "title": "Alpha", "message_count": 2, "updated_at": 1795436863},
			})
		},
		"GET /v1/workspaces/ws-gone/sessions": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"workspace not found"}`, http.StatusNotFound)
		},
	})
	client := crush.New(srv.URL)

	workspaces, err := client.ListWorkspaces(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []crush.WorkspaceInfo{
		{ID: "ws-a", Path: "/work/a"},
		{ID: "ws-b", Path: "/work/b"},
	}, workspaces)

	sessions, err := client.WorkspaceSessions(t.Context(), "ws-a")
	require.NoError(t, err)
	assert.Equal(t, []crush.Session{
		{ID: "s1", Title: "Alpha", MessageCount: 2, UpdatedAt: time.Unix(1795436863, 0)},
	}, sessions)

	_, err = client.WorkspaceSessions(t.Context(), "ws-gone")
	require.ErrorIs(t, err, crush.ErrNotFound)
}
