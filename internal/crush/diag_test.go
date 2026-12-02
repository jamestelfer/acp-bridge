package crush_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/crush"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/diag/diagtest"
)

func httpSpans(rec *diagtest.Capture, msg string) []diagtest.Record {
	var out []diagtest.Record
	for _, r := range rec.Find(msg) {
		if r.String("op") == "crush.http" {
			out = append(out, r)
		}
	}
	return out
}

func wireOf(rec *diagtest.Capture, protocol, direction string) []diagtest.Record {
	var out []diagtest.Record
	for _, r := range rec.Find("wire") {
		if r.String("protocol") == protocol && r.String("direction") == direction {
			out = append(out, r)
		}
	}
	return out
}

func TestEveryCrushCallIsASpanUnderItsCallers(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"GET /v1/health": func(http.ResponseWriter, *http.Request) {},
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "ws-1", "version": "v0.103.0"})
		},
		"POST /v1/workspaces/ws-1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "sess-9"})
		},
		"POST /v1/workspaces/ws-1/agent/init":      func(http.ResponseWriter, *http.Request) {},
		"POST /v1/workspaces/ws-1/current-session": func(http.ResponseWriter, *http.Request) {},
	})
	c := crush.New(srv.URL)

	require.NoError(t, c.Ping(rctx))
	ws, err := c.OpenWorkspace(rctx, "/work/proj")
	require.NoError(t, err)
	_, err = ws.NewSession(rctx, "acp")
	require.NoError(t, err)
	require.NoError(t, ws.SetCurrentSession(rctx, "sess-9"))
	root.End()

	starts := httpSpans(rec, "span.start")
	require.Len(t, starts, 5)
	for _, s := range starts {
		assert.Equal(t, root.Context().TraceID, s.String("trace_id"))
		assert.Equal(t, root.Context().SpanID, s.String("parent_span_id"))
		assert.Nil(t, s["unparented"])
		assert.NotEmpty(t, s.String("http.method"))
		assert.NotEmpty(t, s.String("http.path"))
	}
	ends := httpSpans(rec, "span.end")
	require.Len(t, ends, 5)
	for _, e := range ends {
		assert.Equal(t, "ok", e.String("status"))
		assert.InDelta(t, 200, e["http.status"], 0)
	}
	assert.Equal(t, "v0.103.0", ws.CrushVersion())
	assert.Empty(t, rec.OpenChildrenAtParentEnd())
}

func TestAtDebugBothMessagesAreRecordedOnceWithHeaders(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Served-By", "fake")
			writeJSON(w, map[string]any{"id": "sess-9", "title": "acp"})
		},
	})

	_, err := ws.NewSession(rctx, "acp")
	require.NoError(t, err)
	root.End()

	var call diagtest.Record
	for _, w := range wireOf(rec, "crush_http", "out") {
		if w.String("http.path") == "/workspaces/ws-1/sessions" {
			call = w
		}
	}
	require.NotNil(t, call, "the request was recorded")
	assert.Equal(t, "POST", call.String("http.method"))
	assert.Equal(t, map[string]any{"title": "acp"}, call["payload"], "the body is embedded JSON")
	reqHeaders, ok := call["headers"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"application/json"}, reqHeaders["Content-Type"])

	var reply diagtest.Record
	for _, w := range wireOf(rec, "crush_http", "in") {
		if w.String("http.path") == "/workspaces/ws-1/sessions" {
			reply = w
		}
	}
	require.NotNil(t, reply, "the response was recorded")
	assert.InDelta(t, 200, reply["http.status"], 0)
	assert.Equal(t, map[string]any{"id": "sess-9", "title": "acp"}, reply["payload"])
	respHeaders, ok := reply["headers"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"fake"}, respHeaders["X-Served-By"])

	assert.Empty(t, rec.WireDuplicates(), "each payload is recorded once")
	assert.Len(t, wireOf(rec, "crush_http", "out"), 3, "the workspace open, the agent init and the session call: one request record each")
	assert.Len(t, wireOf(rec, "crush_http", "in"), 3, "and one response record each")
}

