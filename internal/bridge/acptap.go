package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// acpTap attributes every ACP line to a span. The reader tap sits between
// stdin and the SDK: each inbound request or notification starts an acp.in
// span, is recorded as received, and is stamped with the span's traceparent in
// params._meta so the handler the SDK calls can adopt the span. The writer tap
// sits between the SDK and stdout: it reads and strips the stamp from what the
// bridge sends, records the stripped line once on the span the stamp names, and
// ends an acp.in span when its response goes out. The editor therefore sees no
// traceparent the bridge added.
type acpTap struct {
	ctx     context.Context // the serve context: the logger, no span
	linkFor func(method, sessionID string) []diag.SpanContext

	// arrived is told of each inbound request or notification, in the order
	// the lines arrive, with the span ID that identifies it to its handler.
	arrived func(method string, p rpcParams, spanID string)
	// answered is told the span ID of each inbound request whose response is
	// being written.
	answered func(spanID string)

	mu     sync.Mutex
	in     map[string]*acpCall // inbound requests awaiting a response, by JSON-RPC id
	out    map[string]*acpCall // outbound requests awaiting a response, by JSON-RPC id
	bySpan map[string]*acpCall // inbound calls by span ID, so a handler can add to one
	// writing counts the responses to inbound requests that have left in but
	// are still being written to the editor.
	writing int
	// replies is the bridge's output to the editor, for the requests the tap
	// answers itself. It is set before the first line is read.
	replies io.Writer
	// replied is closed, and replaced, each time a response to an inbound
	// request has been written.
	replied chan struct{}
}

// acpCall is one open request, or a notification awaiting its handler.
type acpCall struct {
	ctx  context.Context
	span *diag.Span
	late []slog.Attr // attributes learned during the handler, for the end record
	// withdrawn is set, with the tap's lock held, when the bridge cancelled the
	// request. The span has ended abandoned; a response that still arrives is
	// recorded but does not change that.
	withdrawn bool
	// before runs just before the response is written.
	before []func()
	// after runs once the successful response has been written to the editor.
	after []func()
}

func newACPTap(ctx context.Context, linkFor func(method, sessionID string) []diag.SpanContext) *acpTap {
	return &acpTap{
		ctx: ctx, linkFor: linkFor,
		arrived: func(string, rpcParams, string) {}, answered: func(string) {},
		in: map[string]*acpCall{}, out: map[string]*acpCall{}, bySpan: map[string]*acpCall{},
		replied: make(chan struct{}),
	}
}

// awaitReplies waits until every inbound request has had its response written,
// or ctx ends. It returns the number of requests still unanswered.
func (t *acpTap) awaitReplies(ctx context.Context) int {
	for {
		t.mu.Lock()
		pending, replied := len(t.in)+t.writing, t.replied
		t.mu.Unlock()
		if pending == 0 {
			return 0
		}
		select {
		case <-replied:
		case <-ctx.Done():
			return pending
		}
	}
}

// rpcMessage is the part of a JSON-RPC line the tap reads.
type rpcMessage struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// rpcParams is what the tap reads from a message's params.
type rpcParams struct {
	SessionID string         `json:"sessionId"`
	ConfigID  jsontext.Value `json:"configId"`
	RequestID jsontext.Value `json:"requestId"`
	Meta      jsontext.Value `json:"_meta"`
}

// traceparent is params' _meta.traceparent when it is a string; another type
// does not stop the tap reading the other params.
func (p rpcParams) traceparent() string {
	var meta struct {
		Traceparent string `json:"traceparent"`
	}
	_ = json.Unmarshal(p.Meta, &meta, decodeOptions)
	return meta.Traceparent
}

// configID is params' configId when it is a string; another type does not
// stop the tap reading the other params.
func (p rpcParams) configID() string {
	var id string
	_ = json.Unmarshal(p.ConfigID, &id, decodeOptions)
	return id
}

func (m rpcMessage) isRequest() bool  { return m.Method != "" && len(m.ID) > 0 }
func (m rpcMessage) isResponse() bool { return m.Method == "" && len(m.ID) > 0 }

func idKey(id jsontext.Value) string { return string(bytes.TrimSpace(id)) }

func trimLine(line []byte) []byte { return bytes.TrimRight(line, "\r\n") }

func paramsOf(line []byte) rpcParams {
	var env struct {
		Params jsontext.Value `json:"params"`
	}
	var p rpcParams
	if json.Unmarshal(line, &env, decodeOptions) == nil && len(env.Params) > 0 {
		_ = json.Unmarshal(env.Params, &p, decodeOptions) // best effort: a malformed params has no attributes
	}
	return p
}

