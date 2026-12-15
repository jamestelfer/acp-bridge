package bridge_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

const (
	steerSession = "sess-1"
	steerRun     = "run-1"

	injected       = `{"outcome":"injected"}`
	promptRequired = `{"outcome":"promptRequired","reason":"noRunningTurn"}`
)

// steering is a bridge whose prompt, "hi" with request ID 3, is in session
// sess-1. The test sends what Crush says of the run.
type steering struct {
	*rawBridge
	crush *fakeCrush
	sent  int // Crush events sent
}

func startSteering(t *testing.T, opts ...bridge.Option) *steering {
	t.Helper()
	return startSteeringOn(t, newFakeCrush(steerSession, nil), opts...)
}

func startSteeringOn(t *testing.T, backend *fakeCrush, opts ...bridge.Option) *steering {
	t.Helper()
	opts = append([]bridge.Option{bridge.WithRunIDs(func() string { return steerRun })}, opts...)
	r := startRaw(t, backend, opts...)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.responseTo(2)
	return &steering{rawBridge: r, crush: backend}
}

func (s *steering) prompt(text string) {
	s.t.Helper()
	reads := s.crush.modeReads()
	s.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":%q}]}}`, steerSession, text))
	// The bridge reads the run's mode once Crush has answered the prompt.
	require.Eventually(s.t, func() bool { return s.crush.modeReads() > reads }, 3*time.Second, time.Millisecond)
}

func (f *fakeCrush) modeReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agentReads
}

// logged waits until the bridge has logged msg.
func (s *steering) logged(msg string) {
	s.t.Helper()
	require.Eventually(s.t, func() bool { return len(s.rec.Find(msg)) > 0 }, 3*time.Second, time.Millisecond)
}

// running starts the prompt and its own run, up to a tool call.
func (s *steering) running() *steering {
	s.t.Helper()
	s.prompt("hi")
	s.events(userText("u-1", "hi"), reply("a-1", "tool_use", "working"))
	return s
}

// events has Crush send events, and waits until the bridge has handled them.
func (s *steering) events(events ...string) {
	s.t.Helper()
	for _, e := range events {
		s.crush.events <- []byte(e)
	}
	s.sent += len(events)
	s.eventsProcessed(s.sent)
}

// steer sends a steer of text as request id.
func (s *steering) steer(id int, text string) {
	s.t.Helper()
	s.steerWith(id, fmt.Sprintf(`"prompt":[{"type":"text","text":%q}],"_meta":{"steering":{"idleBehavior":"promptRequired"}}`, text))
}

func (s *steering) steerWith(id int, params string) {
	s.t.Helper()
	s.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"_session/steering","params":{"sessionId":%q,%s}}`, id, steerSession, params))
}

// response returns the result or the error of the response to request id, and
// the lines before it.
func (s *steering) response(id int) (response string, before []string) {
	s.t.Helper()
	for {
		line := s.next()
		var msg struct {
			ID     *int           `json:"id"`
			Method string         `json:"method"`
			Result map[string]any `json:"result"`
			Error  map[string]any `json:"error"`
		}
		require.NoError(s.t, json.Unmarshal([]byte(line), &msg))
		if msg.Method != "" || msg.ID == nil || *msg.ID != id {
			before = append(before, line)
			continue
		}
		body := msg.Result
		if msg.Error != nil {
			body = msg.Error
		}
		out, err := json.Marshal(body, json.Deterministic(true))
		require.NoError(s.t, err)
		return string(out), before
	}
}

func (s *steering) answers(id int, want string) {
	s.t.Helper()
	got, _ := s.response(id)
	assert.JSONEq(s.t, want, got)
}

// unanswered checks that nothing is answered for longer than a held prompt waits
// for quiet.
func (s *steering) unanswered(why string) {
	s.t.Helper()
	for timeout := time.After(100 * time.Millisecond); ; { // HoldQuiet is 20 ms
		select {
		case line := <-s.lines:
			require.NotContains(s.t, line, `"result"`, why)
			require.NotContains(s.t, line, `"error"`, why)
		case <-timeout:
			return
		}
	}
}

// ends has Crush end the prompt's run, and checks how the prompt answers.
func (s *steering) ends() {
	s.t.Helper()
	s.events(reply("a-end", "end_turn", "done"), runDone(steerRun, "a-end", ""))
	s.answers(3, `{"stopReason":"end_turn"}`)
}

func userMessage(id, part string) string {
	return fmt.Sprintf(`{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":"user","parts":[%s]}}}`, id, steerSession, part)
}

func userText(id, text string) string {
	return userMessage(id, fmt.Sprintf(`{"type":"text","data":{"text":%q}}`, text))
}

// steerText is how Crush stores a steered message.
func steerText(id, text string) string {
	return userText(id, text) // Crush keeps its note to the model to itself
}

func report(id string) string {
	return userMessage(id, `{"type":"sub_agent_report","data":{"label":"bianca","output":"all done"}}`)
}

// reply is an assistant message that ends with a finish.
func reply(id, finish, text string) string {
	return fmt.Sprintf(`{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":"assistant","parts":[{"type":"text","data":{"text":%q}},{"type":"finish","data":{"reason":%q}}]}}}`,
		id, steerSession, text, finish)
}

func runDone(runID, messageID, failure string) string {
	return fmt.Sprintf(`{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":%q,"run_id":%q,"message_id":%q,"error":%q}}}`,
		steerSession, runID, messageID, failure)
}

