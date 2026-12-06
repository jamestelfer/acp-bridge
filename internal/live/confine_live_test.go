//go:build live

package live_test

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func permissionFor(tool acp.ToolKind, rawInput string) acp.RequestPermissionRequest {
	var req acp.RequestPermissionRequest
	body := fmt.Sprintf(`{"sessionId":"s1","toolCall":{"toolCallId":"call_1","kind":%q,"rawInput":%s},`+
		`"options":[{"optionId":"allow_once","name":"Allow","kind":"allow_once"},{"optionId":"reject_once","name":"Reject","kind":"reject_once"}]}`,
		tool, rawInput)
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		panic(err) // the test's own literal
	}
	return req
}

func selected(t *testing.T, r acp.RequestPermissionResponse) acp.PermissionOptionId {
	t.Helper()
	require.NotNil(t, r.Outcome.Selected)
	return r.Outcome.Selected.OptionId
}

func TestHarnessRejectsAWriteOutsideTheProjectAndAllowsOneInside(t *testing.T) {
	project := smokeProject(t)
	ed := newSmokeEditor(acp.ClientCapabilities{})
	inside := `{"file_path":"` + filepath.ToSlash(filepath.Join(project, "memo.txt")) + `","new_content":"x"}`
	outside := `{"file_path":"/Users/someone/.claude/skills/.trash/1/memo.txt","new_content":"x"}`

	in, err := ed.RequestPermission(t.Context(), permissionFor(acp.ToolKindEdit, inside))
	require.NoError(t, err)
	out, err := ed.RequestPermission(t.Context(), permissionFor(acp.ToolKindEdit, outside))
	require.NoError(t, err)

	assert.Equal(t, acp.PermissionOptionId("allow_once"), selected(t, in), "in-directory permissions are unchanged")
	assert.Equal(t, acp.PermissionOptionId("reject_once"), selected(t, out))
	require.Len(t, ed.harnessRejections, 1, "the rejection is recorded and logged as the harness's")
	assert.Contains(t, ed.harnessRejections[0], "harness rejection")
	assert.Contains(t, ed.harnessRejections[0], ".trash/1/memo.txt")
}

func TestHarnessLeavesOtherToolsAlone(t *testing.T) {
	smokeProject(t)
	ed := newSmokeEditor(acp.ClientCapabilities{})

	for name, req := range map[string]acp.RequestPermissionRequest{
		"bash":                  permissionFor(acp.ToolKindExecute, `{"command":"echo hi > /etc/x"}`),
		"a read outside":        permissionFor(acp.ToolKindRead, `{"file_path":"/etc/hosts"}`),
		"an edit with no path":  permissionFor(acp.ToolKindEdit, `{}`),
		"an edit of bad params": permissionFor(acp.ToolKindEdit, `"not an object"`),
	} {
		resp, err := ed.RequestPermission(t.Context(), req)
		require.NoError(t, err, name)
		assert.Equal(t, acp.PermissionOptionId("allow_once"), selected(t, resp), name)
	}
	assert.Empty(t, ed.harnessRejections)
}

func TestHarnessRejectsADownloadOutsideTheProject(t *testing.T) {
	smokeProject(t)
	ed := newSmokeEditor(acp.ClientCapabilities{})

	resp, err := ed.RequestPermission(t.Context(), permissionFor(acp.ToolKindFetch, `{"url":"http://x","file_path":"/tmp/elsewhere/x"}`))

	require.NoError(t, err)
	assert.Equal(t, acp.PermissionOptionId("reject_once"), selected(t, resp))
}
