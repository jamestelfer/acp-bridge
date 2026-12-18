package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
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
	assert.Zero(t, w.park.activeLookups())
}

// gatedSessionBackend blocks Session calls on per-session or shared channels
// so tests can observe activeLookups at exact points in the lookup and drain.
type gatedSessionBackend struct {
	Backend
	mu       sync.Mutex
	entered  map[string]chan struct{}
	release  map[string]chan struct{}
	parents  map[string]string
	err      error
	blockCtx bool
}

func newGatedSessionBackend(ids ...string) *gatedSessionBackend {
	b := &gatedSessionBackend{
		entered: map[string]chan struct{}{},
		release: map[string]chan struct{}{},
		parents: map[string]string{},
	}
	for _, id := range ids {
		b.entered[id] = make(chan struct{})
		b.release[id] = make(chan struct{})
	}
	return b
}

func (b *gatedSessionBackend) Session(ctx context.Context, id string) (crush.Session, error) {
	b.mu.Lock()
	entered := b.entered[id]
	release := b.release[id]
	parent := b.parents[id]
	err := b.err
	blockCtx := b.blockCtx
	b.mu.Unlock()

	if entered != nil {
		select {
		case <-entered:
		default:
			close(entered)
		}
	}
	if blockCtx {
		<-ctx.Done()
		return crush.Session{}, ctx.Err()
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return crush.Session{}, ctx.Err()
		}
	}
	if err != nil {
		return crush.Session{}, err
	}
	return crush.Session{ID: id, ParentID: parent}, nil
}

func newParkingHarness(t *testing.T, be Backend) (*Agent, *workspace, *session, *prompt) {
	t.Helper()
	tree := subagent.NewTree()
	a := &Agent{
		log:    slog.New(slog.DiscardHandler),
		timing: defaultTiming(),
		tree:   tree,
		work:   subagent.NewTracker(tree),
	}
	a.streams.init(a, nil)
	a.config.init(a)
	a.reg.init(a)
	a.spans = turnTrace{serve: t.Context(), lookup: func(id string) (*session, string) {
		if s := a.session(id); s != nil {
			return s, ""
		}
		if _, s := a.rootOf(id); s != nil {
			return s, id
		}
		return nil, ""
	}}
	w := &workspace{cwd: "/work", ready: make(chan struct{}), be: be, tr: translate.New()}
	a.streams.workspaces["/work"] = w
	root := &session{cwd: "/work"}
	a.reg.sessions["root"] = root
	p := beginHeldPrompt(t, a, root, "root", "run-1")
	return a, w, root, p
}

func beginHeldPrompt(t *testing.T, a *Agent, s *session, sid, runID string) *prompt {
	t.Helper()
	p := a.newPrompt(s, sid, "prompt", nil, runID)
	require.NoError(t, s.beginPrompt(p, a.turnConfig(), false))
	a.recordFinish(t.Context(), s, sid, finishOf("m-"+runID))
	a.runCompleted(t.Context(), s, sid, completeOf(runID, "m-"+runID))
	select {
	case <-p.notify:
	default:
	}
	return p
}

func parseChildMessage(t *testing.T, sessID, msgID string) (crushevent.Event, crushevent.Keys) {
	t.Helper()
	var parser crushevent.Parser
	data := fmt.Sprintf(
		`{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":"assistant","parts":[]}}}`,
		msgID, sessID,
	)
	ev, err := parser.Parse([]byte(data))
	require.NoError(t, err)
	return ev, ev.Keys()
}

func awaitWake(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		require.FailNow(t, msg)
	}
}

// drainNotify clears any pending EffectCancelTimer wake produced when park()
// admitted a new lookup and cancelled TimerHoldQuiet.
func drainNotify(p *prompt) {
	select {
	case <-p.notify:
	default:
	}
}

func TestParkActiveLookupsStaysPositiveUntilFinalDispatch(t *testing.T) {
	t.Parallel()
	be := newGatedSessionBackend(child)
	be.parents[child] = "root"
	a, w, _, p := newParkingHarness(t, be)

	var dispatched atomic.Int64
	a.streams.afterEvent = func() { dispatched.Add(1) }

	assert.Zero(t, a.activeLookups("/work"))
	assert.False(t, a.hasParked("/work"))
	assert.Zero(t, a.activeLookups("/unknown"))

	ev1, keys1 := parseChildMessage(t, child, "msg-1")
	ev2, keys2 := parseChildMessage(t, child, "msg-2")

	// activeLookups increments and cancels HoldQuiet before park() returns true.
	require.True(t, a.park("/work", w, &ev1, keys1))
	drainNotify(p)
	assert.Equal(t, 1, a.activeLookups("/work"))
	assert.True(t, a.hasParked("/work"))

	awaitWake(t, be.entered[child], "lookup did not start")

	// A second event for the same session queues behind the first without
	// double-counting activeLookups.
	require.True(t, a.park("/work", w, &ev2, keys2))
	assert.Equal(t, 1, a.activeLookups("/work"))

	// Hold trMu to pause lookupThenDrain inside dispatch() after learnParents
	// finishes. Reading activeLookups() under trMu must be lock-free and stay > 0.
	func() {
		w.trMu.Lock()
		defer w.trMu.Unlock()
		close(be.release[child])
		require.Eventually(t, func() bool { return a.tree.Known(child) }, 2*time.Second, time.Millisecond)
		assert.Equal(t, 1, w.park.activeLookups(), "still positive while dispatch is blocked on trMu")
		assert.Equal(t, 1, a.activeLookups("/work"))
		assert.True(t, a.hasParked("/work"))
		select {
		case <-p.notify:
			require.FailNow(t, "held prompt woken before final dispatch finished")
		default:
		}
	}()

	awaitWake(t, p.notify, "held prompt was not woken after drain finished")
	assert.Zero(t, a.activeLookups("/work"))
	assert.False(t, a.hasParked("/work"))

	done := make(chan struct{})
	time.AfterFunc(2*time.Second, func() { close(done) })
	w.out.flush(done)
	assert.Equal(t, int64(2), dispatched.Load())
}

