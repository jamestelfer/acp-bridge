package bridge_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// withWindows offers models with known context windows, the current one
// holding a million tokens.
func withWindows(f *fakeCrush) *fakeCrush {
	f.models = crush.Models{
		Current: crush.SelectedModel{Provider: "vertexai", Model: "gemini-4-hydrogen"},
		Available: []crush.Model{
			{Provider: "anthropic", ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6", Window: 200_000},
			{Provider: "openrouter", ID: "local", Name: "Local"},
			{Provider: "vertexai", ID: "gemini-4-hydrogen", Name: "Gemini 4 Hydrogen", Window: 1_000_000},
		},
	}
	return f
}

// usageUpdate is a usage_update as the editor received it.
type usageUpdate struct {
	Session acp.SessionId
	Used    int64
	Size    int64
	Cost    *acp.Cost
}

func (e *editor) usageUpdates() []usageUpdate {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []usageUpdate
	for i, u := range e.updates {
		if v := u.UsageUpdate; v != nil {
			out = append(out, usageUpdate{Session: e.sessions[i], Used: v.Used, Size: v.Size, Cost: v.Cost})
		}
	}
	return out
}

func awaitUsage(t *testing.T, ed *editor, n int) []usageUpdate {
	t.Helper()
	require.Eventually(t, func() bool { return len(ed.usageUpdates()) >= n }, 2*time.Second, 10*time.Millisecond)
	return ed.usageUpdates()
}

func usd(amount float64) *acp.Cost { return &acp.Cost{Amount: amount, Currency: "USD"} }

func TestTurnReportsContextUsageAndCost(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, bashPrompt)

	// The trace's three session updates each change the usage; its first,
	// the session's creation, has none.
	got := awaitUsage(t, ed, 3)
	assert.Equal(t, []usageUpdate{
		{Session: sid, Used: 181, Size: 1_000_000, Cost: usd(0.000213)},
		{Session: sid, Used: 22254, Size: 1_000_000, Cost: usd(0.000213)},
		{Session: sid, Used: 42408, Size: 1_000_000, Cost: usd(0.000213)},
	}, got)
	var wire []acp.SessionUpdate
	for _, u := range ed.snapshot() {
		if u.UsageUpdate != nil {
			wire = append(wire, u)
		}
	}
	snaps.MatchJSON(t, asJSON(t, wire))
}

func TestUsageIsNotReportedWhileTheContextWindowIsUnknown(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	backend.models.Current = crush.SelectedModel{Provider: "openrouter", Model: "local"}
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	// The trace's last session event comes before its run_complete.
	prompt(t, conn, sid, bashPrompt)

	assert.Empty(t, ed.usageUpdates(), "ACP has no way to say the size is unknown")
}

// A subagent's session has usage of its own, which is not the root's context;
// Crush adds the subagent's cost to the root's, which the root's updates carry.
func TestSubagentUsageIsNotReportedAsTheRoots(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "dispatch a writer")

	const size = 1_000_000
	assert.Equal(t, []usageUpdate{
		{Session: sid, Used: 213, Size: size, Cost: usd(0.000249)},
		{Session: sid, Used: 22397, Size: size, Cost: usd(0.000249)},
		{Session: sid, Used: 42630, Size: size, Cost: usd(0.000249)},
		{Session: sid, Used: 42630, Size: size, Cost: usd(0.00047)},
		{Session: sid, Used: 42648, Size: size, Cost: usd(0.00047)},
		{Session: sid, Used: 42892, Size: size, Cost: usd(0.00047)},
	}, awaitUsage(t, ed, 6))
}

