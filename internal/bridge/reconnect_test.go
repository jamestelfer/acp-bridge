package bridge_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// midText splits the first turn of long-text-cancel.sse part way through the
// assistant's text, which starts at event 6.
const midText = 14

// promptAsync starts a prompt and returns a channel with its outcome.
func promptAsync(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, text string) <-chan promptResult {
	t.Helper()
	done := make(chan promptResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		resp, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
		done <- promptResult{resp, err}
	}()
	return done
}

type promptResult struct {
	resp acp.PromptResponse
	err  error
}

// awaitPrompt returns the outcome of a prompt started by promptAsync.
func awaitPrompt(t *testing.T, done <-chan promptResult) promptResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the turn hung after the event stream was lost")
		return promptResult{}
	}
}

func agentText(ed *editor) string {
	var b strings.Builder
	for _, u := range ed.snapshot() {
		if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
			b.WriteString(u.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

// fullText is the assistant text an editor receives for tr when nothing is
// lost.
func fullText(t *testing.T, tr trace) string {
	t.Helper()
	var b strings.Builder
	tl := translate.New()
	for _, data := range tr {
		updates, err := feedEvent(tl, data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.MessageChunk {
				b.WriteString(u.Text)
			}
		}
	}
	return b.String()
}

// push sends events on the current stream, as the server does.
func (f *fakeCrush) push(tr trace) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, data := range withRunID(tr, f.runSess, f.lastRunLocked()) {
		f.events <- data
	}
}

func TestDroppedEventStreamKeepsTheTurnAndResubscribes(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		opens.Add(1)
		return backend.open(), nil
	}
	ed := &editor{}
	conn := connectWith(t, open, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.drop() // the server dropped a slow client and keeps running the turn

	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond,
		"the bridge subscribes again")
	require.Eventually(t, func() bool {
		cur := backend.currentSessions()
		return len(cur) == 2 && cur[1] == string(sid)
	}, 2*time.Second, 10*time.Millisecond, "the session is reported again so permission prompts still arrive")
	backend.push(turn[midText:]) // Crush resends whole-message snapshots

	r := awaitPrompt(t, done)
	require.NoError(t, r.err, "the turn survives the drop")
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason, "the turn ends with Crush's stop reason")
	assert.Equal(t, fullText(t, turn), agentText(ed), "no text is lost or sent twice")
	assert.Equal(t, int32(1), opens.Load(), "the workspace is not reopened")
}

func TestTurnThatEndsWhileTheStreamIsDownStillCompletes(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	backend.history = turn // the turn finished on the server during the gap
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.drop()

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason, "the end is read from the stored messages")
	assert.Equal(t, fullText(t, turn), agentText(ed), "the editor receives the rest of the text once")
}

func TestResubscribeIgnoresEarlierTurnsOfAResumedSession(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	sessionID := tr.sessionID(t)
	earlier := trace{ // a finished turn from before the bridge resumed the session
		storedMessage(sessionID, "old-u", "user", `{"type":"text","data":{"text":"hello"}}`),
		storedMessage(sessionID, "old-a", "assistant",
			`{"type":"text","data":{"text":"earlier answer"}},{"type":"finish","data":{"reason":"end_turn"}}`),
	}
	backend.history = slices.Concat(earlier, turn[:midText])
	backend.stored = []crush.Session{{ID: tr.sessionID(t), MessageCount: 2}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)
	sid := acp.SessionId(tr.sessionID(t))
	_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: sid, Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	select {
	case r := <-done:
		require.FailNow(t, "an earlier turn's finish ended the running turn", "result: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	backend.push(turn[midText:])
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.NotContains(t, agentText(ed), "earlier answer", "earlier turns are not replayed")
}

// storedMessage is a message event for a session, with parts given as JSON.
func storedMessage(sessionID, id, role, parts string) []byte {
	return []byte(`{"type":"message","payload":{"type":"updated","payload":{"id":"` + id +
		`","session_id":"` + sessionID + `","role":"` + role + `","parts":[` + parts + `]}}}`)
}

func TestPendingPermissionResentAfterResubscribeIsAskedOnce(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := -1
	for i, data := range tr {
		if bytes.Contains(data, []byte(`"type":"permission_request"`)) {
			ask = i
			break
		}
	}
	require.GreaterOrEqual(t, ask, 0)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	var asks atomic.Int32
	release := make(chan struct{})
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asks.Add(1)
		<-release
		return allow(ctx, r)
	}}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return asks.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	backend.push(tr[ask : ask+1]) // Crush re-delivers the pending request to a client that re-reports its session

	assert.Never(t, func() bool { return asks.Load() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"the editor is asked only once")
	close(release)
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.push(tr[ask+1:])
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Len(t, backend.grants, 1, "the request is answered once")
}

func TestResubscribeReusesTheClientID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var clients []string
	drops := make(chan chan struct{}, 4)
	var opens atomic.Int32
	srv := httptest.NewServer(fakecrush.Handler(fakecrush.Hooks{
		OnOpen: func(string) { opens.Add(1) },
		OnSubscribe: func(clientID string) <-chan struct{} {
			mu.Lock()
			clients = append(clients, clientID)
			mu.Unlock()
			drop := make(chan struct{})
			drops <- drop
			return drop
		},
	}))
	t.Cleanup(srv.Close)
	client := crush.New(srv.URL)
	open := func(ctx context.Context, cwd string) (bridge.Backend, error) { return client.OpenWorkspace(ctx, cwd) }
	conn := connectWith(t, open, &editor{})
	start(t, conn)

	nextDrop := func() chan struct{} {
		select {
		case d := <-drops:
			return d
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the bridge did not subscribe")
			return nil
		}
	}
	close(nextDrop()) // the server drops the stream
	nextDrop()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, clients, 2)
	assert.Equal(t, clients[0], clients[1], "the bridge subscribes again as the same client")
	assert.Equal(t, int32(1), opens.Load(), "no new client is registered")
}

