package bridge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// Slash commands (ADR 19). Crush's POST …/agent parses no commands: its TUI
// resolves them before it sends a prompt. The bridge does the same for the
// commands it advertises, in the TUI's order: compact, then the user-invocable
// skills, then the MCP prompts.

// compactCommand compacts the session, as the TUI's "Summarize Session".
const compactCommand = "compact"

type commandKind uint8

const (
	cmdCompact commandKind = iota + 1
	cmdSkill
	cmdMCP
)

// command is one command the bridge advertises.
type command struct {
	kind        commandKind
	name        string
	description string
	hint        string
	skillID     string          // set for cmdSkill
	skillName   string          // set for cmdSkill
	prompt      crush.MCPPrompt // set for cmdMCP
}

// commandSet is the commands a directory advertises. The workspace's trMu
// guards it.
type commandSet struct {
	loaded bool
	seq    uint64
	list   []command
}

func (c commandSet) find(name string) (command, bool) {
	for i := range c.list {
		if c.list[i].name == name {
			return c.list[i], true
		}
	}
	if name == compactCommand {
		return compact(), true // offered before the directory's list is read
	}
	return command{}, false
}

func compact() command {
	return command{kind: cmdCompact, name: compactCommand, description: "Summarize the session to free up its context"}
}

// fetchCommands reads the commands Crush offers in the directory. A list that
// cannot be read is left out, and the rest are offered.
func (c *dirConfig) fetchCommands(ctx context.Context, b Backend) []command {
	list := []command{compact()}
	skills, err := b.Skills(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "skills not read; not offered as commands", "error", err)
	}
	for _, sk := range skills {
		if !sk.UserInvocable {
			continue
		}
		list = append(list, command{
			kind: cmdSkill, name: cmp.Or(sk.Label, "user:"+sk.Name), description: sk.Description,
			hint: "message to send with the skill", skillID: sk.ID, skillName: sk.Name,
		})
	}
	prompts, err := b.MCPPrompts(ctx)
	if err != nil {
		c.a.log.WarnContext(ctx, "MCP prompts not read; not offered as commands", "error", err)
	}
	for _, p := range prompts {
		list = append(list, command{
			kind: cmdMCP, name: p.ID, description: cmp.Or(p.Description, p.Title, p.ID), hint: argumentHint(p), prompt: p,
		})
	}
	return list
}

// argumentHint tells the user what to type after an MCP prompt's command.
func argumentHint(p crush.MCPPrompt) string {
	switch len(p.Arguments) {
	case 0:
		return ""
	case 1:
		return cmp.Or(p.Arguments[0].Title, p.Arguments[0].ID)
	}
	parts := make([]string, len(p.Arguments))
	for i, arg := range p.Arguments {
		parts[i] = arg.ID + "=…"
	}
	return strings.Join(parts, " ")
}

// commandsValue is the directory value that advertises list.
func commandsValue(list []command, seq uint64) dirValue {
	ads := make([]acp.AvailableCommand, len(list))
	for i := range list {
		c := &list[i]
		ads[i] = acp.AvailableCommand{Name: c.name, Description: c.description}
		if c.hint != "" {
			ads[i].Input = &acp.AvailableCommandInput{Unstructured: &acp.UnstructuredCommandInput{Hint: c.hint}}
		}
	}
	return dirValue{seq: seq, render: func(*session) acp.SessionUpdate {
		return acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
			AvailableCommands: ads, SessionUpdate: "available_commands_update",
		}}
	}}
}

// refreshCommands reads the directory's commands and advertises them to every
// session the editor knows there, when they changed. A session the editor
// learns of later is sent them when it is shown.
func (c *dirConfig) refreshCommands(ctx context.Context, cwd string) {
	ctx = context.WithoutCancel(ctx)
	w, b := c.a.dir(cwd), c.a.backend(cwd)
	if w == nil || b == nil {
		return
	}
	seq := w.cmdSeq.Add(1)
	list := c.fetchCommands(ctx, b)
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if w.cmds.seq > seq {
		return // a later refresh has been recorded
	}
	same := w.cmds.loaded && slices.EqualFunc(w.cmds.list, list, sameCommand)
	w.cmds = commandSet{loaded: true, seq: seq, list: list}
	if !same {
		c.publish(ctx, cwd, w, slotCommands, commandsValue(list, seq), "")
	}
}

