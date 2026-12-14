// Package crush is a client for the Crush server HTTP API.
package crush

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// How long a call waits for Crush before it gives up. A caller's own deadline,
// when shorter, wins. Measured on Crush v0.105.0 with `just live`: the longest
// answer was 3.9 s (opening a workspace) and 1.1 s for any other call, so
// openWait is 15 times that and callWait 27 times the other.
const (
	// callWait bounds a REST call: it covers sending the request and reading
	// the whole response.
	callWait = 30 * time.Second
	// openWait bounds opening a workspace and building its agent, which load
	// the project's configuration and may start its servers.
	openWait = 60 * time.Second
	// summarizeWait bounds compacting a session, which waits for the model to
	// write the whole summary.
	summarizeWait = 10 * time.Minute
	// streamHeaderWait bounds the wait for the event stream's response headers,
	// not the stream, which is meant to last.
	streamHeaderWait = 30 * time.Second
	// streamIdle is how long an event stream may go without a line before the
	// bridge asks the server whether it is alive. Crush sends no keepalive on a
	// quiet stream, and a long tool call emits no events, so silence alone is
	// not a fault.
	streamIdle = time.Minute
)

// waits are the deadlines a Client puts on its calls.
type waits struct{ call, open, summarize, streamHeader, streamIdle time.Duration }

func defaultWaits() waits {
	return waits{callWait, openWait, summarizeWait, streamHeaderWait, streamIdle}
}

// of is the deadline on a call to path.
func (w waits) of(method, path string) time.Duration {
	switch {
	case method != http.MethodPost:
		return w.call
	case path == "/workspaces" || strings.HasSuffix(path, "/agent/init"):
		return w.open
	case strings.HasSuffix(path, "/summarize"):
		return w.summarize
	}
	return w.call
}

// errStreamIdle ends an event stream that went quiet while the server did not
// answer its health check.
var errStreamIdle = errors.New("event stream idle and the server is not answering")

// Client talks to a Crush server over HTTP.
type Client struct {
	base  string
	http  *http.Client
	local bool // the server runs on this machine, so it may see the environment
	waits waits
}

// New returns a Client for the server at baseURL: an HTTP URL such as
// "http://127.0.0.1:8484", "unix:///path/to/crush.sock" for a server on a
// Unix socket, or "npipe:////./pipe/name" for one on a Windows named pipe.
// Crush's default shared server uses the socket, or the pipe on Windows; the
// schemes are Crush's own. A pipe URL fails on other platforms.
func New(baseURL string) *Client {
	if sock, ok := strings.CutPrefix(baseURL, "unix://"); ok {
		return localClient(func(ctx context.Context) (net.Conn, error) { return dialUnix(ctx, sock) })
	}
	if pipe, ok := strings.CutPrefix(baseURL, "npipe://"); ok {
		return localClient(func(ctx context.Context) (net.Conn, error) { return dialPipe(ctx, pipe) })
	}
	return &Client{base: strings.TrimRight(baseURL, "/") + "/v1", http: &http.Client{}, local: isLocal(baseURL), waits: defaultWaits()}
}

// localClient returns a Client whose every connection comes from dial.
func localClient(dial func(context.Context) (net.Conn, error)) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	}
	return &Client{base: "http://crush/v1", http: &http.Client{Transport: transport}, local: true, waits: defaultWaits()}
}

