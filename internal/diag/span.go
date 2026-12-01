package diag

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Op names a kind of operation. Call sites pass one of the values below;
// only this package can make an Op, so no caller can invent a kind, such as one
// scoped to a whole session. The unexported policy table decides which kinds
// start a trace.
type Op struct{ name string }

// String is the op field recorded on a span's start and end. The zero Op,
// which no call site should pass, is "unknown".
func (o Op) String() string {
	if o.name == "" {
		return "unknown"
	}
	return o.name
}

// The operation kinds. The roots, which each start a trace, come first.
var (
	OpStartup   = Op{"bridge.start"}
	OpACPIn     = Op{"acp.in"}
	OpCrushTurn = Op{"crush.turn"}
	OpSubscribe = Op{"crush.subscribe"}
	OpReconnect = Op{"crush.reconnect"}
	OpCleanup   = Op{"cleanup"}

	OpACPOut      = Op{"acp.out"}
	OpToolCall    = Op{"tool_call"}
	OpPermission  = Op{"permission"}
	OpElicitation = Op{"elicitation"}
	OpQuestion    = Op{"question"}
	OpCrushHTTP   = Op{"crush.http"}
	OpCrushStream = Op{"crush.stream"}
)

// roots is the policy table: the operations that start a trace. Everything
// else is a child of the span in the context.
var roots = map[Op]bool{
	OpStartup:   true,
	OpACPIn:     true,
	OpCrushTurn: true,
	OpSubscribe: true,
	OpReconnect: true,
	OpCleanup:   true,
}

// SpanContext identifies a span. It may be held on a long-lived struct and
// restored onto a context with ContextWith, to parent work that outlives the
// request that started it.
type SpanContext struct {
	TraceID string
	SpanID  string
}

// IsValid reports whether c names a span.
func (c SpanContext) IsValid() bool {
	return isHexID(c.TraceID, traceIDBytes) && isHexID(c.SpanID, spanIDBytes)
}

type ctxKey int

const (
	spanKey ctxKey = iota
	loggerKey
)

// WithLogger returns a context whose spans and wire records go to l.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey, l)
}

func loggerFrom(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey).(*slog.Logger); ok {
		return l
	}
	return discard
}

var discard = slog.New(slog.DiscardHandler)

// WithoutSpan returns ctx without a current span, so what is logged with it is
// a trace of one record. It is for work that outlives the operation that began
// it, such as a child process's output.
func WithoutSpan(ctx context.Context) context.Context {
	return context.WithValue(ctx, spanKey, nil)
}

// LoggerFrom returns the logger WithLogger put in ctx, or one that discards.
func LoggerFrom(ctx context.Context) *slog.Logger { return loggerFrom(ctx) }

// SpanFrom returns the span in ctx, if any.
func SpanFrom(ctx context.Context) (SpanContext, bool) {
	c, ok := ctx.Value(spanKey).(SpanContext)
	return c, ok
}

// ContextWith returns a context whose current span is c.
func ContextWith(ctx context.Context, c SpanContext) context.Context {
	return context.WithValue(ctx, spanKey, c)
}

// Span is one operation. End, Fail or Abandon closes it; the first call wins.
type Span struct {
	ctx    context.Context
	op     Op
	sc     SpanContext
	start  time.Time
	closed atomic.Bool
}

type startConfig struct {
	attrs  []slog.Attr
	links  []SpanContext
	remote *RemoteParent
}

// StartOption adjusts how a span starts.
type StartOption func(*startConfig)

// Attrs adds the span's domain identifiers to its start record.
func Attrs(attrs ...slog.Attr) StartOption {
	return func(c *startConfig) { c.attrs = append(c.attrs, attrs...) }
}

// Links links the span to spans in other traces.
func Links(links ...SpanContext) StartOption {
	return func(c *startConfig) { c.links = append(c.links, links...) }
}

// WithRemoteParent continues an editor's trace. It applies only to an
// operation that starts a trace; for any other it is ignored.
func WithRemoteParent(p RemoteParent) StartOption {
	return func(c *startConfig) { c.remote = &p }
}

