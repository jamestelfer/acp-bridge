package diag_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// stable replaces the random and timed parts of records, keeping which IDs
// match which, so a snapshot shows the shape.
func stable(t *testing.T, recs []diagtest.Record) []byte {
	t.Helper()
	names := map[string]string{}
	name := func(prefix, id string) string {
		if id == "" {
			return ""
		}
		key := prefix + id
		if _, ok := names[key]; !ok {
			names[key] = fmt.Sprintf("%s%d", prefix, len(names)+1)
		}
		return names[key]
	}
	out := make([]diagtest.Record, len(recs))
	for i, r := range recs {
		c := maps.Clone(r)
		delete(c, "time")
		if _, ok := c["duration_ms"]; ok {
			c["duration_ms"] = "<duration>"
		}
		for _, k := range []string{"trace_id"} {
			if s, ok := c[k].(string); ok {
				c[k] = name("trace-", s)
			}
		}
		for _, k := range []string{"span_id", "parent_span_id"} {
			if s, ok := c[k].(string); ok && c["remote_parent"] != true || k == "span_id" {
				c[k] = name("span-", s)
			}
		}
		out[i] = c
	}
	b, err := json.Marshal(out, json.Deterministic(true))
	require.NoError(t, err)
	return b
}

func TestIDsAreW3CFormat(t *testing.T) {
	ctx, rec := diagtest.New(t)
	seen := map[string]bool{}
	for range 50 {
		_, span := diag.Start(ctx, diag.OpACPIn)
		sc := span.Context()
		assert.Regexp(t, `^[0-9a-f]{32}$`, sc.TraceID)
		assert.Regexp(t, `^[0-9a-f]{16}$`, sc.SpanID)
		assert.True(t, sc.IsValid())
		assert.False(t, seen[sc.TraceID], "trace IDs are unique")
		seen[sc.TraceID] = true
		span.End()
	}
	assert.Len(t, rec.Find("span.start"), 50)
}

func TestRootSpanRecords(t *testing.T) {
	ctx, rec := diagtest.New(t)

	_, span := diag.Start(ctx, diag.OpACPIn, diag.Attrs(slog.String("acp_session_id", "sess-1"), slog.String("method", "session/new")))
	span.End(slog.String("crush_session_id", "crush-9"))

	snaps.MatchJSON(t, stable(t, rec.Records()))
	end := rec.Find("span.end")[0]
	assert.InDelta(t, 0, end["duration_ms"], 1000)
	assert.Equal(t, "ok", end.String("status"))
}

func TestChildSpanIsPartOfTheParentsTrace(t *testing.T) {
	ctx, rec := diagtest.New(t)

	rctx, root := diag.Start(ctx, diag.OpACPIn)
	_, tool := diag.Start(rctx, diag.OpToolCall, diag.Attrs(slog.String("tool_call_id", "call-1")))
	tool.End()
	root.End()

	snaps.MatchJSON(t, stable(t, rec.Records()))
	starts := rec.Find("span.start")
	require.Len(t, starts, 2)
	assert.Equal(t, starts[0].String("trace_id"), starts[1].String("trace_id"))
	assert.Equal(t, starts[0].String("span_id"), starts[1].String("parent_span_id"))
	assert.Nil(t, starts[1]["unparented"])
}

func TestEveryRootKindStartsATraceEvenWithAParentInContext(t *testing.T) {
	for _, op := range []diag.Op{diag.OpStartup, diag.OpACPIn, diag.OpCrushTurn, diag.OpSubscribe, diag.OpReconnect, diag.OpCleanup} {
		t.Run(op.String(), func(t *testing.T) {
			ctx, _ := diagtest.New(t)
			pctx, parent := diag.Start(ctx, diag.OpACPIn)
			_, span := diag.Start(pctx, op)

			assert.NotEqual(t, parent.Context().TraceID, span.Context().TraceID)
			span.End()
			parent.End()
		})
	}
}

func TestChildKindWithoutAParentBecomesAnUnparentedRoot(t *testing.T) {
	ctx, rec := diagtest.NewUnchecked(t)

	_, span := diag.Start(ctx, diag.OpToolCall)
	span.End()

	snaps.MatchJSON(t, stable(t, rec.Records()))
	start := rec.Find("span.start")[0]
	assert.Equal(t, true, start["unparented"])
	assert.Contains(t, rec.Problems(), "unparented span: tool_call")
}

