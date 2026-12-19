package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

const agentMethodSessionSetModel = "session/set_model"

// newSessionResponse wraps acp.NewSessionResponse with the unstable models
// field so editors can read per-model reasoning metadata (ADR 20).
type newSessionResponse struct {
	acp.NewSessionResponse
	Models *sessionModelState `json:"models,omitempty"`
}

// loadSessionResponse wraps acp.LoadSessionResponse with the unstable models
// field (ADR 20).
type loadSessionResponse struct {
	acp.LoadSessionResponse
	Models *sessionModelState `json:"models,omitempty"`
}

// resumeSessionResponse wraps acp.ResumeSessionResponse with the unstable
// models field (ADR 20).
type resumeSessionResponse struct {
	acp.ResumeSessionResponse
	Models *sessionModelState `json:"models,omitempty"`
}

// setSessionModelRequest is the unstable session/set_model request payload.
type setSessionModelRequest struct {
	SessionID acp.SessionId `json:"sessionId"`
	ModelID   string        `json:"modelId"`
	Meta      acp.Meta      `json:"_meta,omitempty"`
}

func (r *setSessionModelRequest) Validate() error {
	if r.SessionID == "" {
		return errors.New("sessionId is required")
	}
	if r.ModelID == "" {
		return errors.New("modelId is required")
	}
	return nil
}

// setSessionModelResponse is the empty JSON object returned by session/set_model.
type setSessionModelResponse struct{}

type validatablePtr[T any] interface {
	*T
	Validate() error
}

