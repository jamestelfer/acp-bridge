package bridge

import (
	"context"
	"io"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
	"github.com/jamestelfer/crush-acp-bridge/internal/translate"
)

// QuestionHandler is the question strategy seam, exported for tests.
type QuestionHandler interface {
	Handle(ctx context.Context, backend Backend, u translate.Update) error
}

// ChatFallbackQuestionHandler is the default strategy.
type ChatFallbackQuestionHandler = chatFallbackQuestionHandler

// WithQuestionHandler replaces the question strategy.
func WithQuestionHandler(h QuestionHandler) Option {
	return func(a *Agent) { a.questions = h }
}

// WithReplyWait bounds how long Serve waits for answers after a disconnect.
func WithReplyWait(d time.Duration) Option {
	return func(a *Agent) { a.replyWait = d }
}

// WithRunIDs replaces how the run ID sent with each prompt is made.
func WithRunIDs(next func() string) Option {
	return func(a *Agent) { a.newRunID = next }
}

// WithHoldQuiet replaces how long held work must look finished before the
// bridge checks with Crush and answers (ADR 15's 400 ms).
func WithHoldQuiet(d time.Duration) Option {
	return func(a *Agent) { a.holdQuiet = d }
}

// HoldQuiet is ADR 15's quiet period.
const HoldQuiet = holdQuiet

// CancelGrace bounds how long a cancelled prompt waits for Crush.
const CancelGrace = cancelGrace

// ACPTap is the ACP line tap, exported for tests.
type ACPTap = acpTap

// NewACPTap makes a tap whose handlers adopt nothing.
func NewACPTap(ctx context.Context) *ACPTap {
	return newACPTap(ctx, func(string, string) []diag.SpanContext { return nil })
}

func (t *acpTap) Reader(r io.Reader) io.Reader { return t.reader(r) }
func (t *acpTap) Writer(w io.Writer) io.Writer { return t.writer(w) }
func (t *acpTap) Shutdown(reason string)       { t.shutdown(reason) }

// Editor is how the bridge sends to the editor with a trace context stamped on.
func Editor(conn *acp.AgentSideConnection) interface {
	SessionUpdate(context.Context, acp.SessionNotification) error
	RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error)
	CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error)
} {
	return editorConn{conn: conn}
}
