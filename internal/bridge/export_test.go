package bridge

import (
	"context"
	"io"
	"sync"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// QuestionHandler is the question strategy seam, exported for tests.
type QuestionHandler interface {
	Handle(ctx context.Context, backend Backend, u translate.Update) error
}

// ChatFallbackQuestionHandler is the default strategy.
type ChatFallbackQuestionHandler = chatFallbackQuestionHandler

// Timing is every duration the bridge waits for.
type Timing = timing

// ACPTap is the ACP line tap, exported for tests.
type ACPTap = acpTap

// WithQuestionHandler replaces the question strategy.
func WithQuestionHandler(h QuestionHandler) Option {
	return func(a *Agent) { a.questions = h }
}

// DefaultTiming is what production runs with.
func DefaultTiming() Timing { return defaultTiming() }

// WithTiming changes the durations the bridge waits for. set receives the
// current values, so a test changes only the waits it is about; options apply
// in order.
func WithTiming(set func(*Timing)) Option {
	return func(a *Agent) { set(&a.timing) }
}

// WithEventProcessed calls f after each Crush event has been translated and
// forwarded, so a test can wait for the bridge to catch up rather than for time.
func WithEventProcessed(f func()) Option {
	return func(a *Agent) { a.streams.afterEvent = f }
}

// WithRunIDs replaces how the run ID sent with each prompt is made.
func WithRunIDs(next func() string) Option {
	return func(a *Agent) { a.newRunID = next }
}

// WithListPageSize sets the maximum number of sessions returned per
// session/list page.
func WithListPageSize(n int) Option {
	return func(a *Agent) { a.reg.listPageSize = n }
}

// NewACPTap makes a tap whose handlers adopt nothing.
func NewACPTap(ctx context.Context) *ACPTap {
	return newACPTap(ctx, func(string, string) []diag.SpanContext { return nil })
}

func (t *acpTap) Reader(r io.Reader) io.Reader { return t.reader(r) }
func (t *acpTap) Writer(w io.Writer) io.Writer { return t.writer(w) }
func (t *acpTap) Shutdown(reason string)       { t.shutdown(reason) }

// Editor is how the bridge sends to the editor with a trace context stamped on.
func Editor(conn *acp.Connection) interface {
	SessionUpdate(context.Context, acp.SessionNotification) error
	RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error)
	CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error)
} {
	return editorConn{conn: conn}
}

// WithModePublishing calls f around each publication of a mode change to the
// directory: before it (done false) and after it (done true).
func WithModePublishing(f func(seq uint64, done bool)) Option {
	return func(a *Agent) { a.config.publishing = f }
}

// WithConfigAnswering calls f when a response that carries a session's options, or
// accepts its session/set_mode, is ready, before it is written, so a
// test can let another change go first.
func WithConfigAnswering(f func()) Option {
	return func(a *Agent) { a.config.answering = f }
}

// WithCommandsAdvertised calls f with each session once the commands that
// follow its session/new, session/load or session/resume response are sent.
func WithCommandsAdvertised(f func(sessionID string)) Option {
	return func(a *Agent) { a.config.advertised = f }
}

// WithAgent hands the agent to f as the bridge starts, so a test can ask it
// about its state.
func WithAgent(f func(*Agent)) Option {
	return func(a *Agent) { f(a) }
}

// HoldWrites stalls the editor writes queued in cwd's directory, from the next
// one on, until release is called.
func (a *Agent) HoldWrites(cwd string) (release func()) {
	release, held := a.HoldWritesBehind(cwd)
	<-held
	return release
}

// HoldWritesBehind is HoldWrites for the writes queued after the call: those
// already queued go out first. held is closed once they have.
func (a *Agent) HoldWritesBehind(cwd string) (release func(), held <-chan struct{}) {
	gate, reached := make(chan struct{}), make(chan struct{})
	a.dir(cwd).out.later(func() {
		close(reached)
		<-gate
	})
	return sync.OnceFunc(func() { close(gate) }), reached
}

// QueuedWrites is how many editor writes, and waits for them, cwd's directory
// has queued behind the one under way.
func (a *Agent) QueuedWrites(cwd string) int {
	q := &a.dir(cwd).out
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.queue)
}

// SessionShown reports whether the editor is known to have the session.
func (a *Agent) SessionShown(id string) bool {
	s := a.session(id)
	if s == nil {
		return false
	}
	w := a.dir(s.cwd)
	if w == nil {
		return false
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	return s.shown
}

// SessionStale reports whether the session's state may be out of date: the
// event stream dropped and the session has not caught up since.
func (a *Agent) SessionStale(id string) bool {
	s := a.session(id)
	return s != nil && s.status().Stale
}

// DropSession is the one teardown for a session, as the shutdown runs it.
func (a *Agent) DropSession(id, reason string) { a.dropSession(id, reason) }

// Answering reports whether the session's prompt is being answered.
func (a *Agent) Answering(id string) bool { return a.session(id).status().Phase == phaseAnswering }

// Tracked reports whether the bridge tracks the session.
func (a *Agent) Tracked(id string) bool { return a.session(id) != nil }
