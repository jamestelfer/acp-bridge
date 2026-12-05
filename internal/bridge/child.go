package bridge

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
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
// own requests. While the root holds a prompt for the child's work (ADR 15),
// the child's tool calls, and the reports that land in it, are shown in the
// root session too, titled with the child's label (issue #64). The child's
// text and reasoning are not: its report carries its result. A tool call shown
// this way is completed when the child's result arrives.
func (a *Agent) forwardChild(u *translate.Update) {
	if u.Kind == translate.UsageUpdated {
		return // Crush rolls a subagent's cost up into its parent's
	}
	root, s := a.rootOf(u.SessionID)
	if s == nil {
		return
	}
	shown := a.showsChild(s, u.SessionID)
	c := *u
	c.SessionID = root
	if u.ToolCallID != "" {
		c.ToolCallID = childToolCallID(u.SessionID, u.ToolCallID)
	}
	id := acp.ToolCallId(c.ToolCallID)
	if u.Kind == translate.SubagentReported {
		id = reportID(u.MessageID)
	}
	if id != "" && (shown || u.Kind == translate.PermissionRequested) {
		s.setView(id, a.childView(u.SessionID))
	}
	if u.Kind == translate.PermissionRequested {
		c.Description = s.viewOf(id).title(cmp.Or(u.Description, u.ToolName))
		s.openChildCall(id)
		a.requestPermission(s, &c, slog.String("child_session_id", u.SessionID))
		return
	}
	a.relayChild(s, acp.SessionId(root), id, &c, shown)
}

// relayChild shows c, a child's update made the root's, in the root session s
// when it shows the child's work, and finishes a tool call it showed.
func (a *Agent) relayChild(s *session, sid acp.SessionId, id acp.ToolCallId, c *translate.Update, shown bool) {
	switch c.Kind {
	case translate.ToolCallStarted:
		if shown {
			s.openChildCall(id)
			a.startToolCall(s, sid, c)
		}
	case translate.ToolCallInput:
		if shown {
			s.openChildCall(id)
			a.toolCallInput(s, sid, c)
		}
	case translate.ToolCallFinished:
		if s.closeChildCall(id) {
			a.finishToolCall(s, sid, c)
		}
	case translate.SubagentReported:
		if shown {
			a.showReport(s, sid, c)
		}
	}
}

// showsChild reports whether the root session s shows the work of child: a
// prompt is held in s, and child is one of its held children or descends from
// one.
func (a *Agent) showsChild(s *session, child string) bool {
	h := s.currentHold()
	if h == nil || !s.active.Load() {
		return false
	}
	held := a.work.Held(h.work)
	return a.tree.Root(child, func(id string) bool { return slices.Contains(held, id) }) != ""
}

// childView is how child's tool calls appear in its root session: under the
// label Crush gave the work, or, for a fetch a subagent runs before it moves
// to the background, the label of the nearest subagent above it.
func (a *Agent) childView(child string) toolView {
	label, id := "", child
	for range maxParentWalk {
		if label = a.work.Label(id); label != "" {
			break
		}
		parent, ok := a.tree.Parent(id)
		if !ok || !subagent.IsChild(parent) {
			break
		}
		id = parent
	}
	return toolView{label: cmp.Or(label, "subagent"), child: child}
}

// toolView is how a tool call appears in the session that shows it. A
// subagent's carries the subagent's label before its title and names the
// child session in _meta; the session's own tool calls have the zero view.
type toolView struct {
	label string
	child string
}

// title is a tool call title as the view shows it.
func (v toolView) title(t string) string {
	if v.label == "" {
		return t
	}
	return v.label + ": " + t
}

// metaKey names the bridge's _meta on a subagent's tool call.
const metaKey = "crushAcpBridge"

