// Package bridge exposes a Crush server session as an ACP agent.
package bridge

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/buildinfo"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

// Backend is the part of a Crush workspace the bridge uses. *crush.Workspace
// satisfies it.
type Backend interface {
	NewSession(ctx context.Context, title string) (string, error)
	DeleteSession(ctx context.Context, sessionID string) error
	SetCurrentSession(ctx context.Context, sessionID string) error
	Prompt(ctx context.Context, sessionID string, p crush.Prompt) error
	// Steer adds a message to the session's running turn. crush.Workspace.Steer
	// says what becomes of one that finds none.
	Steer(ctx context.Context, sessionID string, p crush.Prompt) error
	Cancel(ctx context.Context, sessionID string) error
	Grant(ctx context.Context, permission jsontext.Value, action crush.Action) (bool, error)
	AnswerQuestions(ctx context.Context, batchID string, answers []crush.QuestionAnswer) (bool, error)
	CancelQuestions(ctx context.Context, batchID string) (bool, error)
	Events(ctx context.Context) (<-chan []byte, error)
	Ping(ctx context.Context) error
	Models(ctx context.Context) (crush.Models, error)
	SessionModel(ctx context.Context, sessionID string) (crush.ActiveModel, error)
	SetSessionModel(ctx context.Context, sessionID string, m crush.SelectedModel) error
	SetMainAgent(ctx context.Context, agentID string) error
	MainAgent(ctx context.Context) (string, error)
	Sessions(ctx context.Context) ([]crush.Session, error)
	Messages(ctx context.Context, sessionID string) ([]jsontext.Value, error)
	Session(ctx context.Context, sessionID string) (crush.Session, error)
	SessionBusy(ctx context.Context, sessionID string) (bool, error)
	Summarize(ctx context.Context, sessionID string) error
	Skills(ctx context.Context) ([]crush.Skill, error)
	ReadSkill(ctx context.Context, id string) (crush.SkillContent, error)
	MCPPrompts(ctx context.Context) ([]crush.MCPPrompt, error)
	GetMCPPrompt(ctx context.Context, clientID, promptID string, args map[string]string) (string, error)
}

var _ Backend = (*crush.Workspace)(nil)

// WorkspaceLister lists workspaces currently open on the Crush server and their
// sessions, without opening new workspaces. *crush.Client satisfies it.
type WorkspaceLister interface {
	ListWorkspaces(ctx context.Context) ([]crush.WorkspaceInfo, error)
	WorkspaceSessions(ctx context.Context, workspaceID string) ([]crush.Session, error)
}

var _ WorkspaceLister = (*crush.Client)(nil)

// Opener returns the Backend for the project in cwd. The bridge calls it once
// per directory and reuses the result, and again to reconnect after the
// directory's event stream ends and the server no longer serves the
// workspace.
type Opener func(ctx context.Context, cwd string) (Backend, error)

// Option configures Serve.
type Option func(*Agent)

// WithLogger sets the logger for bridge activity. The default discards logs.
func WithLogger(l *slog.Logger) Option {
	return func(a *Agent) { a.log = l }
}

// WithHoldLimit bounds how long a prompt, once its own run has ended, waits
// for the subagent work it started (ADR 15). At the limit the prompt answers
// with its stop reason so far, and later work reaches the editor out of turn.
// Zero, the default, holds without a limit.
func WithHoldLimit(d time.Duration) Option {
	return func(a *Agent) { a.timing.HoldLimit = d }
}

// WithBuild sets the build the bridge reports to the editor. The default is
// an unreleased build with version "(devel)".
func WithBuild(b buildinfo.Info) Option {
	return func(a *Agent) { a.build = b }
}

// WithWorkspaceLister configures a server-level workspace lister for
// session/list calls that omit cwd.
func WithWorkspaceLister(l WorkspaceLister) Option {
	return func(a *Agent) { a.reg.lister = l }
}

// Serve runs the ACP agent over in and out until the peer disconnects or ctx
// ends. Each ACP session opens Crush in the directory the editor sends. Before
// it returns, Serve deletes the sessions it created that are still empty.
func Serve(ctx context.Context, open Opener, in io.Reader, out io.Writer, opts ...Option) error {
	tree := subagent.NewTree()
	a := &Agent{
		tree:     tree,
		work:     subagent.NewTracker(tree),
		serveCtx: ctx,
		log:      slog.New(slog.DiscardHandler),
		build:    buildinfo.Info{Version: "(devel)"},
		timing:   defaultTiming(),
		newRunID: crush.NewRunID,
	}
	a.streams.init(a, open)
	a.config.init(a)
	a.reg.init(a)
	for _, opt := range opts {
		opt(a)
	}
	a.config.turns.wait = a.timing.ModeTurnWait
	a.config.turns.lapsed = func(cwd string) {
		a.log.WarnContext(ctx, "mode change not started in time; later ones go ahead", "cwd", cwd, "waited", a.timing.ModeTurnWait)
	}
	a.steerTurns.wait = a.timing.ModeTurnWait
	a.steerTurns.refuseLate = true // a late steer would follow newer ones
	a.steerTurns.lapsed = func(id string) {
		a.log.WarnContext(ctx, "steer not started in time; later ones go ahead", "session_id", id, "waited", a.timing.ModeTurnWait)
	}
	// The library starts reading in, and dispatching requests to a, before
	// NewConnection returns. The gate holds its reads until the connection is
	// wired, so no handler sees a half-built connection.
	a.spans = turnTrace{serve: ctx, lookup: func(id string) (*session, string) {
		if s := a.reportableSession(id); s != nil {
			return s, ""
		}
		if _, s := a.rootOf(id); s != nil {
			return s, id
		}
		return nil, ""
	}}
	a.tap = newACPTap(ctx, a.turnLinks)
	a.tap.arrived = a.messageArrived // the tap reads lines in the order they arrive
	a.tap.answered = a.messageAnswered
	gate := make(chan struct{})
	conn := acp.NewConnection(a.handleACP, a.tap.writer(out), gatedReader{r: a.tap.reader(in), open: gate})
	conn.SetLogger(a.log) // the SDK's records go to the diagnostic file
	a.editor = editorConn{conn: conn}
	close(gate)

	// Library and bridge goroutines may still log after Serve returns: the
	// library logs the disconnect after Done closes, and event loops log as
	// they stop. The log destination must tolerate concurrent writes.
	disconnected := false
	select {
	case <-conn.Done():
		disconnected = true
	case <-ctx.Done():
	}
	a.reg.markClosing()
	if disconnected {
		// A prompt cancelled by the disconnect reads the subagent tracker to
		// cancel its held children, so it answers before the tracker is cleared.
		a.awaitReplies(ctx)
	}
	dropped := a.reg.dropAll("the bridge is stopping")
	// The last updates are written while clean-up runs, so an editor that does
	// not read them takes none of the time Crush is given.
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		a.flushAll(ctx)
	}()
	// ctx may already be cancelled by a signal; clean-up still gets a bounded
	// chance to reach Crush.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.CleanupWait)
	defer cancel()
	cleanup, span := diag.Start(cleanup, diag.OpCleanup)
	a.reg.deleteEmpty(cleanup, dropped)
	span.End()
	<-flushed
	a.tap.shutdown("connection closed")
	return ctx.Err()
}

