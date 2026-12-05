package translate_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// todosEvent is a session event for id with the given change and todos as
// JSON, or no todos field when todos is "".
func todosEvent(t *testing.T, change, id, parent, todos string) []byte {
	t.Helper()
	payload := map[string]any{"id": id, "parent_session_id": parent, "title": "trace", "message_count": 3}
	if todos != "" {
		var list []any
		require.NoError(t, json.Unmarshal([]byte(todos), &list))
		payload["todos"] = list
	}
	out, err := json.Marshal(map[string]any{
		"type": "session", "payload": map[string]any{"type": change, "payload": payload},
	})
	require.NoError(t, err)
	return out
}

func plansIn(t *testing.T, tr *translate.Translator, events ...[]byte) []translate.Update {
	t.Helper()
	var plans []translate.Update
	for _, data := range events {
		updates, err := tr.Feed(data)
		require.NoError(t, err)
		for _, u := range updates {
			if u.Kind == translate.PlanUpdated {
				plans = append(plans, u)
			}
		}
	}
	return plans
}

const twoTodos = `[{"content":"Write a.txt","status":"in_progress","active_form":"Writing a.txt"},` +
	`{"content":"Write b.txt","status":"pending","active_form":"Writing b.txt"}]`

func TestRecordedTodoListIsReportedOncePerChange(t *testing.T) {
	plans := plansIn(t, translate.New(), replay(t, "todos-plan.sse")...)

	// Crush resends the session on each title, token and message count
	// change: 11 session events carry todos, in 4 distinct states, then the
	// second prompt clears the list.
	require.Len(t, plans, 5)
	statuses := make([][]translate.TodoStatus, len(plans))
	for i, p := range plans {
		for _, td := range p.Todos {
			statuses[i] = append(statuses[i], td.Status)
		}
	}
	assert.Equal(t, [][]translate.TodoStatus{
		{translate.TodoInProgress, translate.TodoPending, translate.TodoPending},
		{translate.TodoCompleted, translate.TodoInProgress, translate.TodoPending},
		{translate.TodoCompleted, translate.TodoCompleted, translate.TodoInProgress},
		{translate.TodoCompleted, translate.TodoCompleted, translate.TodoCompleted},
		nil,
	}, statuses)
	assert.Equal(t, translate.Todo{
		Content: "Write a.txt containing 'a'", Status: translate.TodoInProgress, ActiveForm: "Writing a.txt containing 'a'",
	}, plans[0].Todos[0])
	for _, p := range plans {
		assert.Equal(t, "3c0e7f1c-d0bb-4677-ba60-e6588e58545e", p.SessionID)
	}
}

func TestSessionWithoutTodosReportsNoPlan(t *testing.T) {
	tr := translate.New()

	plans := plansIn(t, tr,
		todosEvent(t, "created", "s1", "", ""),
		todosEvent(t, "updated", "s1", "", ""),
		todosEvent(t, "updated", "s1", "", "[]"),
	)

	assert.Empty(t, plans, "an empty list is the state before any todos")
	assert.Empty(t, plansIn(t, tr, replay(t, "bash-permission.sse")...), "a recorded turn without todos")
}

func TestUnchangedTodoListIsNotReportedAgain(t *testing.T) {
	tr := translate.New()

	plans := plansIn(t, tr,
		todosEvent(t, "updated", "s1", "", twoTodos),
		todosEvent(t, "updated", "s1", "", twoTodos),
	)

	require.Len(t, plans, 1)
	assert.Equal(t, []translate.Todo{
		{Content: "Write a.txt", Status: translate.TodoInProgress, ActiveForm: "Writing a.txt"},
		{Content: "Write b.txt", Status: translate.TodoPending, ActiveForm: "Writing b.txt"},
	}, plans[0].Todos)
}

func TestClearedTodoListIsReportedEmptyOnce(t *testing.T) {
	tr := translate.New()

	plans := plansIn(t, tr,
		todosEvent(t, "updated", "s1", "", twoTodos),
		todosEvent(t, "updated", "s1", "", ""), // Crush omits an empty list
		todosEvent(t, "updated", "s1", "", ""),
	)

	require.Len(t, plans, 2)
	assert.Empty(t, plans[1].Todos)
	assert.Equal(t, "s1", plans[1].SessionID)
}