func TestInitializeAdvertisesSteering(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush(steerSession, nil))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)

	var got struct {
		Result struct {
			Meta map[string]any `json:"_meta"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(r.next()), &got))
	assert.Equal(t, map[string]any{"steering": map[string]any{"supported": true}}, got.Result.Meta)
}

func TestSteerJoinsTheRunningTurn(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()

	s.steer(10, "use tabs")

	s.answers(10, injected)
	assert.Equal(t, []string{"use tabs"}, s.crush.steered())
	s.events(steerText("u-2", "use tabs"), reply("a-2", "end_turn", "tabs it is"), runDone(steerRun, "a-2", ""))
	end, updates := s.response(3)
	assert.JSONEq(t, `{"stopReason":"end_turn"}`, end)
	assert.Contains(t, strings.Join(updates, "\n"), "tabs it is")
	assert.NotContains(t, strings.Join(updates, "\n"), "use tabs", "the editor shows its own steer")
	assert.Equal(t, 1, s.crush.promptCount(), "no prompt was sent for it")
	assert.Empty(t, s.crush.cancelled())
}

// A client need not send _meta, and may send it as null.
func TestSteerTakesTheRequestWithoutMeta(t *testing.T) {
	t.Parallel()
	for name, meta := range map[string]string{
		"absent": "", "null": `,"_meta":null`, "other members": `,"_meta":{"x":1}`, "null steering": `,"_meta":{"steering":null}`, "no idleBehavior": `,"_meta":{"steering":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()

			s.steerWith(10, `"prompt":[{"type":"text","text":"use tabs"}]`+meta)

			s.answers(10, injected)
		})
	}
}

func TestInvalidSteerIsRefusedWithoutTouchingTheTurn(t *testing.T) {
	t.Parallel()
	const text = `"prompt":[{"type":"text","text":"x"}]`
	for name, c := range map[string]struct{ params, says string }{
		"idleBehavior the bridge lacks": {text + `,"_meta":{"steering":{"idleBehavior":"startNewTurn"}}`, "idleBehavior"},
		"idleBehavior of another type":  {text + `,"_meta":{"steering":{"idleBehavior":1}}`, "idleBehavior"},
		"steering of another type":      {text + `,"_meta":{"steering":true}`, "_meta.steering"},
		"no content":                    {`"prompt":[]`, "needs text"},
		"blank text":                    {`"prompt":[{"type":"text","text":" "}]`, "needs text"},
		"audio without text":            {`"prompt":[{"type":"audio","data":"AAAA","mimeType":"audio/wav"}]`, "needs text"},
		"audio of another type":         {`"prompt":[{"type":"text","text":"x"},{"type":"audio","data":"AAAA","mimeType":"text/plain"}]`, "text/plain"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()

			s.steerWith(10, c.params)

			got, _ := s.response(10)
			assert.Contains(t, got, `"code":-32602`)
			assert.Contains(t, got, c.says)
			assert.Empty(t, s.crush.steered())
			s.ends()
		})
	}
}

func TestSteerOfAnUnknownSessionFails(t *testing.T) {
	t.Parallel()
	s := startSteering(t)

	s.send(`{"jsonrpc":"2.0","id":10,"method":"_session/steering","params":{"sessionId":"nope","prompt":[{"type":"text","text":"x"}]}}`)

	got, _ := s.response(10)
	assert.Contains(t, got, `unknown session \"nope\"`)
}

// Every state in which no turn can take a steer answers promptRequired, sends
// Crush nothing and leaves the prompt, when there is one, to end as it would have.
func TestSteerWithNoTurnToTakeItNeedsAPrompt(t *testing.T) {
	t.Parallel()
	queued := func(s *steering) { // another client's turn runs, and the prompt waits behind it
		s.prompt("hi")
		s.events(userText("u-0", "someone else's"), reply("a-0", "tool_use", "for them"))
	}
	for name, before := range map[string]func(*steering){
		"the prompt's run has not started": func(s *steering) { s.prompt("hi") },
		"another client's turn runs first": queued,
		"another client steers its turn":   func(s *steering) { queued(s); s.events(steerText("u-x", "theirs"), reply("a-x", "tool_use", "ok")) },
		"a permission waits": func(s *steering) {
			s.running().events(`{"type":"permission_request","payload":{"type":"created","payload":{"id":"p-1","session_id":"sess-1","tool_call_id":"c-1","tool_name":"bash","description":"ls","params":{"command":"ls"}}}}`)
		},
		"the last reply has ended": func(s *steering) { s.running().events(reply("a-2", "end_turn", "bye")) },
		"another client's turn runs after the last reply": func(s *steering) {
			s.running().events(reply("a-2", "end_turn", "bye"), userText("u-9", "theirs"), reply("a-9", "tool_use", "for them"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t)
			before(s)

			s.steer(10, "use tabs")

			s.answers(10, promptRequired)
			assert.Empty(t, s.crush.steered())
			assert.Empty(t, s.crush.cancelled())
			assert.Empty(t, s.crush.grants, "a pending permission is not answered")
			assert.Equal(t, 1, s.crush.promptCount())
			s.events(userText("u-1", "hi"), reply("a-end", "end_turn", "done"), runDone(steerRun, "a-end", ""))
			s.answers(3, `{"stopReason":"end_turn"}`)
		})
	}
}

func TestSteerOfAnIdleSessionNeedsAPrompt(t *testing.T) {
	t.Parallel()
	s := startSteering(t)
	s.steer(10, "use tabs")
	s.answers(10, promptRequired)

	s.running().ends()
	s.steer(11, "use tabs")
	s.answers(11, promptRequired)

	s.events(userText("u-8", "theirs"), reply("a-8", "tool_use", "for them"))
	s.steer(12, "use tabs")
	s.answers(12, promptRequired) // another client's turn, with no prompt of the editor's
	assert.Empty(t, s.crush.steered())
}

