//go:build live

package live_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
)

func modelSelector(t *testing.T, opts []acp.SessionConfigOption) *acp.SessionConfigOptionSelect {
	t.Helper()
	for _, o := range opts {
		if o.Select != nil && o.Select.Category != nil && *o.Select.Category == acp.SessionConfigOptionCategoryModel {
			return o.Select
		}
	}
	require.FailNow(t, "no model selector offered")
	return nil
}

// TestLiveModelSwitch switches a session's model after its first reply,
// checks the next reply used it, and checks that the directory's other
// sessions keep the default.
func TestLiveModelSwitch(t *testing.T) {
	ed := &editor{}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	conn, _, url, cwd := dial(t, ctx, ed)

	sess, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	sel := modelSelector(t, sess.ConfigOptions)
	original := sel.CurrentValue
	t.Logf("current model %s, %d offered", original, len(*sel.Options.Ungrouped))

	provider, _, _ := strings.Cut(string(original), "/")
	var target acp.SessionConfigValueId
	for _, o := range *sel.Options.Ungrouped {
		if o.Value != original && strings.HasPrefix(string(o.Value), provider+"/") {
			target = o.Value
			break
		}
	}
	require.NotEmpty(t, target, "needs a second model from the current provider")

	ask := func(text string) {
		reply, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
		require.NoError(t, err)
		require.Equal(t, acp.StopReasonEndTurn, reply.StopReason)
	}
	// Crush keeps a session that has replied on its last reply's model, so a
	// switch must reach the session itself, not only the directory's default.
	ask("Reply with exactly: first")
	require.Equal(t, string(original), lastReplyModel(t, url, cwd, sess.SessionId))

	resp, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{SessionId: sess.SessionId, ConfigId: sel.Id, Value: target},
	})
	require.NoError(t, err)
	require.Equal(t, target, modelSelector(t, resp.ConfigOptions).CurrentValue)

	ask("Reply with exactly: switched")
	require.Equal(t, string(target), lastReplyModel(t, url, cwd, sess.SessionId), "Crush answered with the selected model")

	other, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	require.Equal(t, original, modelSelector(t, other.ConfigOptions).CurrentValue, "the directory's default is unchanged")
}

// lastReplyModel is the provider/model of the session's last assistant
// message, as Crush stored it.
func lastReplyModel(t *testing.T, url, cwd string, sid acp.SessionId) string {
	t.Helper()
	var workspaces []struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	get(t, url+"/v1/workspaces", &workspaces)
	var wsID string
	for _, w := range workspaces {
		if w.Path == cwd {
			wsID = w.ID
		}
	}
	require.NotEmpty(t, wsID)

	var msgs []struct {
		Role     string `json:"role"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	get(t, fmt.Sprintf("%s/v1/workspaces/%s/sessions/%s/messages", url, wsID, sid), &msgs)
	var used string
	for _, m := range msgs {
		if m.Role == "assistant" {
			used = m.Provider + "/" + m.Model
		}
	}
	return used
}
