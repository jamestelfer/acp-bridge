package bridge_test

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/crush-acp-bridge/internal/bridge"
	"github.com/jamestelfer/crush-acp-bridge/internal/crush"
)

// permissionLog records the permission requests the editor receives and
// answers each with answer.
type permissionLog struct {
	mu       sync.Mutex
	requests []acp.RequestPermissionRequest
	answer   func(acp.RequestPermissionRequest) acp.RequestPermissionResponse
}

func (p *permissionLog) handle(r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	p.mu.Lock()
	p.requests = append(p.requests, r)
	p.mu.Unlock()
	return p.answer(r)
}

func (p *permissionLog) all() []acp.RequestPermissionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]acp.RequestPermissionRequest(nil), p.requests...)
}

// grantsMade returns the permission answers the bridge sent Crush.
func (f *fakeCrush) grantsMade() []grant {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]grant(nil), f.grants...)
}

// awaitGrants waits until the bridge has sent Crush n permission answers and
// returns them.
func (f *fakeCrush) awaitGrants(t *testing.T, n int) []grant {
	t.Helper()
	require.Eventually(t, func() bool { return len(f.grantsMade()) >= n }, 5*time.Second, 10*time.Millisecond,
		"%d permission answers never reached Crush", n)
	return f.grantsMade()
}

// finalStatus returns the last status the editor was given for tool call id.
func finalStatus(ed *editor, id acp.ToolCallId) acp.ToolCallStatus {
	var status acp.ToolCallStatus
	for _, u := range ed.snapshot() {
		if c := u.ToolCall; c != nil && c.ToolCallId == id {
			status = c.Status
		}
		if c := u.ToolCallUpdate; c != nil && c.ToolCallId == id {
			if s, ok := c.Status.Value(); ok {
				status = s
			}
		}
	}
	return status
}

// awaitStatus waits until the editor holds a terminal status for id.
func awaitStatus(t *testing.T, ed *editor, id acp.ToolCallId) acp.ToolCallStatus {
	t.Helper()
	require.Eventually(t, func() bool {
		s := finalStatus(ed, id)
		return s == acp.ToolCallStatusCompleted || s == acp.ToolCallStatusFailed
	}, 5*time.Second, 10*time.Millisecond, "tool call %s never finished", id)
	return finalStatus(ed, id)
}

// dispatchChild is the subagent session of dispatch-write.sse and its write.
const (
	dispatchChild = "9f5eb832-fe64-4991-915f-faf40a1cd099$$call_9637016987247353631"
	dispatchWrite = dispatchChild + ":call_16002550767813994964"
)

// A write subagent asks for permission in a session of its own, which the
// editor does not know. Crush sends the request to the client viewing the
// parent, so the bridge asks the editor in the root session (issue #63).
func TestChildPermissionIsAskedThroughTheRootSession(t *testing.T) {
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	perms := &permissionLog{answer: allow}
	ed := &editor{onPermisson: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	grants := backend.awaitGrants(t, 1)
	require.Equal(t, acp.ToolCallStatusCompleted, awaitStatus(t, ed, dispatchWrite))
	reqs := perms.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, sid, reqs[0].SessionId, "asked in the root session")
	assert.Equal(t, acp.ToolCallId(dispatchWrite), reqs[0].ToolCall.ToolCallId)
	require.Len(t, grants, 1)
	assert.Equal(t, crush.Allow, grants[0].Action)
	assert.Contains(t, string(grants[0].Permission), `"session_id":"`+dispatchChild+`"`,
		"Crush gets the child's request back as it sent it")

	out, err := json.Marshal(map[string]any{"permissions": reqs, "updates": ed.snapshot()})
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

// A denied child still reports, failed, and its report starts a turn in which
// the parent carries on (08 Q3, child-denied.sse). The child's tool call fails
// in the root session.
func TestDeniedChildPermissionFailsItsToolCall(t *testing.T) {
	const (
		child = "99b5bee8-cbbc-4ad6-afc1-b0e8a307fb18$$call_11820160581529044855"
		write = child + ":call_7454119934370213767"
	)
	tr := loadTrace(t, "subagents/child-denied.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	perms := &permissionLog{answer: choose(acp.PermissionOptionKindRejectOnce)}
	ed := &editor{onPermisson: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	// The child's request, then the root's own write in the report turn.
	grants := backend.awaitGrants(t, 2)
	require.Equal(t, acp.ToolCallStatusFailed, awaitStatus(t, ed, write))
	for _, g := range grants {
		assert.Equal(t, crush.Deny, g.Action)
	}
	ids := map[acp.ToolCallId]acp.SessionId{}
	for _, r := range perms.all() {
		ids[r.ToolCall.ToolCallId] = r.SessionId
	}
	assert.Equal(t, map[acp.ToolCallId]acp.SessionId{
		write:                       sid, // the child's, through the root
		"call_10406268813114484530": sid, // the root's own, under its own ID
	}, ids)
}

// withoutChildStart drops the session events of the child session id and the
// tool result that started it, as a client that subscribed after they were
// published (one that loaded the session, say) never sees them.
func withoutChildStart(tr trace, id string) trace {
	call, _, _ := strings.Cut(strings.SplitN(id, "$$", 2)[1], ":")
	var out trace
	for _, data := range tr {
		if bytes.Contains(data, []byte(`{"type":"session",`)) && bytes.Contains(data, []byte(`"id":"`+id+`"`)) {
			continue
		}
		if bytes.Contains(data, []byte(`"tool_result"`)) && bytes.Contains(data, []byte(`"tool_call_id":"`+call+`"`)) {
			continue
		}
		out = append(out, data)
	}
	return out
}

// A client that subscribed after the child's session was created (after
// session/load, say) sees no event naming the child's parent. The bridge reads
// it from Crush, once, rather than drop the child's request (08 Q11).
func TestChildOfAnUnseenParentIsFoundThroughCrush(t *testing.T) {
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newFakeCrush(root, withoutChildStart(tr, dispatchChild))
	backend.parents = map[string]string{dispatchChild: root}
	perms := &permissionLog{answer: allow}
	ed := &editor{onPermisson: perms.handle}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	backend.awaitGrants(t, 1)
	require.Equal(t, acp.ToolCallStatusCompleted, awaitStatus(t, ed, dispatchWrite))
	require.Len(t, perms.all(), 1)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Equal(t, []string{dispatchChild}, backend.sessionReads, "one read for the child, which names a tracked parent")
}

// Crush takes the first answer to a request. When another client viewing the
// session answered first, the editor's answer decided nothing; the bridge
// says so in the log rather than drop it silently.
func TestPermissionAnswerLostToAnotherClientIsLogged(t *testing.T) {
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	backend.grantLost = true
	logs := &logCapture{}
	ed := &editor{onPermisson: choose(acp.PermissionOptionKindRejectOnce)}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	rec := logs.await(t, "permission answer lost to another client")
	assert.Equal(t, "WARN", rec["level"])
	assert.Equal(t, "deny", rec["action"])
	assert.Equal(t, "write", rec["tool"])
}
