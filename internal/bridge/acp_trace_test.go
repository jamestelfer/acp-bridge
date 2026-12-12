package bridge_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// rawBridge is a bridge whose ACP lines the test writes and reads itself, with
// its diagnostics captured.
type rawBridge struct {
	t     *testing.T
	in    *io.PipeWriter
	lines chan string
	// commands receives the available_commands_update lines, which follow a
	// session's response at no fixed point among the other lines.
	commands chan string
	rec      *diagtest.Capture
	done     chan struct{}
	replies  *replyHold

	events eventCounter
}

// replyHold is the bridge's stdout. It can keep the write of one response from
// returning once the editor has the line, so the editor acts on the response
// before the bridge knows it was written.
type replyHold struct {
	w io.Writer

	mu      sync.Mutex
	id      string // the id member of the response to hold, as written; empty for none
	written chan struct{}
	release chan struct{}
}

func (h *replyHold) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	h.mu.Lock()
	id, written, release := h.id, h.written, h.release
	held := id != "" && bytes.Contains(p, []byte(id)) && !bytes.Contains(p, []byte(`"method"`))
	if held {
		h.id = ""
	}
	h.mu.Unlock()
	if held {
		close(written)
		<-release
	}
	return n, err
}

// holdReply holds the write of the response to request id after the editor has
// it. written is closed then, and nothing more reaches the editor until release
// is called.
func (r *rawBridge) holdReply(id int) (written <-chan struct{}, release func()) {
	h := r.replies
	h.mu.Lock()
	defer h.mu.Unlock()
	h.id = fmt.Sprintf(`"id":%d,`, id)
	h.written, h.release = make(chan struct{}), make(chan struct{})
	gate := h.release
	release = sync.OnceFunc(func() { close(gate) })
	r.t.Cleanup(release) // before the bridge's own clean-up, which waits for the write
	return h.written, release
}

// eventsProcessed waits until the bridge has handled n Crush events in all,
// and the updates they made are queued behind it.
func (r *rawBridge) eventsProcessed(n int) {
	r.t.Helper()
	require.Eventually(r.t, func() bool { return r.events.n.Load() >= int64(n) }, 5*time.Second, time.Millisecond,
		"the bridge handled %d of %d events", r.events.n.Load(), n)
}

func startRaw(t *testing.T, backend *fakeCrush, opts ...bridge.Option) *rawBridge {
	t.Helper()
	return startRawWith(t, func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }, opts...)
}

// startRawWith is startRaw for any opener.
func startRawWith(t *testing.T, open bridge.Opener, opts ...bridge.Option) *rawBridge {
	t.Helper()
	base, rec := diagtest.NewUnchecked(t)
	ctx, cancel := context.WithCancel(base)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &rawBridge{
		t: t, in: inW, lines: make(chan string, 1024), commands: make(chan string, 1024), rec: rec, done: make(chan struct{}),
		replies: &replyHold{w: outW},
	}
	go func() {
		defer close(r.done)
		_ = bridge.Serve(ctx, open, inR, r.replies, append([]bridge.Option{bridge.WithLogger(diag.LoggerFrom(base)), bridge.WithTiming(shortTiming), r.events.option()}, opts...)...)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
		for sc.Scan() {
			if strings.Contains(sc.Text(), `"available_commands_update"`) {
				r.commands <- sc.Text()
				continue
			}
			r.lines <- sc.Text()
		}
		close(r.lines)
	}()
	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
		<-r.done
	})
	return r
}

func (r *rawBridge) send(line string) {
	r.t.Helper()
	_, err := io.WriteString(r.in, line+"\n")
	require.NoError(r.t, err)
}

func (r *rawBridge) next() string {
	r.t.Helper()
	return r.nextWithin(5 * time.Second)
}

func (r *rawBridge) nextWithin(d time.Duration) string {
	r.t.Helper()
	select {
	case line, ok := <-r.lines:
		require.True(r.t, ok, "stdout closed")
		return line
	case <-time.After(d):
		require.FailNow(r.t, "no line on stdout")
		return ""
	}
}

// span returns the start and end records of the span of op whose rpc.method is
// method, waiting for the end.
func spanOf(t *testing.T, rec *diagtest.Capture, op, method string) (start, end diagtest.Record) {
	t.Helper()
	require.Eventually(t, func() bool {
		start, end = nil, nil
		for _, r := range rec.Find("span.start") {
			if r.String("op") == op && r.String("rpc.method") == method {
				start = r
			}
		}
		if start == nil {
			return false
		}
		for _, r := range rec.Find("span.end") {
			if r.String("span_id") == start.String("span_id") {
				end = r
			}
		}
		return end != nil
	}, 3*time.Second, 5*time.Millisecond, "no ended %s span for %s", op, method)
	return start, end
}