// awaitReplies gives the handlers of requests already read a bounded chance to
// write their responses. The SDK closes Done as soon as stdin ends, while those
// handlers still run; an editor that sends its requests and closes stdin, as a
// pipe does, still reads stdout and expects an answer to each. The SDK has
// cancelled the handlers' contexts, so they finish promptly, except that a mode
// change already sent to Crush waits for its answer.
func (a *Agent) awaitReplies(ctx context.Context) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.ReplyWait)
	defer cancel()
	if n := a.tap.awaitReplies(wait); n > 0 {
		a.log.WarnContext(ctx, "requests left unanswered at disconnect", "count", n, "waited", a.timing.ReplyWait)
	}
}

// gatedReader holds every Read until open closes.
type gatedReader struct {
	r    io.Reader
	open <-chan struct{}
}

func (g gatedReader) Read(p []byte) (int, error) {
	<-g.open
	return g.r.Read(p)
}

// Agent implements acp.Agent on top of a Backend.
type Agent struct {
	unsupported

	editor   editorConn // conn, with the sender's trace context stamped on what it sends
	tap      *acpTap
	serveCtx context.Context
	// spans records turns, tool calls and asks as diag spans.
	spans  turnTrace
	log    *slog.Logger
	build  buildinfo.Info // reported in Initialize
	timing timing         // every duration the bridge waits for
	// newRunID makes the run ID sent with each prompt.
	newRunID func() string

	mu      sync.Mutex
	streams streamRunner
	config  dirConfig
	reg     sessionRegistry
	tree    *subagent.Tree    // which session each subagent's session descends from
	work    *subagent.Tracker // the subagent work held prompts wait for
	// questions, when set (by WithQuestionHandler), settles every question
	// batch; otherwise the strategy follows the client's capabilities.
	questions questionHandler
	// caps are what the editor's first initialize offered; nil before it.
	caps atomic.Pointer[clientCaps]

	// promptCancels tracks the active session/prompt cancel function per
	// session so session/cancel interrupts it.
	promptCancels promptCancels
	// steerTurns has the steers of a session reach Crush one at a time, in the
	// order the editor sent them.
	steerTurns turnLines
}

// errClosing refuses work that arrives while the bridge shuts down.
var errClosing = internalError("the bridge is shutting down")

// workspace is a directory the bridge has open, or is opening.
type workspace struct {
	cwd   string        // the directory
	ready chan struct{} // closed when the first open finishes
	err   error         // why the first open failed; set before ready closes
	be    Backend       // nil until open; replaced on reconnect; guarded by Agent.mu

	// stream is the span of the directory's current event stream.
	stream atomic.Pointer[diag.SpanContext]

	// tr records what the editor has been sent for the directory's messages,
	// across reconnects and session loads. trMu is held while an update is
	// translated and forwarded, so the editor sees them in order.
	trMu sync.Mutex
	tr   *translate.Translator
	dir  dirState   // the values that concern the whole directory; guarded by trMu
	cmds commandSet // the commands last advertised; guarded by trMu
	// cmdSeq numbers command refreshes, so an older list never replaces a
	// newer one.
	cmdSeq atomic.Uint64

	// windows are the sessions of the directory being loaded; guarded by trMu.
	windows map[string]*loadWindow

	// out writes the directory's updates to the editor in order, outside trMu.
	out sender

	// park holds the events of child sessions whose parents are being read.
	park parking

	// unsupported is why the directory cannot be used any more: Crush came back
	// as a version the bridge does not support. Reconnecting stopped, and every
	// session/prompt, session/new, session/load and session/resume for the
	// directory fails with it. Agent.mu guards it.
	unsupported error

	// listed are the sessions the editor has been told are in the directory, and
	// deleted those Crush no longer has. Agent.mu guards both.
	listed  map[string]bool
	deleted deletedSessions
}

