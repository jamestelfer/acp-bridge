package bridge_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// Tool calls in the edit and write traces.
const (
	editCall      acp.ToolCallId = "call_11288469428380342705"
	multiEditCall acp.ToolCallId = "call_1433895364319916640"
	newFileCall   acp.ToolCallId = "call_17858471272148543369"
	overwriteCall acp.ToolCallId = "call_2920355430764220041"
)

// asked records the permission requests an editor receives, and what the
// editor had been told about each tool call when it was asked.
type asked struct {
	ed *editor

	mu       sync.Mutex
	requests []acp.RequestPermissionRequest
	before   map[acp.ToolCallId][]acp.SessionUpdate
}

func newAsked() *asked {
	a := &asked{before: map[acp.ToolCallId][]acp.SessionUpdate{}}
	a.ed = &editor{onPermission: a.allow}
	return a
}

func (a *asked) allow(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	seen := a.ed.snapshot()
	a.mu.Lock()
	a.requests = append(a.requests, r)
	a.before[r.ToolCall.ToolCallId] = seen
	a.mu.Unlock()
	return allow(ctx, r)
}

// sorted returns the requests ordered by tool call ID: the bridge asks
// concurrently, so arrival order varies.
func (a *asked) sorted() []acp.RequestPermissionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := slices.Clone(a.requests)
	slices.SortFunc(out, func(x, y acp.RequestPermissionRequest) int {
		return cmp.Compare(x.ToolCall.ToolCallId, y.ToolCall.ToolCallId)
	})
	return out
}

// runTrace prompts once against a recorded trace and waits for every
// permission request it raises. The trace's events after a request, which
// settle it, are held back until the editor has been asked.
func runTrace(t *testing.T, tr trace, permissions int) *asked {
	t.Helper()

	var cuts []int // each is the index just after a permission request
	for i, data := range tr {
		if bytes.Contains(data, []byte(`"type":"permission_request"`)) {
			cuts = append(cuts, i+1)
		}
	}
	require.Len(t, cuts, permissions)
	backend := newFakeCrush(tr.sessionID(t), tr[:cuts[0]])
	a := newAsked()
	conn := connect(t, backend, a.ed)
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "edit it")
	for k, from := range cuts {
		require.Eventually(t, func() bool { return len(a.sorted()) == k+1 }, 3*time.Second, 5*time.Millisecond)
		to := len(tr)
		if k+1 < len(cuts) {
			to = cuts[k+1]
		}
		backend.push(tr[from:to])
	}
	require.NoError(t, awaitPrompt(t, done).err)
	return a
}

// diffs returns the diff content of the latest update that set a tool call's
// content.
func diffs(updates []acp.SessionUpdate, id acp.ToolCallId) []acp.ToolCallContentDiff {
	var out []acp.ToolCallContentDiff
	for _, u := range updates {
		if u.ToolCallUpdate == nil || u.ToolCallUpdate.ToolCallId != id {
			continue
		}
		content, ok := u.ToolCallUpdate.Content.Value()
		if !ok {
			continue
		}
		out = nil
		for _, c := range content {
			if c.Diff != nil {
				out = append(out, *c.Diff)
			}
		}
	}
	return out
}

func TestEditorViewOfEditTurn(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "edit-permission.sse"), 2)

	snaps.MatchJSON(t, received(t, a.ed))
	out, err := json.Marshal(a.sorted())
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

func TestEditorViewOfWriteTurn(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "write-permission.sse"), 1)

	snaps.MatchJSON(t, received(t, a.ed))
	out, err := json.Marshal(a.sorted())
	require.NoError(t, err)
	snaps.MatchJSON(t, out)
}

func TestEditPermissionCarriesTheWholeFileDiff(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "edit-permission.sse"), 2)

	want := []acp.ToolCallContentDiff{{
		Type: "diff", Path: "/tmp/crushlive/diffproj/greek.txt",
		OldText: new("alpha\nbeta\ngamma\ndelta\n"), NewText: "alpha\nBETA\ngamma\ndelta\n",
	}}
	var req acp.RequestPermissionRequest
	for _, r := range a.sorted() {
		if r.ToolCall.ToolCallId == editCall {
			req = r
		}
	}
	content, ok := req.ToolCall.Content.Value()
	require.True(t, ok, "the request must show the change")
	require.Len(t, content, 1)
	require.NotNil(t, content[0].Diff)
	assert.Equal(t, want[0], *content[0].Diff)

	// Paseo shows the tool call it already holds, not the request's copy.
	assert.Equal(t, want, diffs(a.before[editCall], editCall),
		"the editor must hold the diff before it is asked")
}