// wireOn returns the ACP wire records of a span in one direction.
func wireOn(rec *diagtest.Capture, spanID, direction string) []diagtest.Record {
	var out []diagtest.Record
	for _, r := range rec.Find("wire") {
		if r.String("span_id") == spanID && r.String("direction") == direction && r.String("protocol") == "acp" {
			out = append(out, r)
		}
	}
	return out
}

const (
	editorTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	editorSpan  = "00f067aa0ba902b7"
)

func TestEditorTraceparentContinuesItsTraceAndTheStampNeverReachesStdout(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush("sess-1", nil))
	original := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"traceparent":"00-` + editorTrace + `-` + editorSpan + `-01","baggage":"k=v"},"protocolVersion":1}}`

	r.send(original)
	response := r.next()

	assert.NotContains(t, response, "traceparent", "nothing the bridge added reaches stdout")
	start, end := spanOf(t, r.rec, "acp.in", "initialize")
	assert.Equal(t, editorTrace, start.String("trace_id"), "the editor's trace continues")
	assert.Equal(t, editorSpan, start.String("parent_span_id"))
	assert.Equal(t, true, start["remote_parent"])
	assert.NotEqual(t, editorSpan, start.String("span_id"))
	assert.Equal(t, "ok", end.String("status"))

	in := wireOn(r.rec, start.String("span_id"), "in")
	require.Len(t, in, 1)
	payload, err := json.Marshal(in[0]["payload"], json.Deterministic(true))
	require.NoError(t, err)
	assert.Contains(t, string(payload), editorSpan, "the editor's own traceparent is in the recorded payload")
	assert.Contains(t, string(payload), "baggage", "other _meta fields are recorded as sent")
	assert.Len(t, wireOn(r.rec, start.String("span_id"), "out"), 1)
	assert.Empty(t, r.rec.WireDuplicates())
}

func TestNegotiatedCapabilitiesAreOnTheInitializeSpan(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush("sess-1", nil))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"elicitation":{"form":{}}},"clientInfo":{"name":"zed","version":"1"}}}`)
	r.next()

	_, end := spanOf(t, r.rec, "acp.in", "initialize")
	assert.Equal(t, true, end["elicitation_form"])
	caps, ok := end["client.capabilities"].(map[string]any)
	require.True(t, ok, "capabilities are embedded JSON: %v", end)
	assert.Contains(t, caps, "elicitation")
	assert.Equal(t, map[string]any{"name": "zed", "version": "1"}, end["client.info"])
}

func TestSessionIDLearnedDuringSessionNewIsOnItsEndRecord(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush("sess-1", nil))
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()

	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.next()

	start, end := spanOf(t, r.rec, "acp.in", "session/new")
	assert.NotContains(t, start, "session_id", "the session did not exist when the request began")
	assert.Equal(t, "sess-1", end.String("session_id"))
	assert.InDelta(t, 2, start["rpc.id"], 0)
}

func TestRejectedRequestsAreRecordedAndTheirSpansEndWithAnError(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush("sess-1", nil))

	r.send(`{"jsonrpc":"2.0","id":7,"method":"no/such","params":{}}`)
	r.send(`{"jsonrpc":"2.0","id":8,"method":"session/prompt","params":{"sessionId":5}}`)
	r.next()
	r.next()

	for method, code := range map[string]float64{"no/such": -32601, "session/prompt": -32602} {
		start, end := spanOf(t, r.rec, "acp.in", method)
		assert.Equal(t, "error", end.String("status"), method)
		assert.InDelta(t, code, end["rpc.error_code"], 0, method)
		assert.Equal(t, "WARN", end.String("level"))
		assert.Len(t, wireOn(r.rec, start.String("span_id"), "in"), 1, method)
		assert.Len(t, wireOn(r.rec, start.String("span_id"), "out"), 1, "the error response is recorded: %s", method)
	}
}