// session is an ACP session this bridge has attached: created, loaded or
// resumed.
type session struct {
	cwd string

	// created is set when this bridge created the session in Crush, and
	// prompted once the editor sends it a prompt. Serve deletes a session it
	// created and never prompted if Crush still holds no messages for it.
	created  bool
	prompted atomic.Bool
	// trace holds the spans of the turn the session is in.
	trace sessionTrace

	// mu guards the turn state machine, the active prompt, the asks with their
	// spans, and the failed grants. mu is a leaf: nothing is sent, no call is
	// made and no channel operation can block under it.
	mu          sync.Mutex
	turn        *turn.Machine
	history     int // how many of the messages Crush had stored when the bridge attached it still has
	prompt      *prompt
	closed      error           // why the session was closed, for a prompt that comes later
	asks        map[uint64]*ask // the pending permission requests and question batches, by registration number
	askSpans    map[uint64]*ask // those of them whose span is open
	askRuns     uint64
	steerSeq    uint64               // monotonic steer ID for turn.Machine
	steerSentAt map[uint64]time.Time // when each admitted steer was sent, for logs
	steeredIDs  map[string]bool      // user message IDs matched to steers, for takeSent
	// failedGrants are the permission IDs, with their tool calls, whose answer
	// did not reach Crush; a request that comes again is explained once.
	failedGrants map[string]string

	// views holds how the subagents' tool calls shown in the session appear,
	// by ACP tool call ID.
	viewsMu sync.Mutex
	views   map[acp.ToolCallId]toolView
	// liveOutput holds the update that waits to be written with each running
	// tool call's output, by ACP tool call ID.
	liveOutputMu sync.Mutex
	liveOutput   map[acp.ToolCallId]*liveOutput
	// shown is set once the editor knows the session, and seen holds the
	// generation of each directory value the session was last sent or told.
	// carried is the number of the mode in the session/new, session/load or
	// session/resume response the editor has, or is about to have. overtaken is
	// the number of a later mode that was set before such a response was
	// written, so the editor needs it again even when it asked for it.
	// configDue is set when a refresh changed the session's options before the
	// editor knew the session, so it was not sent them then.
	// The directory's trMu guards all five.
	shown     bool
	seen      map[dirSlot]uint64
	carried   uint64
	overtaken uint64
	configDue bool
	// sentMode is the mode the last current_mode_update built for the session, or
	// the last session/load or session/resume response, names. It is empty before
	// the first. dirConfig.mu guards it.
	sentMode acp.SessionModeId

	// announced holds the ACP tool call IDs this bridge has sent a tool_call
	// notification for in this session, keyed by the ID as sent to the editor.
	announcedMu sync.Mutex
	announced   map[acp.ToolCallId]bool

	// window is the context window of the session's model, in tokens; zero
	// when unknown. lastUsage is the usage last reported, so a model change
	// can report it again against the new window.
	window    atomic.Int64
	lastUsage atomic.Pointer[usage]

	// nonModeConfig holds the session's numbered model and thought_level options as
	// last computed, so a directory mode change can emit config_option_update
	// with each session's own selections without calling Crush under trMu.
	nonModeConfig atomic.Pointer[sessionOptions]
	// selMu serializes the bridge's reads and changes of the session's model
	// selection, from reading it to recording nonModeConfig, so a change never
	// writes back a selection that another change has replaced. Changes of pin
	// happen under it.
	selMu sync.Mutex
	// pin is the selection the session was last seen pinned to: the one the
	// bridge pinned, or one another client pinned that a read has seen since.
	// A reconnect to a server that lost its pins applies it again (#159). It
	// is nil when the session has no pin to restore.
	pin atomic.Pointer[crush.SelectedModel]
	// restoreDue is set when a reconnect reaches a server that lost the pins,
	// and cleared once pin has been restored or dropped. While it is set, a
	// read of the session's selection shows Crush's fallback, not a pin.
	restoreDue atomic.Bool
	// configMu is held by a config_option_update's write from reading
	// nonModeConfig until the editor has the update, and by each change of
	// nonModeConfig, so a response that follows a change also follows any
	// update carrying the options it replaced.
	configMu sync.Mutex

	// reasoning holds the session's active reasoning_effort and think flags as
	// last observed, for prompt span telemetry.
	reasoning atomic.Pointer[sessionReasoning]
}

// sessionReasoning is the active reasoning configuration on a session.
type sessionReasoning struct {
	effort string
	think  bool
}

// turnEnd is how a turn finished: a stop reason from Crush, or an error when
// the bridge lost track of it.
type turnEnd struct {
	reason acp.StopReason
	err    error
	// provider and model ran the turn, when Crush recorded them.
	provider, model string
}

// errStreamLost ends a turn whose event stream dropped: its end will never
// arrive.
var errStreamLost = errors.New("lost the connection to crush during the turn; the bridge is reconnecting, so send the prompt again")

// refusedError is the editor's error for a prompt Crush refused with a 409. It
// says what Crush said, without the HTTP request, and that the prompt did not
// run.
func refusedError(cause error) error {
	reason := "the session is busy"
	if busy, ok := errors.AsType[*crush.BusyError](cause); ok && busy.Message != "" {
		reason = busy.Message
	}
	return internalError("crush refused the prompt: " + strings.TrimSuffix(reason, ".") + ". The prompt did not run; send it again.")
}

// internalError is a JSON-RPC internal error carrying msg for the editor.
func internalError(msg string) error {
	return acp.NewRequestError(-32603, msg, nil)
}

// announce records id as announced in s and reports whether this was the first
// announcement.
func (s *session) announce(id acp.ToolCallId) bool {
	s.announcedMu.Lock()
	defer s.announcedMu.Unlock()
	if s.announced[id] {
		return false
	}
	if s.announced == nil {
		s.announced = map[acp.ToolCallId]bool{}
	}
	s.announced[id] = true
	return true
}

// isAnnounced reports whether the editor has been sent a tool_call for id in s.
func (s *session) isAnnounced(id acp.ToolCallId) bool {
	s.announcedMu.Lock()
	defer s.announcedMu.Unlock()
	return s.announced[id]
}

// sessionOptions are a session's model and thought_level options, with the number
// of the change that made them. A later change has a higher number, so a response
// that carries these is out of date when the session's number is higher.
type sessionOptions struct {
	list []acp.SessionConfigOption
	seq  uint64
}

// setNonModeConfig records the session's non-mode config options (model and
// thought_level). It returns them with their number, which stays the same when
// they do, and reports whether they changed. The caller holds s.selMu.
func (s *session) setNonModeConfig(opts []acp.SessionConfigOption) (recorded sessionOptions, changed bool) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	var old sessionOptions
	if p := s.nonModeConfig.Load(); p != nil {
		old = *p
	}
	changed = !reflect.DeepEqual(old.list, opts)
	recorded = sessionOptions{list: opts, seq: old.seq}
	if changed {
		recorded.seq++
	}
	s.nonModeConfig.Store(&sessionOptions{list: slices.Clone(opts), seq: recorded.seq})
	return recorded, changed
}

// optionsSeq is the number of the session's options as last recorded.
func (s *session) optionsSeq() uint64 {
	if p := s.nonModeConfig.Load(); p != nil {
		return p.seq
	}
	return 0
}

func (s *session) setReasoning(r sessionReasoning) {
	s.reasoning.Store(&r)
}

func (s *session) activeReasoning() sessionReasoning {
	if p := s.reasoning.Load(); p != nil {
		return *p
	}
	return sessionReasoning{}
}

// configWithMode returns the session's full config options with mode appended.
func (s *session) configWithMode(mode acp.SessionModeId) []acp.SessionConfigOption {
	var base []acp.SessionConfigOption
	if p := s.nonModeConfig.Load(); p != nil {
		base = p.list
	}
	out := make([]acp.SessionConfigOption, 0, len(base)+1)
	out = append(out, base...)
	return append(out, modeConfigOption(mode))
}

// resetAnnounced forgets previously announced tool calls before a session/load
// replay re-announces stored history.
func (s *session) resetAnnounced() {
	s.announcedMu.Lock()
	defer s.announcedMu.Unlock()
	clear(s.announced)
}

// clientCaps are what the editor's first initialize said that the bridge gates
// its renderings on: the optional capabilities it offered, and whether it needs
// a workaround. Before initialize, and for anything the editor did not offer,
// the ACP v1 baseline applies: none.
type clientCaps struct {
	elicitationForm   bool // question batches can be asked as one form
	sessionCompaction bool // session.compaction (#156)
	configBoolean     bool // session.configOptions.boolean (#160)
	subagents         bool // subagents (#149)
	providerInName    bool // model names carry their provider (ADR 29)
}

