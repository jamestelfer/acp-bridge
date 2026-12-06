package subagent_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/acp-bridge/internal/subagent"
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

func TestSubtreeIsASessionAndItsDescendantsNearestFirst(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("root", "")
	tree.Learn("a", "root")
	tree.Learn("b", "root")
	tree.Learn("a1", "a")

	assert.Equal(t, []string{"root", "a", "b", "a1"}, tree.Subtree("root", nil))
	assert.Equal(t, []string{"a", "a1"}, tree.Subtree("a", nil))
	assert.Equal(t, []string{"lone"}, tree.Subtree("lone", nil), "a session the tree does not know has no descendants")
}

func TestSubtreeStopsAtAnotherRootWithEverythingUnderIt(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("root", "")
	tree.Learn("child", "root")
	tree.Learn("other", "child") // a session of its own below the child
	tree.Learn("under-other", "other")

	got := tree.Subtree("root", func(id string) bool { return id == "other" })

	assert.Equal(t, []string{"root", "child"}, got)
	assert.Equal(t, []string{"other", "under-other"}, tree.Subtree("other", func(id string) bool { return id == "other" }),
		"the session asked about is always in its own subtree")
}

func TestReparentingMovesTheChildBetweenSubtrees(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("x", "")
	tree.Learn("y", "")
	tree.Learn("c", "x")
	tree.Learn("c", "y")

	assert.Equal(t, []string{"x"}, tree.Subtree("x", nil))
	assert.Equal(t, []string{"y", "c"}, tree.Subtree("y", nil))
}

func TestSubtreeSurvivesACycle(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("p", "q")
	tree.Learn("q", "p")

	assert.ElementsMatch(t, []string{"p", "q"}, tree.Subtree("p", nil))
}

func TestForgetDropsTheSessionAndItsPlaceUnderItsParent(t *testing.T) {
	tree := subagent.NewTree()
	tree.Learn("root", "")
	tree.Learn("child", "root")

	tree.Forget("child")

	assert.False(t, tree.Known("child"))
	assert.Equal(t, []string{"root"}, tree.Subtree("root", nil), "the parent no longer lists it")
	assert.True(t, tree.Known("root"))
}