func TestMalformedLineIsAOneRecordTrace(t *testing.T) {
	t.Parallel()
	r := startRaw(t, newFakeCrush("sess-1", nil))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize"`)

	var bad diagtest.Record
	require.Eventually(t, func() bool {
		for _, w := range r.rec.Find("wire") {
			if strings.Contains(w.String("unattributed"), "malformed JSON") {
				bad = w
			}
		}
		return bad != nil
	}, 3*time.Second, 5*time.Millisecond)
	assert.Equal(t, "in", bad.String("direction"))
	assert.Equal(t, true, bad["one_record_trace"])
	assert.Contains(t, bad.String("payload"), `"method":"initialize"`, "the line is recorded as received")
	assert.NotEqual(t, '}', bad.String("payload")[len(bad.String("payload"))-1], "and still malformed")
}

// A prompt in flight when the editor closes stdin is answered as cancelled
// straight away. Crush is told to cancel its run, but the bridge does not wait
// for it to confirm.
func TestEOFAnswersThePromptStillInFlight(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil) // a prompt that Crush never finishes
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"hi"}]}}`)
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 1
	}, 3*time.Second, 5*time.Millisecond)

	echoPrompt(r, backend, "sess-1", "hi")

	began := time.Now()
	require.NoError(t, r.in.Close())
	<-r.done

	assert.Less(t, time.Since(began), time.Second, "no wait for Crush to confirm the cancellation")
	assert.Equal(t, []string{"sess-1"}, backend.cancelled(), "the run the prompt started is cancelled")
	var reply string
	for line := range r.lines {
		if strings.Contains(line, `"id":3`) {
			reply = line
		}
	}
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`, reply)
	_, end := spanOf(t, r.rec, "acp.in", "session/prompt")
	assert.Equal(t, "ok", end.String("status"))
}

// A request whose handler is still running when the bridge stops waiting for
// answers ends abandoned.
func TestEOFAbandonsRequestsLeftUnanswered(t *testing.T) {
	t.Parallel()
	backend := newGatedCrush(newFakeCrush("sess-1", nil)) // session/new hangs in Crush
	t.Cleanup(func() { close(backend.settable) })
	logs := &logCapture{}
	r := startRawWith(t, func(context.Context, string) (bridge.Backend, error) { return backend, nil },
		bridge.WithTiming(func(tm *bridge.Timing) {
			tm.ReplyWait, tm.CleanupWait = 50*time.Millisecond, 50*time.Millisecond
		}), bridge.WithLogger(logs.logger()))
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	receive(t, backend.setting, "session/new never reached Crush")

	require.NoError(t, r.in.Close())
	<-r.done

	_, end := spanOf(t, r.rec, "acp.in", "session/new")
	assert.Equal(t, "abandoned", end.String("status"))
	assert.Equal(t, "connection closed", end.String("reason"))
	warn := logs.await(t, "requests left unanswered at disconnect")
	assert.Equal(t, "WARN", warn["level"])
	assert.EqualValues(t, 1, warn["count"])
}

func TestCancelRequestIsRecordedOnTheRequestItNames(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"hi"}]}}`)
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 1
	}, 3*time.Second, 5*time.Millisecond)

	r.send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":3}}`)

	start, _ := spanOf(t, r.rec, "acp.in", "session/prompt")
	require.Eventually(t, func() bool { return len(wireOn(r.rec, start.String("span_id"), "in")) == 2 }, 3*time.Second, 5*time.Millisecond,
		"the prompt and the cancel of it are both on the prompt's span")
	for _, s := range r.rec.Find("span.start") {
		assert.NotEqual(t, "$/cancel_request", s.String("rpc.method"), "a cancel_request is not a request of its own")
	}
}