func capsOf(req acp.InitializeRequest) clientCaps {
	c := req.ClientCapabilities
	return clientCaps{
		elicitationForm:   c.Elicitation != nil && c.Elicitation.Form != nil,
		sessionCompaction: c.Session != nil && c.Session.Compaction != nil,
		configBoolean:     c.Session != nil && c.Session.ConfigOptions != nil && c.Session.ConfigOptions.Boolean != nil,
		subagents:         c.Subagents != nil,
		providerInName:    req.ClientInfo != nil && isT3Code(req.ClientInfo.Name),
	}
}

// isT3Code reports whether an ACP client name is one of T3 Code's. Its chats
// use t3-code, and its model catalogue probes t3-code-<purpose>.
func isT3Code(name string) bool {
	return name == "t3-code" || strings.HasPrefix(name, "t3-code-")
}

// clientCaps returns the capabilities in effect: the first initialize's, or
// none before it.
func (a *Agent) clientCaps() clientCaps {
	if c := a.caps.Load(); c != nil {
		return *c
	}
	return clientCaps{}
}

var _ acp.Agent = (*Agent)(nil)

// Initialize negotiates capabilities.
func (a *Agent) Initialize(ctx context.Context, req acp.InitializeRequest) (acp.InitializeResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	offered := capsOf(req)
	first := a.caps.CompareAndSwap(nil, &offered)
	in := a.clientCaps() // the first initialize's, which a repeat does not change
	if !first {
		a.log.WarnContext(ctx, "initialize repeated; the first one's capabilities stay in effect")
	}
	a.recordNegotiation(ctx, req, in, !first)
	return acp.InitializeResponse{
		Meta:            steeringMeta(),
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentInfo:       &acp.Implementation{Name: "acp-bridge", Version: a.build.Version},
		AgentCapabilities: acp.AgentCapabilities{
			LoadSession:        true,
			PromptCapabilities: promptCapabilities,
			SessionCapabilities: acp.SessionCapabilities{
				Delete: &acp.SessionDeleteCapabilities{},
				List:   &acp.SessionListCapabilities{},
				Resume: &acp.SessionResumeCapabilities{},
			},
		},
	}, nil
}

// newSessionTitle is the title a session gets until Crush names it after its
// first prompt.
const newSessionTitle = "ACP"

// NewSession creates a Crush session and starts following its events.
func (a *Agent) NewSession(ctx context.Context, req acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	resp, err := a.newSessionWithModels(ctx, req)
	return resp.NewSessionResponse, err
}

func (a *Agent) newSessionWithModels(ctx context.Context, req acp.NewSessionRequest) (newSessionResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	if !a.reg.beginCreate() {
		return newSessionResponse{}, errClosing
	}
	defer a.reg.endCreate()

	backend, err := a.workspace(ctx, req.Cwd)
	if err != nil {
		return newSessionResponse{}, err
	}
	id, err := backend.NewSession(ctx, newSessionTitle)
	if err != nil {
		return newSessionResponse{}, err
	}
	a.knowTitle(req.Cwd, id, newSessionTitle)
	mode, err := a.attach(ctx, backend, id, req.Cwd, true, 0)
	if err != nil {
		// The editor never learns the ID, so nothing can use the session.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timing.CleanupWait)
		defer cancel()
		if derr := backend.DeleteSession(dctx, id); derr != nil {
			a.log.WarnContext(ctx, "empty session not deleted", "session_id", id, "cwd", req.Cwd, "error", derr)
		}
		return newSessionResponse{}, err
	}
	if a.reg.isClosing() {
		// Clean-up waits for this call, then deletes the session.
		return newSessionResponse{}, errClosing
	}
	a.log.InfoContext(ctx, "session created", "session_id", id, "cwd", req.Cwd)
	a.tap.addEndAttrs(ctx, slog.String("session_id", id))
	cfg := a.config.sessionConfig(ctx, backend, id, mode.mode)
	a.config.tellMode(id, mode)
	a.config.followUp(ctx, id, req.Cwd, answerSeqs{mode: mode.seq, options: cfg.seq})
	return newSessionResponse{
		SessionId:     acp.SessionId(id),
		ConfigOptions: cfg.options,
		Modes:         modeState(mode.mode),
		Models:        cfg.models,
	}, nil
}

func (a *Agent) attach(ctx context.Context, backend Backend, id, cwd string, created bool, history int) (modeRecord, error) {
	return a.reg.attach(ctx, backend, id, cwd, created, history)
}

// Prompt runs one turn and returns when Crush reports it finished.
func (a *Agent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	p, s, err := a.preparePrompt(ctx, req)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	if cmd, args, ok := a.config.matchCommand(ctx, s.cwd, p.Text); ok {
		return a.config.runCommand(ctx, s, req.SessionId, p, cmd, args)
	}
	return a.runPrompt(ctx, s, req.SessionId, p, a.postPrompt)
}

// preparePrompt maps the editor's prompt onto a Crush prompt and checks the
// session can take it. Nothing reaches Crush, so a prompt that fails here
// leaves an empty session eligible for clean-up.
func (a *Agent) preparePrompt(ctx context.Context, req acp.PromptRequest) (crush.Prompt, *session, error) {
	p, err := crushPrompt(req.Prompt)
	if err != nil {
		return crush.Prompt{}, nil, a.refuseContent(ctx, req.SessionId, err)
	}
	s, err := a.lookup(req.SessionId)
	if err != nil {
		return crush.Prompt{}, nil, err
	}
	if err := a.awaitConnected(ctx, s.cwd); err != nil {
		return crush.Prompt{}, nil, err
	}
	a.config.restoreBeforePrompt(ctx, s, string(req.SessionId))
	if err := a.checkCapabilities(ctx, a.backend(s.cwd), string(req.SessionId), p); err != nil {
		return crush.Prompt{}, nil, a.refuseContent(ctx, req.SessionId, err)
	}
	return p, s, nil
}

// postFunc hands a prepared prompt to Crush for the session sid, as the turn
// of the prompt that waits for it.
type postFunc func(ctx context.Context, backend Backend, sid string, p crush.Prompt, turn *prompt) error