func TestEveryWorkspaceOpenAsksForAnInteractiveAgent(t *testing.T) {
	t.Parallel()
	// Crush after v0.104.0 builds no agent until a client asks, and a server
	// that restarted has forgotten the agent along with the workspace.
	var mu sync.Mutex
	var calls []string
	record := func(c string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, c)
	}
	var forgotten atomic.Bool
	drops := make(chan chan struct{}, 4)
	srv := httptest.NewServer(fakecrush.Handler(fakecrush.Hooks{
		OnOpen: func(string) {
			record("open")
			forgotten.Store(false)
		},
		OnInitAgent: func(interactive bool) {
			if interactive {
				record("init interactive")
			} else {
				record("init headless")
			}
		},
		Forgotten: forgotten.Load,
		OnSubscribe: func(string) <-chan struct{} {
			record("subscribe")
			drop := make(chan struct{})
			drops <- drop
			return drop
		},
	}))
	t.Cleanup(srv.Close)
	client := crush.New(srv.URL)
	open := func(ctx context.Context, cwd string) (bridge.Backend, error) { return client.OpenWorkspace(ctx, cwd) }
	conn := connectWith(t, open, &editor{})
	start(t, conn)

	nextDrop := func() chan struct{} {
		select {
		case d := <-drops:
			return d
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the bridge did not subscribe")
			return nil
		}
	}
	first := nextDrop()
	forgotten.Store(true) // the server restarts
	close(first)
	nextDrop()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{
		"open", "init interactive", "subscribe",
		"open", "init interactive", "subscribe",
	}, calls, "the bridge asks for the agent after the open and after the reopen, before it subscribes")
}

func TestRestartedServerFailsTheTurnAndTheBridgeReconnects(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText]) // the turn never finishes
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		opens.Add(1)
		return backend.open(), nil
	}
	ed := &editor{}
	conn := connectWith(t, open, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	sentBefore := agentText(ed)
	backend.restart()

	require.ErrorContains(t, awaitPrompt(t, done).err, "lost", "the editor learns the turn will not finish")
	require.Eventually(t, func() bool { return opens.Load() == 2 }, 5*time.Second, 10*time.Millisecond,
		"the bridge reopens the workspace")
	require.Eventually(t, func() bool {
		cur := backend.currentSessions()
		return len(cur) == 2 && cur[1] == string(sid)
	}, 2*time.Second, 10*time.Millisecond, "the session is reported again so permission prompts still arrive")

	backend.script = turn[midText:] // the server resends the rest of the same message
	resp := prompt(t, conn, sid, "go on")
	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason, "the next prompt works")
	require.True(t, strings.HasPrefix(agentText(ed), sentBefore))
	require.NotContains(t, agentText(ed)[len(sentBefore):], sentBefore[:min(40, len(sentBefore))],
		"text already delivered is not sent again")
}

func TestServerGoneForGoodEndsTheTurnAndIsLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			return nil, errors.New("dial unix /run/user/1000/crush-1000.sock: connect: no such file or directory")
		}
		return backend, nil
	}
	logs := &logCapture{}
	ed := &editor{}
	conn := connectWith(t, open, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.kill()

	require.ErrorContains(t, awaitPrompt(t, done).err, "lost")
	rec := logs.await(t, "crush reconnect failed")
	require.Equal(t, "WARN", rec["level"])
	require.Equal(t, "/work/proj", rec["cwd"])
	require.Contains(t, rec["error"], "no such file")
}

func TestPromptDuringAReconnectWaitsForIt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			time.Sleep(200 * time.Millisecond) // a shared server restarting
		}
		return backend.open(), nil
	}
	ed := &editor{}
	conn := connectWith(t, open, ed)
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart()
	require.ErrorContains(t, awaitPrompt(t, done).err, "lost")

	backend.script = turn[midText:]
	resp := prompt(t, conn, sid, "go on")

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason, "the prompt waited for the reconnect instead of failing")
	require.Equal(t, int32(2), opens.Load())
}

func TestCatchUpBeforeThePromptIsStoredIgnoresTheEarlierTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	sessionID := tr.sessionID(t)
	backend := newFakeCrush(sessionID, turn)
	backend.history = trace{ // only the finished turn from before the resume is stored
		storedMessage(sessionID, "old-u", "user", `{"type":"text","data":{"text":"hello"}}`),
		storedMessage(sessionID, "old-a", "assistant",
			`{"type":"text","data":{"text":"earlier answer"}},{"type":"finish","data":{"reason":"end_turn"}}`),
	}
	backend.stored = []crush.Session{{ID: sessionID, MessageCount: 2}}
	entered := make(chan struct{})
	release := make(chan struct{})
	backend.beforePrompt = func() {
		close(entered)
		<-release
	}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)
	sid := acp.SessionId(sessionID)
	_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: sid, Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)

	done := promptAsync(t, conn, sid, tcpPrompt)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the prompt did not reach crush")
	}
	reads := backend.messageReads.Load()
	backend.drop() // the stream drops before Crush stores the new user message
	require.Eventually(t, func() bool { return backend.messageReads.Load() > reads }, 5*time.Second, 10*time.Millisecond,
		"the bridge resubscribes and reads the stored messages")
	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"the earlier turn's finish does not end the prompt")
	close(release)

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, fullText(t, turn), agentText(ed), "the prompt shows its own turn and not the earlier one")
}

