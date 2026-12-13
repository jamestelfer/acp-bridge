package bridge

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"maps"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// editorConn sends to the editor with the sender's trace context stamped into
// each message's _meta.traceparent, which the writer tap reads to attribute the
// line and strips before the editor sees it.
type editorConn struct{ conn *acp.Connection }

func (e editorConn) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	n.Meta = stampedMeta(ctx, n.Meta)
	return e.conn.SendNotification(ctx, acp.ClientMethodSessionUpdate, n)
}

func (e editorConn) RequestPermission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	r.Meta = stampedMeta(ctx, r.Meta)
	return acp.SendRequest[acp.RequestPermissionResponse](e.conn, ctx, acp.ClientMethodSessionRequestPermission, r)
}

func (e editorConn) CreateElicitation(ctx context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	if r.Form != nil {
		form := *r.Form
		form.Meta = stampedMeta(ctx, form.Meta)
		r.Form = &form
	}
	return acp.SendRequest[acp.CreateElicitationResponse](e.conn, ctx, acp.ClientMethodElicitationCreate, r)
}

// stampedMeta is meta with the traceparent of the span in ctx, or meta as it is
// when ctx has no span.
func stampedMeta(ctx context.Context, meta acp.Meta) acp.Meta {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return meta
	}
	out := make(acp.Meta, len(meta)+1)
	maps.Copy(out, meta)
	_ = out.Set("traceparent", sc.Traceparent()) // a string always encodes
	return out
}

// trackTurn records the span of the prompt request on its session until the
// returned function runs, so a session/cancel can link to the turn.
func (t *turnTrace) trackTurn(ctx context.Context, s *session) func() {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return func() {}
	}
	// Ending another client's turn and starting this one are one step: an
	// external turn that started in between would be left under the prompt's.
	s.trace.mu.Lock()
	external, tools := s.trace.takeExternal()
	s.trace.turn = &sc
	s.trace.mu.Unlock()
	finishExternal(external, s.openUnder(external, tools), "a prompt started", false)
	return func() {
		s.trace.mu.Lock()
		if s.trace.turn == &sc {
			s.trace.markEnded(&sc, diag.OpACPIn.String())
			s.trace.turn = nil
		}
		s.trace.mu.Unlock()
		t.abandonOpen(s, "turn ended")
	}
}

// adopt continues the span the reader tap stamped into a request's _meta, so
// the work a handler does belongs to its acp.in trace.
func (a *Agent) adopt(ctx context.Context, meta acp.Meta) context.Context {
	var traceparent string
	_ = meta.Get("traceparent", &traceparent) // absent when the message was not stamped
	return diag.Adopt(ctx, a.serveCtx, traceparent)
}

// recordNegotiation puts the capabilities in effect on the initialize span's
// end record, so the diagnostic file shows which gates were open. The client
// info and capabilities are what this initialize sent; a repeat is marked, and
// its gates are the first initialize's.
func (a *Agent) recordNegotiation(ctx context.Context, req acp.InitializeRequest, in clientCaps, repeated bool) {
	attrs := []slog.Attr{
		slog.Int("protocol_version", int(req.ProtocolVersion)),
		slog.Bool("elicitation_form", in.elicitationForm),
		slog.Bool("session_compaction", in.sessionCompaction),
		slog.Bool("config_boolean", in.configBoolean),
		slog.Bool("subagents", in.subagents),
	}
	if repeated {
		attrs = append(attrs, slog.Bool("initialize_repeated", true))
	}
	if caps, err := json.Marshal(req.ClientCapabilities); err == nil {
		attrs = append(attrs, slog.Any("client.capabilities", jsontext.Value(caps)))
	}
	if req.ClientInfo != nil {
		if info, err := json.Marshal(req.ClientInfo); err == nil {
			attrs = append(attrs, slog.Any("client.info", jsontext.Value(info)))
		}
	}
	a.tap.addEndAttrs(ctx, attrs...)
}

// turnLinks is what a new request links to: a session/cancel to the turn it
// cancels, and a session/prompt to the directory's current event stream.
func (a *Agent) turnLinks(method, sessionID string) []diag.SpanContext {
	s := a.visibleSession(sessionID)
	if s == nil {
		return nil
	}
	switch method {
	case "session/cancel", agentMethodSessionSteering:
		if sc, ok := s.trace.turnContext(); ok {
			return []diag.SpanContext{sc}
		}
	case "session/prompt":
		if w := a.dir(s.cwd); w != nil {
			if sc := w.stream.Load(); sc != nil {
				return []diag.SpanContext{*sc}
			}
		}
	}
	return nil
}
