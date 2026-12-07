package crush_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

func openWS1(t *testing.T, routes map[string]http.HandlerFunc) (*fakeServer, *crush.Client, *crush.Workspace) {
	t.Helper()
	routes["POST /v1/workspaces"] = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]string{"id": "ws1"}) }
	srv := newFakeServer(t, routes)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)
	return srv, c, ws
}

func TestSummarizePostsToTheSessionAndWaitsPastTheCallDeadline(t *testing.T) {
	t.Parallel()
	var got string
	_, c, ws := openWS1(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws1/agent/sessions/{sid}/summarize": func(w http.ResponseWriter, r *http.Request) {
			got = r.PathValue("sid")
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		},
	})
	c.SetWaits(10*time.Millisecond, time.Second, time.Second)

	require.NoError(t, ws.Summarize(t.Context(), "s/1"))
	assert.Equal(t, "s/1", got)
}

func TestSummarizeGivesUpAtItsOwnDeadline(t *testing.T) {
	t.Parallel()
	_, c, ws := openWS1(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws1/agent/sessions/{sid}/summarize": func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		},
	})
	c.SetSummarizeWait(20 * time.Millisecond)

	err := ws.Summarize(t.Context(), "s1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not answer")
}

func TestSkillsListsTheCatalog(t *testing.T) {
	t.Parallel()
	_, _, ws := openWS1(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws1/skills": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{
				{"id": "/p/.crush/skills/x/SKILL.md", "name": "x", "description": "does x", "label": "project:x", "source": "project", "user_invocable": true},
			})
		},
	})

	got, err := ws.Skills(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []crush.Skill{{
		ID: "/p/.crush/skills/x/SKILL.md", Name: "x", Description: "does x", Label: "project:x", Source: "project", UserInvocable: true,
	}}, got)
}

func TestReadSkillSendsItsIDAndReturnsItsContent(t *testing.T) {
	t.Parallel()
	srv, _, ws := openWS1(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws1/skills/read": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"content": []byte("# X\n"), "result": map[string]any{"name": "x"}})
		},
	})

	got, err := ws.ReadSkill(t.Context(), "/p/SKILL.md")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"skill_id": "/p/SKILL.md"}, srv.last().Body)
	assert.Equal(t, crush.SkillContent{Name: "x", Content: []byte("# X\n")}, got)
}

func TestMCPPromptsListsEveryServersPrompts(t *testing.T) {
	t.Parallel()
	_, _, ws := openWS1(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws1/mcp/prompts": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, []map[string]any{{
				"id": "gh:review", "title": "Review", "description": "review a PR", "prompt_id": "review", "client_id": "gh",
				"arguments": []map[string]any{{"id": "pr", "title": "PR", "required": true}},
			}})
		},
	})

	got, err := ws.MCPPrompts(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []crush.MCPPrompt{{
		ID: "gh:review", Title: "Review", Description: "review a PR", PromptID: "review", ClientID: "gh",
		Arguments: []crush.MCPPromptArgument{{ID: "pr", Title: "PR", Required: true}},
	}}, got)
}

func TestGetMCPPromptExpandsThePrompt(t *testing.T) {
	t.Parallel()
	srv, _, ws := openWS1(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws1/mcp/get-prompt": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]string{"prompt": "Review PR 7"})
		},
	})

	got, err := ws.GetMCPPrompt(t.Context(), "gh", "review", nil)
	require.NoError(t, err)
	assert.Equal(t, "Review PR 7", got)
	assert.Equal(t, map[string]any{"client_id": "gh", "prompt_id": "review", "args": map[string]any{}}, srv.last().Body)
}
