package diag

import (
	"context"
	"log/slog"
	"slices"
)

// handler stamps the trace context of the record's context onto each record.
// It keeps the groups and attributes added with WithGroup and WithAttrs
// itself, and applies them after the trace fields, so trace_id and span_id are
// always top-level fields and never inside a group.
type handler struct {
	root slog.Handler
	ops  []scope
}

// scope is one WithGroup (group != "") or WithAttrs (attrs) call.
type scope struct {
	group string
	attrs []slog.Attr
}

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.root.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	sc, ok := SpanFrom(ctx)
	trace := make([]slog.Attr, 0, 3)
	if !ok {
		sc = SpanContext{TraceID: newTraceID(), SpanID: newSpanID()}
		trace = append(trace, slog.Bool("one_record_trace", true))
	}
	trace = append(trace, slog.String("trace_id", sc.TraceID), slog.String("span_id", sc.SpanID))

	inner := h.root.WithAttrs(trace)
	for _, op := range h.ops {
		if op.group != "" {
			inner = inner.WithGroup(op.group)
		} else {
			inner = inner.WithAttrs(op.attrs)
		}
	}
	return inner.Handle(ctx, r)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return handler{root: h.root, ops: append(slices.Clip(h.ops), scope{attrs: attrs})}
}

func (h handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return handler{root: h.root, ops: append(slices.Clip(h.ops), scope{group: name})}
}
