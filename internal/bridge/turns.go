package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// turnTrace records the sessions' turns, tool calls and asks as diag spans. It
// decides no turn state; it only starts and ends the spans the state calls for.
type turnTrace struct {
	serve context.Context // the serve context: the logger, and no span
	// lookup returns the session that shows the events of Crush session id, and
	// id when that is a subagent's session shown through its root; nil when the
	// bridge tracks neither.
	lookup func(id string) (s *session, child string)
}

// sessionTrace holds the spans of the turn a session is in. It never holds a
// span for the session as a whole: a trace is one request-like unit of work.
type sessionTrace struct {
	mu       sync.Mutex
	turn     *diag.SpanContext // the prompt request's span, or the external crush.turn span
	external *diag.Span        // set when turn is a crush.turn this bridge started
	last     *diag.SpanContext // the turn that ended last, which events trailing it belong to
	lastOp   string            // the op of that turn
	lastAt   time.Time         // when it ended
	tools    map[string]openSpan
	asks     map[string]openSpan // permission requests and question batches, by ID
}

// openSpan is a span that has started and not ended, with the context to start
// its children from.
type openSpan struct {
	ctx  context.Context
	span *diag.Span
	tool string // for an ask: the tool call it is under
	// settling is set, for an ask, once its handler has begun sending Crush the
	// outcome. From then on the handler ends the span itself: a turn or tool
	// call that ends meanwhile, because Crush moved on as soon as the outcome
	// landed, must not abandon an exchange that is being settled.
	settling *atomic.Bool
}

// markEnded records the turn that just ended, with t.mu held.
func (t *sessionTrace) markEnded(sc *diag.SpanContext, op string) {
	t.last, t.lastOp, t.lastAt = sc, op, time.Now()
}

// endedAgo says which turn ended last and how long ago, when none is under way.
func (t *sessionTrace) endedAgo() (op string, ago time.Duration, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.turn != nil || t.last == nil {
		return "", 0, false
	}
	return t.lastOp, time.Since(t.lastAt), true
}

func (t *sessionTrace) turnContext() (diag.SpanContext, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.turn == nil {
		return diag.SpanContext{}, false
	}
	return *t.turn, true
}

// ctxFor returns the context of the most specific span the session has for what
// an event or update is about: the ask, else the tool call, else the turn, else
// the turn that ended last. It reports the context of the serve context alone
// when there is none.
func (t *turnTrace) ctxFor(s *session, askID, toolCallID string) (context.Context, bool) {
	s.trace.mu.Lock()
	defer s.trace.mu.Unlock()
	if o, ok := s.trace.asks[askID]; ok && askID != "" {
		return o.ctx, true
	}
	if o, ok := s.trace.tools[toolCallID]; ok && toolCallID != "" {
		return o.ctx, true
	}
	switch {
	case s.trace.turn != nil:
		return diag.ContextWith(t.serve, *s.trace.turn), true
	case s.trace.last != nil:
		return diag.ContextWith(t.serve, *s.trace.last), true
	}
	return t.serve, false
}

// isTurnWork reports whether an update shows that a turn is under way.
func isTurnWork(u translate.Update) bool {
	switch u.Kind {
	case translate.UserChunk, translate.MessageChunk, translate.ThoughtChunk,
		translate.ToolCallStarted, translate.ToolCallInput, translate.ToolCallFinished,
		translate.PermissionRequested, translate.QuestionAsked:
		return true
	}
	return false
}

// routeEvent starts an external turn when an event shows another client's turn
// under way, and returns the context the event is recorded on, with the reason
// it is attributed to the stream instead when it belongs to no span of a
// tracked session.
//
// An event that trails a turn that has ended is recorded on that turn with
// after_turn_end and ms_since_turn_end, so it is not read as part of the turn;
// session bookkeeping that trails a turn is unattributed, naming the turn.
func (t *turnTrace) routeEvent(w *workspace, keys crushevent.Keys, keysErr error, updates []translate.Update) (context.Context, string, []slog.Attr) {
	stream := t.streamCtx(w)
	switch {
	case keysErr != nil:
		return stream, "unparseable event: " + keysErr.Error(), nil
	case keys.SessionID == "":
		return stream, "event names no session", nil
	}
	// A subagent's event belongs to the root session's spans; its work never
	// starts a turn of the root's own.
	s, child := t.lookup(keys.SessionID)
	if s == nil {
		return stream, "event for an untracked session", nil
	}
	if _, ok := s.trace.turnContext(); !ok && child == "" && slices.ContainsFunc(updates, isTurnWork) {
		t.startExternalTurn(s, keys.SessionID, w)
	}

	askID := cmpOr(keys.PermissionID, keys.BatchID)
	toolID := s.trace.lastOpenTool(child, keys.ToolCallIDs)
	metadata := keys.Type == "session" || keys.Type == "client_session"
	if op, ago, trailing := s.trace.endedAgo(); trailing {
		ms := ago.Milliseconds()
		if metadata {
			return stream, fmt.Sprintf("session metadata outside a turn (follows the %s turn that ended %dms earlier)", op, ms), nil
		}
		ctx, _ := t.ctxFor(s, "", "")
		return ctx, "", []slog.Attr{slog.Bool("after_turn_end", true), slog.Int64("ms_since_turn_end", ms)}
	}
	if ctx, ok := t.ctxFor(s, askID, toolID); ok {
		return ctx, "", nil
	}
	if metadata {
		return stream, "session metadata outside a turn", nil
	}
	return stream, "no turn in progress for the session", nil
}

