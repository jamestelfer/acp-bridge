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
		req, reqErr := decodeParams[acp.PromptRequest](params)
		if reqErr != nil {
			return nil, reqErr
		}
		reqCtx, cancel := context.WithCancel(ctx)
		donePrompt := a.promptCancels.register(string(req.SessionId), cancel)
		resp, err := a.Prompt(reqCtx, req)
		donePrompt()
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

// promptCancelEntry tracks the cancel function of one active session/prompt.
type promptCancelEntry struct {
	cancel context.CancelFunc
}

// promptCancels tracks the active prompt's cancel function per session so
// session/cancel interrupts it immediately.
type promptCancels struct {
	mu     sync.Mutex
	active map[string]*promptCancelEntry
}

func (c *promptCancels) register(sessionID string, cancel context.CancelFunc) func() {
	c.mu.Lock()
	if c.active == nil {
		c.active = map[string]*promptCancelEntry{}
	}
	if prev, ok := c.active[sessionID]; ok {
		prev.cancel()
	}
	entry := &promptCancelEntry{cancel: cancel}
	c.active[sessionID] = entry
	c.mu.Unlock()
	return func() {
		cancel()
		c.mu.Lock()
		if c.active[sessionID] == entry {
			delete(c.active, sessionID)
		}
		c.mu.Unlock()
	}
}

func (c *promptCancels) cancel(sessionID string) {
	c.mu.Lock()
	if entry, ok := c.active[sessionID]; ok {
		entry.cancel()
		delete(c.active, sessionID)
	}
	c.mu.Unlock()
}