func TestPromptDuringAResubscribeWaitsForIt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn)
	pinging := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.onPing = func() {
		once.Do(func() { close(pinging) })
		<-release
	}
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	backend.drop()
	select {
	case <-pinging:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the bridge did not check the server")
	}
	done := promptAsync(t, conn, sid, tcpPrompt)
	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"the prompt waits while the bridge resubscribes")
	close(release)

	r := awaitPrompt(t, done)
	require.NoError(t, r.err, "the prompt reaches crush once the stream is back")
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
}

func TestPromptWhileTheServerIsCheckedWaitsForTheReconnect(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn)
	pinging := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.onPing = func() {
		once.Do(func() { close(pinging) })
		<-release
	}
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		opens.Add(1)
		return backend.open(), nil
	}
	conn := connectWith(t, open, &editor{})
	sid := start(t, conn)

	backend.kill()
	select {
	case <-pinging:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the bridge did not check the server")
	}
	done := promptAsync(t, conn, sid, tcpPrompt)
	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"the prompt waits while the bridge checks the server")
	close(release) // the check fails, so the bridge reopens the workspace

	r := awaitPrompt(t, done)
	require.NoError(t, r.err, "the prompt reaches the reopened workspace")
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, int32(2), opens.Load())
}

// The prompt's run ends while the stream is down and a subagent's report turn
// starts after it. Stored messages hold no run_complete, so catch-up ends the
// prompt's own run on its last message. The report turn belongs to the held
// prompt (ADR 15): catch-up shows it, Crush's is_busy says it is still
// running, and the prompt answers when it ends.
func TestRunThatEndsWhileTheStreamIsDownIsHeldThroughTheNextRun(t *testing.T) {
	t.Parallel()
	const sid = "sess-1"
	user := storedMessage(sid, "u-1", "user", `{"type":"text","data":{"text":"hi"}}`)
	backend := newFakeCrush(sid, trace{user, assistantText(sid, "a-1", "par", "")})
	backend.history = trace{
		user,
		assistantText(sid, "a-1", "partial answer", "end_turn"),
		storedMessage(sid, "r-1", "user", `{"type":"sub_agent_report","data":{"output":"done"}}`),
		assistantText(sid, "r-2", "report turn", ""),
	}
	backend.busy = map[string]bool{sid: true}
	ed := &editor{}
	conn := connect(t, backend, ed)
	acpSID := start(t, conn)

	done := promptAsync(t, conn, acpSID, "hi")
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	reads := backend.messageReads.Load()
	backend.drop()
	require.Eventually(t, func() bool { return agentText(ed) == "partial answerreport turn" }, 5*time.Second, 10*time.Millisecond,
		"catch-up shows the report turn: %q", agentText(ed))
	require.Greater(t, backend.messageReads.Load(), reads)

	assert.Never(t, func() bool { return len(done) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"the report turn still runs")
	backend.mu.Lock()
	backend.busy = nil
	backend.mu.Unlock()
	backend.push(trace{assistantText(sid, "r-2", "report turn", "end_turn"), runCompleteEvent(sid, "r-2", "")})

	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Equal(t, "partial answerreport turn", agentText(ed))
	assert.Empty(t, userChunks(ed))
}

// A finish in the stored messages that is not the end of the prompt's run,
// such as a report turn's that the prompt was queued behind, does not end it.
func TestCatchUpDoesNotEndThePromptOnAnEarlierRunsFinish(t *testing.T) {
	t.Parallel()
	const sid = "sess-1"
	backend := newFakeCrush(sid, trace{assistantText(sid, "r-2", "repo", "")})
	backend.history = trace{
		storedMessage(sid, "r-1", "user", `{"type":"sub_agent_report","data":{"output":"done"}}`),
		assistantText(sid, "r-2", "report turn", "end_turn"),
	}
	ed := &editor{}
	conn := connect(t, backend, ed)
	acpSID := start(t, conn)

	done := promptAsync(t, conn, acpSID, "hi")
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	reads := backend.messageReads.Load()
	backend.drop()
	require.Eventually(t, func() bool { return backend.messageReads.Load() > reads }, 5*time.Second, 10*time.Millisecond)

	assert.Never(t, func() bool { return len(done) > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"the prompt is still queued behind the report turn")
	backend.push(trace{
		storedMessage(sid, "u-1", "user", `{"type":"text","data":{"text":"hi"}}`),
		assistantText(sid, "a-1", "answer", "end_turn"),
		runCompleteEvent(sid, "a-1", ""),
	})
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
	assert.Empty(t, userChunks(ed))
}

// permissionAskIndex is the index of the trace's first permission_request.
func permissionAskIndex(t *testing.T, tr trace) int {
	t.Helper()
	for i, data := range tr {
		if bytes.Contains(data, []byte(`"type":"permission_request"`)) {
			return i
		}
	}
	require.FailNow(t, "the trace has no permission request")
	return -1
}

func (f *fakeCrush) attempts() []crush.Action {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.grantAttempts)
}

// A grant that fails is sent again with the same answer, a few times, and the
// editor is asked once: it has decided, and a failed call may have landed.
func TestFailedGrantIsSentAgainWithTheSameAnswerAndTheEditorIsAskedOnce(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	var asks atomic.Int32
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asks.Add(1)
		return allow(ctx, r)
	}}
	conn, rec := diagServe(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 50 * time.Millisecond }))
	sid := start(t, conn)

	_ = promptAsync(t, conn, sid, "run it")
	awaitSpanEnd(t, rec, "permission")

	assert.Equal(t, []string{"error"}, permissionStatuses(rec), "the span of a grant that never lands ends in error")
	assert.Equal(t, []crush.Action{crush.Allow, crush.Allow, crush.Allow}, backend.attempts(), "the same answer, three times")
	assert.Equal(t, int32(1), asks.Load(), "the editor is asked once")
	assert.NotContains(t, agentText(ed), "Asking again")
}