// postPrompt posts p to Crush as a run, and explains a refusal.
func (a *Agent) postPrompt(ctx context.Context, backend Backend, sid string, p crush.Prompt, _ *prompt) error {
	cause := backend.Prompt(ctx, sid, p)
	if cause == nil {
		return nil
	}
	err := a.explainRefusal(ctx, backend, cause)
	a.log.ErrorContext(ctx, "prompt rejected by crush", "error", err, "cause", cause)
	return err
}

// explainRefusal is what the editor is told when Crush refuses a message with
// cause.
func (a *Agent) explainRefusal(ctx context.Context, backend Backend, cause error) error {
	switch {
	case errors.Is(cause, crush.ErrNoProvider):
		return a.noProviderError(ctx, backend)
	case errors.Is(cause, crush.ErrBusy):
		return refusedError(cause)
	}
	return cause
}

// runPrompt runs the turn that post starts and returns when it ends.
func (a *Agent) runPrompt(ctx context.Context, s *session, id acp.SessionId, p crush.Prompt, post postFunc) (acp.PromptResponse, error) {
	// A prompt sent while another is held answers the held one first.
	a.handOff(ctx, s)
	s, err := a.startPrompt(id)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	sid := string(id)
	// The prompt owns its echo record, its run, what it holds for and its end,
	// from here until it returns, so a catch-up that sees the session running
	// also sees which prompt it waits for, and a later prompt in the session
	// never touches this one's. Crush stores the prompt text without its
	// attachments. The echo check lasts until the prompt returns: a prompt
	// queued behind another turn is echoed only when its own run starts.
	p.RunID = a.newRunID()
	h, err := a.beginHold(s, sid, p.Text, p.RunID)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	h.reqKey = promptKeyFromContext(ctx)
	ended := false
	finishHold := func() {
		if !ended {
			ended = true
			a.endHold(s, h)
		}
	}
	defer finishHold() // last: the session is idle again
	defer a.spans.trackTurn(ctx, s)()
	a.tap.addEndAttrs(ctx, slog.String("run_id", p.RunID))
	a.log.InfoContext(ctx, "prompt started")
	if err := post(ctx, a.backend(s.cwd), sid, p, h); err != nil {
		finishHold()
		a.flush(ctx, s.cwd)
		return acp.PromptResponse{}, err
	}
	s.promptPosted(h)
	// Crush refuses a mode change from when it accepts the prompt until the
	// run ends, so what is read now is the mode the run is in. It is read apart
	// from the prompt, which neither waits for it nor fails with it. A compaction
	// is posted on a goroutine of its own, so there the read can come first.
	go a.config.syncMode(context.WithoutCancel(ctx), a.backend(s.cwd), s.cwd, "")

	end := fromTurnEnd(a.drivePrompt(ctx, s, h, sid))
	return a.answer(ctx, s, end)
}

// answer is the response to a prompt that ended with end.
func (a *Agent) answer(ctx context.Context, s *session, end turnEnd) (acp.PromptResponse, error) {
	a.recordTurnEnd(ctx, s, end)
	if end.err != nil {
		a.log.ErrorContext(ctx, "prompt failed", "error", end.err)
		if reqErr, ok := errors.AsType[*acp.RequestError](end.err); ok {
			return acp.PromptResponse{}, reqErr
		}
		return acp.PromptResponse{}, internalError(end.err.Error())
	}
	return acp.PromptResponse{StopReason: end.reason}, nil
}

// recordTurnEnd puts how the prompt's run ended on the prompt span's end
// record.
func (a *Agent) recordTurnEnd(ctx context.Context, s *session, end turnEnd) {
	reason := string(end.reason)
	if end.err != nil {
		reason = "error"
	}
	attrs := []slog.Attr{
		slog.String("provider", end.provider),
		slog.String("model", end.model),
		slog.String("stop_reason", reason),
	}
	if s != nil {
		r := s.activeReasoning()
		if r.effort != "" {
			attrs = append(attrs, slog.String("reasoning_effort", r.effort))
		}
		if r.think {
			attrs = append(attrs, slog.Bool("think", true))
		}
	}
	a.tap.addEndAttrs(ctx, attrs...)
}

// Cancel stops the running turn, and the held subagents with a run in flight.
// The prompt answers StopReasonCancelled once Crush has ended those runs.
func (a *Agent) Cancel(ctx context.Context, n acp.CancelNotification) error {
	return a.cancelWithTarget(ctx, n, cancelTarget{})
}

func (a *Agent) cancelWithTarget(ctx context.Context, n acp.CancelNotification, target cancelTarget) error {
	ctx = a.adopt(ctx, n.Meta)
	defer a.tap.endNotification(ctx)
	s, err := a.lookup(n.SessionId)
	if err != nil {
		return err
	}
	a.log.InfoContext(ctx, "cancel requested", "session_id", string(n.SessionId))
	return a.cancelSession(ctx, s, string(n.SessionId), target)
}

// cancelSession stops what the session runs, and settles what waits on the editor
// in it. When an active posted prompt is driven by drivePrompt, cancellation
// flows through turn.Machine (EventCancel -> EffectWaitSteersSent ->
// EffectCancelCrush) so steer waiting and Crush cancellation stay effect-driven.
func (a *Agent) cancelSession(ctx context.Context, s *session, id string, target cancelTarget) error {
	st := s.status()
	if target.skips(st.prompt) {
		return nil
	}
	backend := a.backend(s.cwd)
	// Active posted/local prompt: feed EventCancel into turn.Machine before
	// withdrawing permissions so steer admission closes atomically, then let
	// drivePrompt drain admitted steers and execute EffectCancelCrush.
	if st.prompt != nil && st.active() && (st.Posted || st.Local) {
		st.prompt.extendCancelDeadline(ctx)
		out := a.stepTurn(ctx, s, id, turn.EventCancel{
			Gen: st.gen,
		}, stepOpts{expectedPrompt: st.prompt})
		s.withdrawQuestions(func(k *ask) bool { return k.origin == id })
		withdrawn := s.withdrawPermissions(causeCancelled, func(*ask) bool { return true })
		err := a.awaitCancel(ctx, backend, s, id, st, out.Reason)
		a.denyWithdrawn(ctx, backend, withdrawn)
		return err
	}
	if st.prompt != nil && st.active() {
		a.stepTurn(ctx, s, id, turn.EventContextCancelled{Gen: st.gen}, stepOpts{expectedPrompt: st.prompt})
	}
	s.withdrawQuestions(func(k *ask) bool { return k.origin == id })
	withdrawn := s.withdrawPermissions(causeCancelled, func(*ask) bool { return true })
	err := backend.Cancel(ctx, id)
	if err == nil {
		s.steersDropped(st.gen)
	}
	a.denyWithdrawn(ctx, backend, withdrawn)
	return err
}

