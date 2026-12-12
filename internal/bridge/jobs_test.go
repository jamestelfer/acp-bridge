package bridge_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// titledCall is a tool call with every title the editor was given for it, in
// order.
type titledCall struct {
	Kind   acp.ToolKind `json:"kind"`
	Titles []string     `json:"titles"`
}

func titledCalls(ed *editor) []titledCall {
	var out []titledCall
	at := map[acp.ToolCallId]int{}
	for _, u := range ed.snapshot() {
		if c := u.ToolCall; c != nil && !strings.HasPrefix(string(c.ToolCallId), "report:") {
			at[c.ToolCallId] = len(out)
			out = append(out, titledCall{c.Kind, []string{c.Title}})
		}
		if c := u.ToolCallUpdate; c != nil {
			if title, ok := c.Title.Value(); ok {
				i := at[c.ToolCallId]
				out[i].Titles = append(out[i].Titles, title)
			}
		}
	}
	return out
}

// liveOutputs returns the text of each update that shows a running tool call's
// output so far, for the tool calls whose ID ends with id.
func liveOutputs(ed *editor, id string) []string {
	var out []string
	for _, u := range ed.snapshot() {
		c := u.ToolCallUpdate
		if c == nil || !strings.HasSuffix(string(c.ToolCallId), id) {
			continue
		}
		status, _ := c.Status.Value()
		content, ok := c.Content.Value()
		if ok && status == acp.ToolCallStatusInProgress {
			out = append(out, content[0].Content.Content.Text.Text)
		}
	}
	return out
}

func progress(session, call, output string) []byte {
	return fmt.Appendf(nil, `{"type":"tool_progress","payload":{"type":"updated","payload":`+
		`{"session_id":%q,"tool_call_id":%q,"shell_id":"001","output":%q}}}`, session, call, output)
}

// background-shells.sse starts a shell in the background and waits for it,
// starts another, lists, reads and stops it, and has a foreground command moved
// to the background. Each title names the shell once it is known, with the
// command it runs, and a load of the session shows the same titles.
func TestBackgroundShellsAreTitledLiveAndOnLoad(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "background-shells.sse").withoutSettledNotices()
	sid := acp.SessionId(tr.sessionID(t))
	backend := newFakeCrush(string(sid), trace{})
	backend.stored = []crush.Session{{ID: string(sid), MessageCount: 2}}
	live := &editor{onPermission: allow}
	var processed eventCounter
	conn := connect(t, backend, live, processed.option())
	initialize(t, conn)
	_, err := load(t, conn, sid)
	require.NoError(t, err)

	handled := processed.next(len(tr))
	backend.push(tr) // another client's turns
	handled(t)
	processed.syncEditor(t, backend, live, string(sid))

	calls := titledCalls(live)
	out, err := json.Marshal(calls)
	require.NoError(t, err)
	snaps.MatchJSON(t, out)

	backend.history = tr
	later := &editor{}
	conn = connect(t, backend, later)
	initialize(t, conn)
	_, err = load(t, conn, sid)
	require.NoError(t, err)
	assert.Equal(t, calls, titledCalls(later), "a load shows the titles the live run showed")
}

// A shell started while the event stream was down is titled from the stored
// messages.
func TestBackgroundShellStartedInAGapIsTitled(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "background-shells.sse")
	turn := tr.firstTurn(t, "end_turn")
	seen := eventIndex(t, turn, `"name":"bash","input":""`) + 1
	backend := newFakeCrush(tr.sessionID(t), turn[:seen])
	backend.history = turn
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "Run this exact command with the bash tool with run_in_background true: "+
		"for i in 1 2 3; do echo $i; sleep 4; done   Then call job_output with wait true for its shell ID. Then reply only 'done'.")
	require.Eventually(t, func() bool { return len(titledCalls(ed)) == 1 }, 2*time.Second, time.Millisecond)
	backend.drop()

	require.NoError(t, awaitPrompt(t, done).err)
	last := make([]string, 0, 2)
	for _, c := range titledCalls(ed) {
		last = append(last, c.Titles[len(c.Titles)-1])
	}
	assert.Equal(t, []string{
		"Background job 001 started: for i in 1 2 3; do echo $i; sleep 4; done",
		"Read output of background job 001: for i in 1 2 3; do echo $i; sleep 4; done",
	}, last)
}