// wire records one ACP line on the span ctx carries, or on a trace of its own
// when it carries none. diag.Wire formats the payload before it returns and
// keeps no reference, so the line buffer may be reused.
func (t *acpTap) wire(ctx context.Context, dir diag.Direction, payload []byte, unattributed string) {
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolACP, Direction: dir, Payload: payload, Unattributed: unattributed,
	})
}

// inbound handles one line from the editor and returns the line the SDK should
// read, or nothing when the tap answered it.
func (t *acpTap) inbound(line []byte) []byte {
	body := trimLine(line)
	var m rpcMessage
	if err := json.Unmarshal(body, &m, decodeOptions); err != nil || (m.Method == "" && len(m.ID) == 0) {
		reason := "not a JSON-RPC message"
		if err != nil {
			reason = "malformed JSON: " + err.Error()
		}
		t.wire(t.ctx, diag.In, body, reason)
		return line
	}
	switch {
	case m.isResponse():
		t.inboundResponse(m, body)
		return line
	case m.Method == "$/cancel_request":
		t.inboundCancel(body)
		return line
	}

	p := paramsOf(body)
	attrs := []slog.Attr{slog.String("rpc.method", m.Method)}
	if m.isRequest() {
		attrs = append(attrs, slog.Any("rpc.id", m.ID.Clone()))
	}
	if p.SessionID != "" {
		attrs = append(attrs, slog.String("session_id", p.SessionID))
	}
	if id := p.configID(); m.Method == "session/set_config_option" && id != "" {
		attrs = append(attrs, slog.String("config_id", id))
	}
	opts := []diag.StartOption{diag.Attrs(attrs...)}
	if remote, ok := diag.ParseTraceparent(p.traceparent()); ok {
		opts = append(opts, diag.WithRemoteParent(remote))
	}
	if links := t.linkFor(m.Method, p.SessionID); len(links) > 0 {
		opts = append(opts, diag.Links(links...))
	}
	ctx, span := diag.Start(t.ctx, diag.OpACPIn, opts...)
	t.wire(ctx, diag.In, body, "")

	call := &acpCall{ctx: ctx, span: span}
	t.mu.Lock()
	t.bySpan[span.Context().SpanID] = call
	if m.isRequest() {
		t.in[idKey(m.ID)] = call
	}
	t.mu.Unlock()

	return t.deliver(ctx, m, p, line)
}

// deliver stamps a request or notification with the span ctx carries, reports
// its arrival and returns the line the SDK should read, or nothing when the tap
// answered it.
func (t *acpTap) deliver(ctx context.Context, m rpcMessage, p rpcParams, line []byte) []byte {
	span, _ := diag.SpanFrom(ctx)
	key := span.SpanID
	stamped, ok := stampTraceparent(line, span.Traceparent())
	if !ok {
		// Its handler cannot read the span ID back, so it is not known by it.
		stamped, key = line, ""
	}
	t.arrived(m.Method, p, key)
	size := len(stamped)
	if !bytes.HasSuffix(stamped, []byte("\n")) {
		size++ // the SDK needs room for the newline even when the input ends without one
	}
	if m.isRequest() && size > maxLine {
		t.refuseTooLong(ctx, m, len(line))
		return nil
	}
	return stamped
}

// maxLine is the longest line acp-go-sdk reads, newline included. A longer one
// ends the connection, and every session on it, without an answer.
const maxLine = 10 << 20

// refuseTooLong answers a request of size bytes that the SDK cannot read. The
// answer goes out through the writer tap, as the SDK's do. It is written apart
// from the reader, which a slow editor would otherwise hold up.
func (t *acpTap) refuseTooLong(ctx context.Context, m rpcMessage, size int) {
	log := diag.LoggerFrom(ctx)
	reason := fmt.Sprintf("the request is %.1f MiB and must be under %d MiB, "+
		"which holds about 7 MiB of attached files once encoded; attach smaller files",
		float64(size)/(1<<20), maxLine>>20)
	log.LogAttrs(ctx, slog.LevelWarn, "request refused", slog.String("error", reason))
	line, err := json.Marshal(struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      jsontext.Value    `json:"id"`
		Error   *acp.RequestError `json:"error"`
	}{"2.0", m.ID, acp.NewInvalidParams(map[string]string{"error": reason})}, decodeOptions)
	if err != nil {
		log.LogAttrs(ctx, slog.LevelError, "refusal not encoded", slog.Any("error", err))
		return
	}
	go func() {
		if _, err := t.replies.Write(append(line, '\n')); err != nil {
			log.LogAttrs(ctx, slog.LevelWarn, "refusal not sent", slog.Any("error", err))
		}
	}()
}