func TestSessionCancelLinksToTheTurnItCancels(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/p","mcpServers":[]}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"hi"}]}}`)
	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.prompts) == 1
	}, 3*time.Second, 5*time.Millisecond)

	r.send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`)

	prompt, _ := spanOf(t, r.rec, "acp.in", "session/prompt")
	cancel, end := spanOf(t, r.rec, "acp.in", "session/cancel")
	links, ok := cancel["links"].([]any)
	require.True(t, ok, "the cancel links to the turn: %v", cancel)
	assert.Equal(t, map[string]any{"trace_id": prompt.String("trace_id"), "span_id": prompt.String("span_id")}, links[0])
	assert.NotEqual(t, prompt.String("trace_id"), cancel.String("trace_id"), "a cancel is a trace of its own")
	assert.Equal(t, "ok", end.String("status"), "a notification's span ends with its handler")
	assert.Equal(t, "sess-1", cancel.String("session_id"))
}

func TestEveryACPLineOfATurnIsRecordedOnceOnItsSpan(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	turn := tr.firstTurn(t, "end_turn")
	backend := newFakeCrush(tr.sessionID(t), turn)
	base, rec := diagtest.NewUnchecked(t)
	ed := &editor{}
	s := serveIn(t, base, func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }, ed, nil)
	sid := start(t, s.conn)

	resp := prompt(t, s.conn, sid, tcpPrompt)
	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)

	for method, out := range map[string]int{"initialize": 1, "session/new": 2} {
		start, end := spanOf(t, rec, "acp.in", method)
		assert.Equal(t, "ok", end.String("status"), method)
		assert.Len(t, wireOn(rec, start.String("span_id"), "in"), 1, method)
		// session/new's response, and the commands sent after it
		assert.Len(t, wireOn(rec, start.String("span_id"), "out"), out, method)
	}
	// The prompt's span holds its request, the updates sent for it, and one response.
	promptStart, promptEnd := spanOf(t, rec, "acp.in", "session/prompt")
	assert.Equal(t, "ok", promptEnd.String("status"))
	assert.Len(t, wireOn(rec, promptStart.String("span_id"), "in"), 1)
	responses := 0
	for _, w := range wireOn(rec, promptStart.String("span_id"), "out") {
		if p, ok := w["payload"].(map[string]any); ok && p["result"] != nil {
			responses++
		}
	}
	assert.Equal(t, 1, responses)
	updates := 0
	for _, w := range rec.Find("wire") {
		if m, ok := w["payload"].(map[string]any); ok && m["method"] == "session/update" && w.String("direction") == "out" {
			updates++
		}
	}
	assert.Equal(t, len(ed.snapshot())+ed.commandUpdates(), updates, "every session/update the editor got was recorded once")
	assert.Empty(t, rec.WireDuplicates())
	for _, w := range rec.Find("wire") {
		line, err := json.Marshal(w["payload"])
		require.NoError(t, err)
		assert.NotContains(t, string(line), "traceparent", "no stamp is in a recorded outbound line")
	}
}

func TestEveryAgentMethodProducesOnlyItsOwnTrace(t *testing.T) { //nolint:tparallel // the subtests share one connection, one recorder and one session
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	base, rec := diagtest.NewUnchecked(t)
	advertised := make(chan string, 16)
	published := make(chan uint64, 16)
	ed := &editor{}
	s := serveIn(t, base, func(context.Context, string) (bridge.Backend, error) { return backend.open(), nil }, ed, nil,
		bridge.WithCommandsAdvertised(func(id string) { advertised <- id }),
		bridge.WithModePublishing(func(seq uint64, done bool) {
			if done {
				published <- seq
			}
		}))
	conn := s.conn
	sid := start(t, conn)
	<-advertised // the commands that follow session/new belong to its trace

	calls := []struct {
		method string
		do     func(ctx context.Context) error
	}{
		{"initialize", func(ctx context.Context) error {
			_, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
			return err
		}},
		{"session/new", func(ctx context.Context) error {
			_, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/other", McpServers: []acp.McpServer{}})
			return err
		}},
		{"session/list", func(ctx context.Context) error {
			_, err := conn.ListSessions(ctx, acp.ListSessionsRequest{})
			return err
		}},
		{"session/load", func(ctx context.Context) error {
			_, err := conn.LoadSession(ctx, acp.LoadSessionRequest{SessionId: sid, Cwd: "/p", McpServers: []acp.McpServer{}})
			return err
		}},
		{"session/resume", func(ctx context.Context) error {
			_, err := conn.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: sid, Cwd: "/p"})
			return err
		}},
		{"session/set_mode", func(ctx context.Context) error {
			_, err := conn.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: sid, ModeId: "coder"})
			return err
		}},
		{"session/set_config_option", func(ctx context.Context) error {
			_, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
				ValueId: &acp.SetSessionConfigOptionValueId{SessionId: sid, ConfigId: "model", Value: "m"}})
			return err
		}},
		{"authenticate", func(ctx context.Context) error {
			_, err := conn.Authenticate(ctx, acp.AuthenticateRequest{MethodId: "x"})
			return err
		}},
		{"logout", func(ctx context.Context) error { _, err := conn.Logout(ctx, acp.LogoutRequest{}); return err }},
		{"session/close", func(ctx context.Context) error {
			_, err := conn.CloseSession(ctx, acp.CloseSessionRequest{SessionId: sid})
			return err
		}},
		{"session/delete", func(ctx context.Context) error {
			_, err := conn.DeleteSession(ctx, acp.DeleteSessionRequest{SessionId: sid})
			return err
		}},
		{"session/cancel", func(ctx context.Context) error {
			return conn.Cancel(ctx, acp.CancelNotification{SessionId: sid})
		}},
	}
	for _, tc := range calls { //nolint:paralleltest // sequential: see above
		t.Run(tc.method, func(t *testing.T) {
			before := len(rec.Records())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err := tc.do(ctx) // some of these are refused: the span still records it
			if err == nil && slices.Contains([]string{"session/new", "session/load", "session/resume"}, tc.method) {
				<-advertised // its commands follow its response, in its trace
			}
			if err == nil && tc.method == "session/set_mode" {
				<-published // its config_option_update follows its response, in its trace
				require.Eventually(t, func() bool { return len(ed.configOptionUpdates()[sid]) > 0 }, 2*time.Second, 5*time.Millisecond)
			}

			start, end := spanOf(t, rec, "acp.in", tc.method)
			_ = end
			own := start.String("trace_id")
			for _, r := range rec.Records()[before:] {
				assert.NotEqual(t, true, r["unparented"], "no unparented span: %v", r)
				assert.NotEqual(t, true, r["unknown_op"])
				if r.String("trace_id") == own {
					continue
				}
				// Opening a workspace subscribes to its events in a trace of
				// its own, which links to the request that caused it.
				assert.True(t, r["one_record_trace"] == true || isSubscribeTrace(rec, r.String("trace_id")),
					"%s produced a record outside its trace: %v", tc.method, r)
			}
		})
	}
}

func isSubscribeTrace(rec *diagtest.Capture, trace string) bool {
	for _, r := range rec.Find("span.start") {
		if r.String("trace_id") == trace && (r.String("op") == "crush.subscribe" || r.String("op") == "crush.reconnect") {
			return true
		}
	}
	return false
}

// tappedPair joins an agent-side connection to an editor through the taps, and
// returns the tap, the diagnostics it recorded, and the connection.
func tappedPair(t *testing.T, ed *editor) (*bridge.ACPTap, *diagtest.Capture, *acp.Connection, context.Context) {
	t.Helper()
	ctx, rec := diagtest.NewUnchecked(t)
	tap := bridge.NewACPTap(ctx)
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	conn := acp.NewConnection(func(_ context.Context, method string, _ acp.ExtRequest) (any, *acp.RequestError) {
		return nil, acp.NewMethodNotFound(method)
	}, tap.Writer(toEditorW), tap.Reader(toAgentR))
	acp.NewClientSideConnection(ed, toAgentW, toEditorR)
	t.Cleanup(func() { _ = toAgentW.Close(); _ = toEditorW.Close() })
	return tap, rec, conn, ctx
}

func TestStampedNotificationReachesTheEditorUnchangedAndIsRecordedOnItsSpan(t *testing.T) {
	t.Parallel()
	ed := &editor{}
	_, rec, conn, ctx := tappedPair(t, ed)
	sctx, span := diag.Start(ctx, diag.OpACPIn)

	err := bridge.Editor(conn).SessionUpdate(sctx, acp.SessionNotification{
		SessionId: "s1", Update: acp.UpdateAgentMessageText("hi"),
	})
	span.End()
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(ed.snapshot()) == 1 }, 3*time.Second, 5*time.Millisecond)
	ed.mu.Lock()
	meta := ed.metas[0]
	ed.mu.Unlock()
	assert.NotContains(t, meta, "traceparent", "the editor receives the message unchanged")
	out := wireOn(rec, span.Context().SpanID, "out")
	require.Len(t, out, 1, "recorded once, on the span that sent it")
	payload, ok := out[0]["payload"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "session/update", payload["method"])
	assert.NotContains(t, payload["params"], "_meta", "the recorded line is the stripped one")
	assert.Empty(t, out[0]["unattributed"])
}

func TestUnstampedOutboundLineIsARecordedOneRecordTraceNotDropped(t *testing.T) {
	t.Parallel()
	ed := &editor{}
	_, rec, conn, ctx := tappedPair(t, ed)

	err := bridge.Editor(conn).SessionUpdate(ctx, acp.SessionNotification{
		SessionId: "s1", Update: acp.UpdateAgentMessageText("hi"),
	})
	require.NoError(t, err)

	var out []diagtest.Record
	for _, w := range rec.Find("wire") {
		if w.String("direction") == "out" {
			out = append(out, w)
		}
	}
	require.Len(t, out, 1)
	assert.Equal(t, true, out[0]["one_record_trace"])
	assert.NotEmpty(t, out[0].String("unattributed"))
}

func TestOutboundRequestIsAChildSpanThatEndsWithTheEditorsResponse(t *testing.T) {
	t.Parallel()
	ed := &editor{onPermission: func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(r.Options[0].OptionId)}
	}}
	_, rec, conn, ctx := tappedPair(t, ed)
	sctx, span := diag.Start(ctx, diag.OpACPIn)

	_, err := bridge.Editor(conn).RequestPermission(sctx, acp.RequestPermissionRequest{
		SessionId: "s1",
		ToolCall:  acp.ToolCallUpdate{ToolCallId: "c1"},
		Options:   []acp.PermissionOption{{OptionId: "allow", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
	})
	span.End()
	require.NoError(t, err)

	ed.mu.Lock()
	assert.NotContains(t, ed.permMetas[0], "traceparent")
	ed.mu.Unlock()
	start, end := spanOf(t, rec, "acp.out", "session/request_permission")
	assert.Equal(t, span.Context().TraceID, start.String("trace_id"))
	assert.Equal(t, span.Context().SpanID, start.String("parent_span_id"))
	assert.NotNil(t, start["rpc.id"], "the SDK-assigned id")
	assert.Equal(t, "ok", end.String("status"))
	assert.Len(t, wireOn(rec, span.Context().SpanID, "out"), 1, "the request is on the span that sent it")
	assert.Len(t, wireOn(rec, start.String("span_id"), "in"), 1, "the response is on the request's own span")
	assert.Empty(t, rec.WireDuplicates())
}

func TestWithdrawnOutboundRequestRecordsTheCancelOnItsSpan(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	ed := &editor{onPermission: func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		<-release
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}}
	tap, rec, conn, ctx := tappedPair(t, ed)
	sctx, span := diag.Start(ctx, diag.OpACPIn)
	cctx, cancel := context.WithCancel(sctx)
	done := make(chan error, 1)
	go func() {
		_, err := bridge.Editor(conn).RequestPermission(cctx, acp.RequestPermissionRequest{
			SessionId: "s1", ToolCall: acp.ToolCallUpdate{ToolCallId: "c1"},
			Options: []acp.PermissionOption{{OptionId: "a", Name: "A", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		done <- err
	}()
	require.Eventually(t, func() bool { return len(rec.Find("span.start")) == 2 }, 3*time.Second, 5*time.Millisecond)

	cancel()
	require.Error(t, <-done)

	require.Eventually(t, func() bool {
		for _, w := range rec.Find("wire") {
			if p, ok := w["payload"].(map[string]any); ok && p["method"] == "$/cancel_request" {
				return w.String("span_id") != span.Context().SpanID
			}
		}
		return false
	}, 3*time.Second, 5*time.Millisecond, "the cancel is on the request's span, not the sender's")

	// The bridge withdrew the request, so its span ends abandoned at once, by
	// the tap's own account, before the editor does anything else.
	_, end := spanOf(t, rec, "acp.out", "session/request_permission")
	assert.Equal(t, "abandoned", end.String("status"))
	assert.Equal(t, "withdrawn by the bridge", end.String("reason"))

	// A decision that still arrives is recorded on the span, and cannot change
	// how it ended.
	close(release)
	require.Eventually(t, func() bool {
		return len(wireOn(rec, end.String("span_id"), "in")) == 1
	}, 3*time.Second, 5*time.Millisecond, "the late response is recorded on the span")
	tap.Shutdown("test over")
	assert.Equal(t, 1, countEnds(rec, "acp.out"), "the withdrawn span ended once")
	var finalStatus string
	for _, e := range rec.Find("span.end") {
		if e.String("span_id") == end.String("span_id") {
			finalStatus = e.String("status")
		}
	}
	assert.Equal(t, "abandoned", finalStatus)
	span.End()
}

func countEnds(rec *diagtest.Capture, op string) int {
	n := 0
	for _, e := range rec.Find("span.end") {
		if e.String("op") == op {
			n++
		}
	}
	return n
}

// rawEditorLines runs the agent connection through the taps into a pipe the
// test reads directly, so it sees the bytes the editor would receive.
func rawEditorLines(t *testing.T) (*diagtest.Capture, *acp.Connection, context.Context, <-chan string) {
	t.Helper()
	ctx, rec := diagtest.NewUnchecked(t)
	tap := bridge.NewACPTap(ctx)
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	conn := acp.NewConnection(func(_ context.Context, method string, _ acp.ExtRequest) (any, *acp.RequestError) {
		return nil, acp.NewMethodNotFound(method)
	}, tap.Writer(toEditorW), tap.Reader(toAgentR))
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(toEditorR)
		sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	t.Cleanup(func() { _ = toAgentW.Close(); _ = toEditorW.Close() })
	return rec, conn, ctx, lines
}

func TestRequestsToTheEditorReachItWithoutTheStampOnTheWire(t *testing.T) {
	t.Parallel()
	_, conn, ctx, lines := rawEditorLines(t)
	sctx, span := diag.Start(ctx, diag.OpACPIn)
	defer span.End()
	rctx, cancel := context.WithCancel(sctx)
	defer cancel()

	go func() {
		_, _ = bridge.Editor(conn).RequestPermission(rctx, acp.RequestPermissionRequest{
			SessionId: "s1", ToolCall: acp.ToolCallUpdate{ToolCallId: "c1"},
			Options: []acp.PermissionOption{{OptionId: "a", Name: "A", Kind: acp.PermissionOptionKindAllowOnce}},
		})
	}()
	elicitErr := make(chan error, 1)
	go func() {
		name := "q0"
		session := &acp.ElicitationSessionScope{SessionId: "s1"}
		_, err := bridge.Editor(conn).CreateElicitation(rctx, acp.CreateElicitationRequest{Form: &acp.CreateElicitationForm{
			Mode: "form", Message: "m", Session: session,
			RequestedSchema: acp.ElicitationSchema{Type: "object", Properties: map[string]acp.ElicitationPropertySchema{
				"q0": {String: &acp.ElicitationPropertySchemaString{Type: "string", Title: &name}},
			}},
		}})
		elicitErr <- err
	}()

	seen := map[string]string{}
	for len(seen) < 2 {
		select {
		case line := <-lines:
			var m struct {
				Method string `json:"method"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &m))
			seen[m.Method] = line
		case <-time.After(3 * time.Second):
			var err error
			select {
			case err = <-elicitErr:
			default:
			}
			require.FailNow(t, "the editor did not receive both requests", "got %v; elicitation error: %v", seen, err)
		}
	}
	for method, line := range seen {
		assert.NotContains(t, line, "traceparent", method)
		assert.NotContains(t, line, "_meta", method+": the emptied _meta is removed")
	}
	assert.Contains(t, seen, "session/request_permission")
	assert.Contains(t, seen, "elicitation/create")
}