func TestEditShowsTheChangedTextBeforeCrushAsks(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "edit-permission.sse"), 2)

	var input []acp.SessionUpdate
	for _, u := range a.ed.snapshot() {
		input = append(input, u)
		if u.ToolCallUpdate != nil && u.ToolCallUpdate.ToolCallId == multiEditCall &&
			!u.ToolCallUpdate.RawInput.IsUnset() {
			break
		}
	}
	path := "/tmp/crushlive/diffproj/greek.txt"
	assert.Equal(t, []acp.ToolCallContentDiff{
		{Type: "diff", Path: path, OldText: new("gamma"), NewText: "GAMMA"},
		{Type: "diff", Path: path, OldText: new("delta"), NewText: "DELTA"},
	}, diffs(input, multiEditCall), "each edit's own text, until Crush supplies the file")
}

func TestCompletedEditShowsTheWholeFileDiff(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "edit-permission.sse"), 2)

	assert.Equal(t, []acp.ToolCallContentDiff{{
		Type: "diff", Path: "/tmp/crushlive/diffproj/greek.txt",
		OldText: new("alpha\nBETA\ngamma\ndelta\n"), NewText: "alpha\nBETA\nGAMMA\nDELTA\n",
	}}, diffs(a.ed.snapshot(), multiEditCall))
}

func TestNewFileWriteHasNoOldText(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "write-permission.sse"), 1)

	assert.Equal(t, []acp.ToolCallContentDiff{{
		Type: "diff", Path: "/tmp/crushlive/diffproj/notes.txt", NewText: "one\ntwo\n",
	}}, diffs(a.ed.snapshot(), newFileCall))
}

func TestUnaskedOverwriteShowsCrushsUnifiedDiff(t *testing.T) {
	t.Parallel()
	a := runTrace(t, loadTrace(t, "write-permission.sse"), 1)

	// Crush did not ask, so the old content is known only from its diff.
	var text string
	for _, u := range a.ed.snapshot() {
		if u.ToolCallUpdate == nil || u.ToolCallUpdate.ToolCallId != overwriteCall {
			continue
		}
		if content, ok := u.ToolCallUpdate.Content.Value(); ok {
			require.Len(t, content, 1)
			require.NotNil(t, content[0].Content)
			text = content[0].Content.Content.Text.Text
		}
	}
	assert.Equal(t,
		"--- a/greek.txt\n+++ b/greek.txt\n@@ -1,4 +1 @@\n-alpha\n-BETA\n-GAMMA\n-DELTA\n+omega\n", text)
}

func TestRelativeEditPathIsResolvedAgainstTheSessionDirectory(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "edit-permission.sse")
	// Only the tool call input carries an escaped path.
	for i := range tr {
		tr[i] = bytes.ReplaceAll(tr[i],
			[]byte(`\"file_path\":\"/tmp/crushlive/diffproj/greek.txt\"`), []byte(`\"file_path\":\"greek.txt\"`))
	}
	a := runTrace(t, tr, 2)

	var input []acp.SessionUpdate
	for _, u := range a.ed.snapshot() {
		input = append(input, u)
		if u.ToolCallUpdate != nil && u.ToolCallUpdate.ToolCallId == editCall && !u.ToolCallUpdate.RawInput.IsUnset() {
			break
		}
	}
	got := diffs(input, editCall)
	require.Len(t, got, 1)
	assert.Equal(t, filepath.Join("/work/proj", "greek.txt"), got[0].Path)
}

func TestLoadedEditShowsTheWholeFileDiff(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "edit-permission.sse")
	sid := tr.sessionID(t)
	backend := newFakeCrush(sid, nil)
	backend.history = tr
	backend.stored = []crush.Session{{ID: sid, Title: "trace", MessageCount: 8}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	// Stored messages hold no permission requests; the result metadata does.
	assert.Equal(t, []acp.ToolCallContentDiff{{
		Type: "diff", Path: "/tmp/crushlive/diffproj/greek.txt",
		OldText: new("alpha\nbeta\ngamma\ndelta\n"), NewText: "alpha\nBETA\ngamma\ndelta\n",
	}}, diffs(ed.snapshot(), editCall))
}
