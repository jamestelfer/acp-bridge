package bridge

import (
	"context"
	"log/slog"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/crush-acp-bridge/internal/subagent"
	"github.com/jamestelfer/crush-acp-bridge/internal/translate"
)

// A subagent runs in a Crush session of its own, a child of the session that
// started it. The editor knows only the ACP sessions, so what the bridge shows
// of a child's work goes through the root: the ACP session the child descends
// from. Crush delivers a child's permission requests to the client viewing the
// parent session, so without this relay a child that needs approval waits for
// ever (issue #63).

// childToolCallID is the ID under which a child's tool call appears in the
// root session. Tool call IDs are unique only within a Crush session, so the
// child's session ID keeps them apart from the root's own.
func childToolCallID(sessionID, toolCallID string) string {
	return sessionID + ":" + toolCallID
}

// owned reports whether id is an ACP session this bridge tracks.
func (a *Agent) owned(id string) bool { return a.session(id) != nil }

// rootOf returns the ACP session that the child session id descends from, or
// nil when id is not a known descendant of one.
func (a *Agent) rootOf(id string) (string, *session) {
	root := a.tree.Root(id, a.owned)
	if root == "" || root == id {
		return "", nil
	}
	return root, a.session(root)
}

// learnTreeWait bounds the REST walk up from a child the bridge meets before
// any event named its parent.
const learnTreeWait = 5 * time.Second

// learnTree records the parent a session event names. For an event from a
// child session the tree does not know, such as one created before this
// client subscribed (after session/load, say), it reads the parents from
// Crush. The events go by only once, so this runs before they are forwarded.
func (a *Agent) learnTree(cwd string, w *workspace, k translate.Keys) {
	if k.Type == "session" {
		a.tree.Learn(k.SessionID, k.ParentSessionID)
		return
	}
	if k.SessionID == "" || !subagent.IsChild(k.SessionID) || a.tree.Known(k.SessionID) || a.owned(k.SessionID) {
		return
	}
	ctx, cancel := context.WithTimeout(a.streamCtx(w), learnTreeWait)
	defer cancel()
	a.learnParents(ctx, a.backend(cwd), k.SessionID)
}

// learnParents walks up from id through GET …/sessions/{id} until it reaches a
// session the tree already knows. A session Crush cannot report is recorded
// as having no parent, so its later events do not ask again; a session event
// that names its parent corrects that.
func (a *Agent) learnParents(ctx context.Context, b Backend, id string) {
	if b == nil {
		return
	}
	for range maxParentWalk {
		sess, err := b.Session(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "subagent session's parent not found", "session_id", id, "error", err)
			a.tree.Learn(id, "")
			return
		}
		a.tree.Learn(id, sess.ParentID)
		a.log.DebugContext(ctx, "subagent session's parent read from crush", "session_id", id, "parent_session_id", sess.ParentID)
		parent := sess.ParentID
		if parent == "" || a.owned(parent) || a.tree.Known(parent) {
			return
		}
		id = parent
	}
}

// maxParentWalk bounds learnParents. Crush nests a subagent's backgrounded
// fetch under the subagent, two levels below the root.
const maxParentWalk = 4

// forwardChild relays an update from a child session through its root. A
// child's permission request is asked in the root session, under the child's
// namespaced tool call ID, and the answer goes back to Crush as for the root's
// own requests. The tool call it announces is completed in the root session
// when the child's result arrives, so it does not stay pending.
func (a *Agent) forwardChild(u *translate.Update) {
	root, s := a.rootOf(u.SessionID)
	if s == nil {
		return
	}
	switch u.Kind {
	case translate.PermissionRequested:
		c := *u
		c.SessionID, c.ToolCallID = root, childToolCallID(u.SessionID, u.ToolCallID)
		a.requestPermission(s, &c, slog.String("child_session_id", u.SessionID))
	case translate.ToolCallFinished:
		id := childToolCallID(u.SessionID, u.ToolCallID)
		if !s.announcedID(acp.ToolCallId(id)) {
			return
		}
		c := *u
		c.SessionID, c.ToolCallID = root, id
		a.finishToolCall(s, acp.SessionId(root), &c)
	}
}
