package translate_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// A Kind declared without its entry in the kinds table fails here.
func TestEveryKindHasANameAndAScope(t *testing.T) {
	require.NotEmpty(t, translate.Kinds())
	for _, k := range translate.Kinds() {
		assert.NotContains(t, k.String(), "kind(", "kind %d has no name", int(k))
		assert.Contains(t, []translate.Scope{translate.SessionScope, translate.WorkspaceScope}, k.Scope(), "kind %s has no scope", k)
	}
}

func TestOnlyCommandsChangedConcernsTheWorkspace(t *testing.T) {
	for _, k := range translate.Kinds() {
		want := translate.SessionScope
		if k == translate.CommandsChanged {
			want = translate.WorkspaceScope
		}
		assert.Equal(t, want, k.Scope(), "kind %s", k)
	}
}

func TestUnknownKindHasNoScope(t *testing.T) {
	for _, k := range []translate.Kind{-1, 0, 1000} {
		assert.Zero(t, k.Scope())
		assert.Contains(t, k.String(), "kind(")
	}
}

// storedRecord is a session with a value for every kind its record gives.
func storedRecord() *crushevent.Session {
	return &crushevent.Session{
		ID: "s1", Title: "Fix the build", UpdatedAt: 1795436865, PromptTokens: 900, CompletionTokens: 100, Cost: 0.25,
		Todos: []crushevent.Todo{{Content: "Write a.txt", Status: "pending", ActiveForm: "Writing a.txt"}},
	}
}

var (
	storedTitle = translate.Update{
		Kind: translate.SessionInfoChanged, SessionID: "s1", Title: "Fix the build",
		UpdatedAt: time.Date(2026, 11, 23, 12, 27, 45, 0, time.UTC),
	}
	storedUsage = translate.Update{Kind: translate.UsageUpdated, SessionID: "s1", Used: 1000, Cost: 0.25}
	storedPlan  = translate.Update{Kind: translate.PlanUpdated, SessionID: "s1", Todos: []translate.Todo{
		{Content: "Write a.txt", Status: translate.TodoPending, ActiveForm: "Writing a.txt"},
	}}
)

func TestStoredSessionReportsWhatChangedInOrder(t *testing.T) {
	tr := translate.New()
	stored := storedRecord()

	assert.Equal(t, []translate.Update{storedTitle, storedUsage, storedPlan}, tr.FeedSession(stored))
	assert.Empty(t, tr.FeedSession(stored), "the editor has all of it")

	stored.PromptTokens = 1900
	updates := tr.FeedSession(stored)
	require.Len(t, updates, 1)
	assert.Equal(t, translate.UsageUpdated, updates[0].Kind)
}

// An editor that attaches is sent the usage and plan whatever was reported
// before. It has the title from session/list, so that is neither sent nor
// recorded as told.
func TestAttachReportsTheRecordAgainExceptTheTitle(t *testing.T) {
	tr := translate.New()
	tr.KnowTitle("s1", "an older title")
	stored := storedRecord()

	first := tr.AttachSession(stored, tr.Records(stored.ID))
	again := tr.AttachSession(stored, tr.Records(stored.ID))

	assert.Equal(t, []translate.Update{storedUsage, storedPlan}, first)
	assert.Equal(t, first, again)
	assert.Equal(t, "an older title", tr.Title("s1"))
	assert.Equal(t, []translate.Update{storedTitle}, tr.FeedSession(stored), "the stream repeats nothing the attach sent")
}

// An attach to a session with no usage or todos sends nothing, and the
// translator takes the empty record as what the editor has.
func TestAttachToAnEmptyRecordReportsNothing(t *testing.T) {
	tr := translate.New()
	require.Len(t, tr.FeedSession(storedRecord()), 3)

	assert.Empty(t, tr.AttachSession(&crushevent.Session{ID: "s1", Title: "Fix the build"}, tr.Records("s1")))

	assert.Equal(t, []translate.Update{storedUsage, storedPlan}, tr.FeedSession(storedRecord()))
}

// BenchmarkSessionEvent is a session event that changes nothing, which is what
// most are: Crush resends the whole session on every step.
func BenchmarkSessionEvent(b *testing.B) {
	for name, s := range map[string]*crushevent.Session{"full": storedRecord(), "title only": {ID: "s1", Title: "Fix the build"}} {
		b.Run(name, func(b *testing.B) {
			tr := translate.New()
			ev := &crushevent.Event{Type: "session", Change: "updated", Session: s}
			_, err := tr.Feed(ev)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				_, _ = tr.Feed(ev)
			}
		})
	}
}

// BenchmarkSessionEventWithNewUsage is a session event that reports usage.
func BenchmarkSessionEventWithNewUsage(b *testing.B) {
	tr := translate.New()
	ev := &crushevent.Event{Type: "session", Change: "updated", Session: storedRecord()}
	b.ReportAllocs()
	for b.Loop() {
		ev.Session.PromptTokens++
		_, _ = tr.Feed(ev)
	}
}