// A user who rejected is asked once however the grant fares.
func TestRejectedPermissionWhoseGrantFailsIsAskedOnce(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantErr = errors.New("connection reset")
	var asks atomic.Int32
	ed := &editor{onPermission: func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asks.Add(1)
		return choose(acp.PermissionOptionKindRejectOnce)(context.Background(), r)
	}}
	conn, rec := diagServe(t, backend, ed)
	sid := start(t, conn)

	_ = promptAsync(t, conn, sid, "run it")
	awaitSpanEnd(t, rec, "permission")

	assert.Equal(t, []crush.Action{crush.Deny, crush.Deny, crush.Deny}, backend.attempts())
	assert.Equal(t, int32(1), asks.Load())
}

// A request Crush delivers again while the first answer is on its way is a
// duplicate and is not asked. If the answer then never lands, that re-delivery
// is honoured: the editor is told why and asked once more.
func TestPermissionRedeliveredDuringTheGrantWaitIsAskedOnceMoreWhenTheGrantNeverLands(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	var asks atomic.Int32
	var textAtSecondAsk atomic.Value
	ed := &editor{}
	ed.onPermission = func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		if asks.Add(1) == 2 {
			textAtSecondAsk.Store(agentText(ed))
		}
		return allow(ctx, r)
	}
	conn := connect(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 100 * time.Millisecond }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	require.Eventually(t, func() bool { return backend.grantBlocked.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	backend.push(tr[ask : ask+1]) // the stream dropped and came back inside the wait: a duplicate
	assert.Never(t, func() bool { return asks.Load() > 1 }, 50*time.Millisecond, 10*time.Millisecond, "a duplicate is not asked")
	require.Eventually(t, func() bool { return backend.grantBlocked.Load() == 3 }, 2*time.Second, 5*time.Millisecond, "every retry failed")
	backend.grantBlocks.Store(false)

	require.Eventually(t, func() bool { return asks.Load() == 2 }, 2*time.Second, 10*time.Millisecond, "asked once more")
	text, _ := textAtSecondAsk.Load().(string)
	assert.Contains(t, text, "bash", "the message naming the tool came first")
	assert.True(t, strings.HasPrefix(text, "\n\n"), "and starts on a line of its own")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.push(tr[ask+1:])
	require.NoError(t, awaitPrompt(t, done).err)
	assert.Equal(t, int32(2), asks.Load())
}

// When every attempt is used up and Crush delivers the request again later,
// after a reconnect, the editor is told why and asked again.
func TestPermissionWhoseGrantNeverLandedIsAskedAgainWhenCrushDeliversItAgain(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	backend.grantBlocks.Store(true)
	var asks atomic.Int32
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asks.Add(1)
		return allow(ctx, r)
	}}
	conn, rec := diagServe(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 50 * time.Millisecond }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")
	awaitSpanEnd(t, rec, "permission")
	assert.Equal(t, int32(1), asks.Load())
	assert.Empty(t, agentText(ed), "nothing is said until the request comes again")

	backend.grantBlocks.Store(false)
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	backend.push(tr[ask : ask+1])

	require.Eventually(t, func() bool { return asks.Load() == 2 }, 2*time.Second, 10*time.Millisecond, "the editor is asked again")
	assert.Equal(t, 1, strings.Count(agentText(ed), "Asking again"))
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 2*time.Second, 10*time.Millisecond)
	backend.push(tr[ask+1:])
	require.NoError(t, awaitPrompt(t, done).err)
}

// The grant wait starts when the editor answers: an editor that takes longer
// than the wait to decide is granted normally, and sees no repeat.
func TestPermissionTheEditorHoldsPastTheGrantWaitIsGrantedNormally(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	ask := permissionAskIndex(t, tr)
	backend := newFakeCrush(tr.sessionID(t), tr[:ask+1])
	var asks atomic.Int32
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		asks.Add(1)
		time.Sleep(300 * time.Millisecond) // three times the wait
		return allow(ctx, r)
	}}
	conn := connect(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.GrantWait = 100 * time.Millisecond }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "run it")

	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.grants) == 1
	}, 3*time.Second, 10*time.Millisecond, "the answer reached Crush")
	backend.push(tr[ask+1:])
	require.NoError(t, awaitPrompt(t, done).err)
	assert.Equal(t, int32(1), asks.Load())
	assert.NotContains(t, agentText(ed), "Asking again")
}

