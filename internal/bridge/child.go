package bridge

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"slices"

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
func (a *Agent) owned(id string) bool { return a.rootSession(id) != nil }

// rootOf returns the ACP session that the child session id descends from, or
// nil when id is not a known descendant of one.
func (a *Agent) rootOf(id string) (string, *session) {
	root := a.tree.Root(id, a.owned)
	if root == "" || root == id {
		return "", nil
	}
	return root, a.rootSession(root)
}

// learnParents walks up from id through GET …/sessions/{id} until it reaches a
// session the tree already knows, and reports whether it did. A session Crush
// says does not exist is recorded as having no parent, so its later events do
// not ask again; a session event that names its parent corrects that. Any
// other failure, such as a timeout or an unreachable server, is not recorded:
// it may pass, and the session is asked about again later (see parking).
func (a *Agent) learnParents(ctx context.Context, b Backend, id string) bool {
	if b == nil {
		return true
	}
	for range maxParentWalk {
		sess, err := b.Session(ctx, id)
		if err != nil {
			a.log.WarnContext(ctx, "subagent session's parent not found", "session_id", id, "error", err)
			if notFound(err) {
				a.tree.Learn(id, "")
				return true
			}
			return false
		}
		a.tree.Learn(id, sess.ParentID)
		a.log.DebugContext(ctx, "subagent session's parent read from crush", "session_id", id, "parent_session_id", sess.ParentID)
		parent := sess.ParentID
		if parent == "" || a.owned(parent) || a.tree.Known(parent) {
			return true
		}
		id = parent
	}
	return true
}

// maxParentWalk bounds learnParents. Crush nests a subagent's backgrounded
// fetch under the subagent, two levels below the root.
const maxParentWalk = 4

// childPolicy is what becomes of a subagent's update of one kind. The editor
// does not know the subagent's session, so what it sees is shown in the root.
type childPolicy uint8

const (
	// drop shows nothing of it.
	drop childPolicy = iota + 1
	// relayWhenShown shows it while the root holds a prompt for the child's
	// work (ADR 15), titled with the child's label (issue #64).
	relayWhenShown
	// updateShownCall updates the tool call it names, while relayWhenShown
	// applies and the root shows that call as unfinished.
	updateShownCall
	// finishShownCall finishes the tool call it names, when the root shows
	// that as unfinished.
	finishShownCall
	// askInRoot asks it in the root, whether or not the child's work is shown:
	// a child that waits for an answer waits for ever without one (issue #63).
	askInRoot
	// settleInRoot settles what askInRoot asked.
	settleInRoot
)

// forwardChild relays an update from a child session through its root, as its
// kind's childPolicy says. Tool calls appear under the child's namespaced
// tool call ID, and the answer to a permission request goes back to Crush as
// for the root's own.
func (a *Agent) forwardChild(u *translate.Update) {
	kind := updateKinds[u.Kind]
	if kind.child == drop {
		return
	}
	root, s := a.rootOf(u.SessionID)
	if s == nil {
		return
	}
	sid := acp.SessionId(root)
	turn, _ := a.spans.ctxFor(s, "", "")
	c := *u
	c.SessionID = root
	if u.ToolCallID != "" {
		c.ToolCallID = childToolCallID(u.SessionID, u.ToolCallID)
	}
	id := acp.ToolCallId(c.ToolCallID)
	switch kind.child {
	case relayWhenShown:
		if !a.showsChild(s, u.SessionID) {
			return
		}
		if id != "" {
			s.openChildCall(id)
		} else {
			id = reportID(u.MessageID) // a report is shown as a finished tool call of its own
		}
		s.setView(id, a.childView(u.SessionID))
		kind.live(a, turn, s, sid, &c)
	case updateShownCall:
		if a.showsChild(s, u.SessionID) && s.childCallOpen(id) {
			kind.live(a, turn, s, sid, &c)
		}
	case finishShownCall:
		if s.closeChildCall(id) {
			kind.live(a, turn, s, sid, &c)
		}
	case askInRoot:
		s.setView(id, a.childView(u.SessionID))
		c.Description = s.viewOf(id).title(cmp.Or(u.Description, u.ToolName))
		s.openChildCall(id)
		a.requestPermission(s, &c, slog.String("child_session_id", u.SessionID))
	case settleInRoot:
		kind.live(a, turn, s, sid, &c)
	}
}

// showsChild reports whether the root session s shows the work of child: a
// prompt is held in s and not yet being answered, and child is one of its held
// children or descends from one. The caller holds the directory's trMu, as
// stopShowing requires.
func (a *Agent) showsChild(s *session, child string) bool {
	st := s.status()
	if !st.active() {
		return false
	}
	held := a.work.Held(st.prompt.work)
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

// childCallOpen reports whether s shows the subagent's tool call id as
// unfinished.
func (s *session) childCallOpen(id acp.ToolCallId) bool {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()
	return s.childOpen[id]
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

// failChildCalls fails, when a prompt answers, the subagent tool calls it showed
// and did not see finish (takeOpenChildCalls), so none is left pending in the
// editor. When the hold settled, the subagents had stopped, so such a call will
// never finish; after a hand-off, the limit or a cancel the subagent may still
// finish it, out of turn, and the editor is told the prompt stopped following
// it.
func (a *Agent) failChildCalls(s *session, sid acp.SessionId, ids []acp.ToolCallId) {
	for _, id := range ids {
		tool, _ := a.spans.ctxFor(s, "", string(id))
		a.send(tool, sid, acp.UpdateToolCall(id,
			acp.WithUpdateStatus(acp.ToolCallStatusFailed),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(
				"The prompt answered before the subagent finished this tool call."))}),
		))
		a.spans.endTool(s, string(id), true)
	}
}

// reportID is the ID of the tool call that shows the report in messageID.
func reportID(messageID string) acp.ToolCallId { return acp.ToolCallId("report:" + messageID) }

// showReport shows a subagent's report, or a background job's, in the session
// it landed in, as a finished tool call carrying the report's text: failed
// when the subagent failed or was stopped. A live report reaches the editor
// only inside a prompt; one that arrives between prompts, or while one is being
// answered, such as a Stopped report after a cancel, is not shown. The caller
// holds the directory's trMu, as stopShowing requires.
func (a *Agent) showReport(turn context.Context, s *session, sid acp.SessionId, u *translate.Update) {
	if !s.status().active() {
		return
	}
	a.renderReport(turn, s, sid, u)
}

// renderReport sends the report as a finished tool call, once.
func (a *Agent) renderReport(turn context.Context, s *session, sid acp.SessionId, u *translate.Update) {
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
	a.send(turn, sid, acp.StartToolCall(id, s.viewOf(id).title(title),
		acp.WithStartKind(acp.ToolKindOther),
		acp.WithStartStatus(status),
		acp.WithStartContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(u.Text))}),
		s.viewOf(id).meta(),
	))
}