func TestSteerDuringACompactionNeedsAPrompt(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(steerSession, nil)
	compacting, finish := make(chan struct{}), make(chan struct{})
	backend.onSummarize = func(context.Context, string) error {
		close(compacting)
		<-finish
		return nil
	}
	s := startSteeringOn(t, backend)
	s.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"/compact"}]}}`)
	<-compacting
	s.events(userText("u-0", ""), reply("a-0", "tool_use", "")) // not taken for the prompt's own run

	s.steer(10, "use tabs")

	s.answers(10, promptRequired)
	s.events(runDone("", "a-0", ""))
	close(finish)
	s.answers(3, `{"stopReason":"end_turn"}`)
}

// The model would read a command's name as text.
func TestSteerOfACommandNeedsAPrompt(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()

	s.steer(10, "/compact")
	s.answers(10, promptRequired)
	s.steer(11, "/etc/hosts is wrong")
	s.answers(11, injected)

	assert.Equal(t, []string{"/etc/hosts is wrong"}, s.crush.steered())
}

// skillCommand is the name the bridge advertises the session's one skill under.
func (s *steering) skillCommand() string {
	s.t.Helper()
	var listed struct {
		Params struct {
			Update struct {
				Commands []struct {
					Name string `json:"name"`
				} `json:"availableCommands"`
			} `json:"update"`
		} `json:"params"`
	}
	require.NoError(s.t, json.Unmarshal([]byte(<-s.commands), &listed))
	name := ""
	for _, c := range listed.Params.Update.Commands {
		if c.Name != "compact" {
			name = c.Name
		}
	}
	require.NotEmpty(s.t, name)
	return name
}

// A skill with no arguments sends an empty text with the skill attached.
func TestSteerJoinsTheRunOfASkill(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(steerSession, nil)
	backend.skills = []crush.Skill{contractSkill}
	backend.skillContent = map[string]crush.SkillContent{contractSkill.ID: {Name: contractSkill.Name, Content: []byte(contractSkillMD)}}
	s := startSteeringOn(t, backend)
	name := s.skillCommand()
	s.prompt("/" + name)
	s.events(userText("u-1", ""), reply("a-1", "tool_use", "working"))

	s.steer(10, "use tabs")

	s.answers(10, injected)
}

func TestSteerCarriesTheContentAPromptMay(t *testing.T) {
	t.Parallel()
	const (
		image = `"prompt":[{"type":"text","text":"like this"},{"type":"image","data":"UE5H","mimeType":"image/png"}]`
		audio = `"prompt":[{"type":"text","text":"listen"},{"type":"audio","data":"UklGRg==","mimeType":"audio/wav"}]`
	)
	for _, vision := range []bool{true, false} {
		t.Run(fmt.Sprintf("vision %t", vision), func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(steerSession, nil)
			backend.models = crush.Models{
				Current: contractLarge, Available: []crush.Model{{Provider: "prov", ID: "large-1", Vision: vision}},
			}
			s := startSteeringOn(t, backend).running()

			s.steerWith(10, image)

			got, _ := s.response(10)
			if !vision {
				assert.Contains(t, got, "does not accept images")
				assert.Empty(t, backend.steered())
				return
			}
			assert.JSONEq(t, injected, got)
			assert.Equal(t, [][]crush.Attachment{{{FileName: "image", MimeType: "image/png", Content: []byte("PNG")}}}, backend.steerFiles)
		})
	}
	for _, supportsAudio := range []bool{true, false} {
		t.Run(fmt.Sprintf("audio %t", supportsAudio), func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(steerSession, nil)
			backend.models = crush.Models{
				Current: contractLarge, Available: []crush.Model{{Provider: "prov", ID: "large-1", Audio: supportsAudio}},
			}
			s := startSteeringOn(t, backend).running()

			s.steerWith(10, audio)

			got, _ := s.response(10)
			if !supportsAudio {
				assert.Contains(t, got, "does not accept audio attachments")
				assert.Empty(t, backend.steered())
				return
			}
			assert.JSONEq(t, injected, got)
			assert.Equal(t, [][]crush.Attachment{{{FileName: "audio", MimeType: "audio/wav", Content: []byte("RIFF")}}}, backend.steerFiles)
		})
	}
}

// Crush runs a steer that found no further step as a turn of its own, straight
// after the prompt's, and reports the prompt's run complete after both. The order
// of the events is the one recorded from Crush v0.105.0.
func TestSteerThatMissesTheLastStepRunsInsideThePrompt(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.steer(10, "use tabs")
	s.answers(10, injected)

	s.events(reply("a-2", "end_turn", "spaces"), steerText("u-2", "use tabs"), reply("a-3", "tool_use", "switching"))
	s.unanswered("the steer's turn is running")
	s.steer(11, "and be quick")
	s.answers(11, injected) // it can be steered as well
	s.events(steerText("u-3", "and be quick"), reply("a-4", "max_tokens", "tabs"), runDone("", "a-4", ""))
	s.unanswered("Crush has not reported the prompt's run complete")
	s.events(runDone(steerRun, "a-2", ""))

	end, _ := s.response(3)
	assert.JSONEq(t, `{"stopReason":"max_tokens"}`, end, "the last turn's stop reason")
}

// heldSteer has the prompt's run end while a steer is on its way to Crush.
// arrive lets Crush take it.
func heldSteer(t *testing.T, failure string) (s *steering, arrive func()) {
	t.Helper()
	s = startSteering(t).running()
	arrived, gate := make(chan struct{}), make(chan struct{})
	s.crush.onSteer = func(string) { close(arrived); <-gate }
	s.steer(10, "use tabs")
	<-arrived
	finish := "end_turn"
	if failure != "" {
		finish = "error"
	}
	s.events(reply("a-2", finish, "spaces"), runDone(steerRun, "a-2", failure))
	return s, func() { close(gate) }
}

// Crush takes the steer after the run it was meant for has ended, so it starts a
// run in a session that looked finished.
func TestPromptWaitsForTheRunALateSteerStarts(t *testing.T) {
	t.Parallel()
	s, arrive := heldSteer(t, "")
	s.unanswered("a steer is on its way")
	s.crush.setBusy(steerSession, true) // from when Crush takes it
	arrive()
	s.answers(10, injected)
	s.unanswered("Crush is busy with the steer")

	s.events(steerText("u-2", "use tabs"), reply("a-3", "end_turn", "tabs"))
	s.crush.setBusy(steerSession, false)
	s.events(runDone("", "a-3", ""))

	end, updates := s.response(3)
	assert.JSONEq(t, `{"stopReason":"end_turn"}`, end)
	assert.Contains(t, strings.Join(updates, "\n"), "tabs", "the steer's turn is shown inside the prompt")
	assert.Equal(t, []string{steerSession}, uniq(s.crush.busyReads))
}

func uniq(in []string) []string { return slices.Compact(slices.Sorted(slices.Values(in))) }

// A run that failed answers the prompt with its error, but not while a steer may
// have a run of its own.
func TestFailedPromptWaitsForTheRunALateSteerStarts(t *testing.T) {
	t.Parallel()
	s, arrive := heldSteer(t, "provider exploded")
	s.unanswered("a steer is on its way")
	s.crush.setBusy(steerSession, true)
	arrive()
	s.answers(10, injected)
	s.unanswered("Crush is busy with the steer")

	s.events(steerText("u-2", "use tabs"), reply("a-3", "end_turn", "tabs"))
	s.crush.setBusy(steerSession, false)
	s.events(runDone("", "a-3", ""))

	end, _ := s.response(3)
	assert.Contains(t, end, `"code"`)
	assert.Contains(t, end, "provider exploded")
}

// Crush does not keep messages and run_complete in order, so the steer's message
// can arrive before the end of the run that failed.
func TestFailedPromptWaitsForASteersRunThatShowsFirst(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.steer(10, "use tabs")
	s.answers(10, injected)
	s.crush.setBusy(steerSession, true)

	s.events(reply("a-2", "error", ""), steerText("u-2", "use tabs"), runDone(steerRun, "a-2", "provider exploded"))
	s.unanswered("the steer's run is going")

	s.crush.setBusy(steerSession, false)
	s.events(reply("a-3", "end_turn", "tabs"), runDone("", "a-3", ""))
	end, _ := s.response(3)
	assert.Contains(t, end, "provider exploded")
}

// The stream does not show a run that a steer has only just started, so a busy
// check that fails says nothing.
func TestPromptAsksAgainWhenABusyCheckFailsWithASteerUnread(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.steer(10, "use tabs")
	s.answers(10, injected)
	s.crush.fail("busy", errors.New("timed out"))

	s.events(reply("a-2", "end_turn", "spaces"), runDone(steerRun, "a-2", ""))
	s.logged("held session's state not read from crush")
	s.crush.setBusy(steerSession, true)
	s.crush.heal("busy")
	s.unanswered("Crush is busy with the steer")

	s.crush.setBusy(steerSession, false)
	s.events(steerText("u-2", "use tabs"), reply("a-3", "end_turn", "tabs"), runDone("", "a-3", ""))
	s.answers(3, `{"stopReason":"end_turn"}`)
}

// Crush is not asked for ever.
func TestPromptAnswersWhenEveryBusyCheckFails(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.steer(10, "use tabs")
	s.answers(10, injected)
	s.crush.fail("busy", errors.New("timed out"))

	s.ends()
}

// The grace Crush has to confirm a cancel does not run while the cancel waits for
// a steer, so the prompt is still there for the cancel to stop.
func TestCancelOutlastsItsGraceWhileASteerIsOnItsWay(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.crush.onCancel = trace{[]byte(reply("a-2", "canceled", "")),
		[]byte(`{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"sess-1","run_id":"run-1","message_id":"a-2","cancelled":true}}}`)}
	arrived, gate := make(chan struct{}), make(chan struct{})
	s.crush.onSteer = func(string) { close(arrived); <-gate }
	s.steer(10, "use tabs")
	<-arrived

	s.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)
	s.logged("cancel requested")
	s.unanswered("twice the cancel's grace, with Crush not told")
	s.unanswered("twice the cancel's grace, with Crush not told")
	close(gate)

	s.answersInAnyOrder(map[int]string{10: injected, 3: `{"stopReason":"cancelled"}`})
	assert.Empty(t, s.rec.Find("crush did not confirm the cancelled turn"))
}

// Crush keeps a steer that a failed run never read for the session's next run,
// and is not busy meanwhile.
func TestFailedPromptDoesNotWaitForASteerCrushKeeps(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.steer(10, "use tabs")
	s.answers(10, injected)

	s.events(reply("a-2", "error", ""), runDone(steerRun, "a-2", "provider exploded"))

	end, _ := s.response(3)
	assert.Contains(t, end, "provider exploded")
}

// leavesSteer has the prompt's run fail with a steer of text unread, which Crush
// keeps for the session's next run.
func (s *steering) leavesSteer(text string) {
	s.t.Helper()
	s.steer(10, text)
	s.answers(10, injected)
	s.events(reply("a-2", "error", ""), runDone(steerRun, "a-2", "provider exploded"))
	s.response(3)
}

// The next run reads that steer. The editor has shown it, and it makes the run no
// other client's.
func TestNextRunReadsTheSteerAFailedRunLeft(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		left    string
		between func(*steering)
	}{
		"straight after":               {left: "use tabs"},
		"with the prompt's text":       {left: "again"},
		"after a prompt Crush refused": {left: "use tabs", between: (*steering).refusedPrompt},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()
			s.leavesSteer(c.left)
			if c.between != nil {
				c.between(s)
			}

			s.prompt("again")
			s.events(userText("u-2", "again"), steerText("u-3", c.left), reply("a-3", "tool_use", "switching"))
			s.steer(11, "and be quick")

			got, before := s.response(11)
			assert.JSONEq(t, injected, got)
			assert.NotContains(t, strings.Join(before, ""), "user_message_chunk")
		})
	}
}

func (s *steering) refusedPrompt() {
	s.t.Helper()
	s.crush.setPromptErr(errors.New("no"))
	s.send(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"refused"}]}}`)
	s.response(4)
	s.crush.setPromptErr(nil)
}

