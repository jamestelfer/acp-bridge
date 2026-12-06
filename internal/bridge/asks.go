package bridge

import (
	"context"
	"encoding/json/jsontext"
	"log/slog"
	"sync/atomic"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

type askKind uint8

const (
	askPermission askKind = iota
	askQuestions
)

// ask is a permission request or question batch shown in a session. A session
// holds an ask from the moment the editor is asked until Crush no longer needs
// the answer, so a re-delivery in between, after a resubscribe, is recognised.
type ask struct {
	kind       askKind
	id         string // Crush's permission or batch ID; "" for a request without one
	origin     string // the Crush session that asked: a subagent's when shown through its root
	toolCallID string // the tool call the ask is under
	run        uint64 // set when the session registers the ask; tells it from a later ask with the same ID

	// cancel ends the context a question handler works in; set with
	// session.bindCancel, and read under session.mu. withdrawn records a
	// withdrawal that arrived before cancel was bound.
	cancel    context.CancelFunc
	withdrawn bool
	// cause says why it was withdrawn, for its span; raw is the request as Crush
	// sent it, which a denial of it echoes. session.mu guards cause.
	cause string
	raw   jsontext.Value
	// redelivered is set when Crush delivered the same request again while
	// the handler was busy with it; session.mu guards it.
	redelivered bool

	// The ask's diag span. Whoever takes spanOpen (swaps it from true to false)
	// ends the span, so the handler, a turn that ends, a tool call that
	// finishes and a shutdown cannot end it twice or end another ask's.
	ctx      context.Context
	span     *diag.Span
	spanOpen atomic.Bool
	// settling is set once the handler has begun sending Crush the outcome.
	// From then on the handler ends the span itself: a turn or tool call that
	// ends meanwhile, because Crush moved on as soon as the outcome landed,
	// must not abandon an exchange that is being settled.
	settling atomic.Bool
}

// takeRedelivered reports whether Crush delivered k's request again while it
// was handled, and forgets that.
func (s *session) takeRedelivered(k *ask) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := k.redelivered
	k.redelivered = false
	return r
}

// settlePermission records that the handler is about to send Crush the
// answer, and reports false when the request was withdrawn first: Crush settled
// it, so there is nothing to send.
func (s *session) settlePermission(k *ask) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.withdrawn {
		return false
	}
	k.settling.Store(true)
	return true
}

// unsettlePermission records that the handler is asking the editor again, so
// a withdrawal during that wait is honoured.
func (s *session) unsettlePermission(k *ask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k.settling.Store(false)
}

// withdrawPermissions withdraws the editor-held permission requests that match
// and forgets them: Crush settled each, so the editor's dialog is closed by
// ending its request's context. A request whose answer is already on its way
// to Crush is left alone. cause says why, and becomes the reason its span ends
// abandoned. It returns the requests it withdrew.
func (s *session) withdrawPermissions(cause string, match func(*ask) bool) []*ask {
	s.mu.Lock()
	var cancels []context.CancelFunc
	var out []*ask
	for run, k := range s.asks {
		if k.kind != askPermission || k.settling.Load() || !match(k) {
			continue
		}
		delete(s.asks, run)
		k.withdrawn, k.cause = true, cause
		out = append(out, k)
		if k.cancel != nil {
			cancels = append(cancels, k.cancel)
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return out
}

// withdrawalCause is why k was withdrawn.
func (s *session) withdrawalCause(k *ask) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return k.cause
}

// withdrawSelf withdraws k on behalf of its own handler, for a cause the handler
// learned of itself, such as the editor's connection closing.
func (s *session) withdrawSelf(k *ask, cause string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.withdrawn {
		return
	}
	k.withdrawn, k.cause = true, cause
	delete(s.asks, k.run)
}

// forgetFailedGrant forgets the failed answer for toolCallID: the request is
// settled, so it will not come again.
func (s *session) forgetFailedGrant(toolCallID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, tc := range s.failedGrants {
		if tc == toolCallID {
			delete(s.failedGrants, id)
		}
	}
}

// noteFailedGrant records that the answer to permission id, for toolCallID, did
// not reach Crush, so the request is explained when Crush asks again.
func (s *session) noteFailedGrant(id, toolCallID string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedGrants == nil {
		s.failedGrants = map[string]string{}
	}
	s.failedGrants[id] = toolCallID
}

// takeFailedGrant reports whether permission id's answer failed to reach Crush,
// and forgets that: a request is explained once.
func (s *session) takeFailedGrant(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.failedGrants[id]
	delete(s.failedGrants, id)
	return ok
}

// settle records that the handler is sending Crush the outcome.
func (k *ask) settle() { k.settling.Store(true) }

// takeSpan reports whether the caller now owns ending the ask's span.
func (k *ask) takeSpan() bool { return k.spanOpen.CompareAndSwap(true, false) }

// end ends the ask's span with its outcome, unless something else already did.
func (k *ask) end(err error, abandoned string, attrs ...slog.Attr) {
	if !k.takeSpan() {
		return
	}
	switch {
	case abandoned != "":
		k.span.Abandon(abandoned, attrs...)
	case err != nil:
		k.span.Fail(err, attrs...)
	default:
		k.span.End(attrs...)
	}
}

// addAsk registers k in the session. It returns false, and registers nothing,
// when an ask of the same kind and ID is already pending: Crush re-delivered
// it. An ask with no ID is always registered.
func (s *session) addAsk(k *ask) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.id != "" {
		for _, o := range s.asks {
			if o.kind == k.kind && o.id == k.id {
				o.redelivered = true // Crush asked again while this one is being handled
				return false
			}
		}
	}
	s.askRuns++
	k.run = s.askRuns
	if s.asks == nil {
		s.asks = map[uint64]*ask{}
	}
	s.asks[k.run] = k
	return true
}