func TestErrorResponsesAreRecordedAndFailTheSpan(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"message": "agent coordinator not initialized"})
		},
	})

	_, err := ws.NewSession(rctx, "acp")
	root.End()

	require.ErrorIs(t, err, crush.ErrNoProvider, "the error is the same one the caller always got")
	var failed diagtest.Record
	for _, e := range httpSpans(rec, "span.end") {
		if e.String("status") == "error" {
			failed = e
		}
	}
	require.NotNil(t, failed)
	assert.InDelta(t, 400, failed["http.status"], 0)
	assert.Equal(t, "WARN", failed.String("level"))
	var body diagtest.Record
	for _, w := range wireOf(rec, "crush_http", "in") {
		if w["http.status"] == float64(400) {
			body = w
		}
	}
	require.NotNil(t, body, "an error response is recorded too")
	assert.Equal(t, map[string]any{"message": "agent coordinator not initialized"}, body["payload"])
}

func TestTransportFailureFailsTheSpanWithNoStatus(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	err := crush.New("http://127.0.0.1:1").Ping(rctx)
	root.End()

	require.Error(t, err)
	ends := httpSpans(rec, "span.end")
	require.Len(t, ends, 1)
	assert.Equal(t, "error", ends[0].String("status"))
	assert.NotContains(t, ends[0], "http.status")
	assert.Len(t, wireOf(rec, "crush_http", "out"), 1, "the request was recorded")
	assert.Empty(t, wireOf(rec, "crush_http", "in"))
}

func TestAtInfoTheSpanAloneCarriesMethodPathStatusAndDuration(t *testing.T) {
	var buf lockedBuffer
	ctx := diag.WithLogger(t.Context(), diag.NewLogger(&buf, slog.LevelInfo))
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	srv := newFakeServer(t, map[string]http.HandlerFunc{"GET /v1/health": func(http.ResponseWriter, *http.Request) {}})

	require.NoError(t, crush.New(srv.URL).Ping(rctx))
	root.End()

	out := buf.String()
	assert.NotContains(t, out, `"wire"`)
	assert.Contains(t, out, `"http.method":"GET"`)
	assert.Contains(t, out, `"http.path":"/health"`)
	assert.Contains(t, out, `"http.status":200`)
	assert.Contains(t, out, `"duration_ms"`)
}

func TestTheEnvironmentIsRecordedVerbatim(t *testing.T) {
	t.Setenv("CRUSH_DIAG_TEST_SECRET", "hunter2")
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"id": "ws-1"}) },
	})

	_, err := crush.New(srv.URL).OpenWorkspace(rctx, "/work/proj")
	root.End()

	require.NoError(t, err)
	out := wireOf(rec, "crush_http", "out")
	require.NotEmpty(t, out)
	require.Equal(t, "/workspaces", out[0].String("http.path"))
	payload, ok := out[0]["payload"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, payload["env"], "CRUSH_DIAG_TEST_SECRET=hunter2")
}

func TestEventStreamIsASpanWithItsHeadersAndNoEvents(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpSubscribe)
	ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"n\":1}\n\ndata: {\"n\":2}\n\n"))
		},
	})

	events, err := ws.Events(rctx)
	require.NoError(t, err)
	var got []string
	for e := range events {
		got = append(got, string(e))
	}
	root.End()

	assert.Equal(t, []string{`{"n":1}`, `{"n":2}`}, got, "events are delivered unchanged")
	var stream diagtest.Record
	for _, s := range rec.Find("span.start") {
		if s.String("op") == "crush.stream" {
			stream = s
		}
	}
	require.NotNil(t, stream)
	assert.Equal(t, root.Context().SpanID, stream.String("parent_span_id"))
	assert.Equal(t, "/workspaces/ws-1/events", stream.String("http.path"))

	reqs := wireOf(rec, "crush_sse", "out")
	require.Len(t, reqs, 1)
	assert.Empty(t, reqs[0]["payload"])
	assert.Contains(t, reqs[0]["headers"], "Accept")
	resps := wireOf(rec, "crush_sse", "in")
	require.Len(t, resps, 1)
	assert.InDelta(t, 200, resps[0]["http.status"], 0)
	assert.Contains(t, resps[0]["headers"], "Content-Type")
	for _, w := range rec.Find("wire") {
		assert.NotContains(t, w.String("payload"), "n", "no event payload is recorded here")
	}

	// The span ends just after the channel closes.
	require.Eventually(t, func() bool {
		for _, e := range rec.Find("span.end") {
			if e.String("op") == "crush.stream" {
				return e.String("status") == "ok"
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond, "the stream span ends with the stream")
}

func TestEventStreamRefusedFailsItsSpan(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpSubscribe)
	ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{"GET /v1/workspaces/ws-1/events": http.NotFound})

	_, err := ws.Events(rctx)
	root.End()

	require.ErrorIs(t, err, crush.ErrNotFound)
	var status string
	for _, e := range rec.Find("span.end") {
		if e.String("op") == "crush.stream" {
			status = e.String("status")
		}
	}
	assert.Equal(t, "error", status)
}

