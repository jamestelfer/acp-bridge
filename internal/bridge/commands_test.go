package bridge_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// summaryEvent is one event of a compaction's summary message.
func summaryEvent(sid, change, parts string) []byte {
	return fmt.Appendf(nil, `{"type":"message","payload":{"type":%q,"payload":{"id":"sum-1","session_id":%q,"role":"assistant",`+
		`"is_summary_message":true,"parts":[%s]}}}`, change, sid, parts)
}

// summaryEvents is a compaction as Crush streams it: the summary message
// created, its text growing, then its finish.
func summaryEvents(sid string, finish string) trace {
	msg := func(change, parts string) []byte { return summaryEvent(sid, change, parts) }
	tr := trace{
		msg("created", ``),
		msg("updated", `{"type":"text","data":{"text":"## Current State"}}`),
	}
	if finish != "" {
		tr = append(tr, msg("updated", `{"type":"text","data":{"text":"## Current State\nDone"}},`+finish))
	}
	return tr
}

const endFinish = `{"type":"finish","data":{"reason":"end_turn"}}`

// compacting makes the fake's Summarize stream tr and answer once it has.
func compacting(f *fakeCrush, tr trace) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onSummarize = func(context.Context, string) error {
		f.push(tr)
		return nil
	}
}

func initializeWith(t *testing.T, conn *acp.ClientSideConnection, caps acp.ClientCapabilities) acp.SessionId {
	t.Helper()
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: caps})
	require.NoError(t, err)
	sid := newSession(t, conn, "/work/proj")
	awaitCommands(t, conn, sid)
	return sid
}

var compactionCaps = acp.ClientCapabilities{Session: &acp.ClientSessionCapabilities{Compaction: &acp.CompactionCapabilities{}}}

func TestCompactCommandSummarizesAndEndsWhenCrushAnswers(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	compacting(backend, summaryEvents("sess-1", endFinish))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, "/compact")

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	backend.mu.Lock()
	assert.Equal(t, []string{"sess-1"}, backend.summarized)
	assert.Empty(t, backend.prompts, "Crush is not sent /compact as a prompt")
	backend.mu.Unlock()
}

func TestCompactionReachesACompactionEditorAsCompactionUpdates(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	compacting(backend, summaryEvents("sess-1", endFinish))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := initializeWith(t, conn, compactionCaps)

	prompt(t, conn, sid, "/compact")

	var statuses []acp.CompactionStatus
	var chunks string
	var summary []acp.ContentBlock
	for _, u := range ed.snapshot() {
		assert.Nil(t, u.AgentMessageChunk, "no summary text as an agent message")
		if c := u.CompactionUpdate; c != nil {
			assert.Equal(t, acp.CompactionId("sum-1"), c.CompactionId)
			statuses = append(statuses, c.Status)
			if v, ok := c.Summary.Value(); ok {
				summary = v
			}
		}
		if c := u.CompactionSummaryChunk; c != nil {
			chunks += c.Content.Text.Text
		}
	}
	assert.Equal(t, []acp.CompactionStatus{acp.CompactionStatusInProgress, acp.CompactionStatusCompleted}, statuses)
	assert.Equal(t, "## Current State", chunks, "the text that streamed before the finish")
	require.Len(t, summary, 1)
	assert.Equal(t, "## Current State\nDone", summary[0].Text.Text)
}

func TestCompactionReachesOtherEditorsAsTextAndANote(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	compacting(backend, summaryEvents("sess-1", endFinish))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "/compact")

	var messages []string
	for _, u := range ed.snapshot() {
		assert.Nil(t, u.CompactionUpdate)
		assert.Nil(t, u.CompactionSummaryChunk)
		if c := u.AgentMessageChunk; c != nil {
			messages = append(messages, string(*c.MessageId)+": "+c.Content.Text.Text)
		}
	}
	assert.Equal(t, []string{"sum-1: ## Current State", "sum-1: \nDone", "sum-1-note: Context compacted"}, messages)
}

