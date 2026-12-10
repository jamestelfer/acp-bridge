package bridge

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

var _ acp.AgentLoader = (*Agent)(nil)

// LoadSession attaches to a stored Crush session and replays its messages to
// the editor as session updates, before answering.
func (a *Agent) LoadSession(ctx context.Context, req acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	resp, err := a.loadSessionWithModels(ctx, req)
	return resp.LoadSessionResponse, err
}

func (a *Agent) loadSessionWithModels(ctx context.Context, req acp.LoadSessionRequest) (loadSessionResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	sid := string(req.SessionId)
	var messages []jsontext.Value
	reopened, err := a.reopen(ctx, req.Cwd, sid, func(backend Backend) error {
		var err error
		messages, err = backend.Messages(ctx, sid)
		return err
	})
	if err != nil {
		return loadSessionResponse{}, err
	}

	a.replay(ctx, req.Cwd, reopened.stored, reopened.modes.CurrentModeId, messages)
	a.flush(ctx, req.Cwd) // the history reaches the editor before the response
	a.advertiseCommands(ctx, sid, req.Cwd)
	a.log.InfoContext(ctx, "session loaded", "session_id", sid, "cwd", req.Cwd, "messages", len(messages))
	return loadSessionResponse{
		ConfigOptions: reopened.config, Modes: reopened.modes,
		Models: reopened.models,
	}, nil
}

// replay sends a stored session's messages to the editor in full, then its
// usage and plan. The directory's live translator also records them, so when a
// turn still in progress sends a later snapshot of a replayed message, or the
// session's unchanged todo list, the editor receives only what is new. The
// live stream waits while the replay runs.
func (a *Agent) replay(ctx context.Context, cwd string, stored crush.Session, mode acp.SessionModeId, messages []jsontext.Value) {
	sid := stored.ID
	w := a.dir(cwd)
	w.trMu.Lock()
	defer w.trMu.Unlock()

	s := a.visibleSession(sid)
	if s != nil {
		s.resetAnnounced()
	}
	// A fresh translator emits everything, even messages this bridge has
	// already shown in another load or a live run.
	full := translate.New()
	for _, m := range a.parseStored(ctx, sid, messages) {
		updates, err := full.FeedMessage(m)
		if err != nil {
			a.log.WarnContext(ctx, "stored message not translated", "session_id", sid, "error", err)
			continue
		}
		_, _ = w.tr.FeedMessage(m) // the editor has this content now
		for i := range updates {
			a.renderHistory(ctx, s, &updates[i])
		}
	}
	a.restoreUsage(ctx, w, stored)
	a.restorePlan(w, stored)
	a.showDirectory(ctx, w, sid, mode)
}

// renderHistory shows a replayed update in the editor. It reads no turn state
// and changes none: a replayed turn's end, ask, echo or tool call must not
// settle the live turn, withdraw its asks or take its spans, because the
// session may be running a turn, or holding a prompt, while it is loaded.
func (a *Agent) renderHistory(ctx context.Context, s *session, u *translate.Update) {
	if s == nil {
		return
	}
	sid := acp.SessionId(u.SessionID)
	id := acp.ToolCallId(u.ToolCallID)
	switch u.Kind {
	case translate.UserChunk:
		a.send(ctx, sid, acp.UpdateUserMessageText(u.Text))
	case translate.MessageChunk:
		a.send(ctx, sid, acp.UpdateAgentMessageText(u.Text))
	case translate.ThoughtChunk:
		a.send(ctx, sid, acp.UpdateAgentThoughtText(u.Text))
	case translate.ToolCallStarted:
		a.showToolStart(ctx, s, sid, u)
	case translate.ToolCallInput:
		if s.announce(id) {
			a.announceToolCall(ctx, s, sid, id, u.ToolName, acp.ToolCallStatusInProgress)
		}
		a.showToolInput(ctx, s, sid, u)
	case translate.ToolCallFinished:
		if s.announce(id) {
			a.announceToolCall(ctx, s, sid, id, u.ToolName, acp.ToolCallStatusInProgress)
		}
		a.showToolResult(ctx, s, sid, u)
	case translate.SubagentReported:
		a.renderReport(ctx, s, sid, u)
	case translate.CompactionStarted, translate.CompactionChunk, translate.CompactionEnded:
		a.showCompaction(ctx, sid, u)
	case translate.UsageUpdated, translate.PlanUpdated, translate.SessionInfoChanged:
		a.showSessionRecord(ctx, s, sid, u)
	}
}

// stored returns the backend for cwd and the session Crush stores there.
func (a *Agent) stored(ctx context.Context, cwd, sid string) (Backend, crush.Session, error) {
	backend, err := a.workspace(ctx, cwd)
	if err != nil {
		return nil, crush.Session{}, err
	}
	sessions, err := backend.Sessions(ctx)
	if err != nil {
		return nil, crush.Session{}, err
	}
	i := slices.IndexFunc(sessions, func(s crush.Session) bool { return s.ID == sid })
	if i < 0 {
		return nil, crush.Session{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush has no session %q in %s", sid, cwd),
		})
	}
	return backend, sessions[i], nil
}

