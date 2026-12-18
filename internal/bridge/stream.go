package bridge

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// streamRunner owns workspace lifecycle, SSE stream consumption, resubscribe,
// reconnect, and stream-gap catch-up for every open directory.
type streamRunner struct {
	a          *Agent
	open       Opener
	workspaces map[string]*workspace    // by directory; guarded by Agent.mu
	reconnects map[string]chan struct{} // closed when a directory reconnects; guarded by Agent.mu
	// afterEvent, when set, runs once an event of a directory's stream has
	// been forwarded and its updates written. Tests use it to know the bridge
	// has caught up.
	afterEvent func()
}

func (r *streamRunner) init(a *Agent, open Opener) {
	r.a = a
	r.open = open
	r.workspaces = map[string]*workspace{}
	r.reconnects = map[string]chan struct{}{}
}

// dir returns the workspace for cwd, or nil when the bridge has not opened it.
func (r *streamRunner) dir(cwd string) *workspace {
	if r.a == nil {
		return nil
	}
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	return r.workspaces[cwd]
}

// backend returns the current backend for cwd, or nil while it is not open.
// Reconnecting replaces it.
func (r *streamRunner) backend(cwd string) Backend {
	if r.a == nil {
		return nil
	}
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if w, ok := r.workspaces[cwd]; ok {
		return w.be
	}
	return nil
}