func TestCompactionFailureIsNotedAndFailsTheCommand(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.mu.Lock()
	backend.onSummarize = func(context.Context, string) error {
		backend.push(summaryEvents("sess-1", `{"type":"finish","data":{"reason":"error","message":"Summarization Error","details":"boom"}}`))
		return fmt.Errorf("summarize: %w", crushError("boom"))
	}
	backend.mu.Unlock()
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	r := awaitPrompt(t, promptAsync(t, conn, sid, "/compact"))

	require.Error(t, r.err)
	assert.Contains(t, r.err.Error(), "boom")
	assert.Contains(t, agentText(ed), "Context compaction failed: Summarization Error: boom", "the note precedes the answer")
}

type crushError string

func (e crushError) Error() string { return string(e) }

func TestCancelledCompactionCancelsInCrushAndIsNoted(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	started := make(chan struct{})
	backend.mu.Lock()
	backend.onSummarize = func(ctx context.Context, sid string) error {
		backend.push(summaryEvents(sid, ""))
		close(started)
		<-ctx.Done() // until the bridge asks Crush to cancel
		return ctx.Err()
	}
	backend.mu.Unlock()
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "/compact")
	receive(t, started, "compaction never started")
	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	r := awaitPrompt(t, done)

	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonCancelled, r.resp.StopReason)
	backend.mu.Lock()
	assert.Equal(t, []string{"sess-1"}, backend.cancels)
	backend.mu.Unlock()
}

func TestSummaryInAPromptsTurnDoesNotEndIt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	sid := tr.sessionID(t)
	// Crush compacts mid-turn, then carries on with the turn.
	backend := newFakeCrush(sid, append(summaryEvents(sid, endFinish), turn...))
	ed := &editor{}
	conn := connect(t, backend, ed)
	acpSid := start(t, conn)

	resp := prompt(t, conn, acpSid, tcpPrompt)

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Contains(t, agentText(ed), "Context compacted")
	assert.NotEqual(t, "Context compacted", lastAgentText(ed), "the turn's reply follows the compaction")
}

func lastAgentText(ed *editor) string {
	var last string
	for _, u := range ed.snapshot() {
		if c := u.AgentMessageChunk; c != nil && c.Content.Text != nil {
			last = c.Content.Text.Text
		}
	}
	return last
}

func TestLoadReplaysAStoredSummaryAsOneCompaction(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.stored = []crush.Session{{ID: "sess-1", Title: "compacted", MessageCount: 1}}
	backend.history = summaryEvents("sess-1", endFinish)
	ed := &editor{}
	conn := connect(t, backend, ed)
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: compactionCaps})
	require.NoError(t, err)

	_, err = conn.LoadSession(t.Context(), acp.LoadSessionRequest{SessionId: "sess-1", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)

	var compactions []*acp.SessionCompactionUpdate
	for _, u := range ed.snapshot() {
		assert.Nil(t, u.CompactionSummaryChunk, "a stored summary is sent whole")
		if u.CompactionUpdate != nil {
			compactions = append(compactions, u.CompactionUpdate)
		}
	}
	require.Len(t, compactions, 1)
	assert.Equal(t, acp.CompactionStatusCompleted, compactions[0].Status)
	summary, ok := compactions[0].Summary.Value()
	require.True(t, ok)
	assert.Equal(t, "## Current State\nDone", summary[0].Text.Text)
}

func withCommands(f *fakeCrush) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skills = []crush.Skill{
		{ID: "/p/x/SKILL.md", Name: "x", Label: "project:x", Description: "does x", UserInvocable: true},
		{ID: "/p/y/SKILL.md", Name: "y", Description: "the model's only", UserInvocable: false},
		{ID: "/u/z/SKILL.md", Name: "z", Description: "does z", UserInvocable: true},
	}
	f.skillContent = map[string]crush.SkillContent{"/p/x/SKILL.md": {Name: "x", Content: []byte("# X\n")}}
	f.mcpPrompts = []crush.MCPPrompt{
		{ID: "gh:review", PromptID: "review", ClientID: "gh", Description: "review a PR",
			Arguments: []crush.MCPPromptArgument{{ID: "pr", Title: "PR", Required: true}}},
		{ID: "gh:triage", PromptID: "triage", ClientID: "gh", Title: "Triage"},
		{ID: "db:query", PromptID: "query", ClientID: "db", Arguments: []crush.MCPPromptArgument{
			{ID: "table", Required: true}, {ID: "limit"},
		}},
	}
	f.mcpExpanded = map[string]string{"gh:review": "Review PR", "gh:triage": "Triage the issues", "db:query": "Query it"}
}

