package bridge

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// questionHandler settles one batch from Crush's question tool. It returns an
// error only when the outcome did not reach Crush; the batch may then be
// re-delivered and handled again. ctx ends when the batch no longer needs an
// answer, and the handler must not post one after that.
type questionHandler interface {
	Handle(ctx context.Context, backend Backend, u translate.Update) error
}

// batchRun is an active question batch's cancellation.
type batchRun struct {
	run        uint64 // tells this registration from a later one for the same batch
	sessionID  string
	toolCallID string
	cancel     context.CancelFunc
}

func (a *Agent) questionEvent(s *session, u *translate.Update) {
	if u.Kind == translate.QuestionAsked {
		a.askQuestions(s, u)
		return
	}
	a.cancelBatches(func(id string, _ batchRun) bool { return id == u.BatchID })
}

// askQuestions shows a batch on its tool call, then hands it to the question
// handler, unless it already is handling it.
func (a *Agent) askQuestions(s *session, u *translate.Update) {
	if !a.startAsking(u.BatchID) {
		return // re-delivered after a resubscribe while the handler works on it
	}
	sid := acp.SessionId(u.SessionID)
	id := acp.ToolCallId(u.ToolCallID)
	a.ensureToolCall(s, sid, id, cmp.Or(u.ToolName, "question"), acp.ToolCallStatusPending)
	// Paseo shows a request from the tool call it already holds, so the
	// questions go to the tool call first.
	tool, _ := a.spans.ctxFor(s, "", u.ToolCallID)
	a.send(tool, sid, acp.UpdateToolCall(
		id,
		acp.WithUpdateTitle(batchTitle(u.Questions)),
		acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(batchText(u.Questions)))}),
	))

	key := askKey(u.BatchID, u.ToolCallID)
	askCtx, settling := a.spans.startAsk(s, diag.OpQuestion, key, u.ToolCallID,
		slog.String("batch_id", u.BatchID), slog.Int("questions", len(u.Questions)))
	ctx, run := a.beginBatch(askCtx, u)
	// A handler may wait minutes on the editor; do not stall the event loop.
	go func(u translate.Update, backend Backend) {
		// Crush's notification that the batch is resolved cancels ctx as soon
		// as the answer lands, which can be before Handle returns, so the
		// outcome is what the handler did, not what ctx says afterwards.
		settle := &settleRecorder{Backend: backend, settling: settling}
		err := a.questionHandler().Handle(ctx, settle, u)
		switch {
		case err != nil:
			a.log.WarnContext(ctx, "question outcome not delivered",
				"error", err, "batch_id", u.BatchID, "session_id", u.SessionID)
			a.dropBatch(u.BatchID, run)
			a.spans.endAsk(s, key, err, "", settle.end()...)
		case settle.posted.Load():
			a.spans.endAsk(s, key, nil, "", settle.end()...)
		default:
			a.spans.endAsk(s, key, nil, "the batch was withdrawn before it was answered")
		}
	}(*u, a.backend(s.cwd))
}

// settleRecorder notes that a handler sent Crush its outcome for the batch,
// an answer or a cancel.
type settleRecorder struct {
	Backend
	settling *atomic.Bool // the ask's flag, set as the outcome starts to be sent
	posted   atomic.Bool
	mu       sync.Mutex
	outcome  string // "answered" or "cancelled"
	replied  bool   // Crush's reply to the call arrived
	resolved bool   // in that reply: this call resolved the batch
}

func (r *settleRecorder) AnswerQuestions(ctx context.Context, batchID string, answers []crush.QuestionAnswer) (bool, error) {
	r.settling.Store(true)
	resolved, err := r.Backend.AnswerQuestions(ctx, batchID, answers)
	r.note("answered", resolved, err)
	return resolved, err
}

func (r *settleRecorder) CancelQuestions(ctx context.Context, batchID string) (bool, error) {
	r.settling.Store(true)
	resolved, err := r.Backend.CancelQuestions(ctx, batchID)
	r.note("cancelled", resolved, err)
	return resolved, err
}

// note records a call that was made, and Crush's reply when it gave one.
func (r *settleRecorder) note(outcome string, resolved bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posted.Store(true)
	r.outcome = outcome
	r.replied = err == nil
	r.resolved = err == nil && resolved
}

// end is the attributes the question span's end record carries.
func (r *settleRecorder) end() []slog.Attr {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcome == "" {
		return nil
	}
	if !r.replied {
		// No reply was read: the call failed, often because Crush's notification
		// that the batch is resolved cancelled the context first. Whether this
		// call resolved the batch is unknown.
		return []slog.Attr{slog.String("outcome", r.outcome), slog.String("reply", "lost")}
	}
	return []slog.Attr{slog.String("outcome", r.outcome), slog.Bool("resolved", r.resolved)}
}

// questionHandler is the strategy for one batch: the override, when one was
// set, else asking the editor a form if its first initialize offered one, else
// asking in chat.
func (a *Agent) questionHandler() questionHandler {
	switch {
	case a.questions != nil:
		return a.questions
	case a.clientCaps().elicitationForm:
		return &elicitationQuestionHandler{conn: a.editor, log: a.log, fallback: chatFallbackQuestionHandler{}}
	}
	return chatFallbackQuestionHandler{}
}

