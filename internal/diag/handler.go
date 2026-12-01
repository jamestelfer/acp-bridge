package diag

import (
	"context"
	"log/slog"
)

// handler stamps the trace context of the record's context onto each record.
type handler struct {
	inner slog.Handler
}

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	sc, ok := SpanFrom(ctx)
	if !ok {
		sc = SpanContext{TraceID: newTraceID(), SpanID: newSpanID()}
		r.AddAttrs(slog.Bool("one_record_trace", true))
	}
	r.AddAttrs(slog.String("trace_id", sc.TraceID), slog.String("span_id", sc.SpanID))
	return h.inner.Handle(ctx, r)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return handler{inner: h.inner.WithAttrs(attrs)}
}

func (h handler) WithGroup(name string) slog.Handler {
	return handler{inner: h.inner.WithGroup(name)}
}