// permissionStatuses is the end status of each permission span in rec.
func permissionStatuses(rec *diagtest.Capture) []string {
	ops := map[string]bool{}
	for _, r := range rec.Records() {
		if r.Msg() == "span.start" && r.String("op") == "permission" {
			ops[r.String("span_id")] = true
		}
	}
	var out []string
	for _, r := range rec.Records() {
		if r.Msg() == "span.end" && ops[r.String("span_id")] {
			out = append(out, r.String("status"))
		}
	}
	return out
}

// Crush that comes back as a version the bridge does not support will not
// change by waiting: the bridge stops reconnecting, says so once, and fails the
// directory's requests at once, naming the versions.
func TestReconnectStopsWhenCrushComesBackUnsupported(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			return nil, fmt.Errorf("%w: the server runs Crush v0.104.0; the bridge needs v0.105.0 or later", crush.ErrUnsupportedVersion)
		}
		return backend.open(), nil
	}
	logs := &logCapture{}
	ed := &editor{}
	conn := connectWith(t, open, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart() // the server restarted, and now runs an older Crush
	require.ErrorContains(t, awaitPrompt(t, done).err, "lost")
	logs.await(t, "crush came back as an unsupported version; not reconnecting")

	began := time.Now()
	r := awaitPrompt(t, promptAsync(t, conn, sid, "go on"))
	require.Error(t, r.err)
	assert.Contains(t, r.err.Error(), "v0.104.0")
	assert.Contains(t, r.err.Error(), "v0.105.0")
	assert.Contains(t, r.err.Error(), "restart")
	_, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.ErrorContains(t, err, "v0.105.0")
	assert.Less(t, time.Since(began), time.Second, "both fail at once")

	settled := opens.Load()
	time.Sleep(300 * time.Millisecond) // an absence over time: many reconnect delays at shortTiming pass with no further attempt
	assert.Equal(t, settled, opens.Load(), "no further attempts")
	assert.Equal(t, 1, logs.count(t, "crush came back as an unsupported version; not reconnecting"), "one error")
}

// A Crush that accepts the reconnect and then stalls on SetCurrentSession does
// not hold the directory for ever: the post-reconnect catch-up is bounded, and
// when it expires the waiting prompt reaches Crush and the new stream's events
// reach the editor. The sessions it did not reach are logged.
func TestStalledCatchUpAfterReconnectDoesNotHoldPromptsOrTheStream(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	gated := newGatedCrush(backend)
	gated.withContext = true
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			backend.open()    // the server knows the workspace again
			return gated, nil // and its SetCurrentSession never answers
		}
		return backend.open(), nil
	}
	logs := &logCapture{}
	ed := &editor{}
	var agent atomic.Pointer[bridge.Agent]
	conn := connectWith(t, open, ed, bridge.WithLogger(logs.logger()), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }),
		withTiming(func(tm *bridge.Timing) { tm.CatchUpWait = 200 * time.Millisecond }))
	sid := start(t, conn)
	first := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart()
	require.ErrorContains(t, awaitPrompt(t, first).err, "lost")
	receive(t, gated.setting, "SetCurrentSession was never called after the reconnect")

	began := time.Now()
	second := promptAsync(t, conn, sid, "go on")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 2
	}, 3*time.Second, 10*time.Millisecond, "the waiting prompt never reached Crush")
	assert.Less(t, time.Since(began), time.Second, "it waited for the bound, not for ever")

	title := syncMarker + "after-reconnect"
	arrived := ed.expectMarker(title)
	marker, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{
		"type": "updated", "payload": map[string]any{"id": tr.sessionID(t), "title": title, "message_count": 2},
	}})
	require.NoError(t, err)
	backend.push(trace{marker}) // an event of the new stream
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "events of the new stream never reached the editor")
	}
	rec := logs.await(t, "sessions not all reached after the reconnect")
	assert.Contains(t, fmt.Sprint(rec["not_reported"]), tr.sessionID(t))
	assert.True(t, agent.Load().SessionStale(tr.sessionID(t)), "the session the catch-up did not reach stays stale")
	_ = second
}

// A session whose stream dropped is stale until it has caught up: once the
// resubscribe has read the sessions from Crush again it is not.
func TestSessionIsNotStaleOnceTheResubscribeCaughtItUp(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), nil)
	backend.stored = []crush.Session{{ID: tr.sessionID(t), MessageCount: 2}}
	var agent atomic.Pointer[bridge.Agent]
	conn := connect(t, backend, &editor{}, bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	sid := start(t, conn)

	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool { return !agent.Load().SessionStale(string(sid)) }, 2*time.Second, 10*time.Millisecond)
}

// When the resubscribe cannot read the sessions, they stay stale: what they
// show may be behind Crush.
func TestSessionStaysStaleWhenTheResubscribeCouldNotCatchItUp(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), nil)
	var agent atomic.Pointer[bridge.Agent]
	conn := connect(t, backend, &editor{}, bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	sid := start(t, conn)

	backend.fail("sessions", errors.New("listing failed"))
	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	assert.Never(t, func() bool { return !agent.Load().SessionStale(string(sid)) }, 300*time.Millisecond, 10*time.Millisecond)
}