func TestStampThatCannotBeStrippedIsLeftAloneAndWarnedAbout(t *testing.T) {
	t.Parallel()
	ctx, rec := diagtest.NewUnchecked(t)
	tap := bridge.NewACPTap(ctx)
	var out strings.Builder
	line := `{"jsonrpc":"2.0","method":"session/update","params":{"_meta":{"traceparent":5},"sessionId":"s"}}` + "\n"

	_, err := io.WriteString(tap.Writer(&out), line)
	require.NoError(t, err)

	assert.Equal(t, line, out.String(), "a line that cannot be stripped is sent as it is")
	var warn diagtest.Record
	for _, r := range rec.Records() {
		if r.Msg() == "outbound traceparent not stripped" {
			warn = r
		}
	}
	require.NotNil(t, warn, "the failure is visible, not silent")
	assert.Equal(t, "WARN", warn.String("level"))
	assert.Equal(t, "session/update", warn.String("rpc.method"))
}

func TestTapSeesWhatTheSDKSeesForOddButAcceptedLines(t *testing.T) {
	t.Parallel()
	t.Run("repeated names", func(t *testing.T) {
		t.Parallel()
		r := startRaw(t, newFakeCrush("sess-1", nil))

		r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":0},"params":{"protocolVersion":1}}`)
		r.next()

		_, end := spanOf(t, r.rec, "acp.in", "initialize")
		assert.Equal(t, "ok", end.String("status"))
	})
	t.Run("invalid UTF-8", func(t *testing.T) {
		t.Parallel()
		r := startRaw(t, newFakeCrush("sess-1", nil))

		r.send("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":1,\"clientInfo\":{\"name\":\"bad \xff\"}}}")
		r.next()

		start, end := spanOf(t, r.rec, "acp.in", "initialize")
		assert.Equal(t, "ok", end.String("status"))
		assert.Len(t, wireOn(r.rec, start.String("span_id"), "in"), 1, "the line is recorded, not dropped as malformed")
	})
}