func TestParkActiveLookupsReturnsToZeroOnNotFound(t *testing.T) {
	t.Parallel()
	be := newGatedSessionBackend(child)
	be.err = fmt.Errorf("get session: %w", crush.ErrNotFound)
	a, w, _, p := newParkingHarness(t, be)

	ev, keys := parseChildMessage(t, child, "msg-1")
	require.True(t, a.park("/work", w, &ev, keys))
	drainNotify(p)
	assert.Equal(t, 1, a.activeLookups("/work"))
	awaitWake(t, be.entered[child], "lookup did not start")

	close(be.release[child])
	awaitWake(t, p.notify, "held prompt was not woken after ErrNotFound")
	assert.Zero(t, a.activeLookups("/work"))
	assert.False(t, a.hasParked("/work"))

	parent, known := a.tree.Parent(child)
	assert.True(t, known)
	assert.Empty(t, parent)
}

func TestParkActiveLookupsReturnsToZeroOnTimeout(t *testing.T) {
	t.Parallel()
	be := newGatedSessionBackend(child)
	be.blockCtx = true
	a, w, _, p := newParkingHarness(t, be)
	a.timing.LearnTreeWait = 30 * time.Millisecond

	ev, keys := parseChildMessage(t, child, "msg-1")
	require.True(t, a.park("/work", w, &ev, keys))
	drainNotify(p)
	awaitWake(t, be.entered[child], "lookup did not start")

	require.Eventually(t, func() bool { return a.activeLookups("/work") == 0 }, 2*time.Second, time.Millisecond)
	assert.False(t, a.hasParked("/work"))
	assert.False(t, a.tree.Known(child), "timeout is transient and not recorded in tree")
}

func TestParkActiveLookupsReturnsToZeroOnSessionDrop(t *testing.T) {
	t.Parallel()
	be := newGatedSessionBackend(child)
	be.parents[child] = "root"
	a, w, _, p := newParkingHarness(t, be)

	other := &session{cwd: "/work"}
	otherPrompt := beginHeldPrompt(t, a, other, "other", "run-2")
	a.reg.sessions["other"] = other

	ev, keys := parseChildMessage(t, child, "msg-1")
	require.True(t, a.park("/work", w, &ev, keys))
	drainNotify(p)
	drainNotify(otherPrompt)
	assert.Equal(t, 1, a.activeLookups("/work"))
	awaitWake(t, be.entered[child], "lookup did not start")

	// Drop the root session while the child's lookup is still in flight.
	require.NotNil(t, a.dropSession("root", "closed"))
	awaitWake(t, p.notify, "dropped session's prompt was woken by dropSession")
	assert.Equal(t, 1, a.activeLookups("/work"), "lookup is still in flight")
	select {
	case <-otherPrompt.notify:
		require.FailNow(t, "other held prompt woken while lookup is still in flight")
	default:
	}

	close(be.release[child])
	awaitWake(t, otherPrompt.notify, "remaining held prompt was not woken after drain finished")
	assert.Zero(t, a.activeLookups("/work"))
	assert.False(t, a.hasParked("/work"))
}

func TestParkActiveLookupsTracksMultipleChildren(t *testing.T) {
	t.Parallel()
	const child1 = "root$$call_1"
	const child2 = "root$$call_2"
	be := newGatedSessionBackend(child1, child2)
	be.parents[child1] = "root"
	be.parents[child2] = "root"
	a, w, _, p := newParkingHarness(t, be)

	ev1, keys1 := parseChildMessage(t, child1, "msg-1")
	ev2, keys2 := parseChildMessage(t, child2, "msg-2")

	require.True(t, a.park("/work", w, &ev1, keys1))
	assert.Equal(t, 1, a.activeLookups("/work"))
	require.True(t, a.park("/work", w, &ev2, keys2))
	assert.Equal(t, 2, a.activeLookups("/work"))

	awaitWake(t, be.entered[child1], "child1 lookup did not start")
	awaitWake(t, be.entered[child2], "child2 lookup did not start")

	close(be.release[child1])
	require.Eventually(t, func() bool { return a.activeLookups("/work") == 1 }, 2*time.Second, time.Millisecond)
	assert.True(t, a.hasParked("/work"))
	awaitWake(t, p.notify, "first drain pokes held prompts")

	close(be.release[child2])
	awaitWake(t, p.notify, "second drain pokes held prompts")
	assert.Zero(t, a.activeLookups("/work"))
	assert.False(t, a.hasParked("/work"))
}
