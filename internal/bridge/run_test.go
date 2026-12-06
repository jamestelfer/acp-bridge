package bridge_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collision is a trace recorded with a user prompt sent while a subagent's
// report turn ran (the turn-policy spike, #113 Q6), split where the bridge
// meets it.
type collision struct {
	sessionID string
	// dispatch is the first prompt's run: it dispatches the subagent.
	dispatch trace
	// between is what follows out of turn: the subagent's work, its report
	// and the start of the report turn.
	between trace
	// during is what follows the user's second prompt, sent while the report
	// turn ran.
	during trace
	// first and second are the texts of the two prompts.
	first, second string
}

const bananaPrompt = "Also reply with the single word BANANA."

func loadCollision(t *testing.T, name string) collision {
	t.Helper()
	tr := loadTrace(t, name)
	c := collision{sessionID: tr.sessionID(t), second: bananaPrompt}
	end := tr.runComplete(t, 0)
	require.NotEqual(t, -1, end)
	c.dispatch = tr[:end+1]
	c.first = userTextOf(t, tr, c.sessionID)

	// The second prompt was sent once the report turn's assistant message
	// had been created.
	report := -1
	for i := end + 1; i < len(tr); i++ {
		if strings.Contains(string(tr[i]), `"sub_agent_report"`) {
			report = i
			break
		}
	}
	require.NotEqual(t, -1, report, "the trace has no subagent report")
	started := report + 1
	require.Contains(t, string(tr[started]), `"role":"assistant"`, "the report starts a turn")
	c.between, c.during = tr[end+1:started+1], tr[started+1:]
	return c
}

// userTextOf returns the text of the session's first user message.
func userTextOf(t *testing.T, tr trace, sessionID string) string {
	t.Helper()
	for _, data := range tr {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Payload struct {
					SessionID string `json:"session_id"`
					Role      string `json:"role"`
					Parts     []struct {
						Type string `json:"type"`
						Data struct {
							Text string `json:"text"`
						} `json:"data"`
					} `json:"parts"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		m := ev.Payload.Payload
		if ev.Type == "message" && m.SessionID == sessionID && m.Role == "user" && len(m.Parts) > 0 && m.Parts[0].Type == "text" {
			return m.Parts[0].Data.Text
		}
	}
	require.FailNow(t, "the trace has no user message")
	return ""
}

// A prompt sent while a subagent's report turn runs is queued behind that
// turn. Under the hold (ADR 15) the first prompt is still held then, for the
// subagent it dispatched: the second prompt answers it at once with its stop
// reason so far, not cancelled, although the ACP SDK cancels the older
// prompt's context (08 Q11). The report turn's finish must not end the second
// prompt: it ends on its own run's run_complete, after its own reply, and its
// text is not echoed back (#119).
func TestPromptDuringAReportTurnEndsAfterItsOwnReply(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"collide-report-turn-runid.sse", // a one-step report turn: Crush queues the prompt behind it
		"collide-report-fold-runid.sse", // a multi-step one: a prompt with a run ID is not folded into it
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := loadCollision(t, name)
			backend := newFakeCrush(c.sessionID, c.dispatch)
			ed := &editor{onPermission: allow}
			conn := connect(t, backend, ed)
			sid := start(t, conn)

			first := promptAsync(t, conn, sid, c.first)
			require.Eventually(t, func() bool { return agentText(ed) == "dispatched" }, 2*time.Second, 10*time.Millisecond)
			for _, data := range c.between {
				backend.events <- data
			}
			assert.Never(t, func() bool { return len(first) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
				"the first prompt is held for its subagent")
			backend.mu.Lock()
			backend.script = c.during
			backend.mu.Unlock()
			resp := prompt(t, conn, sid, c.second)

			r := awaitPrompt(t, first)
			require.NoError(t, r.err)
			assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason, "handed off, not cancelled")
			assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
			assert.True(t, strings.HasSuffix(agentText(ed), "BANANA"),
				"the prompt returns after its own reply, not at the report turn's finish: %q", agentText(ed))
			assert.Empty(t, userChunks(ed), "neither prompt is echoed back to the editor")
		})
	}
}

// runCompleteEvent is a run_complete for the session, with extra fields.
func runCompleteEvent(sessionID, messageID, extra string) []byte {
	return []byte(`{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"` + sessionID +
		`","message_id":"` + messageID + `"` + extra + `}}}`)
}

func assistantText(sessionID, id, text, finish string) []byte {
	parts := `{"type":"text","data":{"text":"` + text + `"}}`
	if finish != "" {
		parts += `,{"type":"finish","data":{"reason":"` + finish + `"}}`
	}
	return storedMessage(sessionID, id, "assistant", parts)
}

// Crush's event fan-in can deliver a run's run_complete before the update that
// finishes its last message. The prompt still returns after that update.
func TestRunCompleteBeforeTheFinalUpdateWaitsForIt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{
		assistantText("sess-1", "m-1", "hel", ""),
		runCompleteEvent("sess-1", "m-1", `,"text":"hello"`),
		assistantText("sess-1", "m-1", "hello", "max_tokens"),
	})
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, "hi")

	assert.Equal(t, acp.StopReasonMaxTokens, resp.StopReason, "the stop reason is the final message's finish")
	assert.Equal(t, "hello", agentText(ed))
}

func TestRunCompleteWhoseFinishNeverArrivesStillEndsThePrompt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{
		assistantText("sess-1", "m-1", "hello", ""),
		runCompleteEvent("sess-1", "m-1", `,"text":"hello"`),
	})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	began := time.Now()
	resp := prompt(t, conn, sid, "hi")

	assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Less(t, time.Since(began), 3*time.Second)
}

func TestFinishOfAnotherRunDoesNotEndThePrompt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{
		assistantText("sess-1", "m-1", "report", "end_turn"),
	})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "hi")

	assert.Never(t, func() bool { return len(done) > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"a finish with no run_complete for the prompt's run ends nothing")
	backend.push(trace{runCompleteEvent("sess-1", "m-1", "")})
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

func TestRunCompleteOfAnotherRunDoesNotEndThePrompt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "hi")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.runs) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.events <- runCompleteEvent("sess-1", "m-0", `,"run_id":"someone-else"`)
	backend.events <- runCompleteEvent("sess-1", "m-0", "")

	assert.Never(t, func() bool { return len(done) > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"only the run_complete carrying the prompt's run ID ends it")
	backend.push(trace{runCompleteEvent("sess-1", "", "")})
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
}

// A queued prompt that a cancel drops from Crush's queue never runs; its
// run_complete is cancelled and names no message.
func TestCancelledRunCompleteEndsThePromptCancelled(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{runCompleteEvent("sess-1", "", `,"cancelled":true`)})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	resp := prompt(t, conn, sid, "hi")

	assert.Equal(t, acp.StopReasonCancelled, resp.StopReason)
}

func TestRunCompleteWithAnErrorFailsThePrompt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{runCompleteEvent("sess-1", "", `,"error":"agent coordinator not ready"`)})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	reqErr := promptError(t, conn, sid)

	assert.Contains(t, reqErr.Message, "agent coordinator not ready")
}

func TestEveryPromptSendsAFreshRunID(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", trace{runCompleteEvent("sess-1", "", "")})
	conn := connect(t, backend, &editor{})
	sid := start(t, conn)

	prompt(t, conn, sid, "one")
	prompt(t, conn, sid, "two")

	backend.mu.Lock()
	defer backend.mu.Unlock()
	require.Len(t, backend.runs, 2)
	assert.NotEmpty(t, backend.runs[0])
	assert.NotEqual(t, backend.runs[0], backend.runs[1])
}