func (f *fakeCrush) setPromptErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promptErr = err
}

// Once Crush no longer has a steer, a message with its text is another client's,
// which the editor has not seen.
func TestTextOfASteerCrushDroppedIsShownWhenAnotherClientSendsIt(t *testing.T) {
	t.Parallel()
	cancelled := `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"sess-1","run_id":"run-1","message_id":"a-2","cancelled":true}}}`
	cancel := func(s *steering) {
		s.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)
	}
	for name, dropped := range map[string]func(*steering){
		"cancelled after the prompt gave up on the cancel": func(s *steering) {
			s.steer(10, "use tabs")
			s.answers(10, injected)
			s.crush.cancelLatency = 300 * time.Millisecond // longer than CancelGrace
			cancel(s)
			s.response(3)
			s.steer(11, "sync") // the library starts it once the cancel has returned
			s.answers(11, promptRequired)
		},
		"cancelled by the editor": func(s *steering) {
			s.steer(10, "use tabs")
			s.answers(10, injected)
			s.crush.onCancel = trace{[]byte(reply("a-2", "canceled", "")), []byte(cancelled)}
			cancel(s)
			s.response(3)
		},
		"cancelled by another client": func(s *steering) {
			s.steer(10, "use tabs")
			s.answers(10, injected)
			s.events(reply("a-2", "canceled", ""), cancelled)
			s.response(3)
		},
		"queue cleared by another client": func(s *steering) {
			s.steer(10, "use tabs")
			s.answers(10, injected)
			s.ends()
		},
		"cancelled after the run failed": func(s *steering) {
			s.leavesSteer("use tabs")
			cancel(s)
			require.Eventually(s.t, func() bool { return len(s.crush.cancelled()) > 0 }, 3*time.Second, time.Millisecond)
			s.steer(11, "sync") // the library starts it once the cancel has returned
			s.answers(11, promptRequired)
		},
		"lost with the run": func(s *steering) {
			s.steer(10, "use tabs")
			s.answers(10, injected)
			s.crush.history = trace{[]byte(userText("u-1", "hi"))}
			s.crush.drop()
			s.response(3)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t, withTiming(lostRunTiming)).running()
			dropped(s)

			s.crush.events <- []byte(userText("u-9", "use tabs"))

			line := s.next()
			assert.Contains(t, line, "user_message_chunk")
			assert.Contains(t, line, "use tabs")
		})
	}
}

