package bridge_test

import (
	"context"
	"encoding/base64"
	"errors"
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

type fakeWorkspaceLister struct {
	mu         sync.Mutex
	workspaces []crush.WorkspaceInfo
	sessions   map[string][]crush.Session
	listErr    error
	sessErr    map[string]error
}

func (f *fakeWorkspaceLister) ListWorkspaces(context.Context) ([]crush.WorkspaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]crush.WorkspaceInfo(nil), f.workspaces...), nil
}

func (f *fakeWorkspaceLister) WorkspaceSessions(_ context.Context, workspaceID string) ([]crush.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.sessErr[workspaceID]; err != nil {
		return nil, err
	}
	return append([]crush.Session(nil), f.sessions[workspaceID]...), nil
}

func sessionIDs(sessions []acp.SessionInfo) []string {
	out := make([]string, len(sessions))
	for i, s := range sessions {
		out[i] = string(s.SessionId)
	}
	return out
}

func TestListPaginatesWithKeysetCursor(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.stored = []crush.Session{
		{ID: "zero-b", Title: "Zero B", MessageCount: 1},
		{ID: "zero-a", Title: "Zero A", MessageCount: 1},
		{ID: "tie-b", Title: "Tie B", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)},
		{ID: "tie-a", Title: "Tie A", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)},
		{ID: "newest", Title: "Newest", MessageCount: 3, UpdatedAt: time.Unix(1795400300, 0)},
		{ID: "empty", Title: "ACP", MessageCount: 0, UpdatedAt: time.Unix(1795400400, 0)},
		{ID: "sub", ParentID: "newest", Title: "Sub", MessageCount: 2, UpdatedAt: time.Unix(1795400500, 0)},
	}
	conn := connect(t, backend, &editor{}, bridge.WithListPageSize(2))
	initialize(t, conn)
	cwd := "/work/proj"

	var got []string
	var cursor *string
	pages := 0
	for {
		resp, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd, Cursor: cursor})
		require.NoError(t, err)
		pages++
		got = append(got, sessionIDs(resp.Sessions)...)
		if resp.NextCursor == nil {
			break
		}
		assert.Len(t, resp.Sessions, 2)
		cursor = resp.NextCursor
	}
	assert.Equal(t, 3, pages)
	assert.Equal(t, []string{"newest", "tie-a", "tie-b", "zero-a", "zero-b"}, got)

	// Exact multiple of page size returns no trailing empty page.
	backend.stored = backend.stored[:4] // 4 non-empty top-level sessions
	p1, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd})
	require.NoError(t, err)
	require.NotNil(t, p1.NextCursor)
	assert.Len(t, p1.Sessions, 2)

	p2, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd, Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Nil(t, p2.NextCursor)
	assert.Len(t, p2.Sessions, 2)
}

func TestListCursorStableAcrossInsertAndDelete(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.stored = []crush.Session{
		{ID: "s4", MessageCount: 1, UpdatedAt: time.Unix(1795400400, 0)},
		{ID: "s3", MessageCount: 1, UpdatedAt: time.Unix(1795400300, 0)},
		{ID: "s2", MessageCount: 1, UpdatedAt: time.Unix(1795400200, 0)},
		{ID: "s1", MessageCount: 1, UpdatedAt: time.Unix(1795400100, 0)},
	}
	conn := connect(t, backend, &editor{}, bridge.WithListPageSize(2))
	initialize(t, conn)
	cwd := "/work/proj"

	p1, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd})
	require.NoError(t, err)
	require.NotNil(t, p1.NextCursor)
	assert.Equal(t, []string{"s4", "s3"}, sessionIDs(p1.Sessions))

	// Insert a newer session and delete the cursor anchor (s3) between pages.
	backend.mu.Lock()
	backend.stored = []crush.Session{
		{ID: "s5", MessageCount: 1, UpdatedAt: time.Unix(1795400500, 0)},
		{ID: "s4", MessageCount: 1, UpdatedAt: time.Unix(1795400400, 0)},
		{ID: "s2", MessageCount: 1, UpdatedAt: time.Unix(1795400200, 0)},
		{ID: "s1", MessageCount: 1, UpdatedAt: time.Unix(1795400100, 0)},
	}
	backend.mu.Unlock()

	p2, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd, Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Nil(t, p2.NextCursor)
	assert.Equal(t, []string{"s2", "s1"}, sessionIDs(p2.Sessions))
}