// workspace returns the backend for cwd, opening it and starting its event
// loop on first use. Opening may wait for a server to start, so it runs
// without Agent.mu; concurrent callers for one directory share a single open,
// and a failed open is retried by the next caller.
func (r *streamRunner) workspace(ctx context.Context, cwd string) (Backend, error) {
	r.a.mu.Lock()
	w, ok := r.workspaces[cwd]
	if !ok {
		w = &workspace{cwd: cwd, ready: make(chan struct{}), tr: translate.New()}
		r.workspaces[cwd] = w
	}
	r.a.mu.Unlock()

	if !ok {
		r.openWorkspace(ctx, cwd, w)
	}
	select {
	case <-w.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if w.err != nil {
		return nil, w.err
	}
	if err := r.unsupportedIn(cwd); err != nil {
		return nil, err
	}
	return r.backend(cwd), nil
}

// unsupportedIn is the error session requests for cwd fail with once Crush there
// has come back as a version the bridge does not support, or nil.
func (r *streamRunner) unsupportedIn(cwd string) error {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	w, ok := r.workspaces[cwd]
	if !ok || w.unsupported == nil {
		return nil
	}
	return internalError(fmt.Sprintf("crush in %s can no longer be used: %v; restart the agent once Crush is upgraded", cwd, w.unsupported))
}

// openWorkspace connects w, the pending entry for cwd, and releases its
// waiters. On failure it removes the entry so a later call opens it afresh.
func (r *streamRunner) openWorkspace(ctx context.Context, cwd string, w *workspace) {
	defer close(w.ready)
	b, events, stream, err := r.connect(ctx, cwd, true)
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	if err != nil {
		w.err = err
		delete(r.workspaces, cwd)
		return
	}
	w.be = b
	w.stream.Store(&stream)
	r.a.log.InfoContext(ctx, "workspace opened", "cwd", cwd, "crush.version", crushVersionOf(b))
	go r.follow(events, cwd, w)
}

// connect opens cwd, restores the mode last known there (restoreMode), and
// subscribes to its events, which last until the bridge stops. It returns
// the span of the event stream. With subscribeRoot the stream opens under a
// crush.subscribe trace of its own, linked to the operation in ctx; otherwise it
// opens under the span in ctx, such as a reconnect.
func (r *streamRunner) connect(ctx context.Context, cwd string, subscribeRoot bool) (Backend, <-chan []byte, diag.SpanContext, error) {
	prevID := workspaceID(r.backend(cwd))
	b, err := r.open(ctx, cwd)
	if err != nil {
		return nil, nil, diag.SpanContext{}, fmt.Errorf("open %s: %w", cwd, err)
	}
	if err := r.a.config.restoreMode(ctx, b, cwd, sameWorkspace(b, prevID)); err != nil {
		return nil, nil, diag.SpanContext{}, err
	}
	var (
		events <-chan []byte
		stream diag.SpanContext
	)
	if subscribeRoot {
		var cause []diag.SpanContext
		if sc, ok := diag.SpanFrom(ctx); ok {
			cause = append(cause, sc)
		}
		events, stream, err = r.subscribe(b, cause...)
	} else {
		events, err = b.Events(ctx)
		stream = streamOf(b, ctx)
	}
	if err != nil {
		return nil, nil, diag.SpanContext{}, err
	}
	return b, events, stream, nil
}

// subscribe opens the event stream in a crush.subscribe trace of its own,
// linked to what caused it. The stream is a child span that lasts as long as
// the stream; the trace ends once the stream is open.
func (r *streamRunner) subscribe(b Backend, cause ...diag.SpanContext) (<-chan []byte, diag.SpanContext, error) {
	var opts []diag.StartOption
	if len(cause) > 0 {
		opts = append(opts, diag.Links(cause...))
	}
	sctx, span := diag.Start(r.a.serveCtx, diag.OpSubscribe, opts...)
	events, err := b.Events(sctx)
	if err != nil {
		span.Fail(err)
		return nil, diag.SpanContext{}, err
	}
	stream := streamOf(b, sctx)
	span.End()
	return events, stream, nil
}

// streamOf is the span of the event stream b just opened, or the span in ctx
// for a backend that does not say.
func streamOf(b Backend, ctx context.Context) diag.SpanContext {
	if v, ok := b.(interface{ StreamSpan() diag.SpanContext }); ok && v.StreamSpan().IsValid() {
		return v.StreamSpan()
	}
	sc, _ := diag.SpanFrom(ctx)
	return sc
}

// follow translates Crush events and forwards them in order to the editor.
// When the stream ends it subscribes again as the same client while the
// server still serves the workspace, and the directory's turns carry on.
// Otherwise it fails the directory's turns in flight and reconnects. The
// directory's translator spans both, so text the editor already has is not
// sent again when Crush resends a message.
func (r *streamRunner) follow(events <-chan []byte, cwd string, w *workspace) {
	a := r.a
	delay := a.timing.ReconnectMin
	var parser crushevent.Parser // one decoder for the stream, reused for every event
	for {
		received := false
		for data := range events {
			received = true
			r.processEvent(cwd, w, &parser, data)
		}
		// The stream's end ends the turns other clients were running on it.
		w.trMu.Lock() // a parked event's drain must not interleave with the stream's end
		for _, s := range a.sessionsIn(cwd) {
			if tr, ok := s.streamEnded(); ok {
				a.spans.transitioned(s, w, "", tr)
			}
		}
		w.trMu.Unlock()
		if a.serveCtx.Err() != nil {
			a.log.DebugContext(a.spans.streamCtx(w), "crush event stream ended at shutdown", "cwd", cwd)
			return
		}
		a.log.WarnContext(a.spans.streamCtx(w), "crush event stream closed", "cwd", cwd)

		// Prompts sent from here on wait until the stream is back, whether by
		// resubscribing or by reconnecting, rather than reach a server that
		// may be gone.
		a.mu.Lock()
		if _, ok := r.reconnects[cwd]; !ok {
			r.reconnects[cwd] = make(chan struct{})
		}
		a.mu.Unlock()

		// A stream that ends again before it delivers anything backs off, so
		// a server that accepts and drops at once is not hammered.
		if received {
			delay = a.timing.ReconnectMin
		} else {
			delay = min(2*delay, a.timing.ReconnectMax)
		}
		select {
		case <-a.serveCtx.Done():
			return
		case <-time.After(delay):
		}
		if next := r.resubscribe(cwd, w); next != nil {
			a.mu.Lock()
			if done, ok := r.reconnects[cwd]; ok {
				close(done)
				delete(r.reconnects, cwd)
			}
			a.mu.Unlock()
			events = next
			continue
		}

		w.trMu.Lock()
		r.failTurns(cwd)
		w.trMu.Unlock()
		if events = r.reconnect(cwd, w); events == nil {
			return
		}
	}
}

// processEvent handles one Crush event. It is parsed first, before any lock,
// which parsing does not need. An event of a child session the bridge cannot
// place yet is parked until a lookup, which runs off the directory's lock,
// reads its parents; the events of other sessions carry on meanwhile.
func (r *streamRunner) processEvent(cwd string, w *workspace, parser *crushevent.Parser, data []byte) {
	ev, keysErr := parser.Parse(data)
	var keys crushevent.Keys
	if keysErr == nil {
		keys = ev.Keys()
		if !r.a.ignores(w, keys) && r.a.park(cwd, w, &ev, keys) {
			return
		}
	}
	r.dispatch(w, &ev, keys, keysErr)
}

// dispatch translates one Crush event and forwards it, under the directory's
// lock, and then runs afterEvent.
func (r *streamRunner) dispatch(w *workspace, ev *crushevent.Event, keys crushevent.Keys, keysErr error) {
	a := r.a
	defer r.eventHandled(w) // after the unlock: an event counts once it is handled, parked or not
	if keysErr == nil && deletesSession(ev, keys) {
		w.trMu.Lock()
		a.recordOnly(w, ev, keys)
		w.trMu.Unlock()
		a.sessionDeleted(w, keys.SessionID)
		return
	}
	data := ev.Data
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if keysErr == nil && a.ignores(w, keys) {
		a.recordOnly(w, ev, keys)
		return
	}
	var updates []translate.Update
	err := keysErr
	if keysErr == nil {
		if keys.Type == "session" {
			a.tree.Learn(keys.SessionID, keys.ParentSessionID)
		}
		updates, err = w.tr.Feed(ev)
		w.noteEvent(keys.SessionID, ev)
	}
	// Recorded once, on the span it belongs to, before any update from it is
	// forwarded. Translation comes first only so an event that starts another
	// client's turn is recorded inside that turn.
	ctx, unattributed, attrs := a.spans.routeEvent(w, keys, keysErr, updates)
	if err != nil {
		a.log.WarnContext(ctx, "crush event not translated", "error", err)
	}
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushSSE, Direction: diag.In, Payload: data, Valid: keysErr == nil,
		Unattributed: unattributed, Attrs: attrs,
	})
	var roots []string
	if keysErr == nil {
		roots = a.work.Observe(ev)
	}
	if keysErr == nil && ev.Message != nil {
		if ev.Change == "deleted" {
			r.noteDeleted(keys.SessionID)
		} else {
			a.noteUserMessage(ctx, ev.Message)
		}
	}
	for i := range updates {
		u := &updates[i]
		if u.Kind.Scope() == translate.WorkspaceScope {
			updateKinds[u.Kind].workspace(a, ctx, w, u)
			continue
		}
		a.forward(w, u)
	}
	a.pokeHolds(ctx, roots)
}

