package bridge

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

type droppable struct {
	a       *Agent
	w       *workspace
	root    *session
	child   string
	p       *prompt
	feed    func(data string) []translate.Update
	observe func(data string)
}

// newDroppable is an agent with a held root and a backgrounded child it still
// owes a report for, as after a dispatch whose root run has ended.
func newDroppable(t *testing.T) *droppable {
	t.Helper()
	tree := subagent.NewTree()
	a := &Agent{
		log: diag.NewLogger(new(discard), slog.LevelDebug), timing: defaultTiming(),
		sessions: map[string]*session{}, workspaces: map[string]*workspace{},
		tree: tree, work: subagent.NewTracker(tree),
		spans: turnTrace{serve: t.Context()},
	}
	a.timing.HoldQuiet = 20 * time.Millisecond
	w := &workspace{ready: make(chan struct{}), tr: translate.New()}
	a.workspaces["/p"] = w
	root := &session{cwd: "/p"}
	a.sessions["root"] = root
	d := &droppable{a: a, w: w, root: root, child: subagent.ChildID("msg-1", "call_1")}
	var parser crushevent.Parser
	d.observe = func(data string) {
		ev, err := parser.Parse([]byte(data))
		require.NoError(t, err)
		a.work.Observe(&ev)
	}
	d.feed = func(data string) []translate.Update {
		ev, err := parser.Parse([]byte(data))
		require.NoError(t, err)
		out, err := w.tr.Feed(&ev)
		require.NoError(t, err)
		return out
	}
	p, err := a.beginHold(root, "root", "run", "run-1")
	require.NoError(t, err)
	d.p = p
	for _, e := range []string{
		messageEvent("root", "msg-1", "assistant", `{"type":"tool_call","data":{"id":"call_1","name":"agentic_fetch"}}`),
		sessionEvent("created", d.child, "root"),
		messageEvent("root", "msg-2", "tool", fmt.Sprintf(`{"type":"tool_result","data":{"tool_call_id":"call_1","name":"agentic_fetch","metadata":%q}}`, `{"label":"job","backgrounded":true}`)),
		messageEvent(d.child, "msg-3", "assistant", ""),
		`{"type":"run_complete","payload":{"type":"created","payload":{"session_id":"root"}}}`,
	} {
		d.observe(e)
	}
	return d
}

type discard struct{}

func (*discard) Write(p []byte) (int, error) { return len(p), nil }

func messageEvent(session, id, role, parts string) string {
	return fmt.Sprintf(`{"type":"message","payload":{"type":"created","payload":{"id":%q,"session_id":%q,"role":%q,"parts":[%s]}}}`, id, session, role, parts)
}

func sessionEvent(kind, id, parent string) string {
	return fmt.Sprintf(`{"type":"session","payload":{"type":%q,"payload":{"id":%q,"parent_session_id":%q}}}`, kind, id, parent)
}

func TestDropSessionClearsTheRootAndItsChildEverywhere(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)
	tool := messageEvent(d.child, "msg-9", "assistant", `{"type":"tool_call","data":{"id":"call_2","name":"bash","input":"{}","finished":true}}`)
	require.NotEmpty(t, d.feed(tool))
	require.Empty(t, d.feed(tool), "the translator has seen the child's call")
	idle, _ := d.a.work.Idle(d.p.work)
	require.False(t, idle, "the child's report is owed")
	require.True(t, d.a.tree.Known(d.child))

	d.a.dropSession("root", "the bridge is stopping")

	assert.Nil(t, d.a.session("root"), "Agent.sessions")
	assert.False(t, d.a.tree.Known(d.child), "tree: the child")
	_, hasParent := d.a.tree.Parent(d.child)
	assert.False(t, hasParent, "tree: the child's parent")
	assert.False(t, d.a.work.Busy(d.child), "tracker: the child's run")
	assert.Empty(t, d.a.work.Label(d.child), "tracker: the child's label")
	assert.NotEmpty(t, d.feed(tool), "translator: the child starts again")
	assert.Equal(t, phaseClosed, d.root.status().Phase)
}

// The prompt a dropped root held for a child's report must not wait for that
// report: nothing is left to deliver it.
func TestDropSessionSettlesTheHoldOfAHeldRootThatOwesAReport(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)
	idle, why := d.a.work.Idle(d.p.work)
	require.False(t, idle, why)
	ended := make(chan turnEnd, 1)
	go func() { ended <- d.a.awaitWork(t.Context(), d.root, d.p, "root") }()
	d.p.poke()
	require.Eventually(t, func() bool { return len(d.p.changed) == 0 }, 2*time.Second, time.Millisecond,
		"the prompt is waiting: it took the poke") // a poke before the settle would be spent on it

	d.a.dropSession("root", "the bridge is stopping")

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the held prompt still waits for the report")
	}
}

func TestDropSessionCancelsEveryAskIncludingOneBeingSettled(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)
	var cancelled []string
	for _, id := range []string{"idle", "settling"} {
		k := &ask{kind: askPermission, id: id}
		require.True(t, d.root.addAsk(k))
		d.root.bindCancel(k, func() { cancelled = append(cancelled, id) })
		if id == "settling" {
			k.settle() // its Grant is in flight, and may hang
		}
	}

	d.a.dropSession("root", "the bridge is stopping")

	assert.ElementsMatch(t, []string{"idle", "settling"}, cancelled)
	assert.Empty(t, d.root.status().Asks)
}

func TestDropSessionRefusesALaterPromptAndIsRepeatable(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)

	assert.NotNil(t, d.a.dropSession("root", "closed"))
	assert.Nil(t, d.a.dropSession("root", "closed"), "a session already dropped")

	assert.ErrorIs(t, d.root.beginPrompt(&prompt{}, false), errClosing)
}

func TestDropSessionLeavesOtherSessionsAlone(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)
	other := &session{cwd: "/p"}
	d.a.sessions["other"] = other

	d.a.dropSession("root", "closed")

	assert.Same(t, other, d.a.session("other"))
	assert.NotEqual(t, phaseClosed, other.status().Phase)
}

// Once a session is dropped the editor is sent nothing more for it, whoever
// looked it up before: an update is not written past the queue.
func TestUpdateForADroppedSessionIsNotSent(t *testing.T) {
	t.Parallel()
	d := newDroppable(t)
	in, stop := io.Pipe()
	defer func() { _ = stop.Close() }()
	var out bytes.Buffer
	d.a.editor = editorConn{conn: acp.NewConnection(d.a.handleACP, &out, in)}

	d.a.dropSession("root", "closed")
	d.a.failChildCalls(d.root, "root", []acp.ToolCallId{"call_1"}) // runs with no lock held, so a drop can overtake it
	d.w.out.flush(nil)

	assert.Empty(t, out.String())
}
