package diag

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

const (
	traceIDBytes = 16
	spanIDBytes  = 8
)

func newID(n int) string {
	b := make([]byte, n)
	for {
		// crypto/rand.Read does not return an error.
		_, _ = rand.Read(b)
		if !allZero(b) {
			return hex.EncodeToString(b)
		}
	}
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func newTraceID() string { return newID(traceIDBytes) }

func newSpanID() string { return newID(spanIDBytes) }

func isHexID(s string, n int) bool {
	if len(s) != n*2 || strings.Trim(s, "0") == "" {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RemoteParent is a span in another process, named by a W3C traceparent.
type RemoteParent struct {
	TraceID string
	SpanID  string
}

// ParseTraceparent reads a W3C traceparent header value
// (version-traceid-spanid-flags). It reports false for anything that is not a
// valid version 00 value with non-zero IDs.
func ParseTraceparent(s string) (RemoteParent, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[3]) != 2 {
		return RemoteParent{}, false
	}
	if !isHexID(parts[1], traceIDBytes) || !isHexID(parts[2], spanIDBytes) {
		return RemoteParent{}, false
	}
	if _, err := hex.DecodeString(parts[3]); err != nil || parts[3] != strings.ToLower(parts[3]) {
		return RemoteParent{}, false
	}
	return RemoteParent{TraceID: parts[1], SpanID: parts[2]}, true
}

// Traceparent formats a sampled W3C traceparent for the span.
func (c SpanContext) Traceparent() string {
	return "00-" + c.TraceID + "-" + c.SpanID + "-01"
}
