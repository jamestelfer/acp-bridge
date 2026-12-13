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
	if _, err := a.workspace(ctx, req.Cwd); err != nil {
		return loadSessionResponse{}, err
	}
	w := a.dir(req.Cwd)
	w.openWindow(sid) // before anything is read: the replay includes what comes after
	var messages []jsontext.Value
	reopened, err := a.reopen(ctx, req.Cwd, sid, func(backend Backend) error {
		var err error
		messages, err = backend.Messages(ctx, sid)
		return err
	})
	if err != nil {
		a.abandonWindow(w, sid)
		return loadSessionResponse{}, err
	}

	if err := a.replay(ctx, w, reopened.stored, reopened.mode, messages); err != nil {
		return loadSessionResponse{}, err
	}
	a.flush(ctx, req.Cwd) // the history reaches the editor before the response
	a.followUp(ctx, sid, req.Cwd, answerSeqs{mode: reopened.mode.seq, options: reopened.seq})
	a.log.InfoContext(ctx, "session loaded", "session_id", sid, "cwd", req.Cwd, "messages", len(messages))
	return loadSessionResponse{
		ConfigOptions: reopened.config, Modes: modeState(reopened.mode.mode),
		Models: reopened.models,
	}, nil
}

// replay sends a stored session's messages to the editor in full, with what the
// stream brought since they were read (loadWindow), then its usage and plan. The
// directory's live translator also records them, so when a turn still in progress
// sends a later snapshot of a replayed message, or the session's unchanged todo
// list, the editor receives only what is new. The stored messages can be ahead of
// the stream, so what a running turn's state needs, such as the turn's end, still
// comes from the stream or a catch-up (translate.Translator.Replay). The live
// stream waits while the replay runs, and shows the session's conversation again
// once no other load of it has still to replay. It fails when the session has been
// dropped since it was attached.
func (a *Agent) replay(ctx context.Context, w *workspace, stored storedSession, mode modeRecord, messages []jsontext.Value) error {
	sid := stored.ID
	w.trMu.Lock()
	defer w.trMu.Unlock()

	win, _ := w.leaveWindow(sid)
	win.held = nil
	s := a.visibleSession(sid)
	switch {
	case s == nil:
		return a.untracked(sid)
	case s.isDeleting():
		return errDeleting
	}
	st := a.status(sid, s)
	// A prompt waits, or the stream has yet to end what it showed.
	inTurn := st.Phase != phaseIdle || st.RootBusy || len(st.Asks) > 0
	s.resetAnnounced()
	s.resetLiveOutput()
	// A fresh translator emits everything, even messages this bridge has
	// already shown in another load or a live run.
	full := translate.New()
	read := a.parseStored(ctx, sid, messages)
	for _, m := range read {
		w.noteStored(sid, m) // for another load still to replay, which may have read older ones
	}
	for _, ev := range win.merge(read) {
		updates, err := full.Feed(ev)
		if err != nil {
			a.log.WarnContext(ctx, "stored message not translated", "session_id", sid, "error", err)
			continue
		}
		// The editor has this content now.
		if inTurn {
			_ = w.tr.Replay(ev)
		} else {
			_, _ = w.tr.Feed(ev) // history, which no turn waits for
		}
		for i := range updates {
			a.renderHistory(ctx, s, &updates[i])
		}
	}
	a.showWindowOutput(w, win)
	a.attachRecord(w, &stored)
	a.showDirectory(ctx, w, sid, mode)
	return nil
}

// renderHistory shows a replayed update in the editor. It reads no turn state
// and changes none: a replayed turn's end, ask, echo or tool call must not
// settle the live turn, withdraw its asks or take its spans, because the
// session may be running a turn, or holding a prompt, while it is loaded.
func (a *Agent) renderHistory(ctx context.Context, s *session, u *translate.Update) {
	if replay := updateKinds[u.Kind].replay; s != nil && replay != nil {
		replay(a, ctx, s, acp.SessionId(u.SessionID), u)
	}
}

