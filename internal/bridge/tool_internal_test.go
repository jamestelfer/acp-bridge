package bridge

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One decode of a tool call's input serves its title, and its diff is read from
// the same input only for the tools that have one.
func TestToolInputTitlesAndDiffsAnEdit(t *testing.T) {
	t.Parallel()
	in := parseToolInput([]byte(`{"file_path":"a.txt","old_string":"x","new_string":"y"}`))

	title, locs := describeTool("edit", in)
	diffs := inputDiffs("edit", "/work", in)

	assert.Equal(t, "Edit a.txt", title)
	require.Len(t, locs, 1)
	assert.Equal(t, "a.txt", locs[0].Path)
	require.Len(t, diffs, 1)
	assert.Equal(t, filepath.Join("/work", "a.txt"), diffs[0].Diff.Path, "main joins with filepath too")
	assert.Empty(t, inputDiffs("bash", "/work", in), "only edit and multiedit have input diffs")
}

func TestToolInputThatDoesNotDecodeIsTitledByItsName(t *testing.T) {
	t.Parallel()
	in := parseToolInput([]byte(`[1]`))

	title, locs := describeTool("bash", in)

	assert.Equal(t, "Bash", title)
	assert.Empty(t, locs)
	assert.Empty(t, inputDiffs("edit", "/work", in))
}

// A member only an edit tool reads, with another type in the input of some
// other tool, costs the title nothing; and a mistyped argument costs the diff
// nothing.
func TestMemberOfAnotherTypeLosesOnlyItsOwnUse(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		tool, input, title string
		diffs              int
	}{
		"content is an object":      {"bash", `{"command":"ls -la","content":{"x":1}}`, "Bash ls -la", 0},
		"edits is a string":         {"bash", `{"command":"ls","edits":"none"}`, "Bash ls", 0},
		"old_string is a number":    {"grep", `{"pattern":"x","old_string":5}`, "Grep x", 0},
		"new_string is an array":    {"view", `{"file_path":"a.go","new_string":[1]}`, "View a.go", 0},
		"edit with a bad content":   {"edit", `{"file_path":"a","old_string":"x","new_string":"y","content":{"z":1}}`, "Edit a", 0},
		"edit with a bad command":   {"edit", `{"file_path":"a","old_string":"x","new_string":"y","command":7}`, "Edit", 1},
		"multiedit, one edit wrong": {"multiedit", `{"file_path":"a","edits":[{"old_string":"x","new_string":"y"},{"old_string":3}]}`, "Multiedit a", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := parseToolInput([]byte(c.input))

			title, _ := describeTool(c.tool, in)

			assert.Equal(t, c.title, title)
			assert.Len(t, inputDiffs(c.tool, "/work", in), c.diffs)
		})
	}
}

// The parameters of a permission request: the summary and the diff are read
// apart, so a mistyped member of one never loses the other.
func TestPermissionParamsOfAnotherTypeLoseOnlyTheirOwnUse(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "ls -l", permissionSummary([]byte(`{"command":"ls -l","new_content":5,"old_content":{"x":1}}`), "fallback"))
	assert.Len(t, permissionDiffs("edit", "/work", []byte(`{"file_path":"a.txt","old_content":"x","new_content":"y","command":7}`)), 1)
	assert.Equal(t, "fallback", permissionSummary([]byte(`7`), "fallback"))
	assert.Empty(t, permissionDiffs("bash", "/work", []byte(`{"command":"ls"}`)))
}