// dialUnix connects to the Unix socket at path once it has confirmed that
// the server on the other end runs as the current user.
func dialUnix(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := verifyUnixPeer(conn, path); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// isLocal reports whether baseURL names a server on this machine: a Unix
// socket, a named pipe, or an HTTP host that is localhost or a loopback
// address.
func isLocal(baseURL string) bool {
	if strings.HasPrefix(baseURL, "unix://") || strings.HasPrefix(baseURL, "npipe://") {
		return true
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Workspace is a project registered with the server by this client.
type Workspace struct {
	c            *Client
	id           string
	clientID     string
	crushVersion string
	dataDir      string
	stream       atomic.Pointer[diag.SpanContext]
}

// StreamSpan is the span of the most recent event stream Events opened, or
// the zero SpanContext when there has been none.
func (w *Workspace) StreamSpan() diag.SpanContext {
	if sc := w.stream.Load(); sc != nil {
		return *sc
	}
	return diag.SpanContext{}
}

// ID returns the server's workspace ID.
func (w *Workspace) ID() string { return w.id }

// CrushVersion is the version Crush reported when the workspace was opened,
// or "" when its response did not carry one.
func (w *Workspace) CrushVersion() string { return w.crushVersion }

// DataDir is the directory on the server that holds the workspace's sessions, or ""
// when Crush did not name one. Workspaces can share it.
func (w *Workspace) DataDir() string { return w.dataDir }

// WorkspaceInfo is a workspace currently open in the Crush server's memory,
// as GET /v1/workspaces returns it.
type WorkspaceInfo struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	DataDir string `json:"data_dir,omitzero"`
}

// ListWorkspaces returns the workspaces currently open in the server's memory.
// It opens no new workspace.
func (c *Client) ListWorkspaces(ctx context.Context) ([]WorkspaceInfo, error) {
	var out []WorkspaceInfo
	if err := c.do(ctx, http.MethodGet, "/workspaces", nil, &out); err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	return out, nil
}

// OpenWorkspace registers the project at path and returns a handle to it.
func (c *Client) OpenWorkspace(ctx context.Context, path string) (*Workspace, error) {
	clientID, err := newUUID()
	if err != nil {
		return nil, err
	}

	var out struct {
		ID      string `json:"id"`
		Version string `json:"version"`
		DataDir string `json:"data_dir"`
	}
	// Crush clients send their environment: the server resolves provider
	// credentials from it, and may have been started by another client. It
	// holds secrets, so a server on another machine does not receive it.
	body := struct {
		Path     string   `json:"path"`
		ClientID string   `json:"client_id"`
		Env      []string `json:"env,omitempty"`
	}{Path: path, ClientID: clientID}
	if c.local {
		body.Env = os.Environ()
	}
	if err := c.do(ctx, http.MethodPost, "/workspaces", body, &out); err != nil {
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	ws := &Workspace{c: c, id: out.ID, clientID: clientID, crushVersion: out.Version, dataDir: out.DataDir}
	if err := checkVersion(out.Version); err != nil {
		ws.release(ctx)
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	if err := ws.initAgent(ctx); err != nil {
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	return ws, nil
}

// release gives up this client's hold on the workspace, so a server the
// bridge will not use can still go idle. Other clients' holds are kept. A
// failure only leaves the hold until the server exits.
func (w *Workspace) release(ctx context.Context) {
	p := w.path("") + "?client_id=" + url.QueryEscape(w.clientID)
	_ = w.c.do(ctx, http.MethodDelete, p, nil, nil)
}

// initAgent asks Crush to build the workspace's coder agent, as an
// interactive one. Crush after v0.104.0 builds none when a workspace opens and
// refuses every prompt until a client asks; the first client to ask decides
// the agent's interactivity for every client. Earlier versions build the
// agent on open and only refresh its models here.
//
// A server without the endpoint answers 404, which is not an error. Nor is a
// workspace without a usable provider: Crush cannot build its agent, and
// refuses the prompt later with ErrNoProvider, which the bridge explains.
func (w *Workspace) initAgent(ctx context.Context) error {
	body := struct {
		Interactive bool `json:"interactive"`
	}{Interactive: true}
	err := w.c.do(ctx, http.MethodPost, w.path("/agent/init"), body, nil)
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoProvider) {
		return nil
	}
	return fmt.Errorf("init agent: %w", err)
}

// do sends a JSON request and decodes a JSON response into out when non-nil.
// The call is a crush.http span under the span in ctx, and at debug both
// messages are recorded in full, headers and bodies, error responses included.
func (c *Client) do(ctx context.Context, method, path string, in, out any) (err error) {
	wait := c.waits.of(method, path)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	call := ctx
	ctx, span := diag.Start(ctx, diag.OpCrushHTTP, diag.Attrs(
		slog.String("http.method", method), slog.String("http.path", path)))
	var status []slog.Attr
	defer func() {
		err = timedOut(parent, call, err, wait)
		if err != nil {
			span.Fail(err, status...)
		} else {
			span.End(status...)
		}
	}()

	var body bytes.Buffer
	if in != nil {
		if err := json.MarshalWrite(&body, in); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushHTTP, Direction: diag.Out, Payload: body.Bytes(),
		Attrs: httpAttrs(method, path, req.Header),
	})

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	// The body is read whole so it can be recorded and then decoded.
	data, readErr := io.ReadAll(resp.Body)
	status = []slog.Attr{slog.Int("http.status", resp.StatusCode)}
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushHTTP, Direction: diag.In, Payload: data,
		Attrs: append(httpAttrs(method, path, resp.Header), status...),
	})
	resp.Body = io.NopCloser(bytes.NewReader(data))

	// The status decides the error even when the body was cut short.
	switch resp.StatusCode {
	case http.StatusConflict:
		return &BusyError{Method: method, Path: path, Message: messageOf(data)}
	case http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	}
	if resp.StatusCode/100 != 2 {
		return responseError(method, path, resp)
	}
	if out == nil {
		// A caller that wants no result never needed the body, so a read
		// failure is not an error for it; the span still shows it.
		if readErr != nil {
			status = append(status, slog.String("read_error", readErr.Error()))
		}
		return nil
	}
	if readErr != nil {
		return fmt.Errorf("%s %s: %w", method, path, readErr)
	}
	return json.Unmarshal(data, out)
}

// timedOut says so when err is Crush not answering within wait, rather than
// the caller giving up: the caller's context is still live when the call's own
// deadline passes.
func timedOut(parent, call context.Context, err error, wait time.Duration) error {
	if err == nil || parent.Err() != nil || !errors.Is(call.Err(), context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("crush did not answer within %s: %w", wait, err)
}

// httpAttrs are the fields a crush_http wire record carries besides its payload.
func httpAttrs(method, path string, h http.Header) []slog.Attr {
	return []slog.Attr{
		slog.String("http.method", method), slog.String("http.path", path),
		slog.Any("headers", map[string][]string(h)),
	}
}

// noAgentMessage is how Crush 0.102.0 refuses an agent request in a workspace
// whose agent it never built, because no provider had credentials.
const noAgentMessage = "agent coordinator not initialized"

// noAgentConfigMessage is how Crush 0.102.0 and later fail to build an agent
// on POST /agent/init when no provider has credentials.
const noAgentConfigMessage = "coder agent configuration is missing"

// noSessionMessage is how Crush v0.105.0 answers, with a 500, a request about a
// session the workspace does not have: the database's own error (#188).
const noSessionMessage = "sql: no rows in result set"

// responseError describes a failed response, with the message Crush puts in
// its JSON error body.
func responseError(method, path string, resp *http.Response) error {
	var body struct {
		Message string `json:"message"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(data, &body) != nil || body.Message == "" {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if resp.StatusCode == http.StatusBadRequest && body.Message == noAgentMessage ||
		resp.StatusCode == http.StatusInternalServerError && body.Message == noAgentConfigMessage {
		return fmt.Errorf("%s %s: %s: %w", method, path, body.Message, ErrNoProvider)
	}
	if resp.StatusCode == http.StatusInternalServerError && body.Message == noSessionMessage {
		return fmt.Errorf("%s %s: %w", method, path, ErrNoSession)
	}
	return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, body.Message)
}

// newUUID returns a random version 4 UUID. Crush rejects other client IDs.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// NewSession creates a session titled title and returns its ID.
func (w *Workspace) NewSession(ctx context.Context, title string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := w.c.do(ctx, http.MethodPost, w.path("/sessions"), map[string]string{"title": title}, &out); err != nil {
		return "", fmt.Errorf("new session: %w", err)
	}
	return out.ID, nil
}

// SetCurrentSession reports which session this client is viewing. The server
// delivers permission prompts only to the client viewing the session that
// raised them.
func (w *Workspace) SetCurrentSession(ctx context.Context, sessionID string) error {
	p := w.path("/current-session") + "?client_id=" + url.QueryEscape(w.clientID)
	if err := w.c.do(ctx, http.MethodPost, p, map[string]string{"session_id": sessionID}, nil); err != nil {
		return fmt.Errorf("set current session: %w", err)
	}
	return nil
}

func (w *Workspace) path(suffix string) string { return "/workspaces/" + w.id + suffix }

// ErrBusy is returned by Prompt when the session is already running a turn.
var ErrBusy = errors.New("session is busy")

// BusyError is a 409 from Crush, which keeps the reason it gave. It matches
// ErrBusy with errors.Is.
type BusyError struct {
	Method, Path string
	// Message is the reason in Crush's response, or "" when it gave none.
	Message string
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("%s %s: %s (%d)", e.Method, e.Path, cmp.Or(e.Message, ErrBusy.Error()), http.StatusConflict)
}

func (e *BusyError) Unwrap() error { return ErrBusy }

// messageOf is the "message" of a Crush error response, or "".
func messageOf(data []byte) string {
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	return body.Message
}

// ErrNoProvider is returned when the server has no agent for the workspace
// and cannot build one: none of Crush's providers has the credentials it
// needs.
var ErrNoProvider = errors.New("crush has no usable provider")

// ErrNotFound is returned when the server has no such workspace, session or
// resource.
var ErrNotFound = errors.New("not found")

// ErrNoSession is returned when the workspace has no such session, as opposed to
// the server having no such workspace. It matches ErrNotFound with errors.Is.
var ErrNoSession = fmt.Errorf("no such session: %w", ErrNotFound)

// Prompt is what a user sends to start a turn: text and the files attached to
// it.
type Prompt struct {
	Text        string
	Attachments []Attachment
	// RunID identifies the run the prompt starts. Crush echoes it on the
	// run's run_complete event and never folds a prompt that carries one into
	// another turn. Prompt fills in a fresh one when it is empty.
	RunID string
}

// NewRunID returns a fresh run ID for a Prompt: a random version 4 UUID, as
// Crush's own clients send.
func NewRunID() string {
	id, _ := newUUID() // crypto/rand.Read does not return an error
	return id
}

// Attachment is a file sent with a prompt, as Crush's proto.Attachment
// encodes it. Crush inlines text/* content into the prompt, passes audio/*
// content to a model with audio and any other content, such as images and PDFs,
// to a model with vision, and drops the rest without saying so.
type Attachment struct {
	FilePath string `json:"file_path"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	Content  []byte `json:"content"` // standard base64 on the wire, as Crush expects
}

// agentMessage is the body of POST /agent (Crush's proto.AgentMessage).
type agentMessage struct {
	SessionID   string       `json:"session_id"`
	Prompt      string       `json:"prompt"`
	Attachments []Attachment `json:"attachments,omitempty"`
	RunID       string       `json:"run_id,omitempty"`
}

// Prompt starts an agent turn in the session. The run continues on the server
// after Prompt returns; follow it through Events. Its end is the run_complete
// event that carries p.RunID.
func (w *Workspace) Prompt(ctx context.Context, sessionID string, p Prompt) error {
	if p.RunID == "" {
		p.RunID = NewRunID()
	}
	body := agentMessage{SessionID: sessionID, Prompt: p.Text, Attachments: p.Attachments, RunID: p.RunID}
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent"), body, nil); err != nil {
		return fmt.Errorf("prompt: %w", err)
	}
	return nil
}

// Steer adds p to the session's running turn: the model reads it at the turn's
// next step, with a note that the user sent it meanwhile, which Crush keeps to
// itself. It sends no run ID, since Crush never folds a prompt that has one
// into a running turn. Crush answers once it has taken the prompt, before it
// decides where the prompt goes. One that finds no further step in the turn gets
// a run of its own after it, and so does one in an idle session; the run_complete
// of such a run carries no run ID. A turn that fails leaves the prompt queued for
// the session's next run, and a cancel drops it.
//
// Unanswered says whether a failed Steer may have reached Crush.
func (w *Workspace) Steer(ctx context.Context, sessionID string, p Prompt) error {
	body := agentMessage{SessionID: sessionID, Prompt: p.Text, Attachments: p.Attachments}
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent"), body, nil); err != nil {
		return fmt.Errorf("steer: %w", err)
	}
	return nil
}

// Unanswered reports whether err is a call that ended without a response from
// Crush, which may have acted on it all the same.
func Unanswered(err error) bool {
	_, ok := errors.AsType[*url.Error](err)
	return ok
}

// Cancel stops the running turn in the session.
func (w *Workspace) Cancel(ctx context.Context, sessionID string) error {
	if err := w.c.do(ctx, http.MethodPost, w.path("/agent/sessions/"+url.PathEscape(sessionID)+"/cancel"), nil, nil); err != nil {
		return fmt.Errorf("cancel: %w", err)
	}
	return nil
}

// Action is a response to a permission request.
type Action string

// Permission actions understood by the grant endpoint.
const (
	Allow           Action = "allow"
	AllowForSession Action = "allow_session"
	Deny            Action = "deny"
)

// Grant answers a permission request. permission is the request exactly as
// the server sent it. It reports whether this call resolved the request:
// Crush takes the first answer to a request and ignores later ones, such as
// one from another client viewing the same session.
func (w *Workspace) Grant(ctx context.Context, permission jsontext.Value, action Action) (bool, error) {
	body := struct {
		Action     Action         `json:"action"`
		Permission jsontext.Value `json:"permission"`
	}{action, permission}
	var out resolution
	if err := w.c.do(ctx, http.MethodPost, w.path("/permissions/grant"), body, &out); err != nil {
		return false, fmt.Errorf("grant: %w", err)
	}
	return out.Resolved, nil
}

// Events opens the workspace's server-sent event stream and returns the data
// field of each event. The channel closes when the stream ends or ctx is
// cancelled. A server that drops a slow client ends the stream; calling Events
// again subscribes with the same client ID. A server that no longer knows the
// workspace, such as one that restarted, answers with ErrNotFound.
func (w *Workspace) Events(ctx context.Context) (<-chan []byte, error) {
	u := w.c.base + w.path("/events") + "?client_id=" + url.QueryEscape(w.clientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")

	// The stream span lasts as long as the stream. Only the request and the
	// response headers are recorded here; the events are not.
	ctx, span := diag.Start(ctx, diag.OpCrushStream, diag.Attrs(
		slog.String("http.method", http.MethodGet), slog.String("http.path", w.path("/events"))))
	sc := span.Context()
	w.stream.Store(&sc)
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushSSE, Direction: diag.Out,
		Attrs: httpAttrs(http.MethodGet, w.path("/events"), req.Header),
	})
	// Only the headers are bounded: once they arrive the stream may stay quiet
	// for as long as the server likes, and the context lives as long as the
	// stream does.
	ctx, cancel := context.WithCancel(ctx)
	headers := time.AfterFunc(w.c.waits.streamHeader, cancel)
	resp, err := w.c.http.Do(req.WithContext(ctx)) //nolint:bodyclose // closed on every error path below, and by streamEvents
	if !headers.Stop() {                           // the deadline passed, and cancelled the request even if it answered as it did
		if resp != nil {
			_ = resp.Body.Close()
		}
		err = fmt.Errorf("crush did not answer within %s: %w", w.c.waits.streamHeader, context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		span.Fail(err)
		return nil, fmt.Errorf("events: %w", err)
	}
	status := slog.Int("http.status", resp.StatusCode)
	diag.Wire(ctx, diag.WireRecord{
		Protocol: diag.ProtocolCrushSSE, Direction: diag.In,
		Attrs: append(httpAttrs(http.MethodGet, w.path("/events"), resp.Header), status),
	})
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusNotFound {
			span.Fail(ErrNotFound, status)
			return nil, fmt.Errorf("events: %w", ErrNotFound)
		}
		span.Fail(errors.New(resp.Status), status)
		return nil, fmt.Errorf("events: %s", resp.Status)
	}

	out := make(chan []byte, 64)
	go func() {
		defer cancel()
		streamEvents(ctx, span, status, resp.Body, out, watchdog{idle: w.c.waits.streamIdle, probe: w.c.Ping})
	}()
	return out, nil
}

