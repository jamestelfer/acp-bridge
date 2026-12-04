package bridge

import (
	"context"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// usage is what a usage_update reports, short of the context window's size.
type usage struct {
	used int64
	cost float64
}

// windowOf returns the context window of the directory's current model, or
// zero when it is unknown.
func (a *Agent) windowOf(cwd string) int64 {
	if w := a.dir(cwd); w != nil {
		return w.window.Load()
	}
	return 0
}

// noteModels records the context window of the directory's current model, and
// reports whether it changed.
func (a *Agent) noteModels(cwd string, models crush.Models) bool {
	w := a.dir(cwd)
	if w == nil {
		return false
	}
	m, _ := models.CurrentModel()
	return w.window.Swap(m.Window) != m.Window
}

// sendUsage reports a session's usage to the editor. ACP requires the context
// window's size, so while the current model's is unknown nothing is sent: a
// size of zero would show the window as overfull.
func (a *Agent) sendUsage(ctx context.Context, s *session, sid acp.SessionId, u usage) {
	s.lastUsage.Store(&u)
	size := a.windowOf(s.cwd)
	if size == 0 {
		a.log.DebugContext(ctx, "usage not reported: context window unknown", "session_id", string(sid), "used", u.used, "cost", u.cost)
		return
	}
	update := &acp.SessionUsageUpdate{SessionUpdate: "usage_update", Used: u.used, Size: size}
	// Crush reports zero for flat-rate and estimated usage; that is not free.
	if u.cost > 0 {
		update.Cost = &acp.Cost{Amount: u.cost, Currency: "USD"}
	}
	a.send(ctx, sid, acp.SessionUpdate{UsageUpdate: update})
}

// resendUsage reports again the usage of the directory's sessions, after the
// context window changed. It holds trMu so a live update cannot land between
// reading a session's usage and sending it.
func (a *Agent) resendUsage(ctx context.Context, cwd string) {
	w := a.dir(cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	for id, s := range a.sessionsIn(cwd) {
		if u := s.lastUsage.Load(); u != nil {
			a.sendUsage(ctx, s, acp.SessionId(id), *u)
		}
	}
}

// restoreUsage reports a stored session's usage to an editor that attaches to
// it. As replay does for messages, a fresh translator decides what to send and
// the directory's translator records it, so the stream does not repeat it. The
// caller holds w.trMu.
func (a *Agent) restoreUsage(ctx context.Context, w *workspace, stored crush.Session) {
	w.tr.Usage(stored.ID, stored.PromptTokens, stored.CompletionTokens, stored.Cost)
	updates := translate.New().Usage(stored.ID, stored.PromptTokens, stored.CompletionTokens, stored.Cost)
	for i := range updates {
		a.forward(&updates[i])
	}
}
