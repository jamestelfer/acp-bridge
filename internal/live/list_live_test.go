//go:build live

package live_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// TestListCrossDirectoryAndCursor checks against a real Crush server that a
// fresh bridge discovers sessions across server-open workspaces when cwd is
// omitted, respects --cwd, and rejects malformed cursors with -32602 (ADR 27).
func TestListCrossDirectoryAndCursor(t *testing.T) {
	l := startLostRun(t, "")

	// Create a prompted session in l.cwd.
	promptResp, err := l.bridge.conn.Prompt(t.Context(), acp.PromptRequest{
		SessionId: acp.SessionId(l.sid),
		Prompt:    []acp.ContentBlock{acp.TextBlock("NEXT")},
	})
	require.NoError(t, err)
	assert.Equal(t, acp.StopReasonEndTurn, promptResp.StopReason)

	// Open a second directory on the same Crush server through another client
	// and create a prompted session there.
	otherDir := filepath.Join(filepath.Dir(l.cwd), "other")
	require.NoError(t, os.MkdirAll(otherDir, 0o755))
	registerProject(otherDir)

	otherClient := crush.New(l.proxy.server.URL)
	otherWS, err := otherClient.OpenWorkspace(t.Context(), otherDir)
	require.NoError(t, err)
	otherSID, err := otherWS.NewSession(t.Context(), "other")
	require.NoError(t, err)
	require.NoError(t, otherWS.Prompt(t.Context(), otherSID, crush.Prompt{Text: "NEXT", RunID: "other-run"}))
	require.Eventually(t, func() bool {
		s, err := otherWS.Session(t.Context(), otherSID)
		busy, busyErr := otherWS.SessionBusy(t.Context(), otherSID)
		return err == nil && busyErr == nil && s.MessageCount > 1 && !busy
	}, 30*time.Second, 50*time.Millisecond)

	// A fresh bridge with no open directories discovers both workspaces.
	fresh := startSmokeBridge(t, t.Context(), smokeConfig{
		args: []string{"--crush-url", l.proxy.server.URL},
	})
	resp, err := fresh.conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	got := map[string]string{}
	for _, s := range resp.Sessions {
		got[string(s.SessionId)] = s.Cwd
	}
	assert.Equal(t, l.cwd, got[l.sid])
	assert.Equal(t, otherDir, got[otherSID])

	// Malformed cursor returns -32602.
	bad := "not-a-valid-cursor"
	_, err = fresh.conn.ListSessions(t.Context(), acp.ListSessionsRequest{Cursor: &bad})
	reqErr, ok := errors.AsType[*acp.RequestError](err)
	require.True(t, ok, "expected RequestError, got %v", err)
	assert.Equal(t, -32602, reqErr.Code)

	// A fresh bridge with --cwd sees only the forced directory.
	forced := startSmokeBridge(t, t.Context(), smokeConfig{
		args: []string{"--crush-url", l.proxy.server.URL, "--cwd", l.cwd},
	})
	forcedResp, err := forced.conn.ListSessions(t.Context(), acp.ListSessionsRequest{})
	require.NoError(t, err)
	forcedIDs := make([]string, len(forcedResp.Sessions))
	for i, s := range forcedResp.Sessions {
		forcedIDs[i] = string(s.SessionId)
	}
	assert.Contains(t, forcedIDs, l.sid)
	assert.NotContains(t, forcedIDs, otherSID)
}