// A session the reconnect could not report to Crush stays stale even though
// the listing succeeded; the sessions it did report are caught up.
func TestOnlyTheReportedSessionsAreCaughtUpAfterTheReconnect(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-a", nil)
	backend.ids = []string{"sess-a", "sess-b"}
	var agent atomic.Pointer[bridge.Agent]
	logs := &logCapture{}
	open := func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }
	conn := connectWith(t, open, &editor{}, bridge.WithLogger(logs.logger()), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	a, b := start(t, conn), start(t, conn)
	require.NotEqual(t, a, b)

	backend.mu.Lock()
	backend.currentErrFor = map[string]error{string(b): errors.New("not reported")}
	backend.mu.Unlock()
	backend.restart()
	rec := logs.await(t, "sessions not all reached after the reconnect")

	assert.Equal(t, "["+string(b)+"]", fmt.Sprint(rec["not_reported"]))
	assert.False(t, agent.Load().SessionStale(string(a)), "the reported session is caught up")
	assert.True(t, agent.Load().SessionStale(string(b)), "the session Crush was not told about stays stale")
}

// The same when the listing of the sessions stalls rather than the report of
// them: the bound expires, the prompt goes on, and the warning says the
// catch-up did not finish although no session went unreported.
func TestStalledListingAfterReconnectDoesNotHoldPromptsOrTheStream(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	gated := newGatedCrush(backend)
	gated.withContext = true
	close(gated.settable) // every session is reported; only the listing stalls
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		if opens.Add(1) > 1 {
			backend.open()    // the server knows the workspace again
			return gated, nil // and its SetCurrentSession never answers
		}
		return backend.open(), nil
	}
	logs := &logCapture{}
	ed := &editor{}
	conn := connectWith(t, open, ed, bridge.WithLogger(logs.logger()),
		withTiming(func(tm *bridge.Timing) { tm.CatchUpWait = 200 * time.Millisecond }))
	sid := start(t, conn)
	first := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart()
	require.ErrorContains(t, awaitPrompt(t, first).err, "lost")
	receive(t, gated.listing, "the sessions were never listed after the reconnect")

	began := time.Now()
	second := promptAsync(t, conn, sid, "go on")
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 2
	}, 3*time.Second, 10*time.Millisecond, "the waiting prompt never reached Crush")
	assert.Less(t, time.Since(began), time.Second, "it waited for the bound, not for ever")

	title := syncMarker + "after-reconnect"
	arrived := ed.expectMarker(title)
	marker, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{
		"type": "updated", "payload": map[string]any{"id": tr.sessionID(t), "title": title, "message_count": 2},
	}})
	require.NoError(t, err)
	backend.push(trace{marker}) // an event of the new stream
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "events of the new stream never reached the editor")
	}
	rec := logs.await(t, "sessions not all reached after the reconnect")
	assert.Empty(t, rec["not_reported"], "every session was reported")
	assert.Equal(t, false, rec["caught_up"], "the listing did not finish")
	_ = second
}

// A prompt already waiting for the reconnect when it ends on an unsupported
// version fails naming the versions; it does not go on to the old Crush.
func TestWaitingPromptFailsWhenTheReconnectEndsUnsupported(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var opens atomic.Int32
	open := func(ctx context.Context, _ string) (bridge.Backend, error) {
		switch opens.Add(1) {
		case 1:
			return backend.open(), nil
		case 2:
			select { // a temporary failure, after the prompt is already waiting
			case <-time.After(400 * time.Millisecond):
			case <-ctx.Done():
			}
			return nil, errors.New("connection refused")
		}
		return nil, fmt.Errorf("%w: the server runs Crush v0.104.0; the bridge needs v0.105.0 or later", crush.ErrUnsupportedVersion)
	}
	ed := &editor{}
	conn := connectWith(t, open, ed, withTiming(func(tm *bridge.Timing) { tm.ReconnectWait = 5 * time.Second }))
	sid := start(t, conn)
	first := promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)
	backend.restart()
	require.ErrorContains(t, awaitPrompt(t, first).err, "lost")

	r := awaitPrompt(t, promptAsync(t, conn, sid, "go on"))

	require.Error(t, r.err)
	assert.Contains(t, r.err.Error(), "v0.104.0")
	assert.Contains(t, r.err.Error(), "v0.105.0")
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Len(t, backend.prompts, 1, "the second prompt never reached Crush")
}

// The same when the event stream drops and the server still serves the
// workspace: Crush may not re-deliver a session's pending permissions until it
// has been reported, so that session stays stale.
func TestOnlyTheReportedSessionsAreCaughtUpAfterTheResubscribe(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-a", nil)
	backend.ids = []string{"sess-a", "sess-b"}
	var agent atomic.Pointer[bridge.Agent]
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	a, b := start(t, conn), start(t, conn)
	require.NotEqual(t, a, b)

	backend.mu.Lock()
	backend.currentErrFor = map[string]error{string(b): errors.New("not reported")}
	backend.mu.Unlock()
	backend.drop()
	logs.await(t, "crush event stream resumed")

	assert.False(t, agent.Load().SessionStale(string(a)), "the reported session is caught up")
	assert.True(t, agent.Load().SessionStale(string(b)), "the session Crush was not told about stays stale")
}