func TestFailedAndAbandonedSpans(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	_, failed := diag.Start(rctx, diag.OpCrushHTTP)
	failed.Fail(errors.New("connection refused"), slog.Int("http.status", 0))
	_, abandoned := diag.Start(rctx, diag.OpToolCall)
	abandoned.Abandon("turn ended first")
	root.End()

	snaps.MatchJSON(t, stable(t, rec.Records()))
}

func TestSpanClosesOnce(t *testing.T) {
	ctx, rec := diagtest.New(t)
	_, span := diag.Start(ctx, diag.OpACPIn)
	span.End()
	span.Fail(errors.New("late"))
	span.Abandon("later")

	require.Len(t, rec.Find("span.end"), 1)
	assert.Equal(t, "ok", rec.Find("span.end")[0].String("status"))
}

func TestSpanContextHeldOnAStructParentsLaterWork(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	held := root.Context()
	root.End()
	_ = rctx

	later := diag.ContextWith(ctx, held)
	_, span := diag.Start(later, diag.OpToolCall)
	span.End()

	starts := rec.Find("span.start")
	require.Len(t, starts, 2)
	assert.Equal(t, held.TraceID, starts[1].String("trace_id"))
	assert.Equal(t, held.SpanID, starts[1].String("parent_span_id"))
	got, ok := diag.SpanFrom(later)
	assert.True(t, ok)
	assert.Equal(t, held, got)
}

func TestSpanLinksToAnotherTrace(t *testing.T) {
	ctx, rec := diagtest.New(t)
	_, a := diag.Start(ctx, diag.OpACPIn)
	_, stream := diag.Start(ctx, diag.OpSubscribe, diag.Links(a.Context()))
	stream.End()
	a.End()

	links, ok := rec.Find("span.start")[1]["links"].([]any)
	require.True(t, ok)
	require.Len(t, links, 1)
	assert.Equal(t, map[string]any{"trace_id": a.Context().TraceID, "span_id": a.Context().SpanID}, links[0])
}

