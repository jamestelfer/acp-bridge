package bridge

import (
	"context"
	"maps"
	"slices"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// deleteEmpty deletes the sessions this bridge created and never prompted,
// when Crush reports them idle and without messages. Editors open sessions
// they never use, such as Paseo's provider probes; without this, each one
// stays in Crush's history. Another client may have used such a session, so
// Crush's count decides, and any doubt keeps the session.
//
// dropped are the sessions the shutdown has already dropped. Sessions a
// session/new still in flight adds after that are found in sessionRegistry.sessions.
func (r *sessionRegistry) deleteEmpty(ctx context.Context, dropped map[string]*session) {
	a := r.a
	// A session/new still in flight creates a session the editor never sees.
	created := make(chan struct{})
	go func() {
		r.creating.Wait()
		close(created)
	}()
	select {
	case <-created:
	case <-ctx.Done():
	}

	candidates := map[string][]string{} // session IDs by directory
	a.mu.Lock()
	maps.Copy(dropped, r.sessions)
	a.mu.Unlock()
	for id, s := range dropped {
		if s.created && !s.prompted.Load() {
			candidates[s.cwd] = append(candidates[s.cwd], id)
		}
	}

	for cwd, ids := range candidates {
		backend := a.backend(cwd)
		if backend == nil {
			continue
		}
		stored, err := backend.Sessions(ctx)
		if err != nil {
			a.log.WarnContext(ctx, "empty sessions not deleted", "cwd", cwd, "error", err)
			continue
		}
		for _, id := range ids {
			i := slices.IndexFunc(stored, func(s crush.Session) bool { return s.ID == id })
			if i < 0 || stored[i].MessageCount > 0 || stored[i].Busy {
				continue
			}
			if err := backend.DeleteSession(ctx, id); err != nil {
				a.log.WarnContext(ctx, "empty session not deleted", "session_id", id, "cwd", cwd, "error", err)
				continue
			}
			a.log.InfoContext(ctx, "empty session deleted", "session_id", id, "cwd", cwd)
		}
	}
}