// A running prompt whose stored messages the resubscribe could not read is
// behind Crush: its session stays stale.
func TestSessionWithARunningPromptStaysStaleWhenItsMessagesCouldNotBeRead(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn[:midText])
	var agent atomic.Pointer[bridge.Agent]
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()), bridge.WithAgent(func(a *bridge.Agent) { agent.Store(a) }))
	sid := start(t, conn)
	_ = promptAsync(t, conn, sid, tcpPrompt)
	require.Eventually(t, func() bool { return agentText(ed) != "" }, 2*time.Second, 10*time.Millisecond)

	backend.fail("messages", errors.New("messages failed"))
	backend.drop()
	logs.await(t, "crush event stream resumed")

	assert.True(t, agent.Load().SessionStale(string(sid)), "its turn was not caught up")
}

// pinOf is the selection Crush holds for a session, and whether it holds one.
func (f *fakeCrush) pinOf(id string) (crush.SelectedModel, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sel, ok := f.pins[id]
	return sel, ok
}

// setModelCalls is the number of SetSessionModel calls so far.
func (f *fakeCrush) setModelCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.setModels)
}

// unoffer drops a model from those Crush offers, as a provider that lost its
// credentials across a restart does.
func (f *fakeCrush) unoffer(provider, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models.Available = slices.DeleteFunc(f.models.Available, func(m crush.Model) bool {
		return m.Provider == provider && m.ID == id
	})
}

// awaitModelUpdate waits for the session's first config_option_update and
// returns the model it shows.
func awaitModelUpdate(t *testing.T, ed *editor, sid acp.SessionId) acp.SessionConfigValueId {
	t.Helper()
	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[sid]) > 0 },
		5*time.Second, 10*time.Millisecond, "the editor is told the session's options")
	return modelOption(t, ed.configOptionUpdates()[sid][0]).CurrentValue
}

func TestReconnectRestoresTheSessionsModelPin(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := openSessionWithCaps(t, conn, acp.ClientCapabilities{}).SessionId
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	_, err = setThoughtLevel(t, conn, sid, "on")
	require.NoError(t, err)
	want, ok := backend.pinOf(string(sid))
	require.True(t, ok)
	require.True(t, want.Think, "the pin carries the session's reasoning")

	backend.restart() // Crush forgets the pin

	require.Eventually(t, func() bool {
		got, ok := backend.pinOf(string(sid))
		return ok && assert.ObjectsAreEqual(want, got)
	}, 5*time.Second, 10*time.Millisecond, "the bridge pins the session again, reasoning included")
	reported(t, backend, sid)
	assert.Equal(t, 3, backend.setModelCalls(), "the pin is restored once")
	syncEditor(t, backend, ed, sid)
	assert.Empty(t, ed.configOptionUpdates(), "the session's options did not change, so the editor is not told")
}

// syncEditor waits until the editor has every update the bridge queued for
// sid so far, by sending an event of the new stream behind them.
func syncEditor(t *testing.T, backend *fakeCrush, ed *editor, sid acp.SessionId) {
	t.Helper()
	title := syncMarker + string(sid)
	arrived := ed.expectMarker(title)
	marker, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{
		"type": "updated", "payload": map[string]any{"id": string(sid), "title": title},
	}})
	require.NoError(t, err)
	backend.push(trace{marker})
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the editor did not receive the marker")
	}
}

func TestPinOfAModelNoLongerOfferedKeepsCrushsChoiceAfterTheReconnect(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	prompt(t, conn, sid, bashPrompt)
	awaitUsage(t, ed, 3)
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	require.Equal(t, int64(200_000), awaitUsage(t, ed, 4)[3].Size)

	backend.unoffer("anthropic", "claude-sonnet-4-6")
	backend.restart()

	assert.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), awaitModelUpdate(t, ed, sid),
		"the editor is shown the model Crush runs the session on")
	got := awaitUsage(t, ed, 5)
	assert.Equal(t, int64(1_000_000), got[len(got)-1].Size, "usage is reported against that model's window")
	_, pinned := backend.pinOf(string(sid))
	assert.False(t, pinned, "the bridge does not pin a model Crush no longer offers")
	assert.Equal(t, 1, backend.setModelCalls())

	backend.restart()
	resubscribed(t, backend, 3)
	assert.Equal(t, 1, backend.setModelCalls(), "a dropped pin is not restored by a later reconnect")
}

func TestRefusedPinKeepsCrushsChoiceAfterTheReconnect(t *testing.T) {
	t.Parallel()
	backend := withModels(newFakeCrush("sess-1", nil))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := openSession(t, conn).SessionId
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)

	backend.mu.Lock()
	backend.setModelErr = errors.New("model cannot be built")
	backend.mu.Unlock()
	backend.restart()

	assert.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), awaitModelUpdate(t, ed, sid),
		"the reconnect goes on, and the editor is shown the model Crush runs the session on")
	reported(t, backend, sid)
}

// reported waits until the reconnect has reported sid to Crush again, which it
// does after it restores the pins.
func reported(t *testing.T, backend *fakeCrush, sid acp.SessionId) {
	t.Helper()
	require.Eventually(t, func() bool {
		cur := backend.currentSessions()
		return len(cur) == 2 && cur[1] == string(sid)
	}, 5*time.Second, 10*time.Millisecond, "the reconnect goes on to report the session")
}