// lastOpenTool returns the last of ids, an event's tool calls, whose span is
// open, or "". A subagent's tool calls are open under their ID in the root
// session, namespaced by child.
func (t *sessionTrace) lastOpenTool(child string, ids []string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range slices.Backward(ids) {
		if child != "" {
			id = childToolCallID(child, id)
		}
		if _, open := t.tools[id]; open {
			return id
		}
	}
	return ""
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// streamCtx is the context of the directory's current event stream span.
func (t *turnTrace) streamCtx(w *workspace) context.Context {
	if sc := w.stream.Load(); sc != nil {
		return diag.ContextWith(t.serve, *sc)
	}
	return t.serve
}

// startExternalTurn starts the crush.turn root for a turn another Crush client
// runs in s, linked to the stream that delivered its first event.
func (t *turnTrace) startExternalTurn(s *session, id string, w *workspace) {
	var opts []diag.StartOption
	if sc := w.stream.Load(); sc != nil {
		opts = append(opts, diag.Links(*sc))
	}
	opts = append(opts, diag.Attrs(slog.String("session_id", id)))
	_, span := diag.Start(t.serve, diag.OpCrushTurn, opts...)
	sc := span.Context()
	s.trace.mu.Lock()
	defer s.trace.mu.Unlock()
	if s.trace.turn != nil {
		span.Abandon("a prompt started first")
		return
	}
	s.trace.turn, s.trace.external = &sc, span
}

// endExternalTurn ends the crush.turn the bridge started for s, if there is one,
// abandoning what is still open under it. A turn cut short, rather than ended by
// a prompt, ends abandoned.
func (t *turnTrace) endExternalTurn(s *session, endedBy string, abandon bool) {
	s.trace.mu.Lock()
	span, open := s.trace.takeExternal()
	s.trace.mu.Unlock()
	finishExternal(span, open, endedBy, abandon)
}

// takeExternal removes the external turn and the spans open under it, with t.mu
// held. It returns nil when there is no external turn.
func (t *sessionTrace) takeExternal() (*diag.Span, openSpans) {
	span := t.external
	if span == nil {
		return nil, openSpans{}
	}
	t.markEnded(t.turn, diag.OpCrushTurn.String())
	t.turn, t.external = nil, nil
	return span, t.takeOpen(false)
}

// openSpans are the tool call, permission and question spans of a turn.
type openSpans struct{ tools, asks map[string]openSpan }

// takeOpen removes the session's open spans, with t.mu held.
//
// With force it takes the asks being settled as well, for a shutdown, when
// nothing will settle them before the file closes.
func (t *sessionTrace) takeOpen(force bool) openSpans {
	return t.takeOpenWhere(force, func(string) bool { return true })
}

// takeOwnOpen is takeOpen(false) for the spans of the session's own tool
// calls. A subagent's tool calls and permission requests, relayed through the
// session (their tool call IDs name the child's session), outlive the
// session's turns, so their spans stay open.
func (t *sessionTrace) takeOwnOpen() openSpans {
	return t.takeOpenWhere(false, func(toolCallID string) bool { return !subagent.IsChild(toolCallID) })
}

// takeOpenWhere removes the open spans whose tool call satisfies take, with
// t.mu held; see takeOpen for force.
func (t *sessionTrace) takeOpenWhere(force bool, take func(toolCallID string) bool) openSpans {
	open := openSpans{}
	for id, tool := range t.tools {
		if !take(id) {
			continue
		}
		if open.tools == nil {
			open.tools = map[string]openSpan{}
		}
		open.tools[id] = tool
		delete(t.tools, id)
	}
	for id, ask := range t.asks {
		if (!force && ask.settling.Load()) || !take(ask.tool) {
			continue
		}
		if open.asks == nil {
			open.asks = map[string]openSpan{}
		}
		open.asks[id] = ask
		delete(t.asks, id)
	}
	return open
}

func (o openSpans) abandon(reason string) {
	for _, s := range o.asks {
		s.span.Abandon(reason)
	}
	for _, s := range o.tools {
		s.span.Abandon(reason)
	}
}

// finishExternal ends an external turn taken with takeExternal, outside t.mu.
func finishExternal(span *diag.Span, open openSpans, endedBy string, abandon bool) {
	if span == nil {
		return
	}
	open.abandon(endedBy)
	if abandon {
		span.Abandon(endedBy)
		return
	}
	span.End(slog.String("ended_by", endedBy))
}

// startTool starts the span of a tool call under the session's turn.
func (t *turnTrace) startTool(s *session, u *translate.Update) {
	t.startToolSpan(s, u.ToolCallID, u.ToolName)
}

func (t *turnTrace) startToolSpan(s *session, toolCallID, toolName string) {
	s.trace.mu.Lock()
	if _, ok := s.trace.tools[toolCallID]; ok {
		s.trace.mu.Unlock()
		return
	}
	s.trace.mu.Unlock()
	parent, _ := t.ctxFor(s, "", "")
	ctx, span := diag.Start(parent, diag.OpToolCall, diag.Attrs(
		slog.String("tool_call_id", toolCallID), slog.String("tool_name", toolName)))
	s.trace.mu.Lock()
	defer s.trace.mu.Unlock()
	if s.trace.tools == nil {
		s.trace.tools = map[string]openSpan{}
	}
	s.trace.tools[toolCallID] = openSpan{ctx: ctx, span: span}
}

// endTool ends a tool call's span with its outcome.
func (t *turnTrace) endTool(s *session, u *translate.Update) {
	s.trace.mu.Lock()
	o, ok := s.trace.tools[u.ToolCallID]
	delete(s.trace.tools, u.ToolCallID)
	var orphaned []openSpan
	for id, ask := range s.trace.asks {
		if ask.tool == u.ToolCallID && !ask.settling.Load() {
			orphaned = append(orphaned, ask)
			delete(s.trace.asks, id)
		}
	}
	s.trace.mu.Unlock()
	// The tool call finished before the editor answered its permission or
	// question: that exchange has no outcome left to report.
	for _, ask := range orphaned {
		ask.span.Abandon("the tool call finished first")
	}
	if !ok {
		return
	}
	if u.IsError {
		o.span.Fail(errToolFailed, slog.String("outcome", "failed"))
		return
	}
	o.span.End(slog.String("outcome", "completed"))
}

type constError string

func (e constError) Error() string { return string(e) }

const errToolFailed = constError("the tool call failed")

// startAsk starts the span of a permission request or question batch under its
// tool call, or the turn, and returns the context to work in.
func (t *turnTrace) startAsk(s *session, op diag.Op, id, toolCallID string, attrs ...slog.Attr) (context.Context, *atomic.Bool) {
	parent, _ := t.ctxFor(s, "", toolCallID)
	ctx, span := diag.Start(parent, op, diag.Attrs(attrs...))
	s.trace.mu.Lock()
	defer s.trace.mu.Unlock()
	if s.trace.asks == nil {
		s.trace.asks = map[string]openSpan{}
	}
	settling := new(atomic.Bool)
	s.trace.asks[id] = openSpan{ctx: ctx, span: span, tool: toolCallID, settling: settling}
	return ctx, settling
}

// endAsk ends the span of a permission request or question batch.
func (t *turnTrace) endAsk(s *session, id string, err error, abandoned string, attrs ...slog.Attr) {
	s.trace.mu.Lock()
	o, ok := s.trace.asks[id]
	delete(s.trace.asks, id)
	s.trace.mu.Unlock()
	switch {
	case !ok:
	case abandoned != "":
		o.span.Abandon(abandoned, attrs...)
	case err != nil:
		o.span.Fail(err, attrs...)
	default:
		o.span.End(attrs...)
	}
}

// abandonOpen ends every tool call, permission and question span still open in
// s as abandoned: its turn or stream ended before it did.
func (t *turnTrace) abandonOpen(s *session, reason string) {
	s.trace.mu.Lock()
	open := s.trace.takeOpen(false)
	s.trace.mu.Unlock()
	open.abandon(reason)
}

// abandonAll is abandonOpen for a shutdown: it takes the asks that are being
// settled too, because the process is stopping and their handlers may not get
// to end them.
func (t *turnTrace) abandonAll(s *session, reason string) {
	s.trace.mu.Lock()
	open := s.trace.takeOpen(true)
	s.trace.mu.Unlock()
	open.abandon(reason)
}

// endTurn ends the session's turn at TurnEnded: an external crush.turn ends
// here; a prompt's span ends with its response, when its run completes, and
// records how the run ended then. Anything still open under it is abandoned,
// apart from the tool calls and permission requests of a subagent relayed
// through the session, which outlive the turn.
func (t *turnTrace) endTurn(s *session, u *translate.Update) {
	s.trace.mu.Lock()
	external := s.trace.external
	turn := s.trace.turn
	if turn != nil {
		op := diag.OpACPIn
		if external != nil {
			op = diag.OpCrushTurn
		}
		s.trace.markEnded(turn, op.String())
	}
	if external != nil {
		s.trace.turn, s.trace.external = nil, nil
	}
	open := s.trace.takeOwnOpen()
	s.trace.mu.Unlock()
	open.abandon("turn ended")
	if external != nil {
		external.End(slog.String("provider", u.Provider), slog.String("model", u.Model),
			slog.String("stop_reason", u.StopReason))
	}
}

// abandonAllTurns ends every external turn and abandons every open span of the
// sessions, at shutdown, when nothing more will arrive to end them.
func (t *turnTrace) abandonAllTurns(sessions []*session, reason string) {
	for _, s := range sessions {
		t.endExternalTurn(s, reason, true)
		t.abandonAll(s, reason)
	}
}