// A prompt can end with the steer still in Crush's queue. The editor is not shown
// it when Crush reads it after all.
func TestSteerReadAfterThePromptEndedIsNotShown(t *testing.T) {
	t.Parallel()
	for name, ends := range map[string]func(*steering){
		"Crush did not say whether it was busy": func(s *steering) {
			s.crush.fail("busy", errors.New("timed out"))
			s.ends()
		},
		"Crush did not take the cancel": func(s *steering) {
			s.crush.fail("cancel", errors.New("timed out"))
			s.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)
			s.response(3)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()
			s.steer(10, "use tabs")
			s.answers(10, injected)
			ends(s)

			s.crush.events <- []byte(steerText("u-2", "use tabs"))
			s.crush.events <- []byte(reply("a-9", "tool_use", "switching"))

			for line := s.next(); !strings.Contains(line, "switching"); line = s.next() {
				require.NotContains(t, line, "user_message_chunk")
			}
		})
	}
}

// The prompt is known by its own message, though a steer left from before has the
// same text: a disconnect has to stop its run.
func TestDisconnectStopsAPromptWithTheTextOfALeftSteer(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.leavesSteer("again")
	s.prompt("again")
	s.events(userText("u-2", "again"))

	require.NoError(t, s.in.Close())
	<-s.done

	assert.Equal(t, []string{steerSession}, s.crush.cancelled())
}

