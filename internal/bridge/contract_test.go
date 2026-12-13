package bridge_test

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// The bridge's tests run against two stand-ins for Crush: fakeCrush, a Backend
// scripted from recorded traces, and crush.Workspace over fakecrush, which the
// start-up and lifecycle tests use. They must answer alike, or a test that
// passes on one says nothing of the other. These scenarios are the answers the
// two share, as Crush v0.105.0 gives them.

// contractFake is one stand-in, opened on a project.
type contractFake struct {
	// backend is what the bridge talks to.
	backend bridge.Backend
	// restart makes the server restart: it forgets the workspace and the pins
	// it held in memory, and keeps the stored sessions.
	restart func()
	// reopen opens the workspace again after a restart.
	reopen func(t *testing.T) bridge.Backend
}

var (
	contractLarge = crush.SelectedModel{Provider: "prov", Model: "large-1"}
	contractOther = crush.SelectedModel{Provider: "prov", Model: "other-2", ReasoningEffort: "high", MaxTokens: 16000}
)

var (
	contractSkill = crush.Skill{
		ID: "/work/proj/.crush/skills/x/SKILL.md", Name: "x", Description: "does x",
		Label: "project:x", Source: "project", UserInvocable: true,
	}
	contractSkillMD  = "---\nname: x\n---\n# X\n"
	contractPrompt   = crush.MCPPrompt{ID: "gh:review", Title: "Review", PromptID: "review", ClientID: "gh"}
	contractExpanded = "Review the open pull request"
)

// refOf is the pin that names the model a session runs on.
func refOf(m crush.ActiveModel) crush.SelectedModel { return m.Selected }

func newContractFakeCrush(t *testing.T) *contractFake {
	t.Helper()
	f := newFakeCrush("sess-1", nil)
	f.ids = []string{"sess-1", "sess-2", "sess-3", "sess-4"}
	f.skills = []crush.Skill{contractSkill}
	f.skillContent = map[string]crush.SkillContent{contractSkill.ID: {Name: contractSkill.Name, Content: []byte(contractSkillMD)}}
	f.mcpPrompts = []crush.MCPPrompt{contractPrompt}
	f.mcpExpanded = map[string]string{contractPrompt.ID: contractExpanded}
	f.models = crush.Models{
		Current:   contractLarge,
		Available: []crush.Model{{Provider: "prov", ID: "large-1"}, {Provider: "prov", ID: "other-2"}},
	}
	return &contractFake{
		backend: f,
		restart: f.restart,
		reopen:  func(*testing.T) bridge.Backend { return f.open() },
	}
}

func newContractWorkspace(t *testing.T) *contractFake {
	t.Helper()
	server := fakecrush.NewServer(fakecrush.Hooks{
		Stateful: true,
		Large:    fakecrush.Model{Provider: contractLarge.Provider, Model: contractLarge.Model},
		Skills: []fakecrush.Skill{{
			ID: contractSkill.ID, Name: contractSkill.Name, Description: contractSkill.Description,
			Label: contractSkill.Label, Source: contractSkill.Source, UserInvocable: true,
		}},
		SkillContent: map[string]string{contractSkill.ID: contractSkillMD},
		MCPPrompts: []fakecrush.MCPPrompt{{
			ID: contractPrompt.ID, Title: contractPrompt.Title, PromptID: contractPrompt.PromptID, ClientID: contractPrompt.ClientID,
		}},
		MCPExpanded: map[string]string{contractPrompt.ID: contractExpanded},
	})
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	client := crush.New(srv.URL)
	open := func(t *testing.T) bridge.Backend {
		t.Helper()
		w, err := client.OpenWorkspace(t.Context(), "/work/proj")
		require.NoError(t, err)
		return w
	}
	return &contractFake{backend: open(t), restart: server.Restart, reopen: open}
}