// beginBatch returns the context a batch runs under. A batch stays registered
// after it is answered, until Crush resolves it, its tool call finishes or the
// session is cancelled, so a re-delivery in between is ignored. Registering
// happens on the event loop, so a later event for the batch always finds it.
func (a *Agent) beginBatch(base context.Context, u *translate.Update) (context.Context, uint64) {
	ctx, cancel := context.WithCancel(base)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.batchRuns++
	a.batches[u.BatchID] = batchRun{run: a.batchRuns, sessionID: u.SessionID, toolCallID: u.ToolCallID, cancel: cancel}
	return ctx, a.batchRuns
}

// dropBatch forgets the registration run made for a batch whose outcome did
// not reach Crush, so Crush's re-delivery of it is handled again. A later
// registration of the same batch, after it was resolved and re-sent, is left
// alone.
func (a *Agent) dropBatch(batchID string, run uint64) {
	a.mu.Lock()
	b, ok := a.batches[batchID]
	ok = ok && b.run == run
	if ok {
		delete(a.batches, batchID)
		delete(a.asking, batchID)
	}
	a.mu.Unlock()
	if ok {
		b.cancel()
	}
}

// cancelBatches cancels the active batches that match and forgets them as
// asked: a batch Crush resolved or whose tool call finished is never
// re-delivered as pending.
func (a *Agent) cancelBatches(match func(id string, b batchRun) bool) {
	a.mu.Lock()
	var cancels []context.CancelFunc
	for id, b := range a.batches {
		if match(id, b) {
			cancels = append(cancels, b.cancel)
			delete(a.batches, id)
			delete(a.asking, id)
		}
	}
	a.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// chatFallbackNote tells the model why its questions were not asked.
const chatFallbackNote = "The user's client cannot show interactive question forms, so none of these questions " +
	"was asked and no answer was given. Do not call the question tool again. Ask the user in plain text, " +
	"or state your assumptions and proceed."

// chatFallbackQuestionHandler answers a batch at once with empty answers and a
// note that sends the model back to asking in chat. It never asks the editor.
type chatFallbackQuestionHandler struct{}

func (chatFallbackQuestionHandler) Handle(ctx context.Context, backend Backend, u translate.Update) error {
	answers := make([]crush.QuestionAnswer, len(u.Questions))
	for i, q := range u.Questions {
		answers[i] = crush.QuestionAnswer{
			QuestionID: q.ID,
			Notes:      map[string]string{crush.QuestionNoteKey: chatFallbackNote},
		}
	}
	// A cancelled or externally resolved batch needs no answer; one now would
	// be late.
	if ctx.Err() == nil {
		if _, err := backend.AnswerQuestions(ctx, u.BatchID, answers); err != nil && ctx.Err() == nil {
			return err
		}
	}
	return nil
}

// elicitationQuestionHandler asks the editor the whole batch as one form. A
// batch that asks for a credential, or that the editor cannot be asked, goes
// to the fallback instead.
type elicitationQuestionHandler struct {
	conn interface {
		CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error)
	}
	log      *slog.Logger
	fallback questionHandler
}

func (h *elicitationQuestionHandler) Handle(ctx context.Context, backend Backend, u translate.Update) error {
	if asksForCredentials(u.Questions) {
		h.log.InfoContext(ctx, "question batch asks for a credential; asking in chat", "batch_id", u.BatchID, "session_id", u.SessionID)
		return h.fallback.Handle(ctx, backend, u)
	}
	resp, err := h.conn.CreateElicitation(ctx, acp.CreateElicitationRequest{Form: elicitationForm(u)})
	switch {
	case ctx.Err() != nil:
		// The batch is gone; the SDK has told the editor to drop the form.
		return nil //nolint:nilerr // err is the cancellation itself
	case err != nil:
		h.log.WarnContext(ctx, "elicitation failed; asking in chat", "error", err, "batch_id", u.BatchID, "session_id", u.SessionID)
		return h.fallback.Handle(ctx, backend, u)
	}

	var answers []crush.QuestionAnswer
	switch {
	case resp.Accept != nil:
		answers = elicitationAnswers(u.Questions, resp.Accept.Content)
	case resp.Decline != nil:
		answers = elicitationAnswers(u.Questions, nil)
	default:
		// Cancelled, or an action this bridge does not know: stop the turn.
		if _, err := backend.CancelQuestions(ctx, u.BatchID); err != nil && ctx.Err() == nil {
			return err
		}
		return nil
	}
	if _, err := backend.AnswerQuestions(ctx, u.BatchID, answers); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// batchTitle is the question tool call's title while the batch waits.
func batchTitle(qs []translate.Question) string {
	if len(qs) == 1 {
		return qs[0].Text
	}
	return fmt.Sprintf("%d questions", len(qs))
}

// batchText lists every question of the batch, for the tool call's content.
func batchText(qs []translate.Question) string {
	parts := make([]string, len(qs))
	for i, q := range qs {
		parts[i] = "**" + q.Text + "**\n\n" + questionText(q)
	}
	return strings.Join(parts, "\n\n")
}

// questionText is a question's description followed by its choices.
func questionText(q translate.Question) string {
	var b strings.Builder
	b.WriteString(q.Description)
	if len(q.Choices) > 0 && q.Description != "" {
		b.WriteString("\n")
	}
	for _, c := range q.Choices {
		b.WriteString("\n- " + c.Label)
		if c.Description != "" {
			b.WriteString(": " + c.Description)
		}
	}
	return strings.TrimSpace(b.String())
}