func TestListRejectsMalformedCursor(t *testing.T) {
	t.Parallel()
	var opened atomic.Int64
	open := func(_ context.Context, _ string) (bridge.Backend, error) {
		opened.Add(1)
		return newFakeCrush("s1", nil), nil
	}
	conn := connectWith(t, open, &editor{})
	initialize(t, conn)
	cwd := "/work/proj"
	t.Cleanup(func() {
		assert.Zero(t, opened.Load(), "invalid cursors fail before opening any workspace")
	})

	cases := []struct {
		name   string
		cursor string
	}{
		{name: "empty", cursor: ""},
		{name: "bad_base64", cursor: "!!!not-base64!!!"},
		{name: "bad_json", cursor: base64.RawURLEncoding.EncodeToString([]byte("{not json"))},
		{name: "wrong_version", cursor: base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"s":"s1"}`))},
		{name: "missing_session_id", cursor: base64.RawURLEncoding.EncodeToString([]byte(`{"v":1}`))},
		{name: "unknown_field", cursor: base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"s":"s1","extra":1}`))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cur := tc.cursor
			_, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd, Cursor: &cur})
			reqErr, ok := errors.AsType[*acp.RequestError](err)
			require.True(t, ok, "expected RequestError, got %v", err)
			assert.Equal(t, -32602, reqErr.Code)
		})
	}
}

func TestListNotesOnlyReturnedPageForDelete(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s4", nil)
	backend.stored = []crush.Session{
		{ID: "s4", MessageCount: 1, UpdatedAt: time.Unix(1795400400, 0)},
		{ID: "s3", MessageCount: 1, UpdatedAt: time.Unix(1795400300, 0)},
		{ID: "s2", MessageCount: 1, UpdatedAt: time.Unix(1795400200, 0)},
		{ID: "s1", MessageCount: 1, UpdatedAt: time.Unix(1795400100, 0)},
	}
	conn := connect(t, backend, &editor{}, bridge.WithListPageSize(2))
	initialize(t, conn)
	cwd := "/work/proj"

	p1, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd})
	require.NoError(t, err)
	require.NotNil(t, p1.NextCursor)
	assert.Equal(t, []string{"s4", "s3"}, sessionIDs(p1.Sessions))

	// s2 is on page 2 and has not been returned to the editor yet.
	_, err = conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: "s2"})
	reqErr, ok := errors.AsType[*acp.RequestError](err)
	require.True(t, ok, "expected RequestError, got %v", err)
	assert.Equal(t, -32602, reqErr.Code)

	// s4 was returned on page 1, so deleting it succeeds.
	_, err = conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: "s4"})
	require.NoError(t, err)

	// Fetching page 2 reveals s2; deleting it now succeeds.
	p2, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cwd: &cwd, Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, []string{"s2", "s1"}, sessionIDs(p2.Sessions))
	_, err = conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: "s2"})
	require.NoError(t, err)
}

func TestListWithoutCwdDiscoversServerWorkspaces(t *testing.T) {
	t.Parallel()
	opened := 0
	open := func(_ context.Context, _ string) (bridge.Backend, error) {
		opened++
		return newFakeCrush("s1", nil), nil
	}
	lister := &fakeWorkspaceLister{
		workspaces: []crush.WorkspaceInfo{
			{ID: "ws-b", Path: "/work/b"},
			{ID: "ws-a", Path: "/work/a"},
		},
		sessions: map[string][]crush.Session{
			"ws-a": {
				{ID: "shared-id", Title: "In A", MessageCount: 1, UpdatedAt: time.Unix(1795400200, 0)},
				{ID: "empty", Title: "ACP", MessageCount: 0, UpdatedAt: time.Unix(1795400900, 0)},
			},
			"ws-b": {
				{ID: "shared-id", Title: "In B", MessageCount: 1, UpdatedAt: time.Unix(1795400200, 0)},
				{ID: "newest", Title: "Newest B", MessageCount: 2, UpdatedAt: time.Unix(1795400300, 0)},
			},
		},
	}
	conn := connectWith(t, open, &editor{}, bridge.WithWorkspaceLister(lister), bridge.WithListPageSize(2))
	initialize(t, conn)

	p1, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	require.NotNil(t, p1.NextCursor)
	require.Len(t, p1.Sessions, 2)
	assert.Equal(t, acp.SessionId("newest"), p1.Sessions[0].SessionId)
	assert.Equal(t, "/work/b", p1.Sessions[0].Cwd)
	assert.Equal(t, acp.SessionId("shared-id"), p1.Sessions[1].SessionId)
	assert.Equal(t, "/work/a", p1.Sessions[1].Cwd)

	p2, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cursor: p1.NextCursor})
	require.NoError(t, err)
	assert.Nil(t, p2.NextCursor)
	require.Len(t, p2.Sessions, 1)
	assert.Equal(t, acp.SessionId("shared-id"), p2.Sessions[0].SessionId)
	assert.Equal(t, "/work/b", p2.Sessions[0].Cwd)

	assert.Zero(t, opened, "discovering server workspaces does not call Opener")
}