// Start begins a span for op and returns a context carrying it. A root
// operation starts a new trace. Any other operation is a child of the span in
// ctx; with none, it becomes a root marked unparented.
func Start(ctx context.Context, op Op, opts ...StartOption) (context.Context, *Span) {
	var cfg startConfig
	for _, o := range opts {
		o(&cfg)
	}

	parent, hasParent := SpanFrom(ctx)
	sc := SpanContext{SpanID: newSpanID()}
	attrs := []slog.Attr{slog.String("op", op.String())}
	switch {
	case roots[op] && cfg.remote != nil:
		sc.TraceID = cfg.remote.TraceID
		attrs = append(attrs, slog.String("parent_span_id", cfg.remote.SpanID), slog.Bool("remote_parent", true))
	case roots[op]:
		sc.TraceID = newTraceID()
	case hasParent:
		sc.TraceID = parent.TraceID
		attrs = append(attrs, slog.String("parent_span_id", parent.SpanID))
	default:
		sc.TraceID = newTraceID()
		attrs = append(attrs, slog.Bool("unparented", true))
	}
	if op == (Op{}) {
		attrs = append(attrs, slog.Bool("unknown_op", true))
	}
	if len(cfg.links) > 0 {
		attrs = append(attrs, linksAttr(cfg.links))
	}
	attrs = append(attrs, cfg.attrs...)

	s := &Span{ctx: ContextWith(ctx, sc), op: op, sc: sc, start: time.Now()}
	loggerFrom(ctx).LogAttrs(s.ctx, slog.LevelInfo, "span.start", attrs...)
	return s.ctx, s
}

func linksAttr(links []SpanContext) slog.Attr {
	vals := make([]any, len(links))
	for i, l := range links {
		vals[i] = map[string]string{"trace_id": l.TraceID, "span_id": l.SpanID}
	}
	return slog.Any("links", vals)
}

// Context returns the span's identity, to hold on a struct.
func (s *Span) Context() SpanContext { return s.sc }

// End closes the span as successful. attrs are identifiers learned during it.
func (s *Span) End(attrs ...slog.Attr) { s.finish("ok", attrs) }

// Fail closes the span with err.
func (s *Span) Fail(err error, attrs ...slog.Attr) {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	s.finish("error", append([]slog.Attr{slog.String("error", msg)}, attrs...))
}

// Abandon closes a span whose outcome will never arrive, such as a tool call
// whose turn ended first.
func (s *Span) Abandon(reason string, attrs ...slog.Attr) {
	s.finish("abandoned", append([]slog.Attr{slog.String("reason", reason)}, attrs...))
}

func (s *Span) finish(status string, attrs []slog.Attr) {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	all := make([]slog.Attr, 0, len(attrs)+3)
	all = append(all,
		slog.String("op", s.op.String()),
		slog.Float64("duration_ms", float64(time.Since(s.start))/float64(time.Millisecond)),
		slog.String("status", status),
	)
	all = append(all, attrs...)
	level := slog.LevelInfo
	if status != "ok" {
		level = slog.LevelWarn
	}
	loggerFrom(s.ctx).LogAttrs(s.ctx, level, "span.end", all...)
}

// Adopt returns ctx carrying the logger of from and the span a traceparent
// names, so a handler that was started from a stamped message continues that
// span. An absent or invalid traceparent leaves the span out.
func Adopt(ctx, from context.Context, traceparent string) context.Context {
	ctx = WithLogger(ctx, loggerFrom(from))
	if p, ok := ParseTraceparent(traceparent); ok {
		ctx = ContextWith(ctx, p.SpanContext())
	}
	return ctx
}

// Link records that the span in ctx is related to spans in other traces, after
// it started. It writes a "span.link" record naming them.
func Link(ctx context.Context, links ...SpanContext) {
	if _, ok := SpanFrom(ctx); !ok || len(links) == 0 {
		return
	}
	loggerFrom(ctx).LogAttrs(ctx, slog.LevelInfo, "span.link", linksAttr(links))
}