func TestPinTheReconnectCouldNotRestoreInTimeIsRestoredBeforeTheNextPrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := withModels(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()),
		withTiming(func(tm *bridge.Timing) { tm.CatchUpWait = 200 * time.Millisecond }))
	sid := start(t, conn)
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	want, ok := backend.pinOf(string(sid))
	require.True(t, ok)

	backend.mu.Lock()
	backend.setModelStall = make(chan struct{}) // Crush does not answer the pin in time
	backend.mu.Unlock()
	backend.restart()
	logs.await(t, "model pin not restored in time; the next prompt restores it")
	_, pinned := backend.pinOf(string(sid))
	require.False(t, pinned)

	var atPrompt atomic.Pointer[crush.SelectedModel]
	backend.mu.Lock()
	backend.setModelStall = nil
	backend.beforePrompt = func() {
		if got, ok := backend.pinOf(string(sid)); ok {
			atPrompt.Store(&got)
		}
	}
	backend.mu.Unlock()
	resp := prompt(t, conn, sid, tcpPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	require.NotNil(t, atPrompt.Load(), "the pin is restored before the prompt reaches Crush")
	assert.Equal(t, want, *atPrompt.Load())
	assert.Empty(t, ed.configOptionUpdates(), "the editor already shows the pinned model")
}

func TestReconnectRestoresAPinAnotherClientSetOnceTheBridgeHasSeenIt(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	backend.ids = []string{"sess-1", "sess-2"}
	ed := &editor{}
	conn := connect(t, backend, ed)
	first := openSession(t, conn).SessionId
	second := newSession(t, conn, "/work/proj")
	_, err := setModel(t, conn, second, "openai/gpt-4o")
	require.NoError(t, err)
	pinElsewhere(backend, second) // another Crush client pins it
	require.NoError(t, setMode(t, conn, first, "plan"))
	require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[second]) == 1 }, 2*time.Second, 10*time.Millisecond,
		"the bridge reads the other client's pin")
	want, _ := backend.pinOf(string(second))

	backend.restart()

	require.Eventually(t, func() bool {
		got, ok := backend.pinOf(string(second))
		return ok && assert.ObjectsAreEqual(want, got)
	}, 5*time.Second, 10*time.Millisecond, "the reconnect restores the pin the bridge last saw, not its own older one")
}

func TestReconnectToTheWorkspaceCrushStillHoldsLeavesItsPinsAlone(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("sess-1", nil))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := openSession(t, conn).SessionId
	_, err := setModel(t, conn, sid, "openai/gpt-4o")
	require.NoError(t, err)
	pinElsewhere(backend, sid) // another client pins it; the bridge has not read it
	want, _ := backend.pinOf(string(sid))

	backend.kill() // the stream ends, and Crush keeps the workspace and its pins

	logs.await(t, "model pins restored after the reconnect")
	got, ok := backend.pinOf(string(sid))
	require.True(t, ok)
	assert.Equal(t, want, got, "the other client's pin stands")
	assert.Equal(t, 1, backend.setModelCalls(), "nothing is pinned again")
}

func TestPinCrushDidNotAnswerIsRestoredBeforeTheNextPrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := withModels(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	want, _ := backend.pinOf(string(sid))

	backend.mu.Lock()
	backend.setModelErr = errors.New("connection reset by peer")
	backend.sessionModelErr = errors.New("connection refused")
	backend.mu.Unlock()
	backend.restart()
	logs.await(t, "model pin not restored: crush did not answer; the next prompt restores it")

	backend.mu.Lock()
	backend.setModelErr, backend.sessionModelErr = nil, nil
	backend.mu.Unlock()
	resp := prompt(t, conn, sid, tcpPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	got, ok := backend.pinOf(string(sid))
	require.True(t, ok, "the pin is restored before the prompt")
	assert.Equal(t, want, got)
}

func TestPinWhoseCallTimedOutIsRestoredBeforeTheNextPrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := withModels(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	want, _ := backend.pinOf(string(sid))

	backend.mu.Lock()
	backend.setModelErr = fmt.Errorf("crush did not answer within 30s: %w", context.DeadlineExceeded)
	backend.mu.Unlock()
	backend.restart()
	logs.await(t, "model pin not restored in time; the next prompt restores it")

	backend.mu.Lock()
	backend.setModelErr = nil
	backend.mu.Unlock()
	resp := prompt(t, conn, sid, tcpPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	got, ok := backend.pinOf(string(sid))
	require.True(t, ok, "a call that timed out did not refuse the pin")
	assert.Equal(t, want, got)
}

func TestDroppedPinWhoseSessionCouldNotBeReadIsShownBeforeTheNextPrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := withModels(newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn")))
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)
	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)

	backend.unoffer("anthropic", "claude-sonnet-4-6")
	backend.mu.Lock()
	backend.sessionModelErr = errors.New("connection refused")
	backend.mu.Unlock()
	backend.restart()
	logs.await(t, "model pin not restored: crush no longer offers the model")
	logs.await(t, "model pins restored after the reconnect")
	require.Empty(t, ed.configOptionUpdates(), "the session could not be read, so the editor has nothing new")

	backend.mu.Lock()
	backend.sessionModelErr = nil
	backend.mu.Unlock()
	resp := prompt(t, conn, sid, tcpPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	assert.Equal(t, acp.SessionConfigValueId("vertexai/gemini-4-hydrogen"), awaitModelUpdate(t, ed, sid),
		"the editor is shown the model Crush runs the session on")
	_, pinned := backend.pinOf(string(sid))
	assert.False(t, pinned, "a dropped pin is not applied again")
}