// removeAsk forgets k. It reports whether k was still registered.
func (s *session) removeAsk(k *ask) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asks[k.run] != k {
		return false
	}
	delete(s.asks, k.run)
	return true
}

// bindCancel gives k the function that ends its handler's context. If k was
// withdrawn meanwhile, it runs at once.
func (s *session) bindCancel(k *ask, cancel context.CancelFunc) {
	s.mu.Lock()
	k.cancel = cancel
	withdrawn := k.withdrawn
	s.mu.Unlock()
	if withdrawn {
		cancel()
	}
}

// dropAsk forgets a question batch whose outcome did not reach Crush and ends
// its handler's context, so Crush's re-delivery of the batch is handled again.
// A later ask for the same batch is left alone.
func (s *session) dropAsk(k *ask) {
	if !s.removeAsk(k) {
		return
	}
	s.mu.Lock()
	cancel := k.cancel
	k.withdrawn = true
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// withdrawQuestions cancels the question batches that match and forgets them:
// a batch Crush resolved, whose tool call finished or whose session was
// cancelled is never re-delivered as pending.
func (s *session) withdrawQuestions(match func(*ask) bool) {
	s.mu.Lock()
	var cancels []context.CancelFunc
	for run, k := range s.asks {
		if k.kind != askQuestions || !match(k) {
			continue
		}
		delete(s.asks, run)
		k.withdrawn = true
		if k.cancel != nil {
			cancels = append(cancels, k.cancel)
		}
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// openAskSpan makes k's span findable by the events about it. The caller has
// set k.ctx and k.span.
func (s *session) openAskSpan(k *ask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.askSpans == nil {
		s.askSpans = map[uint64]*ask{}
	}
	k.spanOpen.Store(true)
	s.askSpans[k.run] = k
}

// endAsk ends k's span with its outcome, unless something else already did,
// and stops looking for it.
func (s *session) endAsk(k *ask, err error, abandoned string, attrs ...slog.Attr) {
	k.end(err, abandoned, attrs...)
	s.mu.Lock()
	delete(s.askSpans, k.run)
	s.mu.Unlock()
}

// askContext is the context of the open span of the ask with this ID. A failed
// batch is dropped before its span ends, so a stale span can sit beside a
// re-delivered ask's for a moment (attribution only); ending first would lose the re-delivery.
func (s *session) askContext(id string) (context.Context, bool) {
	if id == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.askSpans {
		if k.id == id && k.spanOpen.Load() {
			return k.ctx, true
		}
	}
	return nil, false
}

// takeAskSpans takes the open spans of the asks whose tool call satisfies take.
// With force it takes the asks being settled as well, for a shutdown, when
// nothing will settle them before the file closes. The asks stay registered.
func (s *session) takeAskSpans(force bool, take func(toolCallID string) bool) []*ask {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*ask
	for run, k := range s.askSpans {
		if !k.spanOpen.Load() {
			delete(s.askSpans, run)
			continue
		}
		if (!force && k.settling.Load()) || !take(k.toolCallID) {
			continue
		}
		if k.takeSpan() {
			out = append(out, k)
			delete(s.askSpans, run)
		}
	}
	return out
}