func sameCommand(x, y command) bool {
	return x.kind == y.kind && x.name == y.name && x.description == y.description && x.hint == y.hint &&
		x.skillID == y.skillID && x.prompt.ClientID == y.prompt.ClientID && x.prompt.PromptID == y.prompt.PromptID &&
		slices.Equal(x.prompt.Arguments, y.prompt.Arguments)
}

// followUp brings the session up to date once the editor has the session/new,
// session/load or session/resume response that carries answer: it sends what the
// response does not carry, then the directory's commands, read again from Crush.
func (c *dirConfig) followUp(ctx context.Context, id, cwd string, answer answerSeqs) {
	s := c.a.session(id)
	if s == nil {
		return
	}
	c.afterAnswer(ctx, s, cwd, func(written writtenState) {
		c.showSession(ctx, id, answer, written)
		c.refreshCommands(ctx, cwd)
		if c.advertised != nil {
			c.a.flush(ctx, cwd)
			c.advertised(id)
		}
	})
}

// matchCommand returns the advertised command a prompt's text invokes, and the
// text after it. A prompt that names no advertised command, such as a path,
// is not one.
func (c *dirConfig) matchCommand(ctx context.Context, cwd, text string) (command, string, bool) {
	rest, ok := strings.CutPrefix(text, "/")
	if !ok {
		return command{}, "", false
	}
	name, args, _ := strings.Cut(rest, " ")
	if i := strings.IndexAny(name, "\n\t"); i >= 0 {
		name, args = name[:i], rest[i+1:]
	}
	w := c.a.dir(cwd)
	if w == nil {
		return command{}, "", false
	}
	w.trMu.Lock()
	loaded := w.cmds.loaded
	w.trMu.Unlock()
	if !loaded {
		c.refreshCommands(ctx, cwd)
	}
	w.trMu.Lock()
	cmd, found := w.cmds.find(name)
	w.trMu.Unlock()
	return cmd, strings.TrimSpace(args), found
}

// runCommand runs a slash command the prompt invokes.
func (c *dirConfig) runCommand(ctx context.Context, s *session, id acp.SessionId, p crush.Prompt, cmd command, args string) (acp.PromptResponse, error) {
	a := c.a
	a.log.InfoContext(ctx, "slash command", "command", cmd.name)
	switch cmd.kind {
	case cmdCompact:
		if err := checkCompactContent(p); err != nil {
			return acp.PromptResponse{}, a.refuseContent(ctx, id, err)
		}
		p.Text = "" // Crush stores no user message for a compaction
		return a.runPrompt(ctx, s, id, p, c.postCompact(s))
	case cmdSkill:
		skill, err := a.backend(s.cwd).ReadSkill(ctx, cmd.skillID)
		if err != nil {
			return acp.PromptResponse{}, internalError(fmt.Sprintf("skill %s not read: %v", cmd.name, err))
		}
		name := cmp.Or(skill.Name, cmd.skillName)
		p.Text = args
		p.Attachments = append(p.Attachments, crush.Attachment{
			FilePath: name, FileName: name, MimeType: "text/markdown", Content: skill.Content,
		})
		return a.runPrompt(ctx, s, id, p, a.postPrompt)
	case cmdMCP:
		return c.runMCPPrompt(ctx, s, id, p, cmd, args)
	}
	return a.runPrompt(ctx, s, id, p, a.postPrompt)
}