func (t *acpTap) inboundResponse(m rpcMessage, body []byte) {
	t.mu.Lock()
	call := t.out[idKey(m.ID)]
	delete(t.out, idKey(m.ID))
	withdrawn := call != nil && call.withdrawn
	t.mu.Unlock()
	if call == nil {
		t.wire(t.ctx, diag.In, body, "response to a request the bridge did not send")
		return
	}
	t.wire(call.ctx, diag.In, body, "")
	if !withdrawn {
		finish(call, m)
	}
}

// inboundCancel records $/cancel_request on the request it names.
func (t *acpTap) inboundCancel(body []byte) {
	p := paramsOf(body)
	t.mu.Lock()
	call := t.in[idKey(p.RequestID)]
	t.mu.Unlock()
	if call == nil {
		t.wire(t.ctx, diag.In, body, "cancel of a request that is not in flight")
		return
	}
	t.wire(call.ctx, diag.In, body, "")
}

// outbound handles one line the SDK wrote and returns the line to send the
// editor, with the bridge's stamp removed. answers reports that the line is the
// response to an inbound request in flight: the caller calls written once it
// has been written, and runs after, the functions registered with afterReply,
// if the write succeeded.
func (t *acpTap) outbound(line []byte) (out []byte, answers bool, after []func()) {
	var m rpcMessage
	if err := json.Unmarshal(trimLine(line), &m, decodeOptions); err != nil || (m.Method == "" && len(m.ID) == 0) {
		t.wire(t.ctx, diag.Out, trimLine(line), "malformed outbound line")
		return line, false, nil
	}
	if m.isResponse() {
		answers, after := t.outboundResponse(m, trimLine(line))
		return line, answers, after
	}

	stripped, traceparent := stripTraceparent(line)
	body := trimLine(stripped)
	if traceparent == "" && bytes.Contains(body, []byte(`"traceparent"`)) {
		diag.LoggerFrom(t.ctx).LogAttrs(t.ctx, slog.LevelWarn, "outbound traceparent not stripped",
			slog.String("rpc.method", m.Method), slog.String("reason", "no params._meta.traceparent string to remove"))
	}
	if m.Method == "$/cancel_request" {
		t.outboundCancel(body)
		return stripped, false, nil
	}
	ctx := t.ctx
	unattributed := "outbound message carries no trace context"
	if remote, ok := diag.ParseTraceparent(traceparent); ok {
		ctx = diag.ContextWith(t.ctx, remote.SpanContext())
		unattributed = ""
	}
	t.wire(ctx, diag.Out, body, unattributed)
	if m.isRequest() {
		octx, span := diag.Start(ctx, diag.OpACPOut, diag.Attrs(
			slog.String("rpc.method", m.Method), slog.Any("rpc.id", m.ID.Clone())))
		t.mu.Lock()
		t.out[idKey(m.ID)] = &acpCall{ctx: octx, span: span}
		t.mu.Unlock()
	}
	return stripped, false, nil
}

// written records that a response outbound reported as answering a request
// has been written to the editor, or failed to be.
func (t *acpTap) written() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writing--
	close(t.replied)
	t.replied = make(chan struct{})
}

// outboundResponse records a response the bridge sends and reports whether it
// answers an inbound request in flight.
func (t *acpTap) outboundResponse(m rpcMessage, body []byte) (answers bool, after []func()) {
	t.mu.Lock()
	call := t.in[idKey(m.ID)]
	delete(t.in, idKey(m.ID))
	if call != nil {
		delete(t.bySpan, call.span.Context().SpanID)
		t.writing++
	}
	t.mu.Unlock()
	if call == nil {
		t.wire(t.ctx, diag.Out, body, "response to a request that is not in flight")
		return false, nil
	}
	t.wire(call.ctx, diag.Out, body, "")
	t.answered(call.span.Context().SpanID)
	finish(call, m)
	for _, fn := range call.before {
		fn()
	}
	if m.Error != nil {
		return true, nil // an error response has nothing to follow it
	}
	return true, call.after
}

// outboundCancel records the SDK's $/cancel_request on the request it withdraws.
func (t *acpTap) outboundCancel(body []byte) {
	p := paramsOf(body)
	t.mu.Lock()
	call := t.out[idKey(p.RequestID)]
	if call != nil {
		call.withdrawn = true
	}
	t.mu.Unlock()
	if call == nil {
		t.wire(t.ctx, diag.Out, body, "cancel of a request that is not in flight")
		return
	}
	t.wire(call.ctx, diag.Out, body, "")
	// The bridge gave up on the request: that is how its span ends, whatever
	// the editor does next. Nothing the editor sends later can end it ok.
	call.span.Abandon("withdrawn by the bridge")
}