// The catch-up after a gap reads the turn's messages again, a steer among them.
func TestCatchUpDoesNotShowASteer(t *testing.T) {
	t.Parallel()
	for name, live := range map[string]bool{"read before the gap": true, "read in the gap": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()
			s.steer(10, "use tabs")
			s.answers(10, injected)
			if live {
				s.events(steerText("u-2", "use tabs"))
			}

			s.gap(userText("u-1", "hi"), reply("a-1", "tool_use", "working"), steerText("u-2", "use tabs"), reply("a-2", "tool_use", "switching"))
			s.steer(11, "and be quick")

			got, before := s.response(11)
			assert.JSONEq(t, injected, got)
			assert.Contains(t, strings.Join(before, ""), "switching")
			assert.NotContains(t, strings.Join(before, ""), "user_message_chunk")
		})
	}
}

func TestSteersReachCrushOneAtATimeInTheOrderSent(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	gate := make(chan struct{})
	first := true // Steer calls do not overlap, which is the point
	s.crush.onSteer = func(string) {
		if first {
			first = false
			<-gate
		}
	}
	want := make([]string, 20)
	for i := range want {
		want[i] = fmt.Sprintf("steer %d", i)
		s.steer(10+i, want[i])
	}
	s.unanswered("the first steer is held")
	assert.Equal(t, want[:1], s.crush.steered(), "the others wait for the first")

	close(gate)

	answers := map[int]string{}
	for i := range want {
		answers[10+i] = injected
	}
	s.answersInAnyOrder(answers)
	assert.Equal(t, want, s.crush.steered())
}

// A steer the bridge refuses before its handler takes its turn holds up nothing.
func TestRefusedSteerDoesNotHoldUpTheNext(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()

	s.steerWith(10, `"prompt":7`)
	s.steer(11, "use tabs")

	var refused, steered bool
	for !refused || !steered {
		line := s.next()
		refused = refused || strings.Contains(line, `"id":10,"error"`)
		steered = steered || strings.Contains(line, `"id":11,"result":`+injected)
	}
}

// The turn is cancelled only once Crush has the steer on its way to it, so the
// steer cannot start a run afterwards. The steers behind it are not sent.
func TestCancelWaitsForTheSteerOnItsWay(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	s.crush.onCancel = trace{[]byte(reply("a-2", "canceled", "")),
		[]byte(`{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":"sess-1","run_id":"run-1","message_id":"a-2","cancelled":true}}}`)}
	arrived, gate := make(chan struct{}), make(chan struct{})
	s.crush.onSteer = func(string) { close(arrived); <-gate }
	s.steer(10, "use tabs")
	<-arrived
	s.steer(11, "use spaces")

	s.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)
	s.logged("cancel requested")
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, s.crush.cancelled(), "the steer is still on its way")
	close(gate)

	s.answersInAnyOrder(map[int]string{10: injected, 11: promptRequired, 3: `{"stopReason":"cancelled"}`})
	assert.Equal(t, []string{"use tabs"}, s.crush.steered())
	assert.Equal(t, []string{steerSession}, s.crush.cancelled())
}

func (s *steering) answersInAnyOrder(want map[int]string) {
	s.t.Helper()
	for len(want) > 0 {
		var msg struct {
			ID     *int           `json:"id"`
			Result map[string]any `json:"result"`
		}
		require.NoError(s.t, json.Unmarshal([]byte(s.next()), &msg))
		if msg.ID == nil {
			continue
		}
		got, err := json.Marshal(msg.Result)
		require.NoError(s.t, err)
		assert.JSONEq(s.t, want[*msg.ID], string(got), "request %d", *msg.ID)
		delete(want, *msg.ID)
	}
}

func TestDisconnectWaitsForTheSteerOnItsWayBeforeItCancels(t *testing.T) {
	t.Parallel()
	s := startSteering(t).running()
	arrived, gate := make(chan struct{}), make(chan struct{})
	s.crush.onSteer = func(string) { close(arrived); <-gate }
	s.steer(10, "use tabs")
	<-arrived

	require.NoError(t, s.in.Close())
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, s.crush.cancelled(), "the steer is still on its way")
	close(gate)
	<-s.done

	assert.Equal(t, []string{steerSession}, s.crush.cancelled())
}

func TestSteerCrushDoesNotTakeIsAnError(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err  error
		says string
	}{
		"refused":    {&crush.BusyError{Method: "POST", Path: "/agent", Message: "agent is shutting down"}, "agent is shutting down"},
		"unanswered": {fmt.Errorf("steer: %w", &url.Error{Op: "Post", URL: "http://crush", Err: io.ErrUnexpectedEOF}), "may still reach"},
		"other":      {errors.New("500 Internal Server Error"), "500"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()
			s.crush.steerErr = c.err

			s.steer(10, "use tabs")

			got, _ := s.response(10)
			assert.Contains(t, got, `"code"`)
			assert.Contains(t, got, c.says)
			assert.NotContains(t, got, "injected")
			s.ends()
		})
	}
}

// A held prompt whose own run has ended takes a steer while a subagent's report
// has a turn in the session, and at no other time.
func TestHeldPromptTakesASteerIntoAReportTurnOnly(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(steerSession, nil)
	backend.setBusy(steerSession, true) // keeps the prompt held
	s := startSteeringOn(t, backend).running()
	s.events(reply("a-2", "end_turn", "dispatched"), runDone(steerRun, "a-2", ""))

	s.steer(10, "too soon")
	s.answers(10, promptRequired)

	s.events(userText("u-8", "theirs"), reply("a-8", "tool_use", "for them"))
	s.steer(11, "not theirs")
	s.answers(11, promptRequired)
	s.events(reply("a-9", "end_turn", "theirs is done"), runDone("run-x", "a-9", ""))

	s.events(report("u-3"), reply("a-3", "tool_use", "reading the report"))
	s.steer(12, "use tabs")
	s.answers(12, injected)
	s.unanswered("the report turn is running")

	backend.setBusy(steerSession, false)
	s.events(steerText("u-4", "use tabs"), reply("a-4", "end_turn", "tabs"), runDone("", "a-4", ""))
	s.answers(3, `{"stopReason":"end_turn"}`)
	assert.Equal(t, []string{"use tabs"}, backend.steered())
}