// meta puts the child session and label in the tool call's _meta, for an
// editor that wants to group a subagent's work. It sets nothing for the
// session's own tool calls.
func (v toolView) meta() acp.ToolCallStartOpt {
	return func(tc *acp.SessionUpdateToolCall) {
		if v.child == "" {
			return
		}
		raw, err := json.Marshal(map[string]string{"subagentSessionId": v.child, "subagentLabel": v.label})
		if err != nil {
			return
		}
		if tc.Meta == nil {
			tc.Meta = acp.Meta{}
		}
		tc.Meta[metaKey] = rawValue(tc.Meta, raw)
	}
}

// rawValue converts raw JSON to the value type of an SDK _meta map, which is
// the v1 json.RawMessage this repository may not import.
func rawValue[T ~[]byte](_ map[string]T, raw []byte) T { return T(raw) }

// setView records how tool call id appears in s.
func (s *session) setView(id acp.ToolCallId, v toolView) {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	if s.views == nil {
		s.views = map[acp.ToolCallId]toolView{}
	}
	s.views[id] = v
}

// viewOf returns how tool call id appears in s: the zero view for the
// session's own.
func (s *session) viewOf(id acp.ToolCallId) toolView {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	return s.views[id]
}

// openChildCall records that s shows the subagent's tool call id, and has not
// yet shown it finished.
func (s *session) openChildCall(id acp.ToolCallId) {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	if s.childOpen == nil {
		s.childOpen = map[acp.ToolCallId]bool{}
	}
	s.childOpen[id] = true
}

// closeChildCall reports whether s shows the subagent's tool call id as
// unfinished, and records it finished.
func (s *session) closeChildCall(id acp.ToolCallId) bool {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	open := s.childOpen[id]
	delete(s.childOpen, id)
	return open
}

// takeOpenChildCalls returns the subagents' tool calls s shows unfinished, and
// records them finished.
func (s *session) takeOpenChildCalls() []acp.ToolCallId {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	out := slices.Sorted(maps.Keys(s.childOpen))
	clear(s.childOpen)
	return out
}

// closeChildCalls fails, when a prompt answers, every subagent tool call it
// showed and did not see finish, so none is left pending in the editor. When
// the hold settled, the subagents had stopped, so such a call will never
// finish; after a hand-off, the limit or a cancel the subagent may still
// finish it, out of turn, and the editor is told the prompt stopped following
// it.
func (a *Agent) closeChildCalls(s *session, sid acp.SessionId) {
	for _, id := range s.takeOpenChildCalls() {
		tool, _ := a.ctxFor(s, "", string(id))
		a.send(tool, sid, acp.UpdateToolCall(id,
			acp.WithUpdateStatus(acp.ToolCallStatusFailed),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(
				"The prompt answered before the subagent finished this tool call."))}),
		))
		a.endTool(s, &translate.Update{ToolCallID: string(id), IsError: true})
	}
}

// reportID is the ID of the tool call that shows the report in messageID.
func reportID(messageID string) acp.ToolCallId { return acp.ToolCallId("report:" + messageID) }

// showReport shows a subagent's report, or a background job's, in the session
// it landed in, as a finished tool call carrying the report's text: failed
// when the subagent failed or was stopped. Reports reach the editor only
// inside a prompt or a load; one that arrives between prompts, such as a
// Stopped report after a cancel, is not shown.
func (a *Agent) showReport(s *session, sid acp.SessionId, u *translate.Update) {
	if !s.active.Load() && !s.loading.Load() {
		return
	}
	id := reportID(u.MessageID)
	if !s.announce(id) {
		return
	}
	title := "Report from " + cmp.Or(u.Label, "a subagent")
	if u.Job != "" {
		title = "Background job " + u.Job + " finished: " + u.Label
	}
	status := acp.ToolCallStatusCompleted
	if u.IsError {
		status = acp.ToolCallStatusFailed
	}
	turn, _ := a.ctxFor(s, "", "")
	a.send(turn, sid, acp.StartToolCall(id, s.viewOf(id).title(title),
		acp.WithStartKind(acp.ToolKindOther),
		acp.WithStartStatus(status),
		acp.WithStartContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(u.Text))}),
		s.viewOf(id).meta(),
	))
}