func names(cmds []acp.AvailableCommand) []string {
	out := make([]string, len(cmds))
	for i, c := range cmds {
		out[i] = c.Name
	}
	return out
}

func TestCommandsFollowTheSessionInCrushsOrder(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	withCommands(backend)
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	cmds, ok := ed.commandsOf(sid)

	require.True(t, ok)
	assert.Equal(t, []string{"compact", "project:x", "user:z", "gh:review", "gh:triage", "db:query"}, names(cmds))
	assert.Equal(t, "PR", cmds[3].Input.Unstructured.Hint)
	assert.Nil(t, cmds[4].Input, "a prompt with no arguments takes no input")
}

func TestSkillsOrMCPChangesRefreshEverySessionsCommands(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := start(t, conn)
	second := newSession(t, conn, "/work/proj")
	awaitCommands(t, conn, second)

	withCommands(backend)
	backend.push(trace{[]byte(`{"type":"mcp_event","payload":{"type":"updated","payload":{"type":"prompts_list_changed","name":"gh"}}}`)})

	for _, sid := range []acp.SessionId{first, second} {
		require.Eventually(t, func() bool {
			cmds, _ := ed.commandsOf(sid)
			return len(cmds) == 6
		}, 3*time.Second, time.Millisecond, "session %s was not sent the new commands", sid)
	}
	before := ed.commandUpdates()
	backend.push(trace{[]byte(`{"type":"skills_event","payload":{"type":"updated","payload":{}}}`)})
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, before, ed.commandUpdates(), "unchanged commands are not sent again")
}

func TestSkillCommandAttachesTheSkillAsCrushsTUIDoes(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	withCommands(backend)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, "/project:x fix the build")

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{"fix the build"}, backend.prompts)
	assert.Equal(t, [][]crush.Attachment{{{FilePath: "x", FileName: "x", MimeType: "text/markdown", Content: []byte("# X\n")}}}, backend.attachments)
}

func TestMCPPromptCommandSendsItsExpansion(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	withCommands(backend)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, "/gh:review 42")

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{"Review PR"}, backend.prompts)
	assert.Equal(t, []map[string]string{{"pr": "42"}}, backend.mcpArgs)
}

func TestMCPPromptArgumentsAreAskedInAFormWhenTheEditorHasOne(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	withCommands(backend)
	var asked *acp.CreateElicitationForm
	ed := &editor{onElicit: func(_ context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		asked = r.Form
		return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Content: map[string]acp.ElicitationContentValue{
			"table": str("users"), "limit": str("5"),
		}}}, nil
	}}
	conn := connect(t, backend, ed)
	sid := initializeWith(t, conn, acp.ClientCapabilities{Elicitation: &acp.ElicitationCapabilities{Form: &acp.ElicitationFormCapabilities{}}})

	prompt(t, conn, sid, "/db:query")

	require.NotNil(t, asked)
	assert.Equal(t, []string{"table"}, asked.RequestedSchema.Required)
	assert.Len(t, asked.RequestedSchema.Properties, 2)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []map[string]string{{"table": "users", "limit": "5"}}, backend.mcpArgs)
	assert.Equal(t, []string{"Query it"}, backend.prompts)
}

func TestMCPPromptArgumentsAreExplainedInChatWithoutAForm(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	withCommands(backend)
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, "/db:query limit=5")

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Equal(t, "/db:query needs more arguments:\n\n- `table`\n\nSend it again as `/db:query table=<value> limit=<value>`.", agentText(ed))
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Empty(t, backend.prompts)
	assert.Empty(t, backend.mcpArgs)
}