func decodeParams[T any, P validatablePtr[T]](raw acp.ExtRequest) (T, *acp.RequestError) {
	var p T
	if err := json.Unmarshal(raw, &p, decodeOptions); err != nil {
		return p, acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	if err := P(&p).Validate(); err != nil {
		return p, acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	return p, nil
}

// messageKey identifies an inbound message as the ACP tap saw it: the span ID
// the tap stamped into its _meta.traceparent. It is empty when the message was
// not stamped.
func messageKey(params acp.ExtRequest) string {
	var p struct {
		Meta struct {
			Traceparent string `json:"traceparent"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(params, &p, decodeOptions) // best effort, as the tap's
	if remote, ok := diag.ParseTraceparent(p.Meta.Traceparent); ok {
		return remote.SpanID
	}
	return ""
}

// spanKey is the key of the message whose handler runs in ctx, an adopted
// context: what messageKey reads from its params.
func spanKey(ctx context.Context) string {
	sc, _ := diag.SpanFrom(ctx)
	return sc.SpanID
}

// messageArrived records, in the order the editor sent them, the messages
// whose order matters. key is the tap's span ID for the message.
func (a *Agent) messageArrived(method string, p rpcParams, key string) {
	a.promptCancels.arrived(method, p.SessionID, key)
	if method == acp.AgentMethodSessionSetMode ||
		method == acp.AgentMethodSessionSetConfigOption && p.configID() == string(modeConfigID) {
		if s := a.visibleSession(p.SessionID); s != nil {
			a.config.turns.arrived(key, s.cwd)
		}
	}
	if method == agentMethodSessionSteering {
		a.steerTurns.arrived(key, p.SessionID)
	}
}

// messageAnswered forgets a request whose response is being written, whether or
// not its handler ran.
func (a *Agent) messageAnswered(key string) {
	a.promptCancels.retire(key)
	a.config.turns.retire(key)
	a.steerTurns.retire(key)
}

func toReqErr(err error) *acp.RequestError {
	if err == nil {
		return nil
	}
	if re, ok := errors.AsType[*acp.RequestError](err); ok {
		return re
	}
	if errors.Is(err, context.Canceled) {
		return acp.NewRequestCancelled(map[string]any{"error": err.Error()})
	}
	return acp.NewInternalError(map[string]any{"error": err.Error()})
}

func dispatchRequest[Req any, P validatablePtr[Req], Resp any](ctx context.Context, raw acp.ExtRequest, fn func(context.Context, Req) (Resp, error)) (any, *acp.RequestError) {
	req, reqErr := decodeParams[Req, P](raw)
	if reqErr != nil {
		return nil, reqErr
	}
	resp, err := fn(ctx, req)
	if err != nil {
		return nil, toReqErr(err)
	}
	return resp, nil
}

// handleACP dispatches inbound ACP JSON-RPC requests and notifications for
// acp.NewConnection.
func (a *Agent) handleACP(ctx context.Context, method string, params acp.ExtRequest) (any, *acp.RequestError) {
	switch method {
	case acp.AgentMethodInitialize:
		return dispatchRequest(ctx, params, a.Initialize)
	case acp.AgentMethodSessionNew:
		return dispatchRequest(ctx, params, a.newSessionWithModels)
	case acp.AgentMethodSessionLoad:
		return dispatchRequest(ctx, params, a.loadSessionWithModels)
	case acp.AgentMethodSessionResume:
		return dispatchRequest(ctx, params, a.resumeSessionWithModels)
	case acp.AgentMethodSessionList:
		return dispatchRequest(ctx, params, a.ListSessions)
	case acp.AgentMethodSessionDelete:
		return dispatchRequest(ctx, params, a.DeleteSession)
	case acp.AgentMethodSessionPrompt:
		key := messageKey(params)
		req, reqErr := decodeParams[acp.PromptRequest](params)
		if reqErr != nil {
			return nil, reqErr // the tap retires its arrival when the error is written
		}
		// Registered only once valid, so a malformed prompt never replaces
		// the one running.
		reqCtx, cancel := context.WithCancel(withPromptKey(ctx, key))
		donePrompt := a.promptCancels.register(key, string(req.SessionId), cancel)
		defer donePrompt()
		resp, err := a.Prompt(reqCtx, req)
		if err != nil {
			return nil, toReqErr(err)
		}
		return resp, nil
	case acp.AgentMethodSessionCancel:
		return nil, a.handleCancel(ctx, params)
	case acp.AgentMethodSessionSetMode:
		// An invalid request never takes its turn. It is given up here, not only
		// as the response is written, which a slow editor can hold up.
		defer a.config.turns.retire(messageKey(params))
		return dispatchRequest(ctx, params, a.SetSessionMode)
	case acp.AgentMethodSessionSetConfigOption:
		defer a.config.turns.retire(messageKey(params)) // as above, for the mode option
		return dispatchRequest(ctx, params, a.SetSessionConfigOption)
	case agentMethodSessionSteering:
		defer a.steerTurns.retire(messageKey(params)) // as for a mode change
		return dispatchRequest(ctx, params, a.steer)
	case agentMethodSessionSetModel:
		return dispatchRequest(ctx, params, a.config.setSessionModel)
	default:
		return nil, acp.NewMethodNotFound(method)
	}
}

// handleCancel interrupts the prompts a session/cancel was sent after, then has
// Crush cancel the turn.
func (a *Agent) handleCancel(ctx context.Context, params acp.ExtRequest) *acp.RequestError {
	key := messageKey(params)
	req, reqErr := decodeParams[acp.CancelNotification](params)
	if reqErr != nil {
		a.promptCancels.retire(key)
		return reqErr
	}
	target := a.promptCancels.cancel(key, string(req.SessionId))
	return toReqErr(a.cancelWithTarget(ctx, req, target))
}

type promptKeyContextKey struct{}

func withPromptKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, promptKeyContextKey{}, key)
}

func promptKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(promptKeyContextKey{}).(string)
	return key
}

// cancelTarget records which prompts a session/cancel was sent after when the
// input reader saw it. When scoped is false (session deletion or direct
// Agent.Cancel), cancellation applies to the whole session.
type cancelTarget struct {
	scoped bool
	keys   map[string]bool
}

func (t cancelTarget) skips(p *prompt) bool {
	return t.scoped && p != nil && p.reqKey != "" && !t.keys[p.reqKey]
}

type cancelEntry struct {
	sessionID string
	seq       uint64
}

// promptCancels tracks, per session, the prompts in flight and their cancel
// functions, so session/cancel interrupts the prompts the editor sent before
// it, and only those.
//
// The library runs a notification's handler apart from the request handlers,
// so a session/cancel can run before the session/prompt sent ahead of it has
// registered. The ACP tap reads every line in the order it arrives, so it
// records each prompt as it arrives (arrived), and marks the session's prompts
// in flight when a session/cancel arrives. A prompt is known by the tap's span
// ID for it, which its handler reads back from the stamped _meta.traceparent
// (messageKey). A prompt the tap counted but whose handler never runs, such as
// one the library rejects after $/cancel_request, is retired when its response
// is written. Every session ID is the tap's reading of the message, so the tap
// and the handlers never disagree on the session.
type promptCancels struct {
	mu      sync.Mutex
	seq     uint64
	prompts map[string]*promptEntry          // by key
	bySess  map[string]map[*promptEntry]bool // in-flight prompts by session
	cancels map[string]cancelEntry           // session/cancel key → session + arrival seq, until its handler runs
}

// promptEntry is one session/prompt in flight.
type promptEntry struct {
	key       string
	sessionID string
	seq       uint64             // arrival order
	cancelled bool               // a session/cancel arrived after it
	cancel    context.CancelFunc // set once its handler has registered
}

// arrived records, in the order the editor sent them, the messages that bear on
// prompt cancellation. key is the tap's span ID for the message.
func (c *promptCancels) arrived(method, sessionID, key string) {
	if sessionID == "" || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	switch method {
	case acp.AgentMethodSessionPrompt:
		c.seq++
		e := &promptEntry{key: key, sessionID: sessionID, seq: c.seq}
		c.prompts[key] = e
		c.add(e)
	case acp.AgentMethodSessionCancel:
		for e := range c.bySess[sessionID] {
			e.cancelled = true
		}
		c.cancels[key] = cancelEntry{sessionID: sessionID, seq: c.seq}
	}
}

// register makes cancel the cancel function of the prompt known by key and
// returns the function the prompt calls when it returns. It cancels the prompt
// at once when a session/cancel arrived after it or a newer prompt of the
// session already runs, and otherwise cancels the older prompts it replaces.
func (c *promptCancels) register(key, sessionID string, cancel context.CancelFunc) func() {
	c.mu.Lock()
	c.init()
	e := c.prompts[key]
	if e == nil { // not seen by the tap: it is the newest
		c.seq++
		e = &promptEntry{key: key, sessionID: sessionID, seq: c.seq}
		c.add(e)
	}
	e.cancel = cancel
	for other := range c.bySess[e.sessionID] {
		switch {
		case other == e || other.cancel == nil:
		case other.seq > e.seq:
			e.cancelled = true
		default:
			other.cancel()
		}
	}
	if e.cancelled {
		cancel()
	}
	c.mu.Unlock()
	return func() {
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.remove(e)
	}
}

// cancel interrupts the prompts that the session/cancel known by key was sent
// after, and returns the target set so cancelSession will not cancel a prompt
// sent after the cancel. A cancel the tap did not see cancels every prompt of
// sessionID.
func (c *promptCancels) cancel(key, sessionID string) cancelTarget {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	entry, seen := c.cancels[key]
	delete(c.cancels, key)
	if seen {
		sessionID = entry.sessionID
	}
	var keys map[string]bool
	for e := range c.bySess[sessionID] {
		if !seen || (e.cancelled && e.seq <= entry.seq) {
			if seen && e.key != "" {
				if keys == nil {
					keys = map[string]bool{}
				}
				keys[e.key] = true
			}
			if e.cancel != nil {
				e.cancel()
			}
		}
	}
	return cancelTarget{scoped: seen, keys: keys}
}

// retire forgets the message known by key once it has been answered, whether
// or not its handler ran.
func (c *promptCancels) retire(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	delete(c.cancels, key)
	if e := c.prompts[key]; e != nil {
		c.remove(e)
	}
}

func (c *promptCancels) init() {
	if c.prompts == nil {
		c.prompts = map[string]*promptEntry{}
		c.bySess = map[string]map[*promptEntry]bool{}
		c.cancels = map[string]cancelEntry{}
	}
}

func (c *promptCancels) add(e *promptEntry) {
	if c.bySess[e.sessionID] == nil {
		c.bySess[e.sessionID] = map[*promptEntry]bool{}
	}
	c.bySess[e.sessionID][e] = true
}

// remove drops e, and only e: a later prompt with the same key is another entry.
func (c *promptCancels) remove(e *promptEntry) {
	if c.prompts[e.key] == e {
		delete(c.prompts, e.key)
	}
	if set := c.bySess[e.sessionID]; set != nil {
		delete(set, e)
		if len(set) == 0 {
			delete(c.bySess, e.sessionID)
		}
	}
}