// postCompact compacts the session in place of a prompt. Crush's summarize
// call returns once the summary is stored and sends no run_complete, so the
// call's return ends the prompt's run. session/cancel reaches Crush through
// its cancel endpoint, which deletes the summary and ends the call.
func (c *dirConfig) postCompact(s *session) postFunc {
	a := c.a
	return func(ctx context.Context, backend Backend, sid string, _ crush.Prompt, p *prompt) error {
		s.runsLocally(p)
		ended := c.compactionsEnded(s.cwd, sid)
		go func() {
			err := backend.Summarize(context.WithoutCancel(ctx), sid)
			c.awaitCompactionShown(s.cwd, sid, ended)
			end := turnEnd{reason: acp.StopReasonEndTurn}
			switch {
			case p.stopped():
				end.reason = acp.StopReasonCancelled
			case errors.Is(err, crush.ErrBusy):
				end.err = refusedError(err)
			case err != nil:
				end.err = internalError("crush did not compact the session: " + err.Error())
			}
			a.settleLocal(ctx, s, sid, p, end)
		}()
		return nil
	}
}

// compactionsEnded is how many of the session's compactions the editor has
// been sent the end of.
func (c *dirConfig) compactionsEnded(cwd, sid string) int {
	w := c.a.dir(cwd)
	if w == nil {
		return 0
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	return w.tr.CompactionsEnded(sid)
}

// awaitCompactionShown waits, for at most FinishGrace, until the editor has
// been sent the end of a compaction that ended after before were: Crush
// answers the summarize call as it publishes the summary's last update, which
// the event stream may deliver after the answer. An empty session, which
// Crush leaves as it is, waits the whole grace.
func (c *dirConfig) awaitCompactionShown(cwd, sid string, before int) {
	deadline := time.Now().Add(c.a.timing.FinishGrace)
	for c.compactionsEnded(cwd, sid) <= before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

// runMCPPrompt expands an MCP prompt with the arguments typed after it, asks
// for them when they are missing, and runs the result as the prompt.
func (c *dirConfig) runMCPPrompt(ctx context.Context, s *session, id acp.SessionId, p crush.Prompt, cmd command, args string) (acp.PromptResponse, error) {
	a := c.a
	values := parseArguments(cmd.prompt.Arguments, args)
	if needsArguments(cmd.prompt.Arguments, values, args) {
		asked, ok, err := c.askArguments(ctx, id, cmd, values)
		if err != nil {
			return acp.PromptResponse{}, err
		}
		if !ok {
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}
		values = asked
	}
	if missing := missingArguments(cmd.prompt.Arguments, values); len(missing) > 0 {
		a.send(ctx, id, acp.UpdateAgentMessageText(argumentsHelp(cmd, missing)))
		a.flush(ctx, s.cwd)
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	text, err := a.backend(s.cwd).GetMCPPrompt(ctx, cmd.prompt.ClientID, cmd.prompt.PromptID, values)
	if err != nil {
		return acp.PromptResponse{}, internalError(fmt.Sprintf("MCP prompt %s not expanded: %v", cmd.name, err))
	}
	if strings.TrimSpace(text) == "" {
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	p.Text = text
	// The user may have switched the session's model while the form was open.
	if err := a.checkCapabilities(ctx, a.backend(s.cwd), string(id), p); err != nil {
		return acp.PromptResponse{}, a.refuseContent(ctx, id, err)
	}
	return a.runPrompt(ctx, s, id, p, a.postPrompt)
}

// parseArguments reads the text after an MCP prompt's command: name=value
// pairs for the arguments it names, or, for a prompt with one argument, the
// whole text.
func parseArguments(defs []crush.MCPPromptArgument, text string) map[string]string {
	values := map[string]string{}
	if text == "" || len(defs) == 0 {
		return values
	}
	known := func(name string) bool {
		return slices.ContainsFunc(defs, func(d crush.MCPPromptArgument) bool { return d.ID == name })
	}
	pairs := true
	for field := range strings.FieldsSeq(text) {
		k, v, ok := strings.Cut(field, "=")
		if !ok || !known(k) {
			pairs = false
			break
		}
		values[k] = v
	}
	if pairs {
		return values
	}
	clear(values)
	if len(defs) == 1 {
		values[defs[0].ID] = text
	}
	return values
}

// needsArguments reports whether the user is asked for the prompt's
// arguments: as in Crush's TUI, when it takes some and none were typed, or
// when a required one is missing.
func needsArguments(defs []crush.MCPPromptArgument, values map[string]string, typed string) bool {
	if len(defs) == 0 {
		return false
	}
	return typed == "" || len(missingArguments(defs, values)) > 0
}

func missingArguments(defs []crush.MCPPromptArgument, values map[string]string) []crush.MCPPromptArgument {
	var missing []crush.MCPPromptArgument
	for _, d := range defs {
		if d.Required && values[d.ID] == "" {
			missing = append(missing, d)
		}
	}
	return missing
}

// askArguments asks the editor for an MCP prompt's arguments as one form, when
// it offers form elicitation. ok is false when the user cancelled or declined.
// Without forms, values comes back as it is, and the caller explains what is
// missing.
func (c *dirConfig) askArguments(ctx context.Context, id acp.SessionId, cmd command, values map[string]string) (map[string]string, bool, error) {
	a := c.a
	if !a.clientCaps().elicitationForm {
		return values, true, nil
	}
	resp, err := a.editor.CreateElicitation(ctx, acp.CreateElicitationRequest{Form: argumentsForm(id, cmd, values)})
	switch {
	case ctx.Err() != nil:
		return nil, false, nil //nolint:nilerr // the prompt was cancelled
	case err != nil:
		a.log.WarnContext(ctx, "elicitation failed; explaining the arguments in chat", "error", err)
		return values, true, nil
	case resp.Accept == nil:
		return nil, false, nil
	}
	out := map[string]string{}
	for _, d := range cmd.prompt.Arguments {
		if v := strings.TrimSpace(contentString(resp.Accept.Content[d.ID])); v != "" {
			out[d.ID] = v
		}
	}
	return out, true, nil
}

func argumentsForm(id acp.SessionId, cmd command, values map[string]string) *acp.CreateElicitationForm {
	props := make(map[string]acp.ElicitationPropertySchema, len(cmd.prompt.Arguments))
	var required []string
	for _, d := range cmd.prompt.Arguments {
		title := cmp.Or(d.Title, d.ID)
		field := &acp.ElicitationPropertySchemaString{Type: "string", Title: &title, Description: optional(d.Description)}
		if v := values[d.ID]; v != "" {
			field.Default = &v
		}
		props[d.ID] = acp.ElicitationPropertySchema{String: field}
		if d.Required {
			required = append(required, d.ID)
		}
	}
	return &acp.CreateElicitationForm{
		Mode:            "form",
		Message:         cmp.Or(cmd.prompt.Title, cmd.name) + ": arguments",
		RequestedSchema: acp.ElicitationSchema{Type: "object", Properties: props, Required: required},
		Session:         &acp.ElicitationSessionScope{SessionId: id},
	}
}

// argumentsHelp tells the user which arguments an MCP prompt still needs, and
// how to type them, for an editor that cannot show a form.
func argumentsHelp(cmd command, missing []crush.MCPPromptArgument) string {
	var b strings.Builder
	fmt.Fprintf(&b, "/%s needs more arguments:\n", cmd.name)
	for _, d := range missing {
		fmt.Fprintf(&b, "\n- `%s`", d.ID)
		if d.Description != "" {
			b.WriteString(": " + d.Description)
		}
	}
	b.WriteString("\n\nSend it again as `/" + cmd.name)
	if len(cmd.prompt.Arguments) == 1 {
		b.WriteString(" <" + cmd.prompt.Arguments[0].ID + ">`.")
		return b.String()
	}
	for _, d := range cmd.prompt.Arguments {
		b.WriteString(" " + d.ID + "=<value>")
	}
	b.WriteString("`.")
	return b.String()
}