// Recorded from Crush v0.105.0: a foreground command that prints a line every
// five seconds. Each event carries the output so far, which the editor is shown
// on the running call until the result replaces it.
func TestRunningCommandStreamsItsOutput(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-progress.sse")
	turn := tr.firstTurn(t, "end_turn")
	first := eventIndex(t, turn, `"type":"tool_progress"`)
	finished := eventIndex(t, turn, `"type":"tool_result"`)
	backend := newFakeCrush(tr.sessionID(t), turn[:first])
	b := startAnswering(t, backend)
	sid := start(t, b.conn)
	done := promptAsync(t, b.conn, sid, "go")
	backend.awaitGrants(t, 1)

	for _, ev := range turn[first : finished+1] { // one at a time, so the editor keeps up
		b.deliver(t, ev)
		b.shown(t, sid, "")
	}
	b.deliver(t, turn[finished+1:]...)

	require.NoError(t, awaitPrompt(t, done).err)
	assert.Equal(t, []string{"1", "1\n2", "1\n2\n3"}, liveOutputs(b.ed, ""))
	var calls []acp.SessionUpdate
	for _, u := range b.ed.snapshot() {
		if u.ToolCall != nil || u.ToolCallUpdate != nil {
			calls = append(calls, u)
		}
	}
	out, err := json.Marshal(calls)
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

// runningCommand is a prompt whose bash call c1 runs, and the bridge it runs in.
func runningCommand(t *testing.T) (b *answeringBridge, sid acp.SessionId, done <-chan promptResult) {
	t.Helper()
	const session = "sess-1"
	backend := newFakeCrush(session, trace{
		storedMessage(session, "u1", "user", `{"type":"text","data":{"text":"go"}}`),
		storedMessage(session, "a1", "assistant", `{"type":"tool_call","data":{"id":"c1","name":"bash","input":"{\"command\":\"make\"}","finished":true}}`),
	})
	b = startAnswering(t, backend)
	sid = start(t, b.conn)
	done = promptAsync(t, b.conn, sid, "go")
	require.Eventually(t, func() bool { return len(titledCalls(b.ed)) == 1 }, 5*time.Second, time.Millisecond)
	b.deliver(t)
	return b, sid, done
}

func commandResult(session, call string) []byte {
	return storedMessage(session, "t-"+call, "tool",
		`{"type":"tool_result","data":{"tool_call_id":"`+call+`","name":"bash","content":"all","metadata":"{}"}}`)
}

// While the editor has not taken one update of a running command's output, the
// later ones replace it: a slow editor gets the latest output, and no backlog.
func TestOutputWaitingForTheEditorIsReplacedByTheLatest(t *testing.T) {
	t.Parallel()
	b, sid, _ := runningCommand(t)
	release := b.agent.Load().HoldWrites("/work/proj")
	t.Cleanup(release)
	before := b.agent.Load().QueuedWrites("/work/proj")

	latest := strings.Repeat("0123456789\n", 6_000) // near the 64 KiB Crush sends at most
	b.deliver(t, progress(string(sid), "c1", "1"), progress(string(sid), "c1", "1\n2"), progress(string(sid), "c1", latest))

	assert.Equal(t, 1, b.agent.Load().QueuedWrites("/work/proj")-before)
	b.deliver(t, commandResult(string(sid), "c1"))
	release()
	b.shown(t, sid, "")
	shown := liveOutputs(b.ed, "c1")
	require.Len(t, shown, 1)
	assert.True(t, strings.HasSuffix(shown[0], "\n0123456789\n"), "the latest output is shown")
	assert.Less(t, len(shown[0]), 9<<10, "only its end is sent")
	assert.Equal(t, acp.ToolCallStatusCompleted, finalStatus(b.ed, "c1"), "the result comes last")
}

func TestOutputIsShownOnlyWhileItsCallRuns(t *testing.T) {
	t.Parallel()
	b, sid, _ := runningCommand(t)

	b.deliver(t, progress(string(sid), "c2", "x")) // a call the bridge has not seen
	b.deliver(t, commandResult(string(sid), "c1"), progress(string(sid), "c1", "late"))
	b.shown(t, sid, "")

	assert.Empty(t, liveOutputs(b.ed, ""))
	assert.Equal(t, acp.ToolCallStatusCompleted, finalStatus(b.ed, "c1"))
}

// Once a prompt's end is decided its response is on the way, and the output of
// a command still running would follow it.
func TestOutputDuringTheAnswerIsNotShown(t *testing.T) {
	t.Parallel()
	const cwd = "/work/proj"
	b, sid, done := runningCommand(t)
	agent := b.agent.Load()
	flushing := agent.HoldWrites(cwd)
	t.Cleanup(flushing)
	b.deliver(t, storedMessage(string(sid), "a2", "assistant", `{"type":"finish","data":{"reason":"end_turn"}}`),
		fmt.Appendf(nil, `{"type":"run_complete","payload":{"type":"updated","payload":{"session_id":%q,"message_id":"a2"}}}`, string(sid)))
	require.Eventually(t, func() bool { return agent.Answering(string(sid)) }, 5*time.Second, time.Millisecond)

	b.deliver(t, progress(string(sid), "c1", "late"))
	flushing()

	require.NoError(t, awaitPrompt(t, done).err)
	b.shown(t, sid, "")
	assert.Empty(t, liveOutputs(b.ed, ""))
}

// A subagent's shell appears in the root under the subagent's label, with its
// live output while the prompt is held for it, and none once the call is over.
func TestSubagentsShellCarriesItsLabel(t *testing.T) {
	t.Parallel()
	const child = "ab7f3c30-b27b-4622-a6dd-eb3098203c63$$call_5831698945219865582"
	tr := loadTrace(t, "subagents/child-cancelled.sse")
	cut := eventIndex(t, tr, `"tool_result"`, `"Error: user cancelled assistant tool calling"`)
	backend := newFakeCrush(tr.sessionID(t), tr[:cut])
	b := startAnswering(t, backend)
	sid := start(t, b.conn)
	promptAsync(t, b.conn, sid, "go")
	backend.awaitGrants(t, 1)
	b.deliver(t)

	b.deliver(t, progress(child, "c9", "x")) // before its call is seen
	b.deliver(t, storedMessage(child, "a9", "assistant",
		`{"type":"tool_call","data":{"id":"c9","name":"bash","input":"{\"command\":\"make dev\",\"run_in_background\":true}","finished":true}}`))
	b.deliver(t, progress(child, "c9", "ready"))
	b.shown(t, sid, "c9")
	b.deliver(t, storedMessage(child, "t9", "tool",
		`{"type":"tool_result","data":{"tool_call_id":"c9","name":"bash","content":"started","metadata":"{\"background\":true,\"shell_id\":\"00A\"}"}}`),
		progress(child, "c9", "late"))

	require.Equal(t, []string{child + ":c9"}, b.shown(t, sid, "c9"))
	assert.Equal(t, []string{"ready"}, liveOutputs(b.ed, "c9"))
	calls := titledCalls(b.ed)
	assert.Equal(t, []string{
		"andre-sleep-late: bash",
		"andre-sleep-late: Start background job: make dev",
		"andre-sleep-late: Background job 00A started: make dev",
	}, slices.Compact(calls[len(calls)-1].Titles))
}

// A subagent's output is shown only on a call the editor has, and only while a
// prompt is held for the subagent. The subagent here worked for another client
// before the editor's prompt reopened it: it asked for permission for one call,
// which the root shows whatever is held, and ran another the editor never saw.
func TestSubagentsOutputNeedsAShownCallAndAHeldPrompt(t *testing.T) {
	t.Parallel()
	const child = "9c176ba6-2c72-42df-8c4a-f33eb900ac08$$call_6982652665836500856"
	tr := loadTrace(t, "subagents/agent-send.sse")
	sid := acp.SessionId(tr.sessionID(t))
	send := eventIndex(t, tr, `"name":"agent_send"`)
	reopened := eventIndex(t, tr, `"reopened\":true`)
	backend := newFakeCrush(string(sid), tr[send:reopened+1])
	backend.history = trace{}
	backend.stored = []crush.Session{{ID: string(sid), MessageCount: 2}}
	b := startAnswering(t, backend)
	initialize(t, b.conn)
	_, err := load(t, b.conn, sid)
	require.NoError(t, err)
	b.deliver(t, tr[:send]...)
	b.deliver(t, storedMessage(child, "a8", "assistant",
		`{"type":"tool_call","data":{"id":"c8","name":"bash","input":"{}","finished":true}},`+
			`{"type":"tool_call","data":{"id":"c9","name":"bash","input":"{}","finished":true}}`),
		fmt.Appendf(nil, `{"type":"permission_request","payload":{"type":"created","payload":`+
			`{"id":"p8","session_id":%q,"tool_call_id":"c8","tool_name":"bash","params":{"command":"make"}}}}`, child))
	backend.awaitGrants(t, 1)

	b.deliver(t, progress(child, "c8", "no prompt"), progress(child, "c9", "no prompt"))
	b.shown(t, sid, "")
	assert.Empty(t, liveOutputs(b.ed, ""))

	done := promptAsync(t, b.conn, sid, "go")
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(shownCalls(b.ed), func(c shownCall) bool {
			return c.Title == "Send to roberto-echoer" && c.Status == acp.ToolCallStatusCompleted
		})
	}, 5*time.Second, time.Millisecond)
	b.deliver(t, progress(child, "c8", "held"), progress(child, "c9", "held"))
	b.shown(t, sid, "")

	assert.Equal(t, []string{"held"}, liveOutputs(b.ed, "c8"))
	assert.Empty(t, liveOutputs(b.ed, "c9"), "the editor was never shown this call")

	// The prompt's answer fails the call. Another prompt that holds the subagent
	// does not reopen it.
	backend.onCancelOf = map[string]trace{string(sid): {
		assistantText(string(sid), "a-cancelled", "", "canceled"), runCompleteEvent(string(sid), "a-cancelled", ""),
	}}
	require.NoError(t, b.conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))
	require.NoError(t, awaitPrompt(t, done).err)
	require.Equal(t, acp.ToolCallStatusFailed, finalStatus(b.ed, child+":c8"))
	promptAsync(t, b.conn, sid, "again")
	require.Eventually(t, func() bool { return backend.promptCount() == 2 }, 5*time.Second, time.Millisecond)
	for _, ev := range tr[send : reopened+1] {
		b.deliver(t, bytes.ReplaceAll(bytes.ReplaceAll(ev, []byte("call_4762345327527267050"), []byte("call_again")),
			[]byte(`"id":"`), []byte(`"id":"again-`)))
	}
	b.deliver(t, storedMessage(child, "a7", "assistant",
		`{"type":"tool_call","data":{"id":"c7","name":"bash","input":"{}","finished":true}}`),
		progress(child, "c7", "held again"), progress(child, "c8", "held again"))
	b.shown(t, sid, "")

	assert.Equal(t, []string{"held again"}, liveOutputs(b.ed, "c7"), "the subagent is held again")
	assert.Equal(t, acp.ToolCallStatusFailed, finalStatus(b.ed, child+":c8"))
}

