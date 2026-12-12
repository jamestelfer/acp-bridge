package translate

import "github.com/jamestelfer/acp-bridge/internal/crushevent"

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

// todosOf converts a session record's todo list.
func todosOf(in []crushevent.Todo) []Todo {
	if len(in) == 0 {
		return nil
	}
	out := make([]Todo, len(in))
	for i, td := range in {
		out[i] = todoOf(td)
	}
	return out
}

func todoOf(td crushevent.Todo) Todo {
	return Todo{Content: td.Content, Status: TodoStatus(td.Status), ActiveForm: td.ActiveForm}
}
