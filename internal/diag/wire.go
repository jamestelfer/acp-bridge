package diag

import (
	"context"
	"encoding/json/jsontext"
	"log/slog"
)

// Protocol names what a wire record travelled over.
type Protocol string

// The protocols the bridge speaks.
const (
	ProtocolACP       Protocol = "acp"
	ProtocolCrushHTTP Protocol = "crush_http"
	ProtocolCrushSSE  Protocol = "crush_sse"
)

// Direction is the way a payload travelled, from the bridge's side.
type Direction string

// The two directions.
const (
	In  Direction = "in"
	Out Direction = "out"
)

// WireRecord is one payload exchanged with the editor or with Crush.
type WireRecord struct {
	Protocol  Protocol
	Direction Direction
	Payload   []byte
	// Valid says the payload is already known to be valid JSON, as one the
	// bridge parsed is, so it is not scanned again to find out.
	Valid bool
	// Attrs are extra fields of the record, such as an HTTP method and path.
	Attrs []slog.Attr
	// Unattributed says why the payload is on this span although it does not
	// belong to it: malformed input, an event for an untracked session.
	Unattributed string
}

// Wire records w on the span in ctx, at debug level only.
func Wire(ctx context.Context, w WireRecord) {
	l := loggerFrom(ctx)
	if !l.Enabled(ctx, slog.LevelDebug) {
		return
	}
	attrs := []slog.Attr{
		slog.String("protocol", string(w.Protocol)),
		slog.String("direction", string(w.Direction)),
		slog.Int("bytes", len(w.Payload)),
		payloadAttr(w.Payload, w.Valid),
	}
	attrs = append(attrs, w.Attrs...)
	if w.Unattributed != "" {
		attrs = append(attrs, slog.String("unattributed", w.Unattributed))
	}
	l.LogAttrs(ctx, slog.LevelDebug, "wire", attrs...)
}

func payloadAttr(b []byte, valid bool) slog.Attr {
	if v := jsontext.Value(b); valid || v.IsValid() {
		return slog.Any("payload", v.Clone())
	}
	return slog.String("payload", string(b))
}
