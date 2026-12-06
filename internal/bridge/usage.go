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

// noteWindow records the context window of the session's model, and reports
// the session's usage again when it changed.
func (a *Agent) noteWindow(ctx context.Context, sid string, window int64) {
	s := a.reportableSession(sid)
	if s == nil || s.window.Swap(window) == window {
		return
	}
	a.resendUsage(ctx, s, acp.SessionId(sid))
}

// sendUsage reports a session's usage to the editor. ACP requires the context
// window's size, so while the current model's is unknown nothing is sent: a
// size of zero would show the window as overfull.
func (a *Agent) sendUsage(ctx context.Context, s *session, sid acp.SessionId, u usage) {
	s.lastUsage.Store(&u)
	size := s.window.Load()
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

// resendUsage reports a session's last usage again, after its context window
// changed. It holds trMu so a live update cannot land between reading the
// usage and sending it.
func (a *Agent) resendUsage(ctx context.Context, s *session, sid acp.SessionId) {
	w := a.dir(s.cwd)
	if w == nil {
		return
	}
	w.trMu.Lock()
	defer w.trMu.Unlock()
	if u := s.lastUsage.Load(); u != nil {
		a.sendUsage(ctx, s, sid, *u)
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