// openFakeWithContext is openFake with a diagnostic context for the opening call.
func openFakeWithContext(t *testing.T, ctx context.Context, routes map[string]http.HandlerFunc) (*crush.Workspace, *fakeServer) {
	t.Helper()
	routes["POST /v1/workspaces"] = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"id": "ws-1"})
	}
	withAgentInit(routes)
	srv := newFakeServer(t, routes)
	ws, err := crush.New(srv.URL).OpenWorkspace(ctx, "/work/proj")
	require.NoError(t, err)
	return ws, srv
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Clone(b.buf.String())
}

// truncated answers with status and a body shorter than its Content-Length,
// then drops the connection.
func truncated(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 " + strconv.Itoa(status) + " X\r\nContent-Length: 100\r\nContent-Type: application/json\r\n\r\n{\"x\":1,2}")
		_ = buf.Flush()
	}
}

func TestStatusDecidesTheErrorEvenWhenTheBodyIsCutShort(t *testing.T) {
	tests := map[string]struct {
		status int
		want   error
	}{
		"conflict":  {http.StatusConflict, crush.ErrBusy},
		"not found": {http.StatusNotFound, crush.ErrNotFound},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, rec := diagtest.New(t)
			rctx, root := diag.Start(ctx, diag.OpACPIn)
			srv := newFakeServer(t, map[string]http.HandlerFunc{"POST /v1/workspaces": truncated(tc.status)})

			_, err := crush.New(srv.URL).OpenWorkspace(rctx, "/work/proj")
			root.End()

			require.ErrorIs(t, err, tc.want)
			in := wireOf(rec, "crush_http", "in")
			require.Len(t, in, 1, "what was read is recorded")
			assert.InDelta(t, tc.status, in[0]["http.status"], 0)
		})
	}
}

func TestTruncatedSuccessBodyNamesTheCall(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{"POST /v1/workspaces": truncated(http.StatusOK)})

	_, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "POST /workspaces")
}

func TestEventStreamEndsWithItsReason(t *testing.T) {
	t.Run("server closed it", func(t *testing.T) {
		ctx, rec := diagtest.New(t)
		rctx, root := diag.Start(ctx, diag.OpSubscribe)
		ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
			"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {}\n\n"))
			},
		})
		events, err := ws.Events(rctx)
		require.NoError(t, err)
		for range events { //nolint:revive // drain until the server closes it
		}
		root.End()

		assert.Equal(t, "eof", streamEnd(t, rec))
	})
	t.Run("bridge stopped it", func(t *testing.T) {
		ctx, rec := diagtest.New(t)
		cctx, cancel := context.WithCancel(ctx)
		rctx, root := diag.Start(cctx, diag.OpSubscribe)
		ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
			"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			},
		})
		events, err := ws.Events(rctx)
		require.NoError(t, err)

		cancel()
		for range events { //nolint:revive // drain until the stream stops
		}
		root.End()

		assert.Equal(t, "cancelled", streamEnd(t, rec))
	})
}

// streamEnd waits for the crush.stream span to end and returns its stream_end.
func streamEnd(t *testing.T, rec *diagtest.Capture) string {
	t.Helper()
	var reason string
	require.Eventually(t, func() bool {
		for _, e := range rec.Find("span.end") {
			if e.String("op") == "crush.stream" {
				reason = e.String("stream_end")
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
	return reason
}

func TestCallThatWantsNoResultSucceedsWhenTheBodyIsCutShort(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	ws, _ := openFakeWithContext(t, rctx, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/current-session": truncated(http.StatusOK),
	})

	err := ws.SetCurrentSession(rctx, "sess-1")
	root.End()

	require.NoError(t, err, "the call never needed the body, as before")
	var call diagtest.Record
	for _, e := range httpSpans(rec, "span.end") {
		if e.String("read_error") != "" {
			call = e
		}
	}
	require.NotNil(t, call, "the span shows what happened")
	assert.Equal(t, "ok", call.String("status"))
}
