package translate_test

import (
	"bufio"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// replay reads a recorded SSE trace and returns each event's data payload.
func replay(t *testing.T, name string) [][]byte {
	t.Helper()

	f, err := os.Open(filepath.Join("..", "..", "testdata", name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	var events [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
			events = append(events, []byte(strings.TrimSpace(data)))
		}
	}
	require.NoError(t, sc.Err())
	return events
}

// finalAssistantParts returns, per assistant message ID, the final text and
// reasoning found in the trace. It reads the trace independently of the
// translator so the two can be compared.
func finalAssistantParts(t *testing.T, events [][]byte) (text, thought map[string]string) {
	t.Helper()

	text = map[string]string{}
	thought = map[string]string{}
	for _, data := range events {
		var env struct {
			Type    string `json:"type"`
			Payload struct {
				Payload struct {
					ID    string `json:"id"`
					Role  string `json:"role"`
					Parts []struct {
						Type string `json:"type"`
						Data struct {
							Text     string `json:"text"`
							Thinking string `json:"thinking"`
						} `json:"data"`
					} `json:"parts"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &env))
		msg := env.Payload.Payload
		if env.Type != "message" || msg.Role != "assistant" {
			continue
		}
		for _, p := range msg.Parts {
			switch p.Type {
			case "text":
				text[msg.ID] = p.Data.Text
			case "reasoning":
				if p.Data.Thinking != "" { // a model that shows no reasoning sends an empty part, which yields no chunk
					thought[msg.ID] = p.Data.Thinking
				}
			}
		}
	}
	return text, thought
}

func TestStreamedTextReassemblesIntoFinalMessage(t *testing.T) {
	events := replay(t, "long-text-cancel.sse")
	wantText, wantThought := finalAssistantParts(t, events)
	require.NotEmpty(t, wantText)

	tr := translate.New()
	gotText := map[string]string{}
	gotThought := map[string]string{}
	for _, data := range events {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			switch u.Kind {
			case translate.MessageChunk:
				gotText[u.MessageID] += u.Text
			case translate.ThoughtChunk:
				gotThought[u.MessageID] += u.Text
			}
		}
	}

	require.Equal(t, wantText, gotText)
	require.Equal(t, wantThought, gotThought)
}

func TestToolCallLifecycle(t *testing.T) {
	events := replay(t, "bash-permission.sse")

	tr := translate.New()
	var got []translate.Update
	for _, data := range events {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.ToolCallStarted || u.Kind == translate.ToolCallFinished {
				got = append(got, u)
			}
		}
	}

	// One start and one finish for the single bash call, however many
	// snapshots carried the call.
	require.Len(t, got, 2)

	start, finish := got[0], got[1]
	require.Equal(t, translate.ToolCallStarted, start.Kind)
	require.Equal(t, "bash", start.ToolName)
	require.NotEmpty(t, start.ToolCallID)

	require.Equal(t, translate.ToolCallFinished, finish.Kind)
	require.Equal(t, start.ToolCallID, finish.ToolCallID)
	require.False(t, finish.IsError)
}

func TestPermissionRequestIsSurfacedWithToolCallLink(t *testing.T) {
	events := replay(t, "bash-permission.sse")

	tr := translate.New()
	var started, perm []translate.Update
	for _, data := range events {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			switch u.Kind {
			case translate.ToolCallStarted:
				started = append(started, u)
			case translate.PermissionRequested:
				perm = append(perm, u)
			}
		}
	}

	require.Len(t, started, 1)
	require.Len(t, perm, 1, "notifications for the same call must not duplicate the request")

	p := perm[0]
	require.Equal(t, started[0].ToolCallID, p.ToolCallID)
	require.Equal(t, "bash", p.ToolName)
	require.Equal(t, "Execute command: echo hello > out.txt", p.Description)
	require.NotEmpty(t, p.PermissionID)

	// The raw request is what the grant endpoint expects back verbatim.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(p.RawPermission, &raw))
	require.Equal(t, p.PermissionID, raw["id"])
}

func stopReasons(t *testing.T, name string) []string {
	t.Helper()

	tr := translate.New()
	var reasons []string
	for _, data := range replay(t, name) {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.TurnEnded {
				reasons = append(reasons, u.StopReason)
			}
		}
	}
	return reasons
}

func TestTurnEndsOnceAfterToolUse(t *testing.T) {
	// The intermediate "tool_use" finish must not end the turn.
	require.Equal(t, []string{"end_turn"}, stopReasons(t, "bash-permission.sse"))
}

func TestCancelledTurnReportsCancelled(t *testing.T) {
	require.Equal(t,
		[]string{"end_turn", "cancelled", "end_turn"},
		stopReasons(t, "long-text-cancel.sse"))
}

func TestUpdatesCarryTheirSessionID(t *testing.T) {
	for _, name := range []string{"bash-permission.sse", "long-text-cancel.sse"} {
		t.Run(name, func(t *testing.T) {
			tr := translate.New()
			var n int
			for _, data := range replay(t, name) {
				updates, err := feed(tr, data)
				require.NoError(t, err)
				for _, u := range updates {
					n++
					require.NotEmpty(t, u.SessionID, "update kind %d has no session", u.Kind)
				}
			}
			require.NotZero(t, n)
		})
	}
}

func TestUserMessagesAreEmittedOncePerMessage(t *testing.T) {
	tr := translate.New()
	var got []string
	for _, data := range replay(t, "long-text-cancel.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.UserChunk {
				got = append(got, u.Text)
			}
		}
	}

	// The prompts sent while recording the trace, in order.
	require.Equal(t, []string{
		"Write a 300 word explanation of how TCP congestion control works. No tools.",
		"Now write a 1500 word essay on the history of the internet. No tools.",
		"Say ok.",
	}, got)
}

func TestToolInputIsEmittedOnceWhenComplete(t *testing.T) {
	tr := translate.New()
	var order []translate.Kind
	var inputs []translate.Update
	for _, data := range replay(t, "bash-permission.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			switch u.Kind {
			case translate.ToolCallStarted, translate.ToolCallInput:
				order = append(order, u.Kind)
			}
			if u.Kind == translate.ToolCallInput {
				inputs = append(inputs, u)
			}
		}
	}

	require.Equal(t, []translate.Kind{translate.ToolCallStarted, translate.ToolCallInput}, order,
		"the empty first snapshot starts the call; the finished one supplies input")
	require.Len(t, inputs, 1)
	require.Equal(t, "bash", inputs[0].ToolName)
	require.NotEmpty(t, inputs[0].ToolCallID)
	require.JSONEq(t,
		`{"command":"echo hello > out.txt","description":"Write hello to out.txt"}`,
		string(inputs[0].RawInput))
}

func TestPermissionRequestCarriesTheToolsParameters(t *testing.T) {
	tr := translate.New()
	var perm translate.Update
	for _, data := range replay(t, "bash-permission.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.PermissionRequested {
				perm = u
			}
		}
	}

	require.JSONEq(t, `{
		"description": "Write hello to out.txt", "command": "echo hello > out.txt",
		"working_dir": "", "run_in_background": false, "auto_background_after": 0
	}`, string(perm.RawParams))
}

// finished returns the ToolCallFinished updates of a trace, by tool call ID.
func finished(t *testing.T, name string) map[string]translate.Update {
	t.Helper()

	tr := translate.New()
	out := map[string]translate.Update{}
	for _, data := range replay(t, name) {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.ToolCallFinished {
				out[u.ToolCallID] = u
			}
		}
	}
	return out
}

func TestFinishedToolCallCarriesItsInputAndResultMetadata(t *testing.T) {
	edit := finished(t, "edit-permission.sse")["call_11288469428380342705"]

	require.Equal(t, "edit", edit.ToolName)
	require.JSONEq(t, `{
		"file_path": "/tmp/crushlive/diffproj/greek.txt",
		"old_string": "alpha\nbeta\ngamma", "new_string": "alpha\nBETA\ngamma"
	}`, string(edit.RawInput))
	require.JSONEq(t, `{
		"additions": 1, "removals": 1,
		"old_content": "alpha\nbeta\ngamma\ndelta\n", "new_content": "alpha\nBETA\ngamma\ndelta\n"
	}`, string(edit.Metadata))
}

func TestFinishedToolCallCarriesItsPermissionParameters(t *testing.T) {
	calls := finished(t, "write-permission.sse")

	asked := calls["call_17858471272148543369"]
	require.JSONEq(t,
		`{"file_path": "/tmp/crushlive/diffproj/notes.txt", "new_content": "one\ntwo\n"}`,
		string(asked.RawParams))
	unasked := calls["call_2920355430764220041"]
	require.Empty(t, unasked.RawParams, "Crush did not ask about the second write")
}

// questionsIn returns the QuestionAsked updates a trace yields.
func questionsIn(t *testing.T, name string) []translate.Update {
	t.Helper()
	tr := translate.New()
	var out []translate.Update
	for _, data := range replay(t, name) {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.QuestionAsked {
				out = append(out, u)
			}
		}
	}
	return out
}

func TestQuestionBatchIsSurfacedWithItsToolCall(t *testing.T) {
	asked := questionsIn(t, "question-batch.sse")
	require.Len(t, asked, 1)

	u := asked[0]
	require.Equal(t, "dca7bcbe-e6fd-4a7a-9469-8477434fb92b", u.BatchID)
	require.Equal(t, "0b161945-31e7-4514-8760-665e76f173a7", u.SessionID)
	require.Equal(t, "call_11050021584769864839", u.ToolCallID)
	require.Equal(t, "Confirm greeting choices?", u.ConfirmTitle)
	require.Equal(t, "I will note your chosen language, punctuation preference, and name to summarize your greeting settings.", u.ConfirmDescription)
	require.Equal(t, []translate.Question{
		{
			ID: "ddd299d8-bdeb-49eb-b226-190ac92ace69", Type: translate.SingleChoice, Label: "Language",
			Text:        "Should the greeting be in English or French?",
			Description: "Choose which language the greeting should use.",
			Choices:     []translate.Choice{{ID: "english", Label: "English", Description: "Use an English greeting like Hello."}, {ID: "french", Label: "French", Description: "Use a French greeting like Bonjour."}},
		},
		{
			ID: "f39d8d65-7c4d-4898-9d80-50ed287e18ea", Type: translate.YesNo, Label: "Exclamation",
			Text:        "Should the greeting end with an exclamation mark?",
			Description: "Decide whether the greeting should end with an exclamation mark.",
		},
		{
			ID: "b4234e4b-2e42-417a-a1be-78f9516698a9", Type: translate.FreeText, Label: "Name",
			Text:        "Whose name should be greeted?",
			Description: "Enter the name of the person to greet.",
		},
	}, u.Questions)
}

func TestQuestionBatchNotificationResolvesTheBatch(t *testing.T) {
	tr := translate.New()
	var resolved []translate.Update
	for _, data := range replay(t, "question-batch.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.QuestionResolved {
				resolved = append(resolved, u)
			}
		}
	}
	require.Len(t, resolved, 1)
	require.Equal(t, "dca7bcbe-e6fd-4a7a-9469-8477434fb92b", resolved[0].BatchID)
	require.Equal(t, "0b161945-31e7-4514-8760-665e76f173a7", resolved[0].SessionID)
}

func TestQuestionToolCallFinishesWithTheAnswers(t *testing.T) {
	tr := translate.New()
	var finished []translate.Update
	for _, data := range replay(t, "question-batch.sse") {
		updates, err := feed(tr, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.ToolCallFinished {
				finished = append(finished, u)
			}
		}
	}
	require.Len(t, finished, 1)
	require.Equal(t, "question", finished[0].ToolName)
	require.Contains(t, finished[0].Output, "User provided: Recorded answer")
}

func TestFailedTurnCarriesCrushsErrorAndProvider(t *testing.T) {
	// Crush 0.102.0 ends a turn the provider refused with an error finish
	// whose message is a title and whose details explain it.
	event := `{"type":"message","payload":{"type":"updated","payload":{"id":"m-1","role":"assistant",` +
		`"session_id":"s-1","provider":"vertexai","model":"gemini-4-hydrogen","parts":[{"type":"finish","data":` +
		`{"reason":"error","time":1,"message":"Provider Error","details":"credentials: could not find default credentials"}}]}}}`

	updates, err := feed(translate.New(), []byte(event))
	require.NoError(t, err)

	require.Equal(t, []translate.Update{{
		Kind: translate.TurnEnded, SessionID: "s-1", MessageID: "m-1", StopReason: "error",
		Provider: "vertexai", Model: "gemini-4-hydrogen",
		ErrorTitle: "Provider Error", ErrorDetail: "credentials: could not find default credentials",
	}}, updates)
}

func TestRunCompleteEndsTheRunItNames(t *testing.T) {
	// Crush v0.103.0 proto.RunComplete, for a run whose prompt carried a run ID.
	event := `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"s-1",` +
		`"run_id":"run-1","message_id":"m-1","text":"BANANA"}}}`

	updates, err := feed(translate.New(), []byte(event))
	require.NoError(t, err)

	require.Equal(t, []translate.Update{{
		Kind: translate.RunCompleted, SessionID: "s-1", RunID: "run-1", MessageID: "m-1",
	}}, updates)
}

func TestRunCompleteCarriesCancelAndError(t *testing.T) {
	// A queued prompt dropped by a cancel ends with no message.
	event := `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"s-1",` +
		`"run_id":"run-1","message_id":"","error":"context canceled","cancelled":true}}}`

	updates, err := feed(translate.New(), []byte(event))
	require.NoError(t, err)

	require.Equal(t, []translate.Update{{
		Kind: translate.RunCompleted, SessionID: "s-1", RunID: "run-1", Cancelled: true, RunError: "context canceled",
	}}, updates)
}

func TestFailedTurnErrorDropsTerminalStyling(t *testing.T) {
	// Crush 0.102.0 renders the link in its Copilot "model not enabled"
	// details with lipgloss: an OSC 8 hyperlink around underlined, coloured text.
	link := "\x1b]8;id=copilot;https://github.com/settings/copilot/features\x1b\\" +
		"\x1b[4;38;2;0;255;178mhttps://github.com/settings/copilot/features\x1b[0m" +
		"\x1b]8;;\x1b\\"
	finish, err := json.Marshal(map[string]any{"type": "message", "payload": map[string]any{"type": "updated", "payload": map[string]any{
		"id": "m-1", "role": "assistant", "session_id": "s-1", "provider": "copilot",
		"parts": []any{map[string]any{"type": "finish", "data": map[string]any{
			"reason": "error", "time": 1, "message": "Copilot model not enabled",
			"details": `"GPT-9" is not enabled in Copilot. Go to the following page to enable it. ` + link,
		}}},
	}}})
	require.NoError(t, err)

	updates, err := feed(translate.New(), finish)
	require.NoError(t, err)

	require.Len(t, updates, 1)
	assert.Equal(t, "Copilot model not enabled", updates[0].ErrorTitle)
	assert.Equal(t, `"GPT-9" is not enabled in Copilot. Go to the following page to enable it. `+
		"https://github.com/settings/copilot/features", updates[0].ErrorDetail)
}

// A subagent's session event names the session that started it, which the
// bridge needs to reach the ACP session the subagent's work belongs to.

// Crush posts a subagent's report into the session that started the work, as
// a user message with a sub_agent_report part; a stopped or failed subagent's
// is marked failed, and a background job's carries the job's ID. Each
// message's report is emitted once, however often it is resent.
func TestSubagentReportIsEmittedOnce(t *testing.T) {
	tr := translate.New()
	event := []byte(`{"type":"message","payload":{"type":"created","payload":{"id":"r1","session_id":"root","role":"user",` +
		`"parts":[{"type":"sub_agent_report","data":{"label":"bianca-late-writer","output":"Stopped: cancelled by the user.","failed":true}},` +
		`{"type":"finish","data":{"reason":"stop"}}]}}}`)

	got, err := feed(tr, event)
	require.NoError(t, err)
	assert.Equal(t, []translate.Update{{
		Kind: translate.SubagentReported, SessionID: "root", MessageID: "r1",
		Label: "bianca-late-writer", Text: "Stopped: cancelled by the user.", IsError: true,
	}}, got)

	again, err := feed(tr, event)
	require.NoError(t, err)
	assert.Empty(t, again)

	job, err := feedMessage(tr, []byte(`{"id":"r2","session_id":"root","role":"user","parts":[`+
		`{"type":"sub_agent_report","data":{"label":"run sleep","output":"finished\n","job":"001"}}]}`))
	require.NoError(t, err)
	require.Len(t, job, 1)
	assert.Equal(t, "001", job[0].Job)
}

// titleEvent is a Crush session event for id with the given operation,
// parent, title and updated_at.
func titleEvent(t *testing.T, op, id, parent, title string, updatedAt int64) []byte {
	t.Helper()
	out, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{"type": op, "payload": map[string]any{
		"id": id, "parent_session_id": parent, "title": title, "message_count": 2, "updated_at": updatedAt,
	}}})
	require.NoError(t, err)
	return out
}

func feedAll(t *testing.T, tr *translate.Translator, events ...[]byte) []translate.Update {
	t.Helper()
	var all []translate.Update
	for _, e := range events {
		got, err := feed(tr, e)
		require.NoError(t, err)
		all = append(all, got...)
	}
	return all
}

// Crush names a session after its first prompt, and resends the session on
// every step with new counters and updated_at: only the new title is reported.
func TestSessionTitleChangeIsReportedOnce(t *testing.T) {
	got := feedAll(t, translate.New(),
		titleEvent(t, "created", "s1", "", "ACP", 1795436863),
		titleEvent(t, "updated", "s1", "", "ACP", 1795436864),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436865),
		titleEvent(t, "updated", "s1", "", "Fix the build", 1795436895),
	)

	assert.Equal(t, []translate.Update{{
		Kind: translate.SessionInfoChanged, SessionID: "s1", Title: "Fix the build",
		UpdatedAt: time.Date(2026, 11, 23, 12, 27, 45, 0, time.UTC),
	}}, got)
}

// A rename from another client is a title change like the first.
func TestEachSessionRenameIsReported(t *testing.T) {
	got := feedAll(t, translate.New(),
		titleEvent(t, "created", "s1", "", "ACP", 0),
		titleEvent(t, "updated", "s1", "", "First", 0),
		titleEvent(t, "updated", "s1", "", "Second", 0),
	)

	require.Len(t, got, 2)
	assert.Equal(t, "First", got[0].Title)
	assert.Equal(t, "Second", got[1].Title)
	assert.True(t, got[1].UpdatedAt.IsZero(), "updated_at 0 is unset, not 1970")
}

// A subagent's session is read as any other: what becomes of a child's update
// is the bridge's to decide.
func TestSubagentSessionTitleIsReportedUnderItsOwnSession(t *testing.T) {
	got := feedAll(t, translate.New(),
		titleEvent(t, "created", "m1$$call_1", "root", "Subagent: notes", 1),
		titleEvent(t, "updated", "m1$$call_1", "root", "Create notes.txt", 2),
	)

	require.Len(t, got, 1, "the title the session was created with is not a change")
	assert.Equal(t, translate.SessionInfoChanged, got[0].Kind)
	assert.Equal(t, "m1$$call_1", got[0].SessionID)
	assert.Equal(t, "Create notes.txt", got[0].Title)
}

func TestSessionEventWithoutATitleIsNotReported(t *testing.T) {
	assert.Empty(t, feedAll(t, translate.New(), titleEvent(t, "updated", "s1", "", "", 1)))
}

// The bridge tells the translator the title the editor already has, for a
// session it created or reopened, which Crush sends no created event for.
func TestKnownTitleIsNotReportedAgain(t *testing.T) {
	tr := translate.New()
	tr.KnowTitle("s1", "Fix the build")

	same := feedAll(t, tr, titleEvent(t, "updated", "s1", "", "Fix the build", 1))
	renamed := feedAll(t, tr, titleEvent(t, "updated", "s1", "", "Fix the tests", 2))

	assert.Empty(t, same)
	require.Len(t, renamed, 1)
	assert.Equal(t, "Fix the tests", renamed[0].Title)
}

// A session first seen in an update, with no known title, reports its title.
func TestUnknownSessionReportsItsTitle(t *testing.T) {
	got := feedAll(t, translate.New(), titleEvent(t, "updated", "s1", "", "Fix the build", 1))

	require.Len(t, got, 1)
	assert.Equal(t, "Fix the build", got[0].Title)
}