// knowTitle tells cwd's translator the title the editor has for the session:
// the placeholder for a new session, or the stored title, which the editor
// lists, for one it reopens. Only a later change is sent as session info.
func (a *Agent) knowTitle(cwd, sid, title string) {
	w := a.dir(cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	w.tr.KnowTitle(sid, title)
}

// showTitleSinceAttach sends the session's title when the translator learned a
// new one after the stored title was read: the event came before the session
// was attached, so it was not forwarded.
func (a *Agent) showTitleSinceAttach(cwd, sid, listed string) {
	w := a.dir(cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if title := w.tr.Title(sid); title != listed {
		a.forward(&translate.Update{Kind: translate.SessionInfoChanged, SessionID: sid, Title: title})
	}
}

// sessionInfo is the session_info_update for a session's new title.
func sessionInfo(u *translate.Update) acp.SessionUpdate {
	info := &acp.SessionSessionInfoUpdate{Title: acp.PatchSet(u.Title)}
	if !u.UpdatedAt.IsZero() {
		info.UpdatedAt = acp.PatchSet(timestamp(u.UpdatedAt))
	}
	return acp.SessionUpdate{SessionInfoUpdate: info}
}

// timestamp formats t as ACP's ISO 8601 timestamps.
func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// ResumeSession attaches to a stored Crush session without replaying it.
func (a *Agent) ResumeSession(ctx context.Context, req acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	resp, err := a.resumeSessionWithModels(ctx, req)
	return resp.ResumeSessionResponse, err
}

func (a *Agent) resumeSessionWithModels(ctx context.Context, req acp.ResumeSessionRequest) (resumeSessionResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	reopened, err := a.reopen(ctx, req.Cwd, string(req.SessionId), nil)
	if err != nil {
		return resumeSessionResponse{}, err
	}
	w := a.dir(req.Cwd)
	w.trMu.Lock()
	a.restoreUsage(ctx, w, reopened.stored)
	a.restorePlan(w, reopened.stored)
	a.showDirectory(ctx, w, string(req.SessionId), reopened.modes.CurrentModeId)
	w.trMu.Unlock()
	a.flush(ctx, req.Cwd)
	a.advertiseCommands(ctx, string(req.SessionId), req.Cwd)
	a.log.InfoContext(ctx, "session resumed", "session_id", string(req.SessionId), "cwd", req.Cwd)
	return resumeSessionResponse{
		ConfigOptions: reopened.config, Modes: reopened.modes,
		Models: reopened.models,
	}, nil
}

// reopened is the state an editor receives for a stored session it attaches
// to.
type reopened struct {
	config []acp.SessionConfigOption
	models *sessionModelState
	modes  *acp.SessionModeState
	stored crush.Session
}

// reopen checks that Crush has the stored session, runs before (when set)
// against its backend, and then attaches to it.
func (a *Agent) reopen(ctx context.Context, cwd, sid string, before func(Backend) error) (reopened, error) {
	backend, stored, err := a.stored(ctx, cwd, sid)
	if err != nil {
		return reopened{}, err
	}
	a.knowTitle(cwd, sid, stored.Title)
	if before != nil {
		if err := before(backend); err != nil {
			return reopened{}, err
		}
	}
	modes, err := a.attach(ctx, backend, sid, cwd)
	if err != nil {
		return reopened{}, err
	}
	a.showTitleSinceAttach(cwd, sid, stored.Title)
	cfg := a.sessionConfig(ctx, backend, sid, modes.CurrentModeId)
	return reopened{config: cfg.options, models: cfg.models, modes: modes, stored: stored}, nil
}

// ListSessions lists the conversations Crush holds for a directory, newest
// first. Without a directory it covers the directories this bridge has open,
// rather than open a new one. Sub-agent sessions and sessions with no
// messages are left out. Every session is returned on one page.
func (a *Agent) ListSessions(ctx context.Context, req acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	dirs := map[string]Backend{}
	if req.Cwd != nil {
		backend, err := a.workspace(ctx, *req.Cwd)
		if err != nil {
			return acp.ListSessionsResponse{}, err
		}
		dirs[*req.Cwd] = backend
	} else {
		a.mu.Lock()
		for cwd, w := range a.workspaces {
			if w.be != nil {
				dirs[cwd] = w.be
			}
		}
		a.mu.Unlock()
	}

	type listed struct {
		info    acp.SessionInfo
		updated time.Time
	}
	var all []listed
	for cwd, backend := range dirs {
		sessions, err := backend.Sessions(ctx)
		if err != nil {
			return acp.ListSessionsResponse{}, err
		}
		for i := range sessions {
			s := &sessions[i]
			if s.ParentID != "" || s.MessageCount == 0 {
				continue
			}
			info := acp.SessionInfo{SessionId: acp.SessionId(s.ID), Cwd: cwd}
			if s.Title != "" {
				info.Title = &s.Title
			}
			if !s.UpdatedAt.IsZero() {
				updated := timestamp(s.UpdatedAt)
				info.UpdatedAt = &updated
			}
			all = append(all, listed{info, s.UpdatedAt})
		}
	}
	slices.SortStableFunc(all, func(x, y listed) int {
		return cmp.Or(y.updated.Compare(x.updated), cmp.Compare(x.info.SessionId, y.info.SessionId))
	})

	out := make([]acp.SessionInfo, len(all))
	for i, l := range all {
		out[i] = l.info
	}
	return acp.ListSessionsResponse{Sessions: out}, nil
}