func TestCrushStandInsAnswerAlike(t *testing.T) {
	t.Parallel()
	fakes := map[string]func(*testing.T) *contractFake{
		"fakeCrush":                      newContractFakeCrush,
		"crush.Workspace over fakecrush": newContractWorkspace,
	}
	scenarios := map[string]func(*testing.T, *contractFake){
		"a session created is listed, without messages": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			listed, err := c.backend.Sessions(t.Context())

			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, id, listed[0].ID)
			assert.Zero(t, listed[0].MessageCount)
		},
		"a session deleted is no longer listed": func(t *testing.T, c *contractFake) {
			first, err := c.backend.NewSession(t.Context(), "one")
			require.NoError(t, err)
			second, err := c.backend.NewSession(t.Context(), "two")
			require.NoError(t, err)
			require.NotEqual(t, first, second)

			require.NoError(t, c.backend.DeleteSession(t.Context(), first))

			listed, err := c.backend.Sessions(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, second, listed[0].ID)
			_, err = c.backend.Session(t.Context(), first)
			require.ErrorIs(t, err, crush.ErrNoSession)
			require.ErrorIs(t, c.backend.DeleteSession(t.Context(), first), crush.ErrNoSession)
		},
		"a model pinned to a session is the session's model": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			require.NoError(t, c.backend.SetSessionModel(t.Context(), id, contractOther))

			got, err := c.backend.SessionModel(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, contractOther, refOf(got))
		},
		"a session that is not pinned runs on the large model, and a pin leaves the others alone": func(t *testing.T, c *contractFake) {
			pinned, err := c.backend.NewSession(t.Context(), "pinned")
			require.NoError(t, err)
			free, err := c.backend.NewSession(t.Context(), "free")
			require.NoError(t, err)
			require.NoError(t, c.backend.SetSessionModel(t.Context(), pinned, contractOther))

			got, err := c.backend.SessionModel(t.Context(), free)

			require.NoError(t, err)
			assert.Equal(t, contractLarge, refOf(got))
		},
		"a session with no run in flight is not busy": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			busy, err := c.backend.SessionBusy(t.Context(), id)

			require.NoError(t, err)
			assert.False(t, busy)
		},
		"compacting a session answers once it is done": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			require.NoError(t, c.backend.Summarize(t.Context(), id))
		},
		"the skill catalog lists a skill whose content can be read, and an unknown skill is not found": func(t *testing.T, c *contractFake) {
			skills, err := c.backend.Skills(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []crush.Skill{contractSkill}, skills)

			got, err := c.backend.ReadSkill(t.Context(), contractSkill.ID)
			require.NoError(t, err)
			assert.Equal(t, crush.SkillContent{Name: "x", Content: []byte(contractSkillMD)}, got)

			_, err = c.backend.ReadSkill(t.Context(), "/nowhere/SKILL.md")
			require.ErrorIs(t, err, crush.ErrNotFound)
		},
		"an MCP prompt listed expands, and an unknown one is not found": func(t *testing.T, c *contractFake) {
			prompts, err := c.backend.MCPPrompts(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []crush.MCPPrompt{contractPrompt}, prompts)

			got, err := c.backend.GetMCPPrompt(t.Context(), "gh", "review", nil)
			require.NoError(t, err)
			assert.Equal(t, contractExpanded, got)

			_, err = c.backend.GetMCPPrompt(t.Context(), "gh", "nope", nil)
			require.ErrorIs(t, err, crush.ErrNotFound)
		},
		"the main agent is coder until a client sets it, and again after a restart": func(t *testing.T, c *contractFake) {
			agent, err := c.backend.MainAgent(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "coder", agent)
			require.NoError(t, c.backend.SetMainAgent(t.Context(), "plan"))
			agent, err = c.backend.MainAgent(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "plan", agent)

			c.restart()

			agent, err = c.reopen(t).MainAgent(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "coder", agent)
		},
		"after a restart the workspace is not found until it is opened, and the pins are gone": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)
			require.NoError(t, c.backend.SetSessionModel(t.Context(), id, contractOther))

			c.restart()

			_, err = c.backend.Events(t.Context())
			require.ErrorIs(t, err, crush.ErrNotFound)
			reopened := c.reopen(t)
			got, err := reopened.SessionModel(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, contractLarge, refOf(got), "the pin did not survive")
			listed, err := reopened.Sessions(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1, "the stored session did")
		},
	}
	for fakeName, newFake := range fakes {
		for scenario, run := range scenarios {
			t.Run(fakeName+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				run(t, newFake(t))
			})
		}
	}
}
