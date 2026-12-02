package subagent_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/crush-acp-bridge/internal/subagent"
)

func TestChildIDsNameTheToolCallThatStartedThem(t *testing.T) {
	id := subagent.ChildID("msg-1", "call_7")

	assert.Equal(t, "msg-1$$call_7", id)
	assert.True(t, subagent.IsChild(id))
	assert.False(t, subagent.IsChild("096ab554-3bf5-49fc-9488-9ae183e13a9f"))
	call, ok := subagent.ToolCallOf(id)
	assert.True(t, ok)
	assert.Equal(t, "call_7", call)
	_, ok = subagent.ToolCallOf("root")
	assert.False(t, ok)
}

// A write child's backgrounded fetch is a grandchild of the root
// (grandchild-fetch.sse): its root is two levels up.
func TestRootWalksUpToTheOwnedSession(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("root", "")
	tree.Learn("m1$$c1", "root")
	tree.Learn("m2$$c2", "m1$$c1")
	owned := func(id string) bool { return id == "root" }

	assert.Equal(t, "root", tree.Root("m2$$c2", owned))
	assert.Equal(t, "root", tree.Root("m1$$c1", owned))
	assert.Equal(t, "root", tree.Root("root", owned))
	assert.Empty(t, tree.Root("other", owned))
}

func TestTreeKnowsOnlyWhatItLearnt(t *testing.T) {
	tree := subagent.NewTree()
	assert.False(t, tree.Known("m1$$c1"))

	tree.Learn("m1$$c1", "")
	assert.True(t, tree.Known("m1$$c1"), "a session with no parent is known too")
	parent, ok := tree.Parent("m1$$c1")
	assert.True(t, ok)
	assert.Empty(t, parent)

	tree.Learn("m1$$c1", "root")
	parent, _ = tree.Parent("m1$$c1")
	assert.Equal(t, "root", parent, "a later event corrects an earlier answer")
}

// A cycle in what Crush reported must not hang the walk.
func TestRootStopsOnACycle(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("a$$1", "b$$2")
	tree.Learn("b$$2", "a$$1")

	assert.Empty(t, tree.Root("a$$1", func(string) bool { return false }))
}