// eventHandled runs afterEvent behind the updates the event queued.
func (r *streamRunner) eventHandled(w *workspace) {
	if r.afterEvent != nil {
		w.out.later(r.afterEvent)
	}
}

// noteDeleted records that Crush deleted a message of the session, such as the
// summary of a compaction that was undone. It may be one stored since the bridge
// attached: a count that is too low only has a catch-up without the prompt's echo
// trust the message's text more.
func (r *streamRunner) noteDeleted(id string) {
	if s := r.a.reportableSession(id); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.history = max(0, s.history-1)
	}
}

// resubscribe subscribes to cwd's events again with the current backend, as
// the same client, when the server still answers and still serves the
// workspace. It reports the directory's sessions again and catches up on the
// turns in flight. It returns nil when the server is gone or has forgotten
// the workspace, such as after a restart.
func (r *streamRunner) resubscribe(cwd string, w *workspace) <-chan []byte {
	a := r.a
	b := r.backend(cwd)
	// The resubscribe is a trace of its own, linked to the stream it replaces.
	var opts []diag.StartOption
	if lost := w.stream.Load(); lost != nil {
		opts = append(opts, diag.Links(*lost))
	}
	sctx, span := diag.Start(a.serveCtx, diag.OpSubscribe, opts...)
	ctx, cancel := context.WithTimeout(sctx, a.timing.ResubscribeWait)
	defer cancel()
	if err := b.Ping(ctx); err != nil {
		a.log.WarnContext(sctx, "crush unreachable after the event stream closed", "cwd", cwd, "error", err)
		span.Fail(err)
		return nil
	}
	events, err := b.Events(sctx)
	if err != nil {
		a.log.WarnContext(sctx, "crush event stream not resumed", "cwd", cwd, "error", err)
		span.Fail(err)
		return nil
	}
	stream := streamOf(b, sctx)
	w.stream.Store(&stream)
	r.linkTurnsToStream(cwd, stream)
	unreported := r.reportSessions(ctx, b, cwd)
	behind := r.catchUp(ctx, b, cwd, w)
	a.catchUpCompactions(ctx, b, cwd, w)
	if a.catchUpSessions(ctx, b, cwd, w) {
		for id, s := range a.sessionsIn(cwd) {
			if !behind[id] && !slices.Contains(unreported, id) {
				s.caughtUp()
			}
		}
	}
	a.log.InfoContext(sctx, "crush event stream resumed", "cwd", cwd)
	span.End()
	return events
}