func (a *Agent) awaitCancel(ctx context.Context, backend Backend, s *session, id string, st turnStatus, reason string) error {
	switch reason {
	case "", "cancel_confirmed":
		select {
		case <-st.prompt.cancelDone:
			return st.prompt.cancelErr
		case <-ctx.Done():
			return ctx.Err()
		}
	case "already_cancelling":
		select {
		case <-st.prompt.cancelDone:
			if st.prompt.cancelErr == nil {
				return nil
			}
			err := backend.Cancel(ctx, id)
			if err == nil {
				s.steersDropped(st.gen)
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	default:
		return nil
	}
}

func (a *Agent) session(id string) *session { return a.reg.session(id) }

func (a *Agent) startPrompt(id acp.SessionId) (*session, error) { return a.reg.startPrompt(id) }

func (a *Agent) lookup(id acp.SessionId) (*session, error) { return a.reg.lookup(id) }

func (a *Agent) untracked(id string) error { return a.reg.untracked(id) }

func (a *Agent) dropSession(id, reason string) *session { return a.reg.dropSession(id, reason) }

func (a *Agent) closeSession(id, reason string, failed error) *session {
	return a.reg.closeSession(id, reason, failed)
}

func (a *Agent) dir(cwd string) *workspace { return a.streams.dir(cwd) }

func (a *Agent) backend(cwd string) Backend { return a.streams.backend(cwd) }

func (a *Agent) workspace(ctx context.Context, cwd string) (Backend, error) {
	return a.streams.workspace(ctx, cwd)
}

func (a *Agent) awaitConnected(ctx context.Context, cwd string) error {
	return a.streams.awaitConnected(ctx, cwd)
}

func (a *Agent) dispatch(w *workspace, ev *crushevent.Event, keys crushevent.Keys, keysErr error) {
	a.streams.dispatch(w, ev, keys, keysErr)
}

func (a *Agent) catchUpOwn(ctx context.Context, b Backend, w *workspace, s *session, id string, st turnStatus) ([]*crushevent.Message, error) {
	return a.streams.catchUpOwn(ctx, b, w, s, id, st)
}

func (a *Agent) parseStored(ctx context.Context, sessionID string, raws []jsontext.Value) []*crushevent.Message {
	return a.streams.parseStored(ctx, sessionID, raws)
}

func (a *Agent) sessionsIn(cwd string) map[string]*session { return a.reg.sessionsIn(cwd) }

// forwardAll forwards updates in order. The caller holds the directory's trMu.
func (a *Agent) forwardAll(w *workspace, updates []translate.Update) {
	for i := range updates {
		a.forward(w, &updates[i])
	}
}

// forward handles an update as updateKinds says, in the session it names, or
// through the root when that is a subagent's session. While w loads the session,
// its conversation is left to the replay, and what a replay has shown already only
// changes the turn's state. The caller holds w.trMu.
func (a *Agent) forward(w *workspace, u *translate.Update) {
	s := a.reportableSession(u.SessionID)
	if s == nil {
		a.forwardChild(u)
		return
	}
	if updateKinds[u.Kind].replay != nil {
		if u.Replayed {
			a.settle(s, u)
			return
		}
		if win := w.windows[u.SessionID]; win != nil {
			a.holdBack(win, s, u)
			return
		}
	}
	if live := updateKinds[u.Kind].live; live != nil {
		turn, _ := a.spans.ctxFor(s, "", "")
		live(a, turn, s, acp.SessionId(u.SessionID), u)
	}
}

// endRootTurn ends the turn Crush finished in a session the editor sees: its
// open questions, its span, and the prompt waiting on it.
func (a *Agent) endRootTurn(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	s.withdrawQuestions(func(k *ask) bool { return k.origin == u.SessionID })
	_, wasExternal := s.externalEnded(u)
	a.spans.endTurn(s, u, wasExternal)
	end := turnEndOf(u)
	a.noteRootTurnEnded(ctx, s, string(sid), u.MessageID, end)
	a.recordFinish(ctx, s, string(sid), u)
}

// showUserChunk shows a user message's text, unless it is the echo of the
// editor's own prompt.
func (a *Agent) showUserChunk(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	if s.takeSent(u.Text, u.MessageID) {
		return
	}
	a.send(ctx, sid, acp.UpdateUserMessageText(u.Text))
}

// toolCallInput shows a tool call's complete input: its title, locations and
// any diff the input describes.
func (a *Agent) toolCallInput(_ context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	id := acp.ToolCallId(u.ToolCallID)
	tool := a.ensureToolCall(s, sid, id, u.ToolName, acp.ToolCallStatusInProgress)
	a.showToolInput(tool, s, sid, u)
}

// showToolInput sends a tool call's complete input on ctx.
func (a *Agent) showToolInput(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	id := acp.ToolCallId(u.ToolCallID)
	input := parseToolInput(u.RawInput)
	title, locs := describeTool(u.ToolName, input)
	opts := []acp.ToolCallUpdateOpt{
		acp.WithUpdateTitle(s.viewOf(id).title(title)),
		acp.WithUpdateLocations(locs),
		acp.WithUpdateRawInput(u.RawInput),
	}
	if d := inputDiffs(u.ToolName, s.cwd, input); d != nil {
		opts = append(opts, acp.WithUpdateContent(d))
	}
	a.send(ctx, sid, acp.UpdateToolCall(id, opts...))
}

// finishToolCall reports a tool call's result to the editor.
func (a *Agent) finishToolCall(_ context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	s.withdrawQuestions(func(k *ask) bool { return k.toolCallID == u.ToolCallID })
	id := acp.ToolCallId(u.ToolCallID)
	tool := a.ensureToolCall(s, sid, id, u.ToolName, acp.ToolCallStatusInProgress)
	a.showToolResult(tool, s, sid, u)
	a.spans.endTool(s, u.ToolCallID, u.IsError)
}

// showToolResult sends a tool call's result on ctx.
func (a *Agent) showToolResult(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	id := acp.ToolCallId(u.ToolCallID)
	status := acp.ToolCallStatusCompleted
	content := []acp.ToolCallContent{acp.ToolContent(acp.TextBlock(u.Output))}
	if u.IsError {
		status = acp.ToolCallStatusFailed
	} else if d := resultDiffs(u.ToolName, s.cwd, u.RawInput, u.RawParams, u.Metadata); d != nil {
		// Paseo reads an edit's text content as a unified diff, so the
		// diff replaces Crush's confirmation message.
		content = d
	}
	opts := []acp.ToolCallUpdateOpt{
		acp.WithUpdateStatus(status),
		acp.WithUpdateContent(content),
	}
	if title := jobResultTitle(u.ToolName, u.RawInput, u.RawParams, u.Metadata); title != "" {
		opts = append(opts, acp.WithUpdateTitle(s.viewOf(id).title(title)))
	}
	a.send(ctx, sid, acp.UpdateToolCall(id, opts...))
}

// turnEndOf is how a TurnEnded update ends the turn. ACP has no error stop
// reason, so a turn Crush ended with an account of its error fails with it.
func turnEndOf(u *translate.Update) turnEnd {
	end := turnEnd{reason: acp.StopReason(u.StopReason), provider: u.Provider, model: u.Model}
	if u.ErrorTitle != "" || u.ErrorDetail != "" {
		end.err = turnFailure(u.Provider, u.ErrorTitle, u.ErrorDetail)
	}
	return end
}

// startToolCall announces a tool call when Crush's start event arrives first,
// or updates it to in_progress if an early question or permission already
// announced the same ID.
func (a *Agent) startToolCall(_ context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	a.showToolStart(a.spans.startTool(s, u), s, sid, u)
}

// showToolStart announces a tool call on ctx, or marks it in progress when the
// editor already has it.
func (a *Agent) showToolStart(tool context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	id := acp.ToolCallId(u.ToolCallID)
	name := cmp.Or(u.ToolName, "tool")
	if s.announce(id) {
		a.send(tool, sid, acp.StartToolCall(
			id, s.viewOf(id).title(name),
			acp.WithStartKind(toolKind(name)),
			acp.WithStartStatus(acp.ToolCallStatusInProgress),
			s.viewOf(id).meta(),
		))
		return
	}
	a.send(tool, sid, acp.UpdateToolCall(
		id,
		acp.WithUpdateKind(toolKind(name)),
		acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
	))
}

// ensureToolCall announces id to the editor with a tool_call notification when
// s has not announced it yet, opening its diagnostic span first. It returns the
// context the tool call's updates go on: its span's, once it has one.
func (a *Agent) ensureToolCall(s *session, sid acp.SessionId, id acp.ToolCallId, toolName string, status acp.ToolCallStatus) context.Context {
	if id == "" || !s.announce(id) {
		ctx, _ := a.spans.ctxFor(s, "", string(id))
		return ctx
	}
	tool := a.spans.startToolSpan(s, string(id), cmp.Or(toolName, "tool"))
	a.announceToolCall(tool, s, sid, id, toolName, status)
	return tool
}

// announceToolCall sends the tool_call notification for id on ctx.
func (a *Agent) announceToolCall(ctx context.Context, s *session, sid acp.SessionId, id acp.ToolCallId, toolName string, status acp.ToolCallStatus) {
	name := cmp.Or(toolName, "tool")
	a.send(ctx, sid, acp.StartToolCall(
		id, s.viewOf(id).title(name),
		acp.WithStartKind(toolKind(name)),
		acp.WithStartStatus(status),
		s.viewOf(id).meta(),
	))
}

// requestPermission starts asking the editor about a Crush permission
// request, unless it already is.
func (a *Agent) requestPermission(s *session, u *translate.Update, attrs ...slog.Attr) {
	k := &ask{kind: askPermission, id: u.PermissionID, origin: u.SessionID, toolCallID: u.ToolCallID, raw: u.RawPermission}
	if !s.addAsk(k) {
		return // re-delivered after a resubscribe while the editor answers it
	}
	sid := acp.SessionId(u.SessionID)
	if s.takeFailedGrant(u.PermissionID) {
		// The editor answered, but the answer never reached Crush, which asks
		// again; say why the editor sees the same request twice.
		turn, _ := a.spans.ctxFor(s, "", "")
		a.send(turn, sid, acp.UpdateAgentMessageText(repeatNotice(u.ToolName)))
	}
	id := acp.ToolCallId(u.ToolCallID)
	tool := a.ensureToolCall(s, sid, id, u.ToolName, acp.ToolCallStatusPending)
	diffs := permissionDiffs(u.ToolName, s.cwd, u.RawParams)
	if diffs != nil {
		// Paseo shows the tool call as it already holds it, not the copy in
		// the request, so the diff goes to the tool call first.
		a.send(tool, sid, acp.UpdateToolCall(id, acp.WithUpdateContent(diffs)))
	}
	attrs = append([]slog.Attr{slog.String("permission_id", u.PermissionID), slog.String("tool_name", u.ToolName)}, attrs...)
	ctx := a.spans.startAsk(tool, s, k, diag.OpPermission, attrs...)
	// The editor may take minutes to answer; do not stall the event loop.
	go a.askPermission(ctx, k, s, a.backend(s.cwd), *u, diffs)
}

// maxGrantAttempts is how often one answer is sent to Crush when the calls keep
// failing.
const maxGrantAttempts = 3

// repeatNotice is said to the editor before it is asked about a request again.
// It starts with a blank line so it does not run into the model's text.
func repeatNotice(tool string) string {
	return fmt.Sprintf("\n\nAsking again for permission to use %s: the earlier answer did not reach Crush.\n\n", tool)
}

// askPermission relays a Crush permission request to the editor and sends the
// decision back. Anything other than an explicit allow denies the request.
// diffs, when set, shows the change an edit tool will make.
func (a *Agent) askPermission(ctx context.Context, k *ask, s *session, backend Backend, u translate.Update, diffs []acp.ToolCallContent) {
	title := u.Description
	if title == "" {
		title = u.ToolName
	}
	content := diffs
	if content == nil {
		content = []acp.ToolCallContent{acp.ToolContent(acp.TextBlock(permissionSummary(u.RawParams, title)))}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.bindCancel(k, cancel)
	err, action, resolved, grantErr, withdrawn := a.askAndGrant(ctx, k, s, backend, u, title, content)
	if withdrawn {
		// Crush settled the request elsewhere: nothing to send, and the editor's
		// dialog was closed by the context ending.
		a.log.InfoContext(ctx, "permission withdrawn", "tool", u.ToolName, "session_id", u.SessionID)
		s.endAsk(k, nil, s.withdrawalCause(k))
		return
	}
	if grantErr != nil && err == nil && s.takeRedelivered(k) {
		// Crush delivered the request again while the answer was on its way, and
		// the answer never landed: this is that re-delivery, which would have
		// been asked, so ask again after saying why.
		turn, _ := a.spans.ctxFor(s, "", "")
		a.send(turn, acp.SessionId(u.SessionID), acp.UpdateAgentMessageText(repeatNotice(u.ToolName)))
		s.unsettlePermission(k)
		err, action, resolved, grantErr, withdrawn = a.askAndGrant(ctx, k, s, backend, u, title, content)
		if withdrawn {
			a.log.InfoContext(ctx, "permission withdrawn", "tool", u.ToolName, "session_id", u.SessionID)
			s.endAsk(k, nil, s.withdrawalCause(k))
			return
		}
	}
	ends := []slog.Attr{slog.String("action", string(action))}
	switch {
	case grantErr != nil:
		a.log.WarnContext(ctx, "permission grant failed",
			"error", grantErr, "action", string(action), "tool", u.ToolName, "session_id", u.SessionID)
		s.noteFailedGrant(u.PermissionID, u.ToolCallID)
	case !resolved:
		// Crush took another client's answer first, such as a client that
		// loaded the same session; this one decided nothing.
		a.log.WarnContext(ctx, "permission answer lost to another client",
			"action", string(action), "tool", u.ToolName, "session_id", u.SessionID)
	}
	if grantErr == nil {
		ends = append(ends, slog.Bool("resolved", resolved))
	}
	s.removeAsk(k)
	s.endAsk(k, cmpOrErr(err, grantErr), "", ends...)
}

// askAndGrant asks the editor once and sends Crush its answer. A grant that
// fails is sent again, with the same answer, up to maxGrantAttempts times, each
// bounded by GrantWait: the editor has decided, and a failed call may have
// landed, so a different answer could contradict it.
func (a *Agent) askAndGrant(ctx context.Context, k *ask, s *session, backend Backend, u translate.Update, title string, content []acp.ToolCallContent) (err error, action crush.Action, resolved bool, grantErr error, withdrawn bool) {
	const (
		allowOnce   acp.PermissionOptionId = "allow_once"
		allowAlways acp.PermissionOptionId = "allow_always"
		rejectOnce  acp.PermissionOptionId = "reject_once"
	)
	a.flush(ctx, s.cwd) // the request follows the tool call's updates
	resp, err := a.editor.RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: acp.SessionId(u.SessionID),
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: acp.ToolCallId(u.ToolCallID),
			Title:      acp.PatchSet(title),
			Kind:       acp.PatchSet(toolKind(u.ToolName)),
			Status:     acp.PatchSet(acp.ToolCallStatusPending),
			RawInput:   rawPatch(acp.ToolCallUpdate{}.RawInput, u.RawParams),
			Content:    acp.PatchSet(content),
		},
		Options: []acp.PermissionOption{
			{OptionId: allowOnce, Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: allowAlways, Name: "Allow for this session", Kind: acp.PermissionOptionKindAllowAlways},
			{OptionId: rejectOnce, Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
		},
	})
	if err != nil && a.editorGone() {
		// The editor's connection closed: nobody can answer. Nothing is sent;
		// the cancel after the disconnect makes Crush cancel the request.
		s.withdrawSelf(k, causeDisconnected)
		return err, crush.Deny, false, nil, true
	}
	action = crush.Deny
	if err == nil && resp.Outcome.Selected != nil {
		switch resp.Outcome.Selected.OptionId {
		case allowOnce:
			action = crush.Allow
		case allowAlways:
			action = crush.AllowForSession
		}
	}
	if !s.settlePermission(k) {
		return err, action, false, nil, true // withdrawn: its context ended, which is not a decision
	}
	if err != nil {
		a.log.WarnContext(ctx, "permission request failed", "error", err, "tool", u.ToolName, "session_id", u.SessionID)
	}
	a.log.InfoContext(ctx, "permission decided",
		"action", string(action), "tool", u.ToolName, "session_id", u.SessionID)
	for attempt := 1; ; attempt++ {
		gctx, cancel := context.WithTimeout(ctx, a.timing.GrantWait)
		resolved, grantErr = backend.Grant(gctx, u.RawPermission, action)
		cancel()
		if grantErr == nil || attempt == maxGrantAttempts || ctx.Err() != nil {
			return err, action, resolved, grantErr, false
		}
		a.log.WarnContext(ctx, "permission grant failed; sending the same answer again",
			"error", grantErr, "action", string(action), "tool", u.ToolName, "session_id", u.SessionID, "attempt", attempt)
	}
}

// causeSettled and causeCancelled are why a permission request is withdrawn:
// Crush settled it, or session/cancel stopped the work that asked.
const (
	causeSettled      = "settled by Crush"
	causeCancelled    = "cancelled by session/cancel"
	causeDisconnected = "the editor disconnected"
	causeDeleted      = "the session was deleted"
)

// editorGone reports whether the editor's connection has closed.
func (a *Agent) editorGone() bool {
	select {
	case <-a.editor.conn.Done():
		return true
	default:
		return false
	}
}

// denyWithdrawn sends Crush a denial for each request session/cancel withdrew:
// the editor was never going to answer them, and Crush keeps a request until
// someone does.
func (a *Agent) denyWithdrawn(ctx context.Context, backend Backend, withdrawn []*ask) {
	for _, k := range withdrawn {
		gctx, cancel := context.WithTimeout(ctx, a.timing.GrantWait)
		_, err := backend.Grant(gctx, k.raw, crush.Deny)
		cancel()
		if err != nil {
			a.log.WarnContext(ctx, "denial of a cancelled permission request failed", "error", err, "tool_call_id", k.toolCallID)
		}
	}
}

// permissionResolved withdraws the request Crush settled, when the editor still
// holds it: its context ends, which closes the dialog ($/cancel_request), no
// answer goes to Crush, and its span ends abandoned. A request the bridge has
// already answered is left alone.
func (a *Agent) permissionResolved(_ context.Context, s *session, _ acp.SessionId, u *translate.Update) {
	s.forgetFailedGrant(u.ToolCallID)
	if n := len(s.withdrawPermissions(causeSettled, func(k *ask) bool { return k.toolCallID == u.ToolCallID })); n > 0 {
		a.log.InfoContext(a.serveCtx, "permission request settled by Crush", "tool_call_id", u.ToolCallID, "withdrawn", n)
	}
}

// crushVersionOf is the Crush version the backend learned from traffic the
// bridge already exchanged, or "unknown". It adds no call.
func crushVersionOf(b Backend) string {
	if v, ok := b.(interface{ CrushVersion() string }); ok && v.CrushVersion() != "" {
		return v.CrushVersion()
	}
	return "unknown"
}

// cmpOrErr is the first of two errors that is set.
func cmpOrErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