// finish ends a call's span with the status its response carries.
func finish(call *acpCall, m rpcMessage) {
	if m.Error != nil {
		call.span.Fail(errors.New(m.Error.Message), append(call.late, slog.Int("rpc.error_code", m.Error.Code))...)
		return
	}
	call.span.End(call.late...)
}

// addEndAttrs adds attributes learned during a handler to the end record of the
// inbound span ctx carries.
func (t *acpTap) addEndAttrs(ctx context.Context, attrs ...slog.Attr) {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if call := t.bySpan[sc.SpanID]; call != nil {
		call.late = append(call.late, attrs...)
	}
}

// afterReply runs fn on its own goroutine once the successful response to the
// inbound request ctx belongs to has been written to the editor. It never runs
// when the request fails or the write does. A request the tap does not know,
// such as a call made directly on the Agent, runs fn at once.
func (t *acpTap) afterReply(ctx context.Context, fn func()) {
	if !t.onCall(ctx, func(call *acpCall) { call.after = append(call.after, fn) }) {
		go fn()
	}
}

// beforeReply runs fn just before the response to the inbound request ctx
// belongs to is written. fn runs under the lock every line is written under, so
// an update sent for a change made after fn follows the response. fn must not
// send, or wait for anything that does. A request the tap does not know runs fn
// at once.
func (t *acpTap) beforeReply(ctx context.Context, fn func()) {
	if !t.onCall(ctx, func(call *acpCall) { call.before = append(call.before, fn) }) {
		fn()
	}
}

// unanswered reports whether the response to the inbound request ctx belongs to is
// still to be written. The functions registered with beforeReply have then yet to
// run.
func (t *acpTap) unanswered(ctx context.Context) bool {
	return t.onCall(ctx, func(*acpCall) {})
}

// onCall changes the call of the inbound request ctx belongs to, with the tap's
// lock held, and reports whether the tap knows it.
func (t *acpTap) onCall(ctx context.Context, change func(*acpCall)) bool {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	call := t.bySpan[sc.SpanID]
	if call != nil {
		change(call)
	}
	return call != nil
}

// endNotification ends the span of a notification, which has no response, once
// its handler is done.
func (t *acpTap) endNotification(ctx context.Context) {
	sc, ok := diag.SpanFrom(ctx)
	if !ok {
		return
	}
	t.mu.Lock()
	call := t.bySpan[sc.SpanID]
	delete(t.bySpan, sc.SpanID)
	t.mu.Unlock()
	if call != nil {
		call.span.End(call.late...)
	}
}

// shutdown ends every span still open: its response will never be written.
func (t *acpTap) shutdown(reason string) {
	t.mu.Lock()
	calls := make([]*acpCall, 0, len(t.bySpan)+len(t.in)+len(t.out))
	for _, c := range t.bySpan {
		calls = append(calls, c)
	}
	for _, c := range t.in {
		if t.bySpan[c.span.Context().SpanID] == nil {
			calls = append(calls, c)
		}
	}
	for _, c := range t.out {
		calls = append(calls, c)
	}
	clear(t.bySpan)
	clear(t.in)
	clear(t.out)
	t.mu.Unlock()
	for _, c := range calls {
		c.span.Abandon(reason)
	}
}

// reader wraps the editor's input so each line passes through inbound.
func (t *acpTap) reader(r io.Reader) io.Reader {
	return &tapReader{t: t, br: bufio.NewReader(r)}
}

type tapReader struct {
	t       *acpTap
	br      *bufio.Reader
	pending []byte
	err     error
}

func (r *tapReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.br.ReadBytes('\n')
		r.err = err
		if len(line) > 0 {
			r.pending = r.t.inbound(line)
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// writer wraps the editor's output so each line passes through outbound.
func (t *acpTap) writer(w io.Writer) io.Writer {
	t.replies = &tapWriter{t: t, w: w}
	return t.replies
}

type tapWriter struct {
	t   *acpTap
	w   io.Writer
	mu  sync.Mutex
	buf []byte
}

func (w *tapWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := bytes.Clone(w.buf[:i+1])
		w.buf = w.buf[i+1:]
		out, answers, after := w.t.outbound(line)
		_, err := w.w.Write(out)
		if answers {
			w.t.written()
		}
		if err == nil {
			for _, fn := range after {
				go fn() // Write runs under the SDK's write lock, and fn sends
			}
		}
		if err != nil {
			return 0, fmt.Errorf("write to editor: %w", err)
		}
	}
}