// linkTurnsToStream links the turns in flight in cwd to the stream that now
// delivers their events.
func (r *streamRunner) linkTurnsToStream(cwd string, stream diag.SpanContext) {
	for _, s := range r.a.sessionsIn(cwd) {
		if turn, ok := s.trace.turnContext(); ok {
			diag.Link(diag.ContextWith(r.a.serveCtx, turn), stream)
		}
	}
}

// catchUp feeds the stored messages of each turn in flight in cwd through the
// directory's translator. Events sent while the stream was down are lost, so
// this delivers what the editor missed, and a turn that ended in the gap ends.
// A held prompt's work is rebuilt as well (rebuildHold). It returns the
// sessions whose turn it could not read, which stay stale.
func (r *streamRunner) catchUp(ctx context.Context, b Backend, cwd string, w *workspace) (behind map[string]bool) {
	a := r.a
	behind = map[string]bool{}
	for id, s := range a.sessionsIn(cwd) {
		st := s.status()
		if !st.active() {
			continue
		}
		h := st.prompt
		// A run that ended in the gap and left no finish is not caught up, so
		// the prompt checks for one from now on (lost_run.go).
		a.stepTurn(ctx, s, id, turn.EventStreamResumed{}, stepOpts{})
		if _, err := r.catchUpOwn(ctx, b, w, s, id, st); err != nil {
			a.log.WarnContext(ctx, "turn not caught up after the event stream closed", "session_id", id, "error", err)
			behind[id] = true
			if h != nil {
				a.stepTurn(ctx, s, id, turn.EventWorkChanged{Relevant: true}, stepOpts{
					refreshWork:    true,
					expectedPrompt: h,
				})
			}
			continue
		}
		r.rebuildHold(ctx, b, w, h)
	}
	return behind
}