// replayToolInput shows a stored tool call's input.
func (a *Agent) replayToolInput(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	a.replayToolCall(ctx, s, sid, u)
	a.showToolInput(ctx, s, sid, u)
}

// replayToolResult shows a stored tool call's result.
func (a *Agent) replayToolResult(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	a.replayToolCall(ctx, s, sid, u)
	a.showToolResult(ctx, s, sid, u)
}

// replayToolCall announces a stored tool call, when nothing before it did.
func (a *Agent) replayToolCall(ctx context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	if id := acp.ToolCallId(u.ToolCallID); s.announce(id) {
		a.announceToolCall(ctx, s, sid, id, u.ToolName, acp.ToolCallStatusInProgress)
	}
}

// storedSession is a session as Crush listed it. records is how many records of
// it the directory's translator had read when the listing began. One read since is
// taken for newer; when it is not, the event of the newer one is on its way.
type storedSession struct {
	crush.Session
	records int
}

// stored returns the backend for cwd and the session Crush stores there.
func (a *Agent) stored(ctx context.Context, cwd, sid string) (Backend, storedSession, error) {
	backend, err := a.workspace(ctx, cwd)
	if err != nil {
		return nil, storedSession{}, err
	}
	w := a.dir(cwd)
	w.trMu.Lock()
	records := w.tr.Records(sid)
	w.trMu.Unlock()
	sessions, err := a.listStored(ctx, w, backend)
	if err != nil {
		return nil, storedSession{}, err
	}
	i := slices.IndexFunc(sessions, func(s crush.Session) bool { return s.ID == sid })
	if i < 0 {
		return nil, storedSession{}, acp.NewInvalidParams(map[string]string{
			"error": fmt.Sprintf("crush has no session %q in %s", sid, cwd),
		})
	}
	return backend, storedSession{Session: sessions[i], records: records}, nil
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
		a.forward(w, &translate.Update{Kind: translate.SessionInfoChanged, SessionID: sid, Title: title})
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
	s := a.visibleSession(string(req.SessionId))
	switch {
	case s == nil: // dropped since it was attached
		w.trMu.Unlock()
		return resumeSessionResponse{}, a.untracked(string(req.SessionId))
	case s.isDeleting():
		w.trMu.Unlock()
		return resumeSessionResponse{}, errDeleting
	}
	a.attachRecord(w, &reopened.stored)
	a.showDirectory(ctx, w, string(req.SessionId), reopened.mode)
	w.trMu.Unlock()
	a.flush(ctx, req.Cwd)
	a.followUp(ctx, string(req.SessionId), req.Cwd, answerSeqs{mode: reopened.mode.seq, options: reopened.seq})
	a.log.InfoContext(ctx, "session resumed", "session_id", string(req.SessionId), "cwd", req.Cwd)
	return resumeSessionResponse{
		ConfigOptions: reopened.config, Modes: modeState(reopened.mode.mode),
		Models: reopened.models,
	}, nil
}

// reopened is the state an editor receives for a stored session it attaches
// to.
type reopened struct {
	config []acp.SessionConfigOption
	seq    uint64 // as for sessionConfigResult
	models *sessionModelState
	mode   modeRecord
	stored storedSession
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
	mode, err := a.attach(ctx, backend, sid, cwd, false, int(stored.MessageCount))
	if err != nil {
		return reopened{}, err
	}
	a.showTitleSinceAttach(cwd, sid, stored.Title)
	cfg := a.sessionConfig(ctx, backend, sid, mode.mode)
	return reopened{config: cfg.options, seq: cfg.seq, models: cfg.models, mode: mode, stored: stored}, nil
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
		w := a.dir(cwd)
		sessions, err := a.listStored(ctx, w, backend)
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
			a.mu.Lock()
			w.noteListedLocked(s.ID)
			a.mu.Unlock()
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
