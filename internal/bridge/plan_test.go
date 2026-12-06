package bridge_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

const todosPrompt = "Use the todos tool to track this three-step task."

// sessionUpdated is a session event for id, with no todos field when todos is
// empty, as Crush omits an empty list.
func sessionUpdated(t *testing.T, id, parent string, todos ...crush.Todo) []byte {
	t.Helper()
	payload := map[string]any{"id": id, "parent_session_id": parent, "title": "trace", "message_count": 2}
	if len(todos) > 0 {
		payload["todos"] = todos
	}
	out, err := json.Marshal(map[string]any{
		"type": "session", "payload": map[string]any{"type": "updated", "payload": payload},
	})
	require.NoError(t, err)
	return out
}

var (
	writeTodos = []crush.Todo{
		{Content: "Write a.txt", Status: "completed", ActiveForm: "Writing a.txt"},
		{Content: "Write b.txt", Status: "in_progress", ActiveForm: "Writing b.txt"},
	}
	writePlan = []acp.PlanEntry{
		{Content: "Write a.txt", Status: acp.PlanEntryStatusCompleted, Priority: acp.PlanEntryPriorityMedium},
		{Content: "Write b.txt", Status: acp.PlanEntryStatusInProgress, Priority: acp.PlanEntryPriorityMedium},
	}
)

// plans returns the plan updates the editor received for sid, in order.
func plans(ed *editor, sid acp.SessionId) [][]acp.PlanEntry {
	ed.mu.Lock()
	defer ed.mu.Unlock()
	var out [][]acp.PlanEntry
	for i, u := range ed.updates {
		if u.Plan != nil && ed.sessions[i] == sid {
			out = append(out, u.Plan.Entries)
		}
	}
	return out
}

func awaitPlans(t *testing.T, ed *editor, sid acp.SessionId, n int) [][]acp.PlanEntry {
	t.Helper()
	require.Eventually(t, func() bool { return len(plans(ed, sid)) >= n }, 2*time.Second, 10*time.Millisecond)
	return plans(ed, sid)
}

func TestEditorViewOfTodosTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "todos-plan.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, todosPrompt)

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	got := plans(ed, sid)
	require.Len(t, got, 4, "one plan per change of the list, however often Crush resends the session")
	assert.Equal(t, acp.PlanEntry{
		Content: "Write a.txt containing 'a'", Status: acp.PlanEntryStatusInProgress, Priority: acp.PlanEntryPriorityMedium,
	}, got[0][0], "the entry keeps the todo's imperative content while it is in progress")
	snaps.MatchJSON(t, received(t, ed))
}

func TestClearedTodoListSendsAnEmptyPlan(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	var processed eventCounter
	conn := connect(t, backend, ed, processed.option())
	sid := start(t, conn)

	events := trace{
		sessionUpdated(t, "s1", ""), // a session that never had todos has no plan to send
		sessionUpdated(t, "s1", "", writeTodos...),
		sessionUpdated(t, "s1", ""),
		sessionUpdated(t, "s1", ""),
	}
	caughtUp := processed.next(len(events))
	backend.push(events)

	caughtUp(t) // the last two events are the ones that must send nothing
	processed.syncEditor(t, backend, ed, "s1")
	got := plans(ed, sid)
	require.Len(t, got, 2, "the editor's plan is already empty")
	assert.Equal(t, writePlan, got[0])
	assert.Empty(t, got[1])
	assert.Contains(t, asJSON(t, ed.snapshot()), `"entries":[]`, "an empty plan still lists its entries")
}

func TestSubagentTodoListIsNotTheRootSessionsPlan(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	child := "m1$$call_1"
	backend.push(trace{
		sessionUpdated(t, child, "s1", writeTodos[:1]...),
		sessionUpdated(t, "s1", "", writeTodos...),
	})

	got := awaitPlans(t, ed, sid, 1)
	assert.Equal(t, [][]acp.PlanEntry{writePlan}, got, "only the root's own list reaches the editor")
}

func TestLoadSendsTheStoredPlanAfterTheHistory(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "todos-plan.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, nil)
	backend.history = tr.firstTurn(t, "end_turn")
	backend.stored = []crush.Session{{ID: sid, Title: "trace", MessageCount: 14, Todos: writeTodos}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	updates := ed.snapshot()
	require.NotEmpty(t, updates)
	last := updates[len(updates)-1]
	require.NotNil(t, last.Plan, "the plan is the session's state now, after its history")
	assert.Equal(t, writePlan, last.Plan.Entries)
	assert.Len(t, plans(ed, acp.SessionId(sid)), 1, "the stored messages carry no plan of their own")

	backend.push(trace{sessionUpdated(t, sid, "", writeTodos...)})
	backend.push(trace{sessionUpdated(t, sid, "", writeTodos[0])})
	got := awaitPlans(t, ed, acp.SessionId(sid), 2)
	assert.Len(t, got, 2, "the live stream's copy of the stored list is not sent again")
	assert.Equal(t, writePlan[:1], got[1])
}

func TestLoadOfASessionWithoutTodosSendsNoPlan(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, tr)
	backend.stored = []crush.Session{{ID: sid, Title: "trace", MessageCount: 4}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	require.NotEmpty(t, ed.snapshot())
	assert.Empty(t, plans(ed, acp.SessionId(sid)))
}

func TestResumeSendsTheStoredPlan(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.stored = []crush.Session{{ID: "s1", MessageCount: 2, Todos: writeTodos}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "s1", Cwd: "/work/proj", McpServers: []acp.McpServer{}})
	require.NoError(t, err)

	assert.Equal(t, [][]acp.PlanEntry{writePlan}, plans(ed, "s1"), "the plan is state, not history")
	backend.push(trace{sessionUpdated(t, "s1", "", writeTodos...), sessionUpdated(t, "s1", "", writeTodos[0])})
	got := awaitPlans(t, ed, "s1", 2)
	assert.Equal(t, [][]acp.PlanEntry{writePlan, writePlan[:1]}, got, "the stream's copy of the stored list is not sent again")
}

func TestResubscribeCatchesUpAPlanThatChangedWhileTheStreamWasDown(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	backend.push(trace{sessionUpdated(t, "s1", "", writeTodos...)})
	awaitPlans(t, ed, sid, 1)

	backend.mu.Lock()
	backend.stored = []crush.Session{
		{ID: "s1", Todos: writeTodos[:1]},
		{ID: "other", Todos: writeTodos}, // a session this editor does not view
	}
	backend.mu.Unlock()
	backend.drop()

	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	got := awaitPlans(t, ed, sid, 2)
	assert.Equal(t, [][]acp.PlanEntry{writePlan, writePlan[:1]}, got)
	assert.Empty(t, plans(ed, "other"))
}

func TestResubscribeSendsNoPlanWhenTheListIsUnchanged(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("s1", nil)
	backend.stored = []crush.Session{{ID: "s1", Todos: writeTodos}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	backend.push(trace{sessionUpdated(t, "s1", "", writeTodos...)})
	awaitPlans(t, ed, sid, 1)

	backend.drop()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	backend.push(trace{sessionUpdated(t, "s1", "", writeTodos[0])})

	got := awaitPlans(t, ed, sid, 2)
	assert.Equal(t, [][]acp.PlanEntry{writePlan, writePlan[:1]}, got, "the caught-up list matched the editor's plan")
}