// catchUpOwn reads the session's stored messages and catches up on the turn of
// the prompt st names, which it returns. The turn is empty when Crush has not
// stored the prompt: it is queued, or not yet received, and the live stream
// delivers its run, or its run ended before Crush stored it.
func (r *streamRunner) catchUpOwn(ctx context.Context, b Backend, w *workspace, s *session, id string, st turnStatus) ([]*crushevent.Message, error) {
	messages, err := b.Messages(ctx, id)
	if err != nil {
		return nil, err
	}
	parsed := r.parseStored(ctx, id, messages)
	if st.Local { // a compaction, which stores no user message
		unparsed := len(messages) - len(parsed)
		turnMsgs := slices.DeleteFunc(parsed[min(max(0, st.History-unparsed), len(parsed)):], func(m *crushevent.Message) bool { return !m.IsSummary })
		r.catchUpTurn(ctx, w, s, id, turnMsgs)
		return turnMsgs, nil
	}
	turnMsgs, stored := ownTurn(parsed, st.Own, st.Pending)
	// Without the echo, an earlier turn can look like the prompt's: one stored
	// before the bridge attached, or whose message was read before the prompt began.
	if st.Own == "" && len(turnMsgs) > 0 && (len(messages)-len(turnMsgs) < st.History || turnMsgs[0].ID == st.prompt.before) {
		stored = false
	}
	if !stored {
		return nil, nil
	}
	if st.Own == "" && endsTurn(parsed[:len(parsed)-len(turnMsgs)]) {
		s.missedTurnEnd(turnMsgs)
	}
	r.catchUpTurn(ctx, w, s, id, turnMsgs)
	return turnMsgs, nil
}

// catchUpTurn feeds turn, the stored messages from the prompt's own user
// message on, to the editor. The run's run_complete is never stored, so a run
// that ended in the gap ends on the finish of its last stored message. What
// follows it, such as a turn a subagent's report started, belongs to the held
// prompt too, so it is fed as well; the stop reason of those turns follows
// the run's own.
func (r *streamRunner) catchUpTurn(ctx context.Context, w *workspace, s *session, id string, turnMsgs []*crushevent.Message) {
	a := r.a
	stored := storedMessages(turnMsgs)
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if a.isDeleted(w, id) {
		return
	}
	ended := false
	for i, m := range turnMsgs {
		a.work.ObserveStored(m)
		updates, err := w.tr.FeedMessage(m)
		if err != nil {
			a.log.WarnContext(ctx, "stored message not translated", "session_id", id, "error", err)
			continue
		}
		w.noteStored(id, m)
		a.noteUserMessage(ctx, m)
		a.forwardAll(w, updates)
		if !ended && s.endsRun(stored, i) {
			ended = a.settleStored(ctx, s, id, stored[i].id, true)
		}
	}
}

// rebuildHold restores, after events were lost, what h waits for, since stored
// messages carry no run_complete or session events (ADR 15, "Lost stream"):
// the children dispatched, backgrounded or reopened in the gap and the
// reports owed come from the stored tool results and reports, which
// catchUpTurn fed to the tracker for the root; the held children's stored
// messages are read and fed the same way, and reach the editor through the
// root; the runs in flight come from Crush's REST is_busy.
func (r *streamRunner) rebuildHold(ctx context.Context, b Backend, w *workspace, h *prompt) {
	a := r.a
	for _, child := range a.work.Held(h.work) {
		messages, err := b.Messages(ctx, child)
		if err != nil {
			a.log.WarnContext(ctx, "held subagent not caught up after the event stream closed", "child_session_id", child, "error", err)
			continue
		}
		parsed := r.parseStored(ctx, child, messages)
		w.trMu.Lock()
		if a.isDeleted(w, child) {
			parsed = nil
		}
		for _, m := range parsed {
			a.work.ObserveStored(m)
			updates, err := w.tr.FeedMessage(m)
			if err != nil {
				continue
			}
			a.forwardAll(w, updates)
		}
		w.trMu.Unlock()
	}
	for _, id := range a.work.Sessions(h.work) {
		busy, err := b.SessionBusy(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "held session's state not read from crush", "busy_session_id", id, "error", err)
			continue
		}
		a.work.SetBusy(id, busy)
	}
	idle, waitingOn, rootBusy, activeLookups, busyChildren := a.workSnapshot(h.s, h.sid, h)
	a.stepTurn(ctx, h.s, h.sid, turn.EventWorkChanged{
		Idle:          idle,
		WaitingOn:     waitingOn,
		RootBusy:      rootBusy,
		ActiveLookups: activeLookups,
		BusyChildren:  busyChildren,
		Relevant:      true,
	}, stepOpts{})
}