func TestListWithoutCwdDeduplicatesOpenWorkspacesAndFallsBack(t *testing.T) {
	t.Parallel()
	beA := newFakeCrush("s-a", nil)
	beA.stored = []crush.Session{
		{ID: "from-open-a", Title: "Open A", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)},
	}
	open := func(_ context.Context, cwd string) (bridge.Backend, error) {
		if cwd == "/work/a" {
			return beA, nil
		}
		return newFakeCrush("s-other", nil), nil
	}
	lister := &fakeWorkspaceLister{
		workspaces: []crush.WorkspaceInfo{
			// Same workspace ID as beA ("ws-0"), even under a different path (as with --cwd).
			{ID: beA.ID(), Path: "/forced/a"},
			{ID: "ws-b", Path: "/work/b"},
			{ID: "ws-gone", Path: "/work/gone"},
		},
		sessions: map[string][]crush.Session{
			beA.ID(): {{ID: "from-open-a", Title: "Duplicate", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)}},
			"ws-b":   {{ID: "from-server-b", Title: "Server B", MessageCount: 1, UpdatedAt: time.Unix(1795400100, 0)}},
		},
		sessErr: map[string]error{
			"ws-gone": crush.ErrNotFound,
		},
	}
	conn := connectWith(t, open, &editor{}, bridge.WithWorkspaceLister(lister))
	initialize(t, conn)
	newSession(t, conn, "/work/a")

	resp, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"from-open-a", "from-server-b"}, sessionIDs(resp.Sessions))
	assert.Equal(t, "/work/a", resp.Sessions[0].Cwd)
	assert.Equal(t, "/work/b", resp.Sessions[1].Cwd)

	// When the server does not support GET /v1/workspaces, fall back to open directories.
	lister.mu.Lock()
	lister.listErr = crush.ErrNotFound
	lister.mu.Unlock()

	fallback, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"from-open-a"}, sessionIDs(fallback.Sessions))

	// A transient ListWorkspaces failure returns an error instead of silently
	// truncating server-only sessions across pages.
	lister.mu.Lock()
	lister.listErr = errors.New("server temporarily unavailable")
	lister.mu.Unlock()

	_, err = conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.Error(t, err)
}

func TestDeleteRefusesSessionAmbiguousWithServerListedWorkspace(t *testing.T) {
	t.Parallel()
	beA := newFakeCrush("s-a", nil)
	beA.stored = []crush.Session{
		{ID: "shared-id", Title: "In A", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)},
	}
	open := func(_ context.Context, cwd string) (bridge.Backend, error) {
		if cwd == "/work/a" {
			return beA, nil
		}
		return newFakeCrush("s-other", nil), nil
	}
	lister := &fakeWorkspaceLister{
		workspaces: []crush.WorkspaceInfo{
			{ID: "ws-b", Path: "/work/b"},
		},
		sessions: map[string][]crush.Session{
			"ws-b": {
				{ID: "shared-id", Title: "In B", MessageCount: 2, UpdatedAt: time.Unix(1795400200, 0)},
			},
		},
	}
	conn := connectWith(t, open, &editor{}, bridge.WithWorkspaceLister(lister))
	initialize(t, conn)
	newSession(t, conn, "/work/a")

	resp, err := conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	require.Len(t, resp.Sessions, 2)

	_, err = conn.DeleteSession(t.Context(), acp.DeleteSessionRequest{SessionId: "shared-id"})
	reqErr, ok := errors.AsType[*acp.RequestError](err)
	require.True(t, ok, "expected RequestError, got %v", err)
	assert.Equal(t, -32602, reqErr.Code)
	assert.Contains(t, reqErr.Message, "/work/a")
	assert.Contains(t, reqErr.Message, "/work/b")

	// The session in /work/a was not deleted.
	_, err = beA.Session(t.Context(), "shared-id")
	require.NoError(t, err)
}
