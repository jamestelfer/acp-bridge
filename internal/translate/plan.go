package translate

import "slices"

// TodoStatus is the state of one entry of a session's todo list.
type TodoStatus string

// The statuses Crush's todos tool accepts; it rejects any other.
const (
	TodoPending    TodoStatus = "pending"
	TodoInProgress TodoStatus = "in_progress"
	TodoCompleted  TodoStatus = "completed"
)

// Todo is one entry of a session's todo list, as Crush's proto.Todo encodes
// it. Content is the task in the imperative ("Run tests") and ActiveForm the
// same task in the present continuous ("Running tests").
type Todo struct {
	Content    string     `json:"content"`
	Status     TodoStatus `json:"status"`
	ActiveForm string     `json:"active_form,omitzero"`
}

// FeedPlan consumes a session's todo list, as the server's session endpoints
// return it, and returns a PlanUpdated update when the list differs from the
// last one seen for the session. A session never seen with todos has an empty
// list, so an empty list is reported only when it clears a non-empty one.
func (t *Translator) FeedPlan(sessionID string, todos []Todo) []Update {
	if slices.Equal(t.plans[sessionID], todos) {
		return nil
	}
	if len(todos) == 0 {
		delete(t.plans, sessionID)
	} else {
		t.plans[sessionID] = slices.Clone(todos)
	}
	return []Update{{Kind: PlanUpdated, SessionID: sessionID, Todos: slices.Clone(todos)}}
}