// parseStored decodes each stored message once. A message that does not decode
// is logged and left out: it ends no run and shows nothing.
func (r *streamRunner) parseStored(ctx context.Context, sessionID string, raws []jsontext.Value) []*crushevent.Message {
	var parser crushevent.Parser
	out := make([]*crushevent.Message, 0, len(raws))
	for _, raw := range raws {
		m, err := parser.ParseMessage(raw)
		if err != nil {
			r.a.log.WarnContext(ctx, "stored message not parsed", "session_id", sessionID, "error", err)
			continue
		}
		out = append(out, m)
	}
	return out
}

// ownTurn returns the stored messages from the prompt's own user message on.
// It reports false when Crush has not stored that message yet. Without the
// message's ID, the echo has not arrived, and the prompt's message can only be
// the last user message, with the prompt's text.
func ownTurn(messages []*crushevent.Message, ownID, pending string) ([]*crushevent.Message, bool) {
	if ownID != "" {
		for i, m := range messages {
			if m.ID == ownID {
				return messages[i:], true
			}
		}
		return nil, false
	}
	turnMsgs := currentTurn(messages)
	if pending != "" && userText(turnMsgs) != pending {
		return nil, false
	}
	return turnMsgs, true
}

// currentTurn returns the messages from the last user message on: the turn in
// flight. Earlier turns may predate the bridge, so their text and finish must
// not reach the editor.
func currentTurn(messages []*crushevent.Message) []*crushevent.Message {
	for i, m := range slices.Backward(messages) {
		if m.Role == "user" {
			return messages[i:]
		}
	}
	return messages
}

// userText returns the visible text of the user message that starts turn, or
// "" when turn does not start with one.
func userText(turnMsgs []*crushevent.Message) string {
	if len(turnMsgs) == 0 || turnMsgs[0].Role != "user" {
		return ""
	}
	var b strings.Builder
	for i := range turnMsgs[0].Parts {
		if p := &turnMsgs[0].Parts[i]; p.Text != nil && !p.Text.Hidden {
			b.WriteString(p.Text.Text)
		}
	}
	return b.String()
}

// failTurns ends every turn waiting in cwd with errStreamLost.
// The caller holds the directory's trMu.
func (r *streamRunner) failTurns(cwd string) {
	a := r.a
	for id, s := range a.sessionsIn(cwd) {
		a.stepTurn(a.serveCtx, s, id, turn.EventStreamEnded{Err: errStreamLost}, stepOpts{holdingTrMu: true})
		a.spans.abandonOpen(s, "stream lost")
	}
}

// awaitConnected waits while cwd is reconnecting, so a prompt sent just after
// a lost connection reaches the new server instead of the dead one.
func (r *streamRunner) awaitConnected(ctx context.Context, cwd string) error {
	r.a.mu.Lock()
	done, ok := r.reconnects[cwd]
	r.a.mu.Unlock()
	if !ok {
		return r.unsupportedIn(cwd)
	}
	select {
	case <-done:
		return r.unsupportedIn(cwd)
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.a.timing.ReconnectWait):
		return internalError("crush is unreachable; the bridge is still reconnecting")
	}
}