func TestLoadReportsTheStoredSessionsUsage(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	sid := tr.sessionID(t)
	backend := withWindows(newFakeCrush(sid, tr))
	backend.stored = []crush.Session{{ID: sid, MessageCount: 4, PromptTokens: 42398, CompletionTokens: 10, Cost: 0.000213}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	updates := ed.snapshot()
	require.NotEmpty(t, updates)
	assert.NotNil(t, updates[len(updates)-1].UsageUpdate, "usage follows the replayed history")
	assert.Equal(t, []usageUpdate{{Session: acp.SessionId(sid), Used: 42408, Size: 1_000_000, Cost: usd(0.000213)}}, ed.usageUpdates())
}

func TestLoadOfASessionWithoutUsageReportsNone(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	sid := tr.sessionID(t)
	backend := withWindows(newFakeCrush(sid, tr))
	backend.stored = []crush.Session{{ID: sid, MessageCount: 4}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := load(t, conn, acp.SessionId(sid))
	require.NoError(t, err)

	assert.Empty(t, ed.usageUpdates())
}

func TestResumeReportsTheStoredSessionsUsageWithoutCost(t *testing.T) {
	t.Parallel()
	backend := withWindows(newFakeCrush("s1", nil))
	// Crush records no cost for flat-rate or estimated usage.
	backend.stored = []crush.Session{{ID: "s1", MessageCount: 2, PromptTokens: 900, CompletionTokens: 100}}
	ed := &editor{}
	conn := connect(t, backend, ed)
	initialize(t, conn)

	_, err := conn.ResumeSession(t.Context(), acp.ResumeSessionRequest{SessionId: "s1", Cwd: "/work/proj"})
	require.NoError(t, err)

	assert.Equal(t, []usageUpdate{{Session: "s1", Used: 1000, Size: 1_000_000}}, ed.usageUpdates())
}

func TestModelChangeReportsUsageAgainstTheNewWindow(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := withWindows(newFakeCrush(tr.sessionID(t), tr))
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)
	prompt(t, conn, sid, bashPrompt)
	awaitUsage(t, ed, 3)

	_, err := setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)

	got := awaitUsage(t, ed, 4)
	assert.Equal(t, usageUpdate{Session: sid, Used: 42408, Size: 200_000, Cost: usd(0.000213)}, got[len(got)-1])

	_, err = setModel(t, conn, sid, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	assert.Len(t, ed.usageUpdates(), 4, "the same window is not reported again")
}

// Each session has its own model, so its usage is reported against its own
// window: another session's model change, or a session opening on a new
// default, leaves it alone.
func TestModelChangeElsewhereLeavesASessionsWindow(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	sid := acp.SessionId(tr.sessionID(t))
	backend := withWindows(newFakeCrush("", tr))
	backend.ids = []string{string(sid), "sess-2", "sess-3"}
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	require.Equal(t, sid, start(t, conn))
	prompt(t, conn, sid, bashPrompt)
	awaitUsage(t, ed, 3)

	second := newSession(t, conn, "/work/proj")
	_, err := setModel(t, conn, second, "anthropic/claude-sonnet-4-6")
	require.NoError(t, err)
	backend.mu.Lock()
	backend.pins[string(sid)] = crush.SelectedModel{Provider: "vertexai", Model: "gemini-4-hydrogen"} // Crush pinned it at its turn
	backend.models.Current = crush.SelectedModel{Provider: "anthropic", Model: "claude-sonnet-4-6"}
	backend.mu.Unlock()
	newSession(t, conn, "/work/proj")

	got := ed.usageUpdates()
	assert.Len(t, got, 3, "no usage is reported again")
	for _, u := range got {
		assert.Equal(t, int64(1_000_000), u.Size)
	}
}

func resubscribed(t *testing.T, backend *fakeCrush, n int32) {
	t.Helper()
	require.Eventually(t, func() bool { return backend.subscribes.Load() == n }, 5*time.Second, 10*time.Millisecond)
}

func TestResubscribeCatchesUpUsageThatChangedWhileTheStreamWasDown(t *testing.T) {
	t.Parallel()
	backend := withWindows(newFakeCrush("s1", nil))
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)
	backend.mu.Lock()
	backend.stored = []crush.Session{
		{ID: "s1", PromptTokens: 900, CompletionTokens: 100, Cost: 0.25},
		{ID: "other", PromptTokens: 50, CompletionTokens: 50}, // a session this editor does not view
	}
	backend.mu.Unlock()

	backend.drop()
	resubscribed(t, backend, 2)

	got := awaitUsage(t, ed, 1)
	assert.Equal(t, []usageUpdate{{Session: "s1", Used: 1000, Size: 1_000_000, Cost: usd(0.25)}}, got)
}

