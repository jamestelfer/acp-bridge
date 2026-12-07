package crush

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Summarize compacts a session: Crush replaces its history with a summary the
// model writes. The call returns once the summary is stored, and the summary
// streams meanwhile as a message marked is_summary_message. No run_complete
// follows. An empty session is left as it is.
func (w *Workspace) Summarize(ctx context.Context, sessionID string) error {
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/sessions/"+url.PathEscape(sessionID)+"/summarize"), nil, nil); err != nil {
		return fmt.Errorf("summarize: %w", err)
	}
	return nil
}

// Skill is one skill in a workspace's catalog, from GET …/skills.
type Skill struct {
	// ID names the skill to ReadSkill: the path of its SKILL.md.
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Label is the name Crush's TUI shows the skill under as a command, such
	// as project:name; empty when it has none.
	Label string `json:"label"`
	// Source is where the skill came from, such as builtin, user or project.
	Source string `json:"source"`
	// UserInvocable is set for a skill a user may invoke as a command.
	UserInvocable bool `json:"user_invocable"`
}

// Skills lists the workspace's visible skills.
func (w *Workspace) Skills(ctx context.Context) ([]Skill, error) {
	var out []Skill
	if err := w.c.do(ctx, http.MethodGet, w.path("/skills"), nil, &out); err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	return out, nil
}

// SkillContent is a skill's SKILL.md and the name Crush gives it.
type SkillContent struct {
	Name    string
	Content []byte
}

// ReadSkill returns the content of the skill whose ID is id.
func (w *Workspace) ReadSkill(ctx context.Context, id string) (SkillContent, error) {
	in := struct {
		SkillID string `json:"skill_id"`
	}{id}
	var out struct {
		Content []byte `json:"content"`
		Result  struct {
			Name string `json:"name"`
		} `json:"result"`
	}
	if err := w.c.do(ctx, http.MethodPost, w.path("/skills/read"), in, &out); err != nil {
		return SkillContent{}, fmt.Errorf("read skill: %w", err)
	}
	return SkillContent{Name: out.Result.Name, Content: out.Content}, nil
}

// MCPPrompt is a prompt an MCP server offers, from GET …/mcp/prompts.
type MCPPrompt struct {
	// ID is the prompt's command name in Crush's TUI: client_id:prompt_id.
	ID          string              `json:"id"`
	Title       string              `json:"title"`
	Description string              `json:"description"`
	PromptID    string              `json:"prompt_id"`
	ClientID    string              `json:"client_id"`
	Arguments   []MCPPromptArgument `json:"arguments"`
}

// MCPPromptArgument is one argument an MCP prompt takes.
type MCPPromptArgument struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// MCPPrompts lists the prompts of the workspace's connected MCP servers.
func (w *Workspace) MCPPrompts(ctx context.Context) ([]MCPPrompt, error) {
	var out []MCPPrompt
	if err := w.c.do(ctx, http.MethodGet, w.path("/mcp/prompts"), nil, &out); err != nil {
		return nil, fmt.Errorf("list mcp prompts: %w", err)
	}
	return out, nil
}

// GetMCPPrompt expands an MCP server's prompt with args into prompt text.
func (w *Workspace) GetMCPPrompt(ctx context.Context, clientID, promptID string, args map[string]string) (string, error) {
	if args == nil {
		args = map[string]string{}
	}
	in := struct {
		ClientID string            `json:"client_id"`
		PromptID string            `json:"prompt_id"`
		Args     map[string]string `json:"args"`
	}{clientID, promptID, args}
	var out struct {
		Prompt string `json:"prompt"`
	}
	if err := w.c.do(ctx, http.MethodPost, w.path("/mcp/get-prompt"), in, &out); err != nil {
		return "", fmt.Errorf("get mcp prompt: %w", err)
	}
	return out.Prompt, nil
}
