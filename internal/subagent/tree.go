// Package subagent follows the Crush sessions that subagents run in: which
// session each descends from, and so which ACP session the bridge owns that a
// subagent's work belongs to.
//
// Crush runs a dispatched subagent, and a backgrounded agentic_fetch, in a
// child session whose ID has the form <messageID>$$<toolCallID> and whose
// parent_session_id names the session that started it. A child's events reach
// the clients of the workspace like any other session's, so the bridge reads
// them to learn the tree. It has no ACP or HTTP dependency.
package subagent

import (
	"strings"
	"sync"
)

// childSeparator separates the message ID from the tool call ID in the ID of a
// session Crush starts for a subagent.
const childSeparator = "$$"

// IsChild reports whether id has the form of a session Crush starts for a
// subagent or a backgrounded fetch.
func IsChild(id string) bool { return strings.Contains(id, childSeparator) }

// ChildID is the ID of the session Crush starts for the tool call toolCallID,
// made in the assistant message messageID.
func ChildID(messageID, toolCallID string) string {
	return messageID + childSeparator + toolCallID
}

// ToolCallOf returns the tool call that started the child session id, and
// false when id is not a child's.
func ToolCallOf(id string) (string, bool) {
	_, call, ok := strings.Cut(id, childSeparator)
	return call, ok
}

// maxDepth bounds a walk up the tree, so a cycle in what Crush reported cannot
// loop. Crush nests at most a child's backgrounded fetch under a child.
const maxDepth = 16

// Tree records each session's parent. It is safe for concurrent use.
type Tree struct {
	mu     sync.Mutex
	parent map[string]string // by session; "" for a session known to have none
}

// NewTree returns an empty tree.
func NewTree() *Tree {
	return &Tree{parent: map[string]string{}}
}

// Learn records that parent is id's parent; parent is "" for a top-level
// session. A later call for the same session replaces the earlier one.
func (t *Tree) Learn(id, parent string) {
	if id == "" || id == parent {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.parent[id] = parent
}

// Known reports whether the tree has recorded id's parent, or that it has
// none.
func (t *Tree) Known(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.parent[id]
	return ok
}

// Parent returns id's parent, and false when the tree has not recorded it.
func (t *Tree) Parent(id string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.parent[id]
	return p, ok
}

// Root returns the nearest session in id's chain of parents, id itself
// included, for which owned is true, or "" when there is none.
func (t *Tree) Root(id string, owned func(string) bool) string {
	for _, s := range t.chain(id) {
		if owned(s) {
			return s
		}
	}
	return ""
}

// chain returns id and its recorded ancestors, nearest first.
func (t *Tree) chain(id string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for range maxDepth {
		if id == "" {
			break
		}
		out = append(out, id)
		id = t.parent[id]
	}
	return out
}
