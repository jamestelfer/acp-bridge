package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
)

// sessionBackend answers Session with one fixed error, or with the parents in
// its map.
type sessionBackend struct {
	Backend
	err     error
	parents map[string]string
	calls   int
}

func (b *sessionBackend) Session(_ context.Context, id string) (crush.Session, error) {
	b.calls++
	if b.err != nil {
		return crush.Session{}, b.err
	}
	return crush.Session{ID: id, ParentID: b.parents[id]}, nil
}

func lookupAgent() *Agent {
	return &Agent{tree: subagent.NewTree(), timing: defaultTiming(), log: slog.New(slog.DiscardHandler)}
}

const child = "root$$call_1"

func TestSessionCrushDoesNotHaveIsRecordedAsHavingNoParent(t *testing.T) {
	t.Parallel()
	a := lookupAgent()
	b := &sessionBackend{err: fmt.Errorf("get session: %w", crush.ErrNotFound)}

	assert.True(t, a.learnParents(t.Context(), b, child))

	parent, known := a.tree.Parent(child)
	assert.True(t, known, "later events of the session do not ask again")
	assert.Empty(t, parent)
}

func TestFailedLookupThatMayPassIsNotRecorded(t *testing.T) {
	t.Parallel()
	a := lookupAgent()
	b := &sessionBackend{err: errors.New("connection refused")}

	assert.False(t, a.learnParents(t.Context(), b, child))

	assert.False(t, a.tree.Known(child), "the session's callers can still be learned later")
}

func TestLookupLearnsTheChainUpToAKnownSession(t *testing.T) {
	t.Parallel()
	a := lookupAgent()
	a.tree.Learn("root", "")
	b := &sessionBackend{parents: map[string]string{"root$$a$$b": "root$$a", "root$$a": "root"}}

	assert.True(t, a.learnParents(t.Context(), b, "root$$a$$b"))

	assert.Equal(t, 2, b.calls)
	got, _ := a.tree.Parent("root$$a$$b")
	assert.Equal(t, "root$$a", got)
}

// A session whose lookup just failed is not asked about again at once: its
// events go on unplaced, and the next one after the wait asks again.
func TestSessionWhoseLookupJustFailedIsNotParkedAgain(t *testing.T) {
	t.Parallel()
	a := lookupAgent()
	a.timing.LearnTreeWait = time.Hour
	w := &workspace{}
	w.park.failed = map[string]time.Time{child: time.Now()}
	ev := &crushevent.Event{}
	keys := crushevent.Keys{Type: "message", SessionID: child}

	assert.False(t, a.park("/work", w, ev, keys))
	assert.Empty(t, w.park.queues)
}