// promptLine is a session/prompt request of exactly size bytes with its newline.
func promptLine(sid string, id, size int) string {
	head := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":%q,"prompt":[{"type":"text","text":"`, id, sid)
	tail := `"}]}}`
	return head + strings.Repeat("a", size-len(head)-len(tail)-1) + tail
}

// longLineWait is how long a test waits for the answer to a 10 MiB line, which
// the race detector makes slow to parse.
// Tests that send one are not parallel: they would starve the tests beside them
// that measure time.
const longLineWait = time.Minute

// stampSize is how many bytes the tap adds to a request.
func stampSize(t *testing.T) int {
	t.Helper()
	line := promptLine("sess-1", 3, 200) + "\n"
	stamped, err := io.ReadAll(bridge.NewACPTap(t.Context()).Reader(strings.NewReader(line)))
	require.NoError(t, err)
	require.Greater(t, len(stamped), len(line))
	return len(stamped) - len(line)
}

// A line longer than the ACP library reads would end the connection, and with
// it every session. The bridge answers the request itself instead.
func TestRequestTooLongForTheLibraryIsRefusedAndTheConnectionLives(t *testing.T) { //nolint:paralleltest // starves tests that measure time, see longLineWait
	backend := newFakeCrush("sess-1", nil)
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.next()

	// One byte over once the tap has stamped it.
	r.send(promptLine("sess-1", 3, 10<<20-stampSize(t)+1))
	var resp struct {
		ID    int `json:"id"`
		Error struct {
			Code int               `json:"code"`
			Data map[string]string `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(r.nextWithin(longLineWait)), &resp))

	assert.Equal(t, 3, resp.ID)
	assert.Equal(t, acp.NewInvalidParams(nil).Code, resp.Error.Code)
	assert.Contains(t, resp.Error.Data["error"], "10.0 MiB")
	assert.Contains(t, resp.Error.Data["error"], "smaller")
	assert.Empty(t, backend.prompts, "Crush never received the prompt")
	_, end := spanOf(t, r.rec, "acp.in", "session/prompt")
	assert.Equal(t, "error", end.String("status"), "the request's span ends with the refusal")

	r.send(`{"jsonrpc":"2.0","id":4,"method":"session/list","params":{}}`)
	assert.Contains(t, r.next(), `"id":4`, "the connection still serves requests")
}

// The longest line the bridge passes on is one the library does read.
func TestLongestRequestTheLibraryReadsIsServed(t *testing.T) { //nolint:paralleltest // starves tests that measure time, see longLineWait
	tr := loadTrace(t, "long-text-cancel.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, tr.firstTurn(t, "end_turn"))
	r := startRaw(t, backend)
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	r.next()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/work/proj","mcpServers":[]}}`)
	r.next()

	r.send(promptLine(sid, 3, 10<<20-stampSize(t)))
	line := r.nextWithin(longLineWait)
	for !strings.Contains(line, `"id":3,`) {
		line = r.nextWithin(longLineWait)
	}

	assert.Contains(t, line, `"stopReason":"end_turn"`)
	assert.Len(t, backend.prompts, 1)
}

// An editor that is not reading must not stop the bridge reading, and the
// library's limit covers a newline the last line may lack.
func TestRefusingALongRequestDoesNotHoldUpTheNextLine(t *testing.T) { //nolint:paralleltest // starves tests that measure time, see longLineWait
	tap := bridge.NewACPTap(t.Context())
	_, unread := io.Pipe()
	t.Cleanup(func() { _ = unread.Close() })
	tap.Writer(unread)
	last := promptLine("sess-1", 2, 10<<20-stampSize(t)+1)

	crlf := promptLine("sess-1", 3, 10<<20-stampSize(t)) + "\r\n" // the CR is one byte too many

	got, err := io.ReadAll(tap.Reader(strings.NewReader(
		promptLine("sess-1", 1, 11<<20) + "\n" + crlf + `{"jsonrpc":"2.0","method":"next","params":{}}` + "\n" + last)))

	require.NoError(t, err)
	assert.Less(t, len(got), 1024, "no long request reaches the library")
	assert.Contains(t, string(got), `"next"`)
}
