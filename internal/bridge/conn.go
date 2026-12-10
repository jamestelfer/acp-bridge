package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync"

	"github.com/coder/acp-go-sdk"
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

// sessionIDOf reads params' sessionId the way the ACP tap does, so the two
// agree on which messages belong to a session.
func sessionIDOf(params acp.ExtRequest) string {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p, decodeOptions) // best effort, as the tap's
	return p.SessionID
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
	case acp.AgentMethodSessionPrompt:
		// Register before decoding, so the count of started handlers matches
		// the count the tap made of the prompts that arrived.
		reqCtx, cancel := context.WithCancel(ctx)
		donePrompt := a.promptCancels.register(sessionIDOf(params), cancel)
		defer donePrompt()
		req, reqErr := decodeParams[acp.PromptRequest](params)
		if reqErr != nil {
			return nil, reqErr
		}
		resp, err := a.Prompt(reqCtx, req)
		if err != nil {
			return nil, toReqErr(err)
		}
		return resp, nil
	case acp.AgentMethodSessionCancel:
		req, reqErr := decodeParams[acp.CancelNotification](params)
		if reqErr != nil {
			return nil, reqErr
		}
		a.promptCancels.cancel(string(req.SessionId))
		if err := a.Cancel(ctx, req); err != nil {
			return nil, toReqErr(err)
		}
		return nil, nil
	case acp.AgentMethodSessionSetMode:
		return dispatchRequest(ctx, params, a.SetSessionMode)
	case acp.AgentMethodSessionSetConfigOption:
		return dispatchRequest(ctx, params, a.SetSessionConfigOption)
	case agentMethodSessionSetModel:
		return dispatchRequest(ctx, params, a.setSessionModel)
	default:
		return nil, acp.NewMethodNotFound(method)
	}
}

// promptCancels tracks, per session, the active prompt's cancel function so
// session/cancel interrupts it, in the order the editor sent the messages.
//
// The library runs a notification's handler apart from the request handlers,
// so a session/cancel can run before the session/prompt sent ahead of it has
// registered. The ACP tap reads every line in the order it arrives and calls
// arrived for it; a prompt that registers later finds that a cancel was sent
// after it and is cancelled at once. A prompt sent after the cancel is not.
// The Nth prompt to register is taken to be the Nth to arrive, which holds
// unless an editor overlaps prompts on one session; a newer registration
// cancels the one it replaces.
type promptCancels struct {
	mu       sync.Mutex
	sessions map[string]*promptState
}

// promptState is what promptCancels holds for one session.
type promptState struct {
	arrived       int // session/prompt messages read from the editor
	entered       int // session/prompt handlers started
	registered    int // registrations made, to tell them apart
	cancelledUpTo int // the prompts that had arrived when the last session/cancel did
	active        context.CancelFunc
	registration  int // identifies the registration active belongs to
}

// arrived records, in the order the editor sent them, the messages that bear on
// prompt cancellation.
func (c *promptCancels) arrived(method, sessionID string) {
	if sessionID == "" {
		return
	}
	switch method {
	case acp.AgentMethodSessionPrompt, acp.AgentMethodSessionCancel:
	default:
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.state(sessionID)
	if method == acp.AgentMethodSessionPrompt {
		st.arrived++
	} else {
		st.cancelledUpTo = st.arrived
	}
	c.forget(sessionID, st)
}

// register makes cancel the session's active prompt and returns the function
// the prompt calls when it returns. It cancels the prompt it replaces, and
// cancels this one at once when a session/cancel arrived after it.
func (c *promptCancels) register(sessionID string, cancel context.CancelFunc) func() {
	if sessionID == "" {
		return cancel
	}
	c.mu.Lock()
	st := c.state(sessionID)
	st.entered++
	if st.active != nil {
		st.active()
	}
	st.registered++
	id := st.registered
	st.active, st.registration = cancel, id
	if st.entered <= st.cancelledUpTo {
		cancel()
	}
	c.mu.Unlock()
	return func() {
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		st := c.state(sessionID)
		if st.active != nil && st.registration == id {
			st.active, st.registration = nil, 0
		}
		c.forget(sessionID, st)
	}
}

// cancel interrupts the session's active prompt.
func (c *promptCancels) cancel(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.state(sessionID)
	if st.active != nil {
		st.active()
		st.active, st.registration = nil, 0
	}
	c.forget(sessionID, st)
}

func (c *promptCancels) state(sessionID string) *promptState {
	if c.sessions == nil {
		c.sessions = map[string]*promptState{}
	}
	st := c.sessions[sessionID]
	if st == nil {
		st = &promptState{}
		c.sessions[sessionID] = st
	}
	return st
}

// forget drops a session's state once every prompt that arrived has run and
// none is active.
func (c *promptCancels) forget(sessionID string, st *promptState) {
	if st.active == nil && st.entered >= st.arrived {
		delete(c.sessions, sessionID)
	}
}
