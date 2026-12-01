package bridge

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"maps"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
)

// editorConn sends to the editor with the sender's trace context stamped into
// each message's _meta.traceparent, which the writer tap reads to attribute the
// line and strips before the editor sees it.
type editorConn struct{ conn *acp.AgentSideConnection }

func (e editorConn) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	n.Meta = stampedMeta(ctx, n.Meta)
	return e.conn.SessionUpdate(ctx, n)
}

func (e editorConn) RequestPermission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	r.Meta = stampedMeta(ctx, r.Meta)
	return e.conn.RequestPermission(ctx, r)
}

func (e editorConn) CreateElicitation(ctx context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	if r.Form != nil {
		form := *r.Form
		form.Meta = stampedMeta(ctx, form.Meta)
		r.Form = &form
	}
	return e.conn.CreateElicitation(ctx, r)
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
func trackTurn(ctx context.Context, s *session) func() {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return func() {}
	}
	s.turnSpan.Store(&sc)
	return func() { s.turnSpan.Store(nil) }
}

// adopt continues the span the reader tap stamped into a request's _meta, so
// the work a handler does belongs to its acp.in trace.
func (a *Agent) adopt(ctx context.Context, meta acp.Meta) context.Context {
	var traceparent string
	_ = meta.Get("traceparent", &traceparent) // absent when the message was not stamped
	return diag.Adopt(ctx, a.serveCtx, traceparent)
}

// recordNegotiation puts what the editor offered on the initialize span's end
// record, so the diagnostic file shows which capabilities were in effect.
func (a *Agent) recordNegotiation(ctx context.Context, req acp.InitializeRequest, elicitationForm bool) {
	attrs := []slog.Attr{
		slog.Int("protocol_version", int(req.ProtocolVersion)),
		slog.Bool("elicitation_form", elicitationForm),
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

// turnLinks links a session/cancel to the turn it cancels.
func (a *Agent) turnLinks(method, sessionID string) []diag.SpanContext {
	if method != "session/cancel" {
		return nil
	}
	if s := a.session(sessionID); s != nil {
		if sc := s.turnSpan.Load(); sc != nil {
			return []diag.SpanContext{*sc}
		}
	}
	return nil
}