// reconnect reopens cwd until it succeeds or the bridge stops, then reports
// the directory's sessions to Crush again and returns the new event stream.
// It returns nil when the bridge is shutting down, and when Crush came back as
// a version the bridge does not support (workspace.unsupported says so).
func (r *streamRunner) reconnect(cwd string, w *workspace) <-chan []byte {
	a := r.a
	// The reconnect is a trace of its own, linked to the stream it replaces.
	var opts []diag.StartOption
	if lost := w.stream.Load(); lost != nil {
		opts = append(opts, diag.Links(*lost))
	}
	rctx, span := diag.Start(a.serveCtx, diag.OpReconnect, opts...)
	prevID := workspaceID(r.backend(cwd))

	delay := a.timing.ReconnectMin
	for attempt := 1; ; attempt++ {
		select {
		case <-a.serveCtx.Done():
			span.Abandon("the bridge is stopping")
			return nil
		case <-time.After(delay):
		}
		delay = min(2*delay, a.timing.ReconnectMax)

		b, events, stream, err := r.connect(rctx, cwd, false)
		if errors.Is(err, crush.ErrUnsupportedVersion) {
			// Retrying cannot help: the server will not become a supported version
			// by itself. Fail what waits, and the directory's requests from now on.
			a.log.ErrorContext(rctx, "crush came back as an unsupported version; not reconnecting", "cwd", cwd, "error", err)
			a.mu.Lock()
			w.unsupported = err
			if done, ok := r.reconnects[cwd]; ok {
				close(done)
				delete(r.reconnects, cwd)
			}
			a.mu.Unlock()
			span.Fail(err)
			return nil
		}
		if err != nil {
			a.log.WarnContext(rctx, "crush reconnect failed", "cwd", cwd, "attempt", attempt, "error", err)
			continue
		}

		if !sameWorkspace(b, prevID) {
			a.config.pinsLost(cwd) // before any prompt can reach the new server
		}
		a.mu.Lock()
		r.workspaces[cwd].be = b
		w.stream.Store(&stream)
		if done, ok := r.reconnects[cwd]; ok {
			defer close(done) // after the sessions below are reported
			delete(r.reconnects, cwd)
		}
		a.mu.Unlock()
		r.catchUpAfterReconnect(rctx, b, cwd, w)
		// The pins are restored apart from the reconnect, which the new event
		// stream waits for: restoring records each session's options, which
		// waits for the editor to read the updates already sent. A prompt
		// restores its session's pin first if this has not.
		go a.config.restorePins(context.WithoutCancel(rctx), b, cwd)
		a.log.InfoContext(rctx, "crush reconnected", "cwd", cwd, "attempt", attempt)
		span.End(slog.Int("attempts", attempt))
		return events
	}
}

// catchUpAfterReconnect reports the directory's sessions to Crush and catches
// them up, under one bound. The new event stream
// waits for it, so when the bound expires the stream goes on, and the sessions
// it did not reach are logged: their permission requests may not be
// re-delivered and what they missed may not have been sent. A prompt sent once
// the connection is back is not held for it; one already waiting is released
// when it ends.
func (r *streamRunner) catchUpAfterReconnect(ctx context.Context, b Backend, cwd string, w *workspace) {
	a := r.a
	ctx, cancel := context.WithTimeout(ctx, a.timing.CatchUpWait)
	defer cancel()
	unreported := r.reportSessions(ctx, b, cwd)
	caughtUp := a.catchUpSessions(ctx, b, cwd, w)
	a.catchUpCompactions(ctx, b, cwd, w)
	if caughtUp {
		for id, s := range a.sessionsIn(cwd) {
			if !slices.Contains(unreported, id) {
				s.caughtUp()
			}
		}
	}
	if len(unreported) > 0 || !caughtUp {
		a.log.WarnContext(ctx, "sessions not all reached after the reconnect",
			"cwd", cwd, "not_reported", unreported, "caught_up", caughtUp, "limit", a.timing.CatchUpWait)
	}
}

// reportSessions tells Crush again which sessions this client views in cwd.
// Permission prompts reach only the client viewing the session, and Crush
// re-delivers those still pending. It returns the sessions it could not report.
func (r *streamRunner) reportSessions(ctx context.Context, b Backend, cwd string) (unreported []string) {
	for _, id := range slices.Sorted(maps.Keys(r.a.sessionsIn(cwd))) {
		if err := b.SetCurrentSession(ctx, id); err != nil {
			r.a.log.WarnContext(ctx, "session not reported after reconnect", "session_id", id, "error", err)
			unreported = append(unreported, id)
		}
	}
	return unreported
}
