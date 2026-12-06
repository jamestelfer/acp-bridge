package bridge_test

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
)

// sessionParents returns the parent each child session names in the trace's
// session events.
func sessionParents(t *testing.T, tr trace) map[string]string {
	t.Helper()
	parents := map[string]string{}
	for _, data := range tr {
		if !bytes.HasPrefix(data, []byte(`{"type":"session",`)) {
			continue
		}
		var ev struct {
			Payload struct {
				Payload struct {
					ID     string `json:"id"`
					Parent string `json:"parent_session_id"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		if p := ev.Payload.Payload; p.Parent != "" {
			parents[p.ID] = p.Parent
		}
	}
	return parents
}

// withoutChildResults drops the tool result that names each child in parents,
// the one other event through which the bridge learns a child's session.
func withoutChildResults(tr trace, parents map[string]string) trace {
	var out trace
next:
	for _, data := range tr {
		for id := range parents {
			call, _, _ := strings.Cut(strings.SplitN(id, "$$", 2)[1], ":")
			if bytes.Contains(data, []byte(`"tool_result"`)) && bytes.Contains(data, []byte(`"tool_call_id":"`+call+`"`)) {
				continue next
			}
		}
		out = append(out, data)
	}
	return out
}

// withoutChildSessions drops the session events that create each child in
// parents, as a client that subscribed late would never see them.
func withoutChildSessions(tr trace, parents map[string]string) trace {
	var out trace
next:
	for _, data := range tr {
		for id := range parents {
			if bytes.HasPrefix(data, []byte(`{"type":"session",`)) && bytes.Contains(data, []byte(`"id":"`+id+`"`)) {
				continue next
			}
		}
		out = append(out, data)
	}
	return out
}

// The events of a child session wait while the bridge reads its parents from
// Crush, in order, and the directory goes on without them: a session/new and
// the root's updates do not wait for the lookup.
func TestSlowParentLookupDoesNotHoldUpTheDirectory(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "subagents/dispatch-write.sse")
	root := tr.sessionID(t)
	backend := newStallingCrush(newFakeCrush(root, withoutChildStart(tr, dispatchChild)))
	backend.parents = map[string]string{dispatchChild: root}
	backend.ids = []string{root, "sess-extra"}
	backend.stallSession.Store(true)
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.LearnTreeWait = 5 * time.Second }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "dispatch a writer")
	require.Eventually(t, func() bool { return backend.sessionCalls.Load() > 0 }, 5*time.Second, 5*time.Millisecond, "Crush was asked for the child's parent")

	began := time.Now()
	newSession(t, conn, "/work/proj") // the same directory, so the same lock
	assert.Less(t, time.Since(began), 100*time.Millisecond, "session/new does not wait for the lookup")
	require.Eventually(t, func() bool { return strings.HasPrefix(agentText(ed), "dispatched") }, 2*time.Second, 5*time.Millisecond,
		"the root's updates reach the editor while the lookup is stuck")
	assert.Empty(t, backend.stalled, "the lookup is still waiting")

	backend.stallSession.Store(false)
	backend.releaseStalledSessions()
	awaitPrompt(t, done)
}

// A client that subscribed late learns the tree by asking Crush, and the
// events that waited for the answer reach the editor in the order they
// arrived, as they do when the events name the parents themselves. A chain of
// sessions costs at most maxParentWalk lookups.
func TestParkedEventsReachTheEditorInTheOrderTheyArrived(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"two-children.sse", "grandchild-fetch.sse"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parents := sessionParents(t, loadTrace(t, "subagents/"+name))
			tr := withoutChildResults(loadTrace(t, "subagents/"+name), parents)
			want := func() []acp.SessionUpdate {
				backend := newFakeCrush(tr.sessionID(t), tr)
				ed := &editor{onPermission: allow}
				conn := connect(t, backend, ed)
				promptFor(t, conn, start(t, conn), 5*time.Second)
				return ed.snapshot()
			}()

			backend := newFakeCrush(tr.sessionID(t), withoutChildSessions(tr, parents))
			backend.parents = parents
			ed := &editor{onPermission: allow}
			conn := connect(t, backend, ed)
			promptFor(t, conn, start(t, conn), 5*time.Second)

			got := ed.snapshot()
			assert.ElementsMatch(t, updateLines(t, want), updateLines(t, got), "the same updates")
			// Each session's updates keep their order. Two children are not ordered
			// against each other: each waits on a lookup of its own, so the one
			// whose answer comes first reaches the editor first.
			shown := 0
			for child := range parents {
				wantLines := updatesOf(t, want, child+":")
				if len(wantLines) == 0 {
					continue // a session that showed nothing has no order to keep
				}
				shown += len(wantLines)
				assert.Equal(t, wantLines, updatesOf(t, got, child+":"), "the updates of %s in the same order", child)
			}
			require.NotZero(t, shown, "the children's updates are compared")
			assert.Equal(t, updatesWithout(t, want, "$$"), updatesWithout(t, got, "$$"), "the root's own updates in the same order")
			reads := backend.sessionReadIDs()
			require.NotEmpty(t, reads)
			for child := range parents {
				chain := map[string]bool{child: true}
				for id := child; parents[id] != ""; id = parents[id] {
					chain[parents[id]] = true
				}
				calls := 0
				for _, id := range reads {
					if chain[id] {
						calls++
					}
				}
				assert.LessOrEqual(t, calls, 4, "Session calls for the chain of %s", child)
			}
		})
	}
}

func updateLines(t *testing.T, updates []acp.SessionUpdate) []string {
	t.Helper()
	out := make([]string, len(updates))
	for i, u := range updates {
		b, err := json.Marshal(u)
		require.NoError(t, err)
		var v any // read back as maps, so the _meta's key order is the sorted one
		require.NoError(t, json.Unmarshal(b, &v))
		b, err = json.Marshal(v, json.Deterministic(true))
		require.NoError(t, err)
		out[i] = string(b)
	}
	return out
}

// updatesOf is the updates whose JSON mentions marker, in order. A child's
// tool calls carry its session ID, which holds "$$", in their IDs; the order
// among sessions is not kept, the order within one is.
func updatesOf(t *testing.T, updates []acp.SessionUpdate, marker string) []string {
	t.Helper()
	var out []string
	for _, line := range updateLines(t, updates) {
		if strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}

// unparkedRun is what the editor receives when the bridge is told of the
// children, as the baseline for a run in which it has to look them up.
func unparkedRun(t *testing.T, tr trace) []acp.SessionUpdate {
	t.Helper()
	backend := newFakeCrush(tr.sessionID(t), tr)
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	promptFor(t, conn, start(t, conn), 5*time.Second)
	return ed.snapshot()
}

// A held prompt does not answer while events of a session whose parents are
// still being read wait: they may be the work it is held for, and the editor
// would see the report before the child's tool call.
func TestHeldPromptWaitsForEventsParkedForALookup(t *testing.T) {
	t.Parallel()
	full := loadTrace(t, "subagents/dispatch-write.sse")
	parents := sessionParents(t, full)
	tr := withoutChildResults(full, parents)
	want := unparkedRun(t, tr)

	backend := newStallingCrush(newFakeCrush(tr.sessionID(t), withoutChildSessions(tr, parents)))
	backend.parents = parents
	backend.stallSession.Store(true)
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed, withTiming(func(tm *bridge.Timing) { tm.LearnTreeWait = 5 * time.Second }))
	sid := start(t, conn)

	done := promptAsync(t, conn, sid, "dispatch a writer")
	require.Eventually(t, func() bool { return backend.sessionCalls.Load() > 0 }, 5*time.Second, 5*time.Millisecond)
	select {
	case <-done:
		require.FailNow(t, "the prompt answered while the child's events waited for the lookup")
	case <-time.After(300 * time.Millisecond): // many times the hold's quiet period
	}

	backend.releaseStalledSessions()
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.ElementsMatch(t, updateLines(t, want), updateLines(t, ed.snapshot()))
	assert.Equal(t, updatesOf(t, want, "$$"), updatesOf(t, ed.snapshot(), "$$"))
}

// Events of a session that arrive while its parked events are being handled
// join them, so the session's events keep their order.
func TestEventsArrivingDuringTheDrainFollowTheParkedOnes(t *testing.T) {
	t.Parallel()
	full := loadTrace(t, "subagents/dispatch-write.sse")
	parents := sessionParents(t, full)
	tr := withoutChildResults(full, parents)
	want := unparkedRun(t, tr)
	// The child's events up to the root's run_complete wait for the lookup;
	// the rest arrive during the drain.
	cut := tr.runComplete(t, 0) + 1
	later := tr[cut:]

	backend := newStallingCrush(newFakeCrush(tr.sessionID(t), withoutChildSessions(tr[:cut], parents)))
	backend.parents = parents
	backend.stallSession.Store(true)
	ed := &editor{onPermission: allow}
	var released atomic.Bool
	var pushed, handledAgain sync.Once
	next := make(chan struct{})
	hook := func() {
		if !released.Load() {
			return
		}
		pushed.Do(func() {
			for _, data := range later {
				backend.events <- data
			}
			select { // an event that was not queued would be handled now, ahead of the parked ones
			case <-next:
			case <-time.After(300 * time.Millisecond):
			}
		})
		handledAgain.Do(func() { close(next) })
	}
	conn := connect(t, backend, ed, bridge.WithEventProcessed(hook), withTiming(func(tm *bridge.Timing) { tm.LearnTreeWait = 5 * time.Second }))
	sid := start(t, conn)
	done := promptAsync(t, conn, sid, "dispatch a writer")
	require.Eventually(t, func() bool { return backend.sessionCalls.Load() > 0 }, 5*time.Second, 5*time.Millisecond)

	released.Store(true)
	backend.releaseStalledSessions()
	r := awaitPrompt(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, updatesOf(t, want, "$$"), updatesOf(t, ed.snapshot(), "$$"), "the child's updates in the order they arrived")
}

// updatesWithout is the updates whose JSON does not mention marker, in order.
func updatesWithout(t *testing.T, updates []acp.SessionUpdate, marker string) []string {
	t.Helper()
	var out []string
	for _, line := range updateLines(t, updates) {
		if !strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}