func TestTodoListsAreTrackedPerSession(t *testing.T) {
	tr := translate.New()

	plans := plansIn(t, tr,
		todosEvent(t, "updated", "s1", "", twoTodos),
		todosEvent(t, "updated", "s2", "", twoTodos),
		todosEvent(t, "updated", "s1$$call", "s1", twoTodos),
	)

	require.Len(t, plans, 3, "the translator reports each session's plan; the bridge decides where it goes")
	assert.Equal(t, []string{"s1", "s2", "s1$$call"}, []string{plans[0].SessionID, plans[1].SessionID, plans[2].SessionID})
}

func TestDeletedSessionForgetsItsTodoList(t *testing.T) {
	tr := translate.New()

	plans := plansIn(t, tr,
		todosEvent(t, "updated", "s1", "", twoTodos),
		todosEvent(t, "deleted", "s1", "", twoTodos),
		todosEvent(t, "updated", "s1", "", twoTodos),
	)

	assert.Len(t, plans, 2, "a deletion reports nothing, and a later list is new")
}

func TestFedTodoListSeedsTheLiveStream(t *testing.T) {
	tr := translate.New()
	stored := []translate.Todo{{Content: "Write a.txt", Status: translate.TodoInProgress, ActiveForm: "Writing a.txt"},
		{Content: "Write b.txt", Status: translate.TodoPending, ActiveForm: "Writing b.txt"}}

	fed := tr.FeedPlan("s1", stored)
	again := tr.FeedPlan("s1", stored)
	live := plansIn(t, tr, todosEvent(t, "updated", "s1", "", twoTodos))

	require.Len(t, fed, 1)
	assert.Equal(t, translate.PlanUpdated, fed[0].Kind)
	assert.Equal(t, stored, fed[0].Todos)
	assert.Empty(t, again)
	assert.Empty(t, live, "the stream's copy of the stored list is not news")
}

func TestReportedTodoListIsACopy(t *testing.T) {
	tr := translate.New()
	todos := []translate.Todo{{Content: "Write a.txt", Status: translate.TodoPending}}

	fed := tr.FeedPlan("s1", todos)
	todos[0].Status = translate.TodoCompleted

	assert.Equal(t, translate.TodoPending, fed[0].Todos[0].Status)
	assert.Len(t, tr.FeedPlan("s1", todos), 1, "the caller's change is a change of list")
}

func TestKeysOfASessionEventWithTodos(t *testing.T) {
	k, err := translate.KeysOf(todosEvent(t, "updated", "s1$$call", "s1", twoTodos))

	require.NoError(t, err)
	assert.Equal(t, translate.Keys{Type: "session", SessionID: "s1$$call", ParentSessionID: "s1"}, k)
}

func TestOneSessionEventReportsUsageAndPlan(t *testing.T) {
	data := []byte(`{"type":"session","payload":{"type":"updated","payload":{"id":"s1","prompt_tokens":100,"completion_tokens":20,"cost":0.01,` +
		`"todos":[{"content":"Write a.txt","status":"pending","active_form":"Writing a.txt"}]}}}`)

	updates, err := translate.New().Feed(data)

	require.NoError(t, err)
	require.Len(t, updates, 2)
	assert.Equal(t, translate.Update{Kind: translate.UsageUpdated, SessionID: "s1", Used: 120, Cost: 0.01}, updates[0])
	assert.Equal(t, translate.PlanUpdated, updates[1].Kind)
}

func TestDeletedSessionReportsNoUsage(t *testing.T) {
	data := []byte(`{"type":"session","payload":{"type":"deleted","payload":{"id":"s1","prompt_tokens":100,"completion_tokens":20}}}`)

	updates, err := translate.New().Feed(data)

	require.NoError(t, err)
	assert.Empty(t, updates)
}