// streamEvents pumps the stream and ends its span with the stream.
func streamEvents(ctx context.Context, span *diag.Span, status slog.Attr, body io.ReadCloser, out chan<- []byte, dog watchdog) {
	if err := pump(ctx, body, out, dog); err != nil {
		span.Fail(err, status)
		return
	}
	// A stream that ends while the bridge still wants it was closed by the
	// server; one that ends because the bridge stopped is not a fault.
	reason := "eof"
	if ctx.Err() != nil {
		reason = "cancelled"
	}
	span.End(status, slog.String("stream_end", reason))
}

// watchdog watches a stream for silence: when no line arrives for idle, it asks
// probe whether the server is alive. A server that answers keeps the stream
// open, and is asked again after another idle period; one that does not ends
// the stream.
type watchdog struct {
	idle  time.Duration
	probe func(context.Context) error
}

// pump forwards the data field of each SSE event to out, then closes both body
// and out. It returns the error that ended the stream, if one did.
func pump(ctx context.Context, body io.ReadCloser, out chan<- []byte, dog watchdog) error {
	defer close(out)
	defer func() { _ = body.Close() }()

	var lastLine atomic.Int64 // UnixNano of the last line read
	lastLine.Store(time.Now().UnixNano())
	quiet := func() time.Duration { return time.Since(time.Unix(0, lastLine.Load())) }
	var stalled atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		timer := time.NewTimer(dog.idle)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-timer.C:
				// The stream may have spoken since the timer was set: wait out
				// only what is left of the idle time, or silence is found late.
				if q := quiet(); q < dog.idle {
					timer.Reset(dog.idle - q)
					continue
				}
				seen := lastLine.Load()
				if dog.probe(ctx) == nil {
					timer.Reset(dog.idle)
					continue
				}
				if ctx.Err() != nil {
					return
				}
				if lastLine.Load() != seen {
					timer.Reset(max(dog.idle-quiet(), 0))
					continue
				}
				stalled.Store(true)
				_ = body.Close() // unblocks the read below
				return
			}
		}
	}()

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), 32<<20) // messages carry full tool output
	for sc.Scan() {
		lastLine.Store(time.Now().UnixNano())
		data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		select {
		case out <- bytes.Clone(bytes.TrimSpace(data)):
		case <-ctx.Done():
			return nil
		}
	}
	if ctx.Err() != nil {
		return nil // the caller stopped the stream, whatever the probe in flight found
	}
	if stalled.Load() {
		return errStreamIdle
	}
	return sc.Err()
}

// Ping checks that the workspace's server is reachable and healthy.
func (w *Workspace) Ping(ctx context.Context) error { return w.c.Ping(ctx) }

// Ping checks that the server is reachable and healthy.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.do(ctx, http.MethodGet, "/health", nil, nil); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}