func TestResubscribeSendsNoUsageWhenItIsUnchanged(t *testing.T) {
	t.Parallel()
	backend := withWindows(newFakeCrush("s1", nil))
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)
	backend.mu.Lock()
	backend.stored = []crush.Session{{ID: "s1", PromptTokens: 900, CompletionTokens: 100}}
	backend.mu.Unlock()
	backend.drop()
	resubscribed(t, backend, 2)
	awaitUsage(t, ed, 1)

	backend.drop()
	resubscribed(t, backend, 3)
	// A title that changes is caught up in the same pass, so by the time it
	// arrives the pass has run.
	backend.mu.Lock()
	backend.stored[0].Title = "renamed"
	backend.mu.Unlock()
	backend.drop()
	resubscribed(t, backend, 4)
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(ed.snapshot(), func(u acp.SessionUpdate) bool { return u.SessionInfoUpdate != nil })
	},
		2*time.Second, 10*time.Millisecond)

	assert.Len(t, ed.usageUpdates(), 1, "usage the editor already has is not sent again")
}

// The editor sees what changed in the order title, usage, plan.
func TestResubscribeCatchesUpTitleThenUsageThenPlan(t *testing.T) {
	t.Parallel()
	backend := withWindows(newFakeCrush("s1", nil))
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)
	backend.mu.Lock()
	backend.stored = []crush.Session{{ID: "s1", Title: "renamed", PromptTokens: 900, CompletionTokens: 100, Todos: writeTodos}}
	backend.mu.Unlock()

	backend.drop()
	resubscribed(t, backend, 2)

	require.Eventually(t, func() bool { return len(ed.usageUpdates()) == 1 && len(plans(ed, "s1")) == 1 }, 2*time.Second, 10*time.Millisecond)
	var order []string
	for _, u := range ed.snapshot() {
		switch {
		case u.SessionInfoUpdate != nil:
			order = append(order, "title")
		case u.UsageUpdate != nil:
			order = append(order, "usage")
		case u.Plan != nil:
			order = append(order, "plan")
		}
	}
	assert.Equal(t, []string{"title", "usage", "plan"}, order)
}

// A reconnect, where the server was gone and the workspace is opened again,
// catches up usage the same way a resubscribe does.
func TestReconnectCatchesUpUsageThatChangedWhileTheServerWasGone(t *testing.T) {
	t.Parallel()
	backend := withWindows(newFakeCrush("s1", nil))
	var opens atomic.Int32
	open := func(context.Context, string) (bridge.Backend, error) {
		opens.Add(1)
		return backend.open(), nil
	}
	ed := &editor{}
	conn := connectWith(t, open, ed)
	start(t, conn)
	backend.mu.Lock()
	backend.stored = []crush.Session{
		{ID: "s1", PromptTokens: 900, CompletionTokens: 100, Cost: 0.25},
		{ID: "other", PromptTokens: 50, CompletionTokens: 50}, // a session this editor does not view
	}
	backend.mu.Unlock()

	backend.kill()

	require.Eventually(t, func() bool { return opens.Load() == 2 }, 10*time.Second, 10*time.Millisecond, "the bridge opened the workspace again")
	got := awaitUsage(t, ed, 1)
	assert.Equal(t, []usageUpdate{{Session: "s1", Used: 1000, Size: 1_000_000, Cost: usd(0.25)}}, got)
}