func TestParseTraceparent(t *testing.T) {
	const trace, span = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	want := diag.RemoteParent{TraceID: trace, SpanID: span}
	tests := map[string]struct {
		in   string
		want diag.RemoteParent
		ok   bool
	}{
		"valid":                       {"00-" + trace + "-" + span + "-01", want, true},
		"not sampled":                 {"00-" + trace + "-" + span + "-00", want, true},
		"later version":               {"01-" + trace + "-" + span + "-01", want, true},
		"later version with more":     {"cc-" + trace + "-" + span + "-01-extra-fields", want, true},
		"version ff":                  {"ff-" + trace + "-" + span + "-01", diag.RemoteParent{}, false},
		"version 00 with extra":       {"00-" + trace + "-" + span + "-01-x", diag.RemoteParent{}, false},
		"version not hex":             {"0g-" + trace + "-" + span + "-01", diag.RemoteParent{}, false},
		"version upper case":          {"0A-" + trace + "-" + span + "-01", diag.RemoteParent{}, false},
		"empty":                       {"", diag.RemoteParent{}, false},
		"short trace id":              {"00-abc-" + span + "-01", diag.RemoteParent{}, false},
		"zero trace id":               {"00-00000000000000000000000000000000-" + span + "-01", diag.RemoteParent{}, false},
		"zero span id":                {"00-" + trace + "-0000000000000000-01", diag.RemoteParent{}, false},
		"upper case trace":            {"00-4BF92F3577B34DA6A3CE929D0E0E4736-" + span + "-01", diag.RemoteParent{}, false},
		"non hex flags":               {"00-" + trace + "-" + span + "-zz", diag.RemoteParent{}, false},
		"missing flags":               {"00-" + trace + "-" + span, diag.RemoteParent{}, false},
		"later version, bad trace id": {"01-abc-" + span + "-01", diag.RemoteParent{}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := diag.ParseTraceparent(tc.in)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestTraceparentRoundTrips(t *testing.T) {
	ctx, _ := diagtest.New(t)
	_, span := diag.Start(ctx, diag.OpACPIn)
	defer span.End()

	got, ok := diag.ParseTraceparent(span.Context().Traceparent())

	require.True(t, ok)
	assert.Equal(t, diag.RemoteParent{TraceID: span.Context().TraceID, SpanID: span.Context().SpanID}, got)
}

func TestRootWithARemoteParentContinuesTheEditorsTrace(t *testing.T) {
	ctx, rec := diagtest.New(t)
	remote := diag.RemoteParent{TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7"}

	rctx, root := diag.Start(ctx, diag.OpACPIn, diag.WithRemoteParent(remote))
	_, child := diag.Start(rctx, diag.OpToolCall)
	child.End()
	root.End()

	starts := rec.Find("span.start")
	assert.Equal(t, remote.TraceID, starts[0].String("trace_id"))
	assert.Equal(t, remote.SpanID, starts[0].String("parent_span_id"))
	assert.Equal(t, true, starts[0]["remote_parent"])
	assert.NotEqual(t, remote.SpanID, starts[0].String("span_id"), "the bridge's span has its own ID")
	assert.Equal(t, remote.TraceID, starts[1].String("trace_id"), "children stay in the editor's trace")
	assert.Nil(t, starts[1]["remote_parent"])
	snaps.MatchJSON(t, stable(t, rec.Records()))
}

func TestRemoteParentIsIgnoredForAChildKind(t *testing.T) {
	ctx, rec := diagtest.New(t)
	remote := diag.RemoteParent{TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "00f067aa0ba902b7"}
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	_, child := diag.Start(rctx, diag.OpToolCall, diag.WithRemoteParent(remote))
	child.End()
	root.End()

	start := rec.Find("span.start")[1]
	assert.Equal(t, root.Context().TraceID, start.String("trace_id"))
	assert.Equal(t, root.Context().SpanID, start.String("parent_span_id"))
	assert.Nil(t, start["remote_parent"])
}

func TestRecordWithNoSpanIsItsOwnTrace(t *testing.T) {
	ctx, rec := diagtest.New(t)
	logger := slog.New(slog.DiscardHandler)
	_ = logger

	l := loggerOf(ctx, rec)
	l.InfoContext(ctx, "acp sdk says hello", "component", "acp-go-sdk")
	l.InfoContext(ctx, "crush server output", "line", "listening")

	recs := rec.Records()
	require.Len(t, recs, 2)
	for _, r := range recs {
		assert.Len(t, r.String("trace_id"), 32)
		assert.Len(t, r.String("span_id"), 16)
		assert.Equal(t, true, r["one_record_trace"])
	}
	assert.NotEqual(t, recs[0].String("trace_id"), recs[1].String("trace_id"))
	assert.Empty(t, rec.Problems(), "a one-record trace is allowed")
	snaps.MatchJSON(t, stable(t, recs))
}

func TestOrdinaryRecordsCarryTheSpansContextAndAreNotFiltered(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	loggerOf(ctx, rec).InfoContext(rctx, "opening workspace", "env", "ANTHROPIC_API_KEY=sk-live-123")
	root.End()

	r := rec.Find("opening workspace")[0]
	assert.Equal(t, root.Context().TraceID, r.String("trace_id"))
	assert.Equal(t, root.Context().SpanID, r.String("span_id"))
	assert.Nil(t, r["one_record_trace"])
	assert.Equal(t, "ANTHROPIC_API_KEY=sk-live-123", r.String("env"), "content is recorded verbatim")
}

func TestWireRecords(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolACP, Direction: diag.In, Payload: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)})
	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: []byte("data: not json"), Unattributed: "event for an untracked session"})
	root.End()

	wire := rec.Find("wire")
	require.Len(t, wire, 2)
	assert.Equal(t, "DEBUG", wire[0].String("level"))
	assert.Equal(t, map[string]any{"jsonrpc": "2.0", "id": float64(1), "method": "initialize"}, wire[0]["payload"], "JSON is embedded, not escaped")
	assert.InDelta(t, len(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`), wire[0]["bytes"], 0)
	assert.Equal(t, "data: not json", wire[1]["payload"])
	assert.Equal(t, "event for an untracked session", wire[1].String("unattributed"))
	assert.Nil(t, wire[0]["unattributed"])
	snaps.MatchJSON(t, stable(t, rec.Records()))
}

func TestWireIsDebugOnly(t *testing.T) {
	var buf lockedBuffer
	ctx := diag.WithLogger(t.Context(), diag.NewLogger(&buf, slog.LevelInfo))
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolACP, Direction: diag.Out, Payload: []byte(`{}`)})
	root.End()

	assert.NotContains(t, buf.String(), `"wire"`)
}

func TestSpansWithNoLoggerInContextAreSilent(t *testing.T) {
	assert.NotPanics(t, func() {
		ctx, span := diag.Start(context.Background(), diag.OpACPIn)
		diag.Wire(ctx, diag.WireRecord{Payload: []byte(`{}`)})
		span.End()
	})
}

func TestCaptureReportsWhatTheHarnessForbids(t *testing.T) {
	ctx, rec := diagtest.NewUnchecked(t)
	_, never := diag.Start(ctx, diag.OpACPIn)
	_ = never
	_, unparented := diag.Start(ctx, diag.OpToolCall)
	unparented.End()

	problems := rec.Problems()

	assert.Contains(t, problems, "span started and never ended: acp.in")
	assert.Contains(t, problems, "unparented span: tool_call")
}

func TestCaptureReportsARecordWithoutTraceContext(t *testing.T) {
	_, rec := diagtest.NewUnchecked(t)
	_, err := rec.Write([]byte(`{"msg":"bare","level":"INFO"}` + "\n"))
	require.NoError(t, err)

	assert.Equal(t, []string{"record without trace context: bare"}, rec.Problems())
}

func TestCaptureSeesAPayloadRecordedTwiceAcrossSpansOfATrace(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	cctx, call := diag.Start(rctx, diag.OpCrushHTTP)
	line := diag.WireRecord{Protocol: diag.ProtocolCrushHTTP, Direction: diag.Out, Payload: []byte(`{"a":1}`)}

	diag.Wire(rctx, line)
	assert.Empty(t, rec.WireDuplicates())
	diag.Wire(cctx, line)
	call.End()
	root.End()

	assert.Len(t, rec.WireDuplicates(), 1, "the parent and the child both recorded it")
}

func TestEmptyPayloadsAreNotDuplicates(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushHTTP, Direction: diag.Out})
	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushHTTP, Direction: diag.Out})
	root.End()

	assert.Empty(t, rec.WireDuplicates())
}

func TestWireRecordsCarryTheirExtraAttrs(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	diag.Wire(rctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushHTTP, Direction: diag.In, Payload: []byte(`{}`),
		Attrs: []slog.Attr{slog.String("http.method", "GET"), slog.Int("http.status", 200)},
	})
	root.End()

	w := rec.Find("wire")[0]
	assert.Equal(t, "GET", w.String("http.method"))
	assert.InDelta(t, 200, w["http.status"], 0)
}

func TestOpenChildrenAtParentEndAreListed(t *testing.T) {
	ctx, rec := diagtest.NewUnchecked(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	_, child := diag.Start(rctx, diag.OpToolCall)

	root.End()
	assert.Equal(t, []string{"tool_call still open when acp.in ended"}, rec.OpenChildrenAtParentEnd())
	child.End()
}

func TestCaptureSeesAPayloadRecordedTwice(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	line := diag.WireRecord{Protocol: diag.ProtocolACP, Direction: diag.In, Payload: []byte(`{"id":1}`)}

	diag.Wire(rctx, line)
	assert.Empty(t, rec.WireDuplicates())
	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolACP, Direction: diag.Out, Payload: []byte(`{"id":1}`)})
	assert.Empty(t, rec.WireDuplicates(), "the other direction is another payload")
	diag.Wire(rctx, line)
	root.End()

	require.Len(t, rec.WireDuplicates(), 1)
	assert.Contains(t, rec.WireDuplicates()[0], `{"id":1}`)
}

func TestFailWithNoErrorRecordsAnUnknownError(t *testing.T) {
	ctx, rec := diagtest.New(t)
	_, span := diag.Start(ctx, diag.OpACPIn)

	assert.NotPanics(t, func() { span.Fail(nil) })

	end := rec.Find("span.end")[0]
	assert.Equal(t, "error", end.String("status"))
	assert.Equal(t, "unknown error", end.String("error"))
}

func TestOnlyFailedAndAbandonedSpansEndAtWarn(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	_, ok := diag.Start(rctx, diag.OpCrushHTTP)
	ok.End()
	_, failed := diag.Start(rctx, diag.OpCrushHTTP)
	failed.Fail(errors.New("boom"))
	_, abandoned := diag.Start(rctx, diag.OpToolCall)
	abandoned.Abandon("turn ended")
	root.End()

	ends := rec.Find("span.end")
	levels := make([]string, 0, len(ends))
	for _, r := range ends {
		levels = append(levels, r.String("status")+":"+r.String("level"))
	}
	assert.Equal(t, []string{"ok:INFO", "error:WARN", "abandoned:WARN", "ok:INFO"}, levels)
	for _, r := range rec.Find("span.start") {
		assert.Equal(t, "INFO", r.String("level"))
	}
}

func TestAWarnLevelFileStillShowsFailures(t *testing.T) {
	var buf lockedBuffer
	ctx := diag.WithLogger(t.Context(), diag.NewLogger(&buf, slog.LevelWarn))
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	_, failed := diag.Start(rctx, diag.OpCrushHTTP)
	failed.Fail(errors.New("boom"))
	root.End()

	assert.Equal(t, 1, strings.Count(buf.String(), "\n"), "only the failed span's end")
	assert.Contains(t, buf.String(), `"status":"error"`)
}

func TestEmptyWirePayloadIsRecordedAsAnEmptyString(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)

	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushHTTP, Direction: diag.Out})
	root.End()

	w := rec.Find("wire")[0]
	assert.Empty(t, w["payload"])
	assert.IsType(t, "", w["payload"])
	assert.InDelta(t, 0, w["bytes"], 0)
}

func TestAnOneRecordTracesSpanIDMatchesNoSpanStart(t *testing.T) {
	ctx, rec := diagtest.New(t)
	loggerOf(ctx, rec).InfoContext(ctx, "orphan")
	_, root := diag.Start(ctx, diag.OpACPIn)
	root.End()

	orphan := rec.Find("orphan")[0]
	for _, s := range rec.Find("span.start") {
		assert.NotEqual(t, orphan.String("span_id"), s.String("span_id"))
	}
}

func TestTraceFieldsStayTopLevelUnderGroupsAndAttrs(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	l := loggerOf(ctx, rec).With("component", "bridge").WithGroup("req").With("id", 7)

	l.InfoContext(rctx, "inside a group", "method", "session/new")
	root.End()

	r := rec.Find("inside a group")[0]
	assert.Equal(t, root.Context().TraceID, r.String("trace_id"))
	assert.Equal(t, root.Context().SpanID, r.String("span_id"))
	assert.Equal(t, "bridge", r.String("component"))
	group, ok := r["req"].(map[string]any)
	require.True(t, ok, "the group holds the call's own fields: %v", r)
	assert.Equal(t, map[string]any{"id": float64(7), "method": "session/new"}, group)
	assert.NotContains(t, group, "trace_id")
	assert.NotContains(t, group, "span_id")
}

func TestOneRecordTraceFieldsStayTopLevelUnderAGroup(t *testing.T) {
	ctx, rec := diagtest.New(t)

	loggerOf(ctx, rec).WithGroup("sdk").InfoContext(ctx, "orphan in a group", "k", "v")

	r := rec.Find("orphan in a group")[0]
	assert.Len(t, r.String("trace_id"), 32)
	assert.Equal(t, true, r["one_record_trace"])
	assert.Equal(t, map[string]any{"k": "v"}, r["sdk"])
}

func TestZeroOpIsFlaggedAsAnUnknownOp(t *testing.T) {
	ctx, rec := diagtest.NewUnchecked(t)

	rctx, root := diag.Start(ctx, diag.OpACPIn)
	_, span := diag.Start(rctx, diag.Op{})
	span.End()
	root.End()

	start := rec.Find("span.start")[1]
	assert.Equal(t, "unknown", start.String("op"))
	assert.Equal(t, true, start["unknown_op"])
	assert.Contains(t, rec.Problems(), "span with an unknown op")
	assert.Equal(t, "unknown", rec.Find("span.end")[0].String("op"))
}

func TestWithoutSpanLeavesTheLoggerAndDropsTheSpan(t *testing.T) {
	ctx, rec := diagtest.New(t)
	sctx, span := diag.Start(ctx, diag.OpACPIn)

	detached := diag.WithoutSpan(sctx)
	_, inSpan := diag.SpanFrom(sctx)
	_, afterDetach := diag.SpanFrom(detached)
	loggerOf(ctx, rec).InfoContext(detached, "child process output")
	span.End()

	assert.True(t, inSpan)
	assert.False(t, afterDetach, "no current span")
	r := rec.Find("child process output")[0]
	assert.Equal(t, true, r["one_record_trace"], "what is logged with it is a trace of its own")
	assert.NotEqual(t, span.Context().TraceID, r.String("trace_id"))
	assert.NotEqual(t, span.Context().SpanID, r.String("span_id"))
}

// A payload the bridge has parsed is recorded without being scanned for
// validity again: it is embedded as JSON just as a scanned one is.
func TestWireOfAPayloadKnownToBeValidIsEmbeddedAsJSON(t *testing.T) {
	ctx, rec := diagtest.New(t)
	rctx, root := diag.Start(ctx, diag.OpACPIn)
	payload := []byte(`{"type":"run_complete","payload":{"session_id":"s1"}}`)

	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: payload, Valid: true})
	diag.Wire(rctx, diag.WireRecord{Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: payload})
	root.End()

	wire := rec.Find("wire")
	require.Len(t, wire, 2)
	assert.Equal(t, wire[1]["payload"], wire[0]["payload"])
	assert.IsType(t, map[string]any{}, wire[0]["payload"])
}