// A session resumed while a command runs in it, started by another client, has
// no tool call to show the output on: a resume replays nothing.
func TestOutputOfACallFromBeforeAResumeIsNotShown(t *testing.T) {
	t.Parallel()
	const resumed = "sess-2"
	b, _, _ := runningCommand(t)
	b.backend.stored = []crush.Session{{ID: resumed, MessageCount: 2}}
	b.deliver(t, storedMessage(resumed, "a9", "assistant",
		`{"type":"tool_call","data":{"id":"c9","name":"bash","input":"{\"command\":\"make\"}","finished":true}}`))
	_, err := b.conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: resumed, Cwd: "/work/proj"})
	require.NoError(t, err)

	b.deliver(t, progress(resumed, "c9", "out"))
	b.shown(t, resumed, "")

	assert.Empty(t, liveOutputs(b.ed, "c9"))
}

// A load replays the running call behind an update that still waits for the
// editor. Output that arrives after the replay follows it, rather than
// replacing the text of the update before it.
func TestOutputAfterALoadFollowsTheReplay(t *testing.T) {
	t.Parallel()
	b, sid, _ := runningCommand(t)
	b.backend.stored = []crush.Session{{ID: string(sid), MessageCount: 2}}
	b.backend.history = trace{storedMessage(string(sid), "a1", "assistant",
		`{"type":"tool_call","data":{"id":"c1","name":"bash","input":"{\"command\":\"make\"}","finished":true}}`)}
	agent := b.agent.Load()
	release := agent.HoldWrites("/work/proj")
	t.Cleanup(release)
	b.deliver(t, progress(string(sid), "c1", "1"))
	before := agent.QueuedWrites("/work/proj")
	loaded := make(chan error, 1)
	go func() {
		_, err := load(t, b.conn, sid)
		loaded <- err
	}()
	// The replay announces the call and shows its input.
	require.Eventually(t, func() bool { return agent.QueuedWrites("/work/proj") >= before+2 }, 5*time.Second, time.Millisecond)

	b.deliver(t, progress(string(sid), "c1", "1\n2"))
	release()
	require.NoError(t, <-loaded)
	b.shown(t, sid, "")

	assert.Equal(t, []string{"1", "1\n2"}, liveOutputs(b.ed, "c1"))
	updates := b.ed.snapshot()
	last := func(match func(acp.SessionUpdate) bool) int {
		for i, u := range slices.Backward(updates) {
			if match(u) {
				return i
			}
		}
		return -1
	}
	announced := last(func(u acp.SessionUpdate) bool { return u.ToolCall != nil })
	output := last(func(u acp.SessionUpdate) bool {
		if u.ToolCallUpdate == nil {
			return false
		}
		_, ok := u.ToolCallUpdate.Content.Value()
		return ok
	})
	assert.Greater(t, output, announced, "the latest output follows the replayed call")
}