func TestMCPPromptTakesNamedArguments(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	withCommands(backend)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, "/db:query table=users limit=5")

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []map[string]string{{"table": "users", "limit": "5"}}, backend.mcpArgs)
}

func TestSlashTextThatNamesNoCommandGoesToCrushUnchanged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	withCommands(backend)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, "/usr/local/bin/foo is broken")

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{"/usr/local/bin/foo is broken"}, backend.prompts)
	assert.Empty(t, backend.summarized)
}

func TestCompactionCancelledWhileTheStreamIsDownEndsAsCancelled(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.history = trace{} // Crush deleted the summary during the gap
	ed := &editor{}
	conn := connect(t, backend, ed)
	initializeWith(t, conn, compactionCaps)

	backend.push(summaryEvents("sess-1", "")) // another client's compaction starts
	require.Eventually(t, func() bool { return len(compactionStatuses(ed)) == 1 }, 3*time.Second, time.Millisecond)
	backend.drop()

	require.Eventually(t, func() bool {
		s := compactionStatuses(ed)
		return len(s) == 2 && s[1] == acp.CompactionStatusCancelled
	}, 5*time.Second, 10*time.Millisecond, "the compaction ends as cancelled once the stream is back")
}

func TestCompactionFinishedWhileTheStreamIsDownEndsAsStored(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	backend.history = summaryEvents("sess-1", endFinish)
	ed := &editor{}
	conn := connect(t, backend, ed)
	initializeWith(t, conn, compactionCaps)

	backend.push(summaryEvents("sess-1", "")[:1])
	require.Eventually(t, func() bool { return len(compactionStatuses(ed)) == 1 }, 3*time.Second, time.Millisecond)
	backend.drop()

	require.Eventually(t, func() bool {
		s := compactionStatuses(ed)
		return len(s) == 2 && s[1] == acp.CompactionStatusCompleted
	}, 5*time.Second, 10*time.Millisecond, "the stored summary ends the compaction")
}

func compactionStatuses(ed *editor) []acp.CompactionStatus {
	var out []acp.CompactionStatus
	for _, u := range ed.snapshot() {
		if u.CompactionUpdate != nil {
			out = append(out, u.CompactionUpdate.Status)
		}
	}
	return out
}

func TestCompactRefusesAnAttachmentItWouldDrop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		block acp.ContentBlock
		want  string
	}{
		"PDF":   {pdfBlock("file:///work/proj/spec.pdf", "application/pdf"), "/compact does not take PDFs"},
		"audio": {acp.AudioBlock(b64("RIFF"), "audio/wav"), "/compact does not take audio attachments"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush("sess-1", nil)
			backend.models = visionModels
			compacting(backend, summaryEvents("sess-1", endFinish))
			conn := connect(t, backend, &editor{})
			sid := start(t, conn)

			_, err := promptBlocks(t, conn, sid, acp.TextBlock("/compact"), tc.block)

			requireInvalidParams(t, err, tc.want)
		})
	}
}

func TestPDFIsCheckedAgainstTheModelChosenWhileAnMCPPromptAskedForArguments(t *testing.T) {
	t.Parallel()
	backend := attachmentBackend(t)
	withCommands(backend)
	ed := &editor{onElicit: func(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		backend.pins = map[string]crush.SelectedModel{backend.sessionID: {Provider: "vertexai", Model: "text-only"}}
		return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Content: map[string]acp.ElicitationContentValue{
			"table": str("users"),
		}}}, nil
	}}
	conn := connect(t, backend, ed)
	sid := initializeWith(t, conn, acp.ClientCapabilities{Elicitation: &acp.ElicitationCapabilities{Form: &acp.ElicitationFormCapabilities{}}})

	_, err := promptBlocks(t, conn, sid, acp.TextBlock("/db:query"), pdfBlock("file:///work/proj/spec.pdf", "application/pdf"))

	requireInvalidParams(t, err, "Text Only")
	assert.Empty(t, backend.prompts)
}