// What the bridge missed while the event stream was down includes whose turn the
// session runs, and whether it runs one: a run that ended in the gap may have left
// no finish, and a steer would then start a run of its own.
func TestSteerAfterTheStreamComesBack(t *testing.T) {
	t.Parallel()
	for busy, want := range map[bool]string{true: injected, false: promptRequired} {
		t.Run(fmt.Sprintf("busy %t", busy), func(t *testing.T) {
			t.Parallel()
			s := startSteering(t).running()
			s.crush.history = trace{[]byte(userText("u-1", "hi")), []byte(reply("a-1", "tool_use", "working")), []byte(reply("a-2", "tool_use", "more"))}
			s.crush.setBusy(steerSession, busy)

			s.crush.drop()
			s.logged("crush event stream resumed")

			s.steer(10, "use tabs")
			s.answers(10, want)
		})
	}
}

// The prompt is queued behind another client's turn, which began before it.
func TestSteerStaysOutOfATurnThatBeganBeforeThePrompt(t *testing.T) {
	t.Parallel()
	for name, joins := range map[string]string{
		"a message with the prompt's text joins it": userText("u-5", "hi"),
		"a report joins it":                         report("u-5"),
		"its user runs a shell command":             userMessage("u-5", `{"type":"shell_command","data":{"command":"ls"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t)
			s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"))
			s.prompt("hi")
			s.events(joins, reply("a-5", "tool_use", "still theirs"))

			s.steer(10, "use tabs")

			s.answers(10, promptRequired)
		})
	}
}

// A run that stops on a tool call sends no end of its turn, so what another
// client sends next may have started a turn of its own.
func TestSteerStaysOutOfTheTurnAfterARunThatStoppedOnAToolCall(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(steerSession, nil)
	backend.setBusy(steerSession, true) // keeps the prompt held
	s := startSteeringOn(t, backend).running()
	s.events(runDone(steerRun, "a-1", ""))
	s.logged("held work still busy in crush")
	s.events(userText("u-9", "theirs"), reply("a-9", "tool_use", "for them"))

	s.steer(10, "use tabs")

	s.answers(10, promptRequired)
}

// A disconnect must not stop another client's turn. A skill without arguments has
// no text, so a message without text does not tell whose turn it starts.
func TestNoOtherMessageIsTheEchoOfAPromptWithoutText(t *testing.T) {
	t.Parallel()
	for name, theirs := range map[string][]string{
		"shell command":                   {userMessage("u-5", `{"type":"shell_command","data":{"command":"ls"}}`)},
		"message with only an attachment": {userText("u-5", "")},
		"skill queued ahead":              {reply("a-1", "end_turn", "done"), userText("u-5", ""), reply("a-5", "tool_use", "for them")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeCrush(steerSession, nil)
			backend.skills = []crush.Skill{contractSkill}
			backend.skillContent = map[string]crush.SkillContent{contractSkill.ID: {Name: contractSkill.Name, Content: []byte(contractSkillMD)}}
			s := startSteeringOn(t, backend)
			name := s.skillCommand()
			s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"))
			s.prompt("/" + name)
			s.events(theirs...)

			require.NoError(t, s.in.Close())
			<-s.done

			assert.Empty(t, backend.cancelled())
		})
	}
}

// A lost run that could not be cancelled may show itself after all, and takes
// steers again.
func TestSteerJoinsARunThatWasTakenForLost(t *testing.T) {
	t.Parallel()
	s := startSteering(t, withTiming(lostRunTiming))
	s.crush.history = earlierTurn
	s.crush.fail("cancel", errors.New("timed out"))
	s.prompt("hi")
	s.crush.drop()
	s.logged("lost run not cancelled; checking again")

	s.crush.setBusy(steerSession, true)
	s.events(userText("u-1", "hi"), reply("a-1", "tool_use", "working"))
	s.steer(10, "use tabs")

	s.answers(10, injected)
}

// Crush can compact the session and run its hooks between a turn's last reply and
// the end of its run. A prompt sent then has a run of its own next.
func TestSteerJoinsAPromptSentAsAnotherTurnEnds(t *testing.T) {
	t.Parallel()
	s := startSteering(t)
	s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"), reply("a-1", "end_turn", "done"))
	s.running()

	s.steer(10, "use tabs")

	s.answers(10, injected)
}

// The end of the turn the prompt was queued behind can be lost with the stream.
func TestSteerJoinsAQueuedPromptThatStartedInAStreamGap(t *testing.T) {
	t.Parallel()
	for finish, want := range map[string]string{"end_turn": injected, "tool_use": promptRequired} {
		t.Run(finish, func(t *testing.T) {
			t.Parallel()
			s := startSteering(t)
			s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"))
			s.prompt("hi")
			s.gap(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"), reply("a-1", finish, "more"),
				userText("u-1", "hi"), reply("a-2", "tool_use", "working"))

			s.steer(10, "use tabs")

			s.answers(10, want)
		})
	}
}

// The turn the prompt is queued behind is still running after the gap, and the
// end stored before it is that of an older one.
func TestSteerStaysOutOfATurnThatOutlivesAStreamGap(t *testing.T) {
	t.Parallel()
	t.Run("with the prompt's text", func(t *testing.T) {
		t.Parallel()
		s := startSteering(t)
		s.events(userText("u-5", "hi"), reply("a-5", "tool_use", "for them"))
		s.prompt("hi")
		s.gap(userText("u-0", "older"), reply("a-0", "end_turn", "done"), userText("u-5", "hi"), reply("a-5", "tool_use", "for them"))

		s.steer(10, "use tabs")

		s.answers(10, promptRequired)
	})
	t.Run("the prompt has no text", func(t *testing.T) {
		t.Parallel()
		backend := newFakeCrush(steerSession, nil)
		backend.skills = []crush.Skill{contractSkill}
		backend.skillContent = map[string]crush.SkillContent{contractSkill.ID: {Name: contractSkill.Name, Content: []byte(contractSkillMD)}}
		s := startSteeringOn(t, backend)
		name := s.skillCommand()
		s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"))
		s.prompt("/" + name)
		s.events(reply("a-1", "end_turn", "done"), userText("u-5", "theirs too"), reply("a-5", "tool_use", "for them"))
		s.gap(userText("u-0", "theirs"), reply("a-1", "end_turn", "done"), userText("u-5", "theirs too"), reply("a-5", "tool_use", "for them"))
		s.events(report("u-6"), reply("a-6", "tool_use", "still theirs"))

		s.steer(10, "use tabs")

		s.answers(10, promptRequired)
	})
}

// gap drops the event stream of a busy session, with stored as its messages, and
// waits until it is back.
func (s *steering) gap(stored ...string) {
	s.t.Helper()
	s.crush.setBusy(steerSession, true)
	for _, m := range stored {
		s.crush.history = append(s.crush.history, []byte(m))
	}
	s.crush.drop()
	s.logged("crush event stream resumed")
}

// The echo of a queued skill without arguments is not known, but what runs once
// its own run has ended is its work.
func TestDisconnectStopsTheReportTurnOfAQueuedSkill(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush(steerSession, nil)
	backend.skills = []crush.Skill{contractSkill}
	backend.skillContent = map[string]crush.SkillContent{contractSkill.ID: {Name: contractSkill.Name, Content: []byte(contractSkillMD)}}
	backend.setBusy(steerSession, true) // keeps the prompt held
	s := startSteeringOn(t, backend)
	name := s.skillCommand()
	s.events(userText("u-0", "theirs"), reply("a-0", "tool_use", "for them"))
	s.prompt("/" + name)
	s.events(reply("a-1", "end_turn", "done"), userText("u-1", ""), reply("a-2", "end_turn", "ok"), runDone(steerRun, "a-2", ""),
		report("u-3"), reply("a-3", "tool_use", "reading the report"))

	require.NoError(t, s.in.Close())
	<-s.done

	assert.Equal(t, []string{steerSession}, backend.cancelled())
}

// Crush compacts a long session by itself, then carries the run on from a user
// message of its own.
func TestSteerAroundAnAutomaticCompaction(t *testing.T) {
	t.Parallel()
	summary := func(parts string) string {
		return fmt.Sprintf(`{"type":"message","payload":{"type":"updated","payload":{"id":"sum-1","session_id":%q,"role":"assistant","is_summary_message":true,"parts":[%s]}}}`, steerSession, parts)
	}
	s := startSteering(t).running()
	s.events(summary(`{"type":"text","data":{"text":"so far"}}`))
	s.steer(10, "use tabs")
	s.answers(10, promptRequired)

	s.events(summary(`{"type":"text","data":{"text":"so far"}},{"type":"finish","data":{"reason":"end_turn"}}`),
		userText("u-2", "The previous session was interrupted because it got too long, the initial user request was: `hi`"),
		reply("a-2", "tool_use", "carrying on"))
	s.steer(11, "use tabs")
	s.answers(11, injected)
}

// The same steer through the real client, to a server that keeps a run going.
func TestSteerReachesCrushOverHTTP(t *testing.T) {
	t.Parallel()
	steered := make(chan string, 1)
	srv := httptest.NewServer(fakecrush.Handler(fakecrush.Hooks{
		OnSteer: func(sessionID, text string) { steered <- sessionID + ": " + text },
	}))
	t.Cleanup(srv.Close)
	r := startRawWith(t, func(ctx context.Context, cwd string) (bridge.Backend, error) {
		return crush.New(srv.URL).OpenWorkspace(ctx, cwd)
	})
	s := &steering{rawBridge: r}
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.responseTo(1)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.responseTo(2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"` + fakecrush.HoldPrompt + `"}]}}`)
	r.eventsProcessed(1) // the run has started
	id := 10
	for ; ; id++ { // the bridge may not have the answer to the prompt's POST yet
		s.steer(id, "use tabs")
		if got, _ := s.response(id); strings.Contains(got, "injected") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	assert.Equal(t, "sess-1: use tabs", <-steered)
	s.logged("steered message read by the model")
	s.unanswered("the run goes on")

	s.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)

	s.answers(3, `{"stopReason":"cancelled"}`)
	assert.Empty(t, steered, "only the steer that was injected was sent")
}

func TestSteerIsOnItsSpan(t *testing.T) {
	t.Parallel()
	s := startSteering(t)
	s.steer(10, "use tabs")
	s.answers(10, promptRequired)

	_, end := spanOf(t, s.rec, "acp.in", "_session/steering")

	assert.Equal(t, "promptRequired", end.String("steer_outcome"))
	assert.Equal(t, "ok", end.String("status"))
}
