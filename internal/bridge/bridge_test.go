package bridge_test

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// shortTiming makes the bridge wait for as little as a test can allow: long
// enough that the doubles answer first, short enough that a wait the test is
// about to run out costs a fraction of a second. A test about one wait sets
// its own after this.
func shortTiming(tm *bridge.Timing) {
	tm.CleanupWait = 300 * time.Millisecond
	tm.ReplyWait = 300 * time.Millisecond
	tm.CancelGrace = 100 * time.Millisecond
	tm.HoldQuiet = 20 * time.Millisecond
	tm.RestCheckWait = time.Second
	tm.HandOffWait = time.Second
	tm.ResubscribeWait = time.Second
	tm.ReconnectWait = 5 * time.Second
	tm.ReconnectMin = 10 * time.Millisecond
	tm.ReconnectMax = 100 * time.Millisecond
	tm.LearnTreeWait = time.Second
	tm.FinishGrace = 100 * time.Millisecond
	tm.SteerWait = time.Second
	tm.DeleteWait = 2 * time.Second
	tm.DeletePoll = 5 * time.Millisecond
}

// eventCounter counts the Crush events the bridge has processed, which gives a
// test an ordered point to wait for: once n more events are counted, the
// bridge has handled everything before them, so a check that something did not
// happen needs no sleep.
type eventCounter struct {
	n     atomic.Int64
	marks atomic.Int64 // markers sent by syncEditor
}

func (c *eventCounter) option() bridge.Option {
	return bridge.WithEventProcessed(func() { c.n.Add(1) })
}

// next is called before the test sends k events. The function it returns
// waits until the bridge has processed them.
func (c *eventCounter) next(k int) func(t *testing.T) {
	want := c.n.Load() + int64(k)
	return func(t *testing.T) {
		t.Helper()
		require.Eventually(t, func() bool { return c.n.Load() >= want }, 5*time.Second, time.Millisecond,
			"the bridge processed %d of the %d events it was sent", c.n.Load(), want)
	}
}

// syncEditor waits until the editor has received every update the bridge sent
// before it. next only says the bridge has handled its events; the client SDK
// delivers updates to the editor on a queue of its own, in order, so a check on
// what the editor holds can still run before an earlier update lands. A
// session event with a title no other event carries makes the bridge send a
// session_info_update that the editor double takes out of its record and
// reports, and every update before it has arrived by then.
func (c *eventCounter) syncEditor(t *testing.T, backend *fakeCrush, ed *editor, sessionID string) {
	t.Helper()
	title := fmt.Sprintf("%s%d", syncMarker, c.marks.Add(1))
	arrived := ed.expectMarker(title)
	processed := c.next(1)
	out, err := json.Marshal(map[string]any{"type": "session", "payload": map[string]any{
		"type": "updated", "payload": map[string]any{"id": sessionID, "title": title, "message_count": 2},
	}})
	require.NoError(t, err)
	backend.push(trace{out})
	processed(t)
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the editor never received the marker the bridge sent after its updates")
	}
}

// syncMarker starts the title of the session event syncEditor sends.
const syncMarker = "sync-marker-"

// trace is a recorded Crush SSE stream.
type trace [][]byte

func loadTrace(t *testing.T, name string) trace {
	t.Helper()

	f, err := os.Open(filepath.Join("..", "..", "testdata", name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	var out trace
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
			out = append(out, []byte(strings.TrimSpace(data)))
		}
	}
	require.NoError(t, sc.Err())
	return out
}

// sessionID returns the Crush session ID the trace was recorded against.
func (tr trace) sessionID(t *testing.T) string {
	t.Helper()
	for _, data := range tr {
		var ev struct {
			Payload struct {
				Payload struct {
					SessionID string `json:"session_id"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		if id := ev.Payload.Payload.SessionID; id != "" {
			return id
		}
	}
	require.FailNow(t, "trace has no session ID")
	return ""
}

// firstTurn returns the events up to and including both the first assistant
// message that ends with the given finish reason and the run_complete of the
// trace session that ends its run, which may come first.
func (tr trace) firstTurn(t *testing.T, reason string) trace {
	t.Helper()
	marker := `"reason":"` + reason + `"`
	finish := -1
	for i, data := range tr {
		if strings.Contains(string(data), `"role":"assistant"`) && strings.Contains(string(data), marker) {
			finish = i
			break
		}
	}
	require.NotEqualf(t, -1, finish, "trace has no assistant finish %q", reason)
	complete := tr.runComplete(t, 0)
	require.NotEqual(t, -1, complete, "trace has no run_complete")
	return tr[:max(finish, complete)+1]
}

// runComplete returns the index of the first run_complete of the trace
// session at or after from, or -1.
func (tr trace) runComplete(t *testing.T, from int) int {
	t.Helper()
	sid := tr.sessionID(t)
	for i := from; i < len(tr); i++ {
		if isRunComplete(tr[i], sid) {
			return i
		}
	}
	return -1
}

// isRunComplete reports whether data is a run_complete event for session sid.
func isRunComplete(data []byte, sid string) bool {
	var ev struct {
		Type    string `json:"type"`
		Payload struct {
			Payload struct {
				SessionID string `json:"session_id"`
			} `json:"payload"`
		} `json:"payload"`
	}
	return json.Unmarshal(data, &ev) == nil && ev.Type == "run_complete" && ev.Payload.Payload.SessionID == sid
}

// withRunID returns tr with the run ID of each run_complete for session sid
// set to runID, as Crush echoes the run ID of the prompt that started the run.
// The fake sends events while the bridge reads them, so the events are
// rewritten before the first is sent, to keep the timing tests rely on.
func withRunID(tr trace, sid, runID string) trace {
	if runID == "" {
		return tr
	}
	out := make(trace, len(tr))
	for i, data := range tr {
		out[i] = data
		if !bytes.Contains(data, []byte(`"type":"run_complete"`)) || !isRunComplete(data, sid) {
			continue
		}
		var ev map[string]any
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		ev["payload"].(map[string]any)["payload"].(map[string]any)["run_id"] = runID
		if stamped, err := json.Marshal(ev); err == nil {
			out[i] = stamped
		}
	}
	return out
}

// fakeCrush is a scripted Crush backend: a prompt replays recorded events.
type fakeCrush struct {
	sessionID string
	dataDir   string   // where Crush says the workspace's sessions are stored
	ids       []string // handed out in order by NewSession when set
	// onModels runs at the start of every Models call, with no lock held; a
	// test uses it to do something while a session attaches.
	onModels func()
	// modelsStall, when set, holds every Models call until it is closed or the
	// call's context ends, as a stalled GET /config does.
	modelsStall chan struct{}
	// onSessionModel runs as SessionModel returns, after it has read the
	// session's selection, with no lock held.
	onSessionModel func()
	script         trace
	onCancel       trace // replayed when the session is cancelled
	// onCancelOf, when it has an entry for a session, is replayed instead of
	// onCancel when that session is cancelled.
	onCancelOf map[string]trace
	// cancelDelay, when set, delays the events a cancel replays, and
	// cancelLatency the cancel's answer.
	cancelDelay, cancelLatency time.Duration
	events                     chan []byte

	mu              sync.Mutex
	steers          []string // Steer calls' texts, in order, refused ones too
	steerFiles      [][]crush.Attachment
	steerErr        error // returned by Steer when set
	prompts         []string
	attachments     [][]crush.Attachment // each prompt's attachments, in order
	cancels         []string
	grants          []grant
	grantErr        error
	grantLost       bool              // Crush took another client's answer first
	grantBlocks     atomic.Bool       // Grant waits for its context to end
	grantCalls      atomic.Int32      // Grant calls, blocked or not
	grantBlocked    atomic.Int32      // Grant calls that waited for their context
	grantRelease    chan struct{}     // closed to let the blocked Grant calls through; nil never lets them
	grantAttempts   []crush.Action    // the answer of each Grant call, in order
	callOrder       []string          // Cancel, DeleteSession and landed Grant calls, in order
	settledNotices  trace             // permission_notifications held until an answer arrives
	parents         map[string]string // subagent sessions' parents, for Session
	sessionReads    []string          // Session calls, in order
	busy            map[string]bool   // sessions SessionBusy reports busy
	busyReads       []string          // SessionBusy calls, in order
	onMessagesRead  func()            // called by each Messages that answers, with no lock held
	onBusyRead      func() bool       // answers SessionBusy in busy's place when set, with no lock held
	answered        []answered        // question batches answered, in order
	cancelledQ      []string          // question batches cancelled, in order
	answerErr       error             // returned once by AnswerQuestions when set
	cancelErr       error             // returned by CancelQuestions when set
	onAnswer        trace             // events Crush emits once a question batch is answered
	onCancelQ       trace             // events Crush emits once a question batch is cancelled
	notResolved     bool              // Crush replies that the answer did not resolve the batch (another client did)
	models          crush.Models
	modelsErr       error
	setModels       []crush.SelectedModel          // SetSessionModel calls' models, in order
	pins            map[string]crush.SelectedModel // the model each session is pinned to
	sessionModelErr error                          // returned by SessionModel when set
	setModelErr     error                          // returned by SetSessionModel when set
	generation      atomic.Int32                   // restarts so far
	workspace       atomic.Int32                   // the generation the workspace was last opened in, its ID
	setModelStall   chan struct{}                  // SetSessionModel waits on it, or for its context, when set
	readBackErr     error                          // returned by SessionModel once a model has been set
	noSelection     bool                           // Crush names no model for any session
	unlisted        []crush.Model                  // models Crush runs sessions on but no longer lists
	agents          []string
	agentErr        error
	// onAgentSet runs once SetMainAgent has applied the agent id, with no lock
	// held, and returns the call's error: a test uses it to hold the answer.
	onAgentSet func(ctx context.Context, id string) error
	mainAgent  string // the agent last set; empty is coder, which Crush starts on
	agentReads int    // MainAgent calls that reached a server which knows the workspace
	// onAgentRead, when set, answers MainAgent in the server's place, with no
	// lock held.
	onAgentRead   func(ctx context.Context) (string, error)
	currents      []string
	currentErr    error            // returned by SetCurrentSession when set
	currentErrFor map[string]error // returned by SetCurrentSession for those sessions
	onCurrent     func(id string)  // called by SetCurrentSession, as Crush records the client's view
	deleted       []string
	deleteErr     error
	stored        []crush.Session // returned by Sessions
	history       trace           // the stored messages' source when set; else script
	down          atomic.Bool
	stale         atomic.Bool                                       // the server restarted and no longer knows the workspace
	gone          atomic.Bool                                       // nothing answers: Ping fails
	subscribes    atomic.Int32                                      // Events calls that succeeded
	summarized    []string                                          // Summarize calls' sessions, in order
	onSummarize   func(ctx context.Context, sessionID string) error // runs Summarize when set
	skills        []crush.Skill
	skillContent  map[string]crush.SkillContent // ReadSkill's answer, by skill ID
	mcpPrompts    []crush.MCPPrompt
	mcpExpanded   map[string]string   // GetMCPPrompt's answer, by client_id:prompt_id
	mcpArgs       []map[string]string // GetMCPPrompt calls' arguments, in order

	// runs are the run IDs of the prompts sent, in order. The run_complete
	// events of the prompted session that a prompt replays or push sends
	// carry the latest, as Crush echoes it.
	runs    []string
	runSess string

	// scripts, for a session it has an entry for, replace script as what a
	// prompt replays and what Messages stores.
	scripts map[string]trace
	// failures are the errors the next calls of an operation return, until
	// healed: "messages", "busy", "sessions", "session", "events" and
	// "cancel", or "messages:<session>" for one session's messages.
	failures map[string]error

	promptErr    error             // returned by Prompt when set, as Crush refusing the prompt
	messageReads atomic.Int32      // Messages calls
	onPing       func()            // called by Ping before it answers, when set
	onSteer      func(text string) // called by Steer before it answers, with no lock held
	beforePrompt func()            // called by Prompt before Crush stores or refuses the prompt, when set
}

// Ping fails once the server has gone.
func (f *fakeCrush) Ping(context.Context) error {
	if f.onPing != nil {
		f.onPing()
	}
	if f.gone.Load() {
		return errors.New("dial unix crush.sock: connect: connection refused")
	}
	return nil
}

// fail makes every call of op return err until heal. See failures for the ops.
func (f *fakeCrush) fail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures == nil {
		f.failures = map[string]error{}
	}
	f.failures[op] = err
}

func (f *fakeCrush) heal(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.failures, op)
}

// failure is the error set for op, or nil.
func (f *fakeCrush) failure(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failures[op]
}

// scriptFor is what a prompt in the session replays: its own script, else the
// shared one.
func (f *fakeCrush) scriptFor(sessionID string) trace {
	if s, ok := f.scripts[sessionID]; ok {
		return s
	}
	return f.script
}

func (f *fakeCrush) Sessions(context.Context) ([]crush.Session, error) {
	if err := f.failure("sessions"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]crush.Session(nil), f.stored...), nil
}

// Messages returns what Crush would store for the history, or else the
// script: the last snapshot of each message, in the order the messages first
// appeared, without the messages it deleted.
func (f *fakeCrush) Messages(_ context.Context, sessionID string) ([]jsontext.Value, error) {
	f.messageReads.Add(1)
	if err := cmp.Or(f.failure("messages:"+sessionID), f.failure("messages")); err != nil {
		return nil, err
	}
	f.mu.Lock()
	read := f.onMessagesRead
	f.mu.Unlock()
	if read != nil {
		read()
	}
	var order []string
	last := map[string]jsontext.Value{}
	source := f.scriptFor(sessionID)
	if f.history != nil {
		source = f.history
	}
	for _, data := range source {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string         `json:"type"`
				Payload jsontext.Value `json:"payload"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(data, &ev); err != nil || ev.Type != "message" {
			continue
		}
		var msg struct {
			ID        string `json:"id"`
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(ev.Payload.Payload, &msg); err != nil || msg.SessionID != sessionID {
			continue
		}
		if _, seen := last[msg.ID]; !seen {
			order = append(order, msg.ID)
		}
		last[msg.ID] = ev.Payload.Payload
		if ev.Payload.Type == "deleted" {
			last[msg.ID] = nil
		}
	}
	out := make([]jsontext.Value, 0, len(order))
	for _, id := range order {
		if last[id] != nil {
			out = append(out, last[id])
		}
	}
	return out, nil
}

func (f *fakeCrush) SetMainAgent(ctx context.Context, id string) error {
	f.mu.Lock()
	if f.agentErr != nil {
		defer f.mu.Unlock()
		return f.agentErr
	}
	f.agents = append(f.agents, id)
	f.mainAgent = id
	hook := f.onAgentSet
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, id)
	}
	return nil
}

// MainAgent reports the agent last set by any client. Like the rest of Crush's
// API it knows the workspace only until the server restarts.
func (f *fakeCrush) MainAgent(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if f.gone.Load() {
		return "", errors.New("main agent: dial unix crush.sock: connect: connection refused")
	}
	if f.stale.Load() {
		return "", fmt.Errorf("main agent: %w", crush.ErrNotFound)
	}
	f.mu.Lock()
	f.agentReads++
	hook, agent := f.onAgentRead, cmp.Or(f.mainAgent, "coder")
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return agent, nil
}

func (f *fakeCrush) Models(ctx context.Context) (crush.Models, error) {
	if err := ctx.Err(); err != nil {
		return crush.Models{}, err // as an HTTP call does
	}
	f.mu.Lock()
	hook, stall := f.onModels, f.modelsStall
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if stall != nil {
		select {
		case <-stall:
		case <-ctx.Done():
			return crush.Models{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.models, f.modelsErr
}

// SessionModel reports the model a session runs on as Crush v0.105.0 does: its
// pin, else the directory's default, with what the configuration says of it.
func (f *fakeCrush) SessionModel(_ context.Context, id string) (crush.ActiveModel, error) {
	f.mu.Lock()
	hook := f.onSessionModel
	active, err := f.sessionModelLocked(id)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return active, err
}

func (f *fakeCrush) sessionModelLocked(id string) (crush.ActiveModel, error) {
	if f.sessionModelErr != nil {
		return crush.ActiveModel{}, f.sessionModelErr
	}
	if f.noSelection {
		return crush.ActiveModel{}, nil
	}
	if f.readBackErr != nil && len(f.setModels) > 0 {
		return crush.ActiveModel{}, f.readBackErr
	}
	sel, ok := f.pins[id]
	if !ok {
		sel = f.models.Current
	}
	if sel.Model == "" {
		return crush.ActiveModel{}, nil
	}
	for _, m := range slices.Concat(f.models.Available, f.unlisted) {
		if m.Provider == sel.Provider && m.ID == sel.Model {
			m.ProviderName = ""
			return crush.ActiveModel{Model: m, Selected: sel}, nil
		}
	}
	return crush.ActiveModel{Model: crush.Model{Provider: sel.Provider, ID: sel.Model}, Selected: sel}, nil
}

func (f *fakeCrush) SetSessionModel(ctx context.Context, id string, m crush.SelectedModel) error {
	f.mu.Lock()
	stall := f.setModelStall
	f.mu.Unlock()
	if stall != nil {
		select {
		case <-stall:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setModels = append(f.setModels, m)
	if f.setModelErr != nil {
		return f.setModelErr
	}
	if f.pins == nil {
		f.pins = map[string]crush.SelectedModel{}
	}
	f.pins[id] = m
	return nil
}

type grant struct {
	Permission jsontext.Value
	Action     crush.Action
}

func newFakeCrush(sessionID string, script trace) *fakeCrush {
	return &fakeCrush{sessionID: sessionID, script: script, events: make(chan []byte, 1024)}
}

func (f *fakeCrush) NewSession(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.sessionID
	if len(f.ids) > 0 {
		id = f.ids[0]
		f.ids = f.ids[1:]
	}
	if !slices.ContainsFunc(f.stored, func(s crush.Session) bool { return s.ID == id }) {
		f.stored = append(f.stored, crush.Session{ID: id}) // Crush stores what it creates
	}
	return id, nil
}
func (f *fakeCrush) SetCurrentSession(_ context.Context, id string) error {
	f.mu.Lock()
	if err := cmp.Or(f.currentErr, f.currentErrFor[id]); err != nil {
		defer f.mu.Unlock()
		return err
	}
	f.currents = append(f.currents, id)
	hook := f.onCurrent
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return nil
}

func (f *fakeCrush) DeleteSession(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if !slices.ContainsFunc(f.stored, func(s crush.Session) bool { return s.ID == id }) {
		return fmt.Errorf("delete session: %w", crush.ErrNoSession)
	}
	f.deleted = append(f.deleted, id)
	f.callOrder = append(f.callOrder, "delete")
	f.stored = slices.DeleteFunc(f.stored, func(s crush.Session) bool { return s.ID == id })
	return nil
}

func (f *fakeCrush) deletedSessions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakeCrush) Events(context.Context) (<-chan []byte, error) {
	if err := f.failure("events"); err != nil {
		return nil, err
	}
	if f.gone.Load() {
		return nil, errors.New("events: dial unix crush.sock: connect: connection refused")
	}
	if f.stale.Load() {
		return nil, fmt.Errorf("events: GET /workspaces/ws-1/events: %w", crush.ErrNotFound)
	}
	f.down.Store(false)
	f.subscribes.Add(1)
	return f.current(), nil
}

// open is what a fresh workspace open returns: the backend, known to the
// server again.
func (f *fakeCrush) open() *fakeCrush {
	f.workspace.Store(f.generation.Load())
	f.stale.Store(false)
	f.gone.Store(false)
	return f
}

func (f *fakeCrush) current() chan []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.events
}

// ID is the workspace's ID. Reopening it after a restart changes it, as Crush
// gives a workspace it opens afresh a new one.
func (f *fakeCrush) DataDir() string { return f.dataDir }

func (f *fakeCrush) ID() string { return fmt.Sprintf("ws-%d", f.workspace.Load()) }

// restart ends the event stream as a server restart does: the server answers
// but no longer knows the workspace until it is opened again.
func (f *fakeCrush) restart() {
	f.generation.Add(1) // a restarted server opens the workspace afresh
	f.stale.Store(true)
	f.mu.Lock()
	clear(f.pins) // Crush keeps pins and the main agent in memory, so a restart loses them
	f.mainAgent = ""
	f.mu.Unlock()
	f.drop()
}

// kill ends the event stream and leaves nothing answering until the workspace
// is opened again.
func (f *fakeCrush) kill() {
	f.gone.Store(true)
	f.drop()
}

// drop ends the current event stream, as a server that drops a slow client
// does. The server keeps running; the next Events call returns a fresh
// stream.
func (f *fakeCrush) drop() {
	f.down.Store(true) // like a dead server, refuse work until resubscribed
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.events)
	f.events = make(chan []byte, 1024)
}

func (f *fakeCrush) currentSessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.currents)
}

func (f *fakeCrush) currentSessions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.currents...)
}

func (f *fakeCrush) Prompt(_ context.Context, sessionID string, p crush.Prompt) error {
	if f.down.Load() {
		return errors.New("dial unix crush.sock: connect: connection refused")
	}
	if f.beforePrompt != nil {
		f.beforePrompt()
	}
	if f.promptErr != nil {
		return f.promptErr
	}
	// Hold mu while sending so drop cannot close the stream mid-turn.
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, p.Text)
	f.attachments = append(f.attachments, p.Attachments)
	f.runs = append(f.runs, p.RunID)
	f.runSess = sessionID
	for _, data := range withRunID(f.scriptFor(sessionID), sessionID, p.RunID) {
		if isSettledNotice(data) {
			// Crush reports a permission as settled after somebody answered it.
			f.settledNotices = append(f.settledNotices, data)
			continue
		}
		f.events <- data
	}
	return nil
}

// Steer records the message. What Crush then does with it, a test sends as events.
func (f *fakeCrush) Steer(ctx context.Context, _ string, p crush.Prompt) error {
	f.mu.Lock()
	f.steers = append(f.steers, p.Text)
	f.steerFiles = append(f.steerFiles, p.Attachments)
	hook, err := f.onSteer, f.steerErr
	f.mu.Unlock()
	if hook != nil {
		hook(p.Text)
	}
	return cmp.Or(err, ctx.Err())
}

func (f *fakeCrush) steered() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.steers)
}

// withoutSettledNotices is tr without the notifications that say a permission
// was settled. A test that pushes whole stretches of a recording at once would
// otherwise have Crush settle a request the editor has not answered yet.
func (tr trace) withoutSettledNotices() trace {
	var out trace
	for _, data := range tr {
		if !isSettledNotice(data) {
			out = append(out, data)
		}
	}
	return out
}

// isSettledNotice reports whether data is a permission_notification that says
// the request was granted, denied or cancelled.
func isSettledNotice(data []byte) bool {
	if !bytes.Contains(data, []byte(`"type":"permission_notification"`)) {
		return false
	}
	return bytes.Contains(data, []byte(`"granted":true`)) || bytes.Contains(data, []byte(`"denied":true`)) || bytes.Contains(data, []byte(`"cancelled":true`))
}

// lastRunLocked returns the run ID of the latest prompt, or "" before any,
// with mu held.
func (f *fakeCrush) lastRunLocked() string {
	if len(f.runs) == 0 {
		return ""
	}
	return f.runs[len(f.runs)-1]
}

func (f *fakeCrush) Cancel(_ context.Context, sessionID string) error {
	if err := f.failure("cancel"); err != nil {
		return err
	}
	time.Sleep(f.cancelLatency)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, sessionID)
	f.callOrder = append(f.callOrder, "cancel")
	replay := f.onCancel
	if tr, ok := f.onCancelOf[sessionID]; ok {
		replay = tr
	}
	replay = withRunID(replay, sessionID, f.lastRunLocked())
	if f.cancelDelay > 0 {
		// Crush ends the cancelled run a little after it answers.
		events := f.events
		time.AfterFunc(f.cancelDelay, func() {
			for _, data := range replay {
				events <- data
			}
		})
		return nil
	}
	for _, data := range replay {
		f.events <- data
	}
	return nil
}

func (f *fakeCrush) Grant(ctx context.Context, p jsontext.Value, a crush.Action) (bool, error) {
	f.mu.Lock()
	f.grantAttempts = append(f.grantAttempts, a)
	f.mu.Unlock()
	f.grantCalls.Add(1)
	if f.grantBlocks.Load() {
		f.grantBlocked.Add(1)
		select { // a server that stops answering: nothing is recorded, until it is let go
		case <-ctx.Done():
			return false, ctx.Err()
		case <-f.grantRelease:
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants = append(f.grants, grant{p, a})
	f.callOrder = append(f.callOrder, "grant:"+string(a))
	if f.grantErr == nil && !f.grantLost && len(f.settledNotices) > 0 {
		f.events <- f.settledNotices[0] // Crush reports the answer it just took
		f.settledNotices = f.settledNotices[1:]
	}
	return f.grantErr == nil && !f.grantLost, f.grantErr
}

// SessionBusy reports Crush's is_busy for a session: what busy says, else idle.
func (f *fakeCrush) Summarize(ctx context.Context, sessionID string) error {
	if err := f.failure("summarize"); err != nil {
		return err
	}
	f.mu.Lock()
	f.summarized = append(f.summarized, sessionID)
	run := f.onSummarize
	f.mu.Unlock()
	if run != nil {
		return run(ctx, sessionID)
	}
	return nil
}

func (f *fakeCrush) Skills(context.Context) ([]crush.Skill, error) {
	if err := f.failure("skills"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.skills), nil
}

func (f *fakeCrush) ReadSkill(_ context.Context, id string) (crush.SkillContent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.skillContent[id]
	if !ok {
		return crush.SkillContent{}, crush.ErrNotFound
	}
	return c, nil
}

func (f *fakeCrush) MCPPrompts(context.Context) ([]crush.MCPPrompt, error) {
	if err := f.failure("mcp prompts"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.mcpPrompts), nil
}

func (f *fakeCrush) GetMCPPrompt(_ context.Context, clientID, promptID string, args map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpArgs = append(f.mcpArgs, args)
	text, ok := f.mcpExpanded[clientID+":"+promptID]
	if !ok {
		return "", crush.ErrNotFound
	}
	return text, nil
}

func (f *fakeCrush) SessionBusy(_ context.Context, id string) (bool, error) {
	if err := f.failure("busy"); err != nil {
		return false, err
	}
	f.mu.Lock()
	f.busyReads = append(f.busyReads, id)
	hook, busy := f.onBusyRead, f.busy[id]
	f.mu.Unlock()
	if hook != nil {
		return hook(), nil
	}
	return busy, nil
}

// sessionReadIDs are the sessions Session was called for, in order.
func (f *fakeCrush) sessionReadIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sessionReads)
}

// Session returns a stored session, with the parent recorded in parents for a
// subagent's session.
func (f *fakeCrush) Session(_ context.Context, id string) (crush.Session, error) {
	if err := f.failure("session"); err != nil {
		return crush.Session{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionReads = append(f.sessionReads, id)
	for _, s := range f.stored {
		if s.ID == id {
			return s, nil
		}
	}
	if parent, ok := f.parents[id]; ok {
		return crush.Session{ID: id, ParentID: parent}, nil
	}
	return crush.Session{}, fmt.Errorf("get session: %w", crush.ErrNoSession)
}

// answered is one question batch the bridge answered.
type answered struct {
	BatchID string                 `json:"batch_id"`
	Answers []crush.QuestionAnswer `json:"answers"`
}

func (f *fakeCrush) AnswerQuestions(_ context.Context, batchID string, answers []crush.QuestionAnswer) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answered = append(f.answered, answered{batchID, answers})
	for _, data := range withRunID(f.onAnswer, f.runSess, f.lastRunLocked()) {
		f.events <- data
	}
	err := f.answerErr
	f.answerErr = nil
	return err == nil && !f.notResolved, err
}

func (f *fakeCrush) CancelQuestions(_ context.Context, batchID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelledQ = append(f.cancelledQ, batchID)
	for _, data := range withRunID(f.onCancelQ, f.runSess, f.lastRunLocked()) {
		f.events <- data
	}
	return f.cancelErr == nil, f.cancelErr
}

// editor is an in-memory ACP client that records what the agent sends.
type editor struct {
	mu           sync.Mutex
	updates      []acp.SessionUpdate
	sessions     []acp.SessionId // the session of each entry in updates
	metas        []acp.Meta      // the _meta of each entry in updates, as the editor received it
	permMetas    []acp.Meta      // the _meta of each permission request
	onPermission func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionResponse
	// gate, once holdUpdates has set it, stalls every SessionUpdate until it
	// closes or the update's context ends; arrived receives each stalled one.
	gateMu sync.Mutex
	gate   chan struct{}
	// markers are the syncEditor titles the editor waits for, each with the
	// channel to close when its update arrives.
	markerMu sync.Mutex
	markers  map[string]chan struct{}
	arrived  chan struct{}
	elicited atomic.Int32 // elicitation requests received
	// commands are the available_commands_update notifications received, kept
	// apart from updates: the bridge sends them after a session's response, at
	// no fixed point among a turn's updates.
	commands []acp.SessionNotification
	// requested counts the permission requests received, before onPermission runs.
	requested atomic.Int32
	// onElicit answers elicitation requests; without it the editor refuses
	// them, as one that does not support elicitation does. ctx ends when the
	// agent withdraws the request.
	onElicit func(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error)
}

// holdUpdates makes SessionUpdate block until the returned release is called
// or the update's context ends, as an editor that is slow to take updates
// does. A held update delays the editor's handling of every later update,
// which the ACP library queues in order; the bridge's sends do not block. The
// client SDK closes the connection past 1024 queued notifications, so a long
// replay under a held gate fails with a disconnect. arrived receives once for
// each update that reaches the gate.
func (e *editor) holdUpdates() (release func(), arrived <-chan struct{}) {
	e.gateMu.Lock()
	defer e.gateMu.Unlock()
	gate, ch := make(chan struct{}), make(chan struct{}, 64)
	e.gate, e.arrived = gate, ch
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }, ch
}

// expectMarker returns a channel that closes when the editor receives the
// session_info_update that carries title.
func (e *editor) expectMarker(title string) <-chan struct{} {
	e.markerMu.Lock()
	defer e.markerMu.Unlock()
	if e.markers == nil {
		e.markers = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	e.markers[title] = ch
	return ch
}

// takeMarker reports whether u is a syncEditor marker, which it removes from
// the editor's record, and releases whoever waits for it.
func (e *editor) takeMarker(u acp.SessionUpdate) bool {
	if u.SessionInfoUpdate == nil {
		return false
	}
	raw, err := json.Marshal(u.SessionInfoUpdate)
	if err != nil || !strings.Contains(string(raw), syncMarker) {
		return false
	}
	e.markerMu.Lock()
	defer e.markerMu.Unlock()
	for title, ch := range e.markers {
		if strings.Contains(string(raw), title) {
			delete(e.markers, title)
			close(ch)
		}
	}
	return true
}

func (e *editor) waitAtGate(ctx context.Context) {
	e.gateMu.Lock()
	gate, arrived := e.gate, e.arrived
	e.gateMu.Unlock()
	if gate == nil {
		return
	}
	select {
	case arrived <- struct{}{}:
	default:
	}
	select {
	case <-gate:
	case <-ctx.Done():
	}
}

func (e *editor) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	if n.Update.AvailableCommandsUpdate != nil {
		// Not held: the gate is about a turn's updates, and start waits for these.
		e.mu.Lock()
		defer e.mu.Unlock()
		e.commands = append(e.commands, n)
		return nil
	}
	e.waitAtGate(ctx)
	if e.takeMarker(n.Update) {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.updates = append(e.updates, n.Update)
	e.sessions = append(e.sessions, n.SessionId)
	e.metas = append(e.metas, n.Meta)
	return nil
}

func (e *editor) RequestPermission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	e.requested.Add(1)
	e.mu.Lock()
	e.permMetas = append(e.permMetas, r.Meta)
	e.mu.Unlock()
	if e.onPermission == nil {
		return acp.RequestPermissionResponse{}, errors.New("unexpected permission request")
	}
	return e.onPermission(ctx, r), nil
}

// commandsOf returns the commands last advertised to the session, and whether
// any were.
func (e *editor) commandsOf(sid acp.SessionId) ([]acp.AvailableCommand, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, n := range slices.Backward(e.commands) {
		if n.SessionId == sid {
			return n.Update.AvailableCommandsUpdate.AvailableCommands, true
		}
	}
	return nil, false
}

// commandUpdates is how many available_commands_update notifications arrived.
func (e *editor) commandUpdates() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.commands)
}

func (e *editor) snapshot() []acp.SessionUpdate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]acp.SessionUpdate(nil), e.updates...)
}

var errNoFS = errors.New("editor does not offer this capability")

func (*editor) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, errNoFS
}
func (*editor) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, errNoFS
}
func (*editor) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, errNoFS
}
func (*editor) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, errNoFS
}
func (*editor) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, errNoFS
}
func (*editor) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, errNoFS
}
func (*editor) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, errNoFS
}

func (e *editor) CreateElicitation(ctx context.Context, r acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	e.elicited.Add(1)
	if e.onElicit != nil {
		return e.onElicit(ctx, r)
	}
	return acp.CreateElicitationResponse{}, errNoFS
}
func (*editor) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return errNoFS
}

// connect serves the bridge with a single backend for every directory.
func connect(t *testing.T, backend bridge.Backend, ed *editor, opts ...bridge.Option) *acp.ClientSideConnection {
	t.Helper()
	return connectWith(t, func(context.Context, string) (bridge.Backend, error) {
		if f, ok := backend.(*fakeCrush); ok {
			return f.open(), nil
		}
		return backend, nil
	}, ed, opts...)
}

// connectWith serves the bridge over in-memory pipes and returns the editor's
// view of the connection.
func connectWith(t *testing.T, open bridge.Opener, ed *editor, opts ...bridge.Option) *acp.ClientSideConnection {
	t.Helper()
	return serveWith(t, open, ed, opts...).conn
}

// served is a running bridge whose end the test controls.
type served struct {
	conn   *acp.ClientSideConnection
	cancel context.CancelFunc // ends Serve as a signal does
	input  *io.PipeWriter     // the bridge's stdin
	done   chan struct{}      // closed when Serve returns
}

// serveWith serves the bridge over in-memory pipes until the test ends.
func serveWith(t *testing.T, open bridge.Opener, ed *editor, opts ...bridge.Option) *served {
	t.Helper()
	return serveRewritten(t, open, ed, nil, opts...)
}

// lineRewriter passes each newline-terminated message the editor writes
// through rewrite, so a test can put on the wire what the SDK would not send.
type lineRewriter struct {
	w       io.Writer
	rewrite func([]byte) []byte
	buf     []byte
}

func (l *lineRewriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := l.rewrite(append([]byte(nil), l.buf[:i+1]...))
		l.buf = l.buf[i+1:]
		if _, err := l.w.Write(line); err != nil {
			return 0, err
		}
	}
}

// serveRewritten is serveWith with the editor's output passed through rewrite
// when it is set.
func serveRewritten(t *testing.T, open bridge.Opener, ed *editor, rewrite func([]byte) []byte, opts ...bridge.Option) *served {
	t.Helper()
	return serveIn(t, t.Context(), open, ed, rewrite, opts...)
}

// serveIn is serveRewritten with the serve context's parent chosen by the test,
// such as one that carries a diagnostic logger.
func serveIn(t *testing.T, base context.Context, open bridge.Opener, ed *editor, rewrite func([]byte) []byte, opts ...bridge.Option) *served {
	t.Helper()

	ctx, cancel := context.WithCancel(base)
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()

	opts = append([]bridge.Option{bridge.WithTiming(shortTiming)}, opts...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Serve(ctx, open, toAgentR, toEditorW, opts...)
	}()
	t.Cleanup(func() {
		cancel()
		_ = toAgentW.Close()
		_ = toEditorW.Close()
		<-done
	})

	var editorOut io.Writer = toAgentW
	if rewrite != nil {
		editorOut = &lineRewriter{w: toAgentW, rewrite: rewrite}
	}
	conn := acp.NewClientSideConnection(ed, editorOut, toEditorR)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	editors.Store(conn, ed)
	t.Cleanup(func() { editors.Delete(conn) })
	return &served{conn: conn, cancel: cancel, input: toAgentW, done: done}
}

// disconnect closes the bridge's stdin, as an editor that exits does, and
// waits for Serve to return.
func (s *served) disconnect(t *testing.T) {
	t.Helper()
	require.NoError(t, s.input.Close())
	s.wait(t)
}

// stop cancels Serve's context, as SIGTERM does, and waits for it to return.
func (s *served) stop(t *testing.T) {
	t.Helper()
	s.cancel()
	s.wait(t)
}

func (s *served) wait(t *testing.T) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Serve did not return")
	}
}

// start initialises the connection and creates a session.
func start(t *testing.T, conn *acp.ClientSideConnection) acp.SessionId {
	t.Helper()

	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)
	sid := newSession(t, conn, "/work/proj")
	awaitCommands(t, conn, sid)
	return sid
}

// editors maps each test connection to its editor, so a helper given only the
// connection can read what the editor received.
var editors sync.Map // *acp.ClientSideConnection → *editor

// awaitCommands waits until the session's commands, sent after its response,
// have reached the editor, so they precede what the test does next.
func awaitCommands(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId) {
	t.Helper()
	v, ok := editors.Load(conn)
	if !ok {
		return
	}
	ed, _ := v.(*editor)
	require.Eventually(t, func() bool { _, ok := ed.commandsOf(sid); return ok }, 3*time.Second, time.Millisecond,
		"the session's commands never arrived")
}

func newSession(t *testing.T, conn *acp.ClientSideConnection, cwd string) acp.SessionId {
	t.Helper()

	sess, err := conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	return sess.SessionId
}

func prompt(t *testing.T, conn *acp.ClientSideConnection, sid acp.SessionId, text string) acp.PromptResponse {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
	require.NoError(t, err)
	return resp
}

func TestPromptStreamsAssistantTextAndEndsTurn(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	resp := prompt(t, conn, sid, "explain TCP")

	require.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
	require.Equal(t, []string{"explain TCP"}, backend.prompts)

	var text strings.Builder
	for _, u := range ed.snapshot() {
		if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
			text.WriteString(u.AgentMessageChunk.Content.Text.Text)
		}
	}
	require.Greater(t, text.Len(), 1000, "the recorded reply is over 2000 characters")
}

func TestToolCallIsReportedWithKindAndCompletion(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "run it")

	var started *acp.SessionUpdateToolCall
	var finished *acp.SessionToolCallUpdate
	for _, u := range ed.snapshot() {
		if u.ToolCall != nil {
			started = u.ToolCall
		}
		if u.ToolCallUpdate != nil {
			if status, ok := u.ToolCallUpdate.Status.Value(); ok && status == acp.ToolCallStatusCompleted {
				finished = u.ToolCallUpdate
			}
		}
	}
	require.NotNil(t, started, "no tool call reported")
	require.Equal(t, acp.ToolKindExecute, started.Kind)
	require.NotNil(t, finished, "no completed update reported")
	require.Equal(t, started.ToolCallId, finished.ToolCallId)
}

// allow answers every permission request by picking the allow-once option.
func allow(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	for _, o := range r.Options {
		if o.Kind == acp.PermissionOptionKindAllowOnce {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(o.OptionId)}
		}
	}
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
}

// choose answers a permission request by picking the option of the given kind.
func choose(kind acp.PermissionOptionKind) func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionResponse {
	return func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		for _, o := range r.Options {
			if o.Kind == kind {
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(o.OptionId)}
			}
		}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}
}

func TestPermissionDecisionIsRelayedToCrush(t *testing.T) {
	t.Parallel()
	cancelled := func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}
	tests := []struct {
		name   string
		answer func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionResponse
		want   crush.Action
	}{
		{"allow once", choose(acp.PermissionOptionKindAllowOnce), crush.Allow},
		{"allow always", choose(acp.PermissionOptionKindAllowAlways), crush.AllowForSession},
		{"reject", choose(acp.PermissionOptionKindRejectOnce), crush.Deny},
		{"dismissed prompt", cancelled, crush.Deny},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := loadTrace(t, "bash-permission.sse")
			backend := newFakeCrush(tr.sessionID(t), tr)
			var asked acp.RequestPermissionRequest
			ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
				asked = r
				return tc.answer(ctx, r)
			}}
			conn := connect(t, backend, ed)
			sid := start(t, conn)

			prompt(t, conn, sid, "run it")

			require.Eventually(t, func() bool {
				backend.mu.Lock()
				defer backend.mu.Unlock()
				return len(backend.grants) == 1
			}, 2*time.Second, 10*time.Millisecond)

			backend.mu.Lock()
			g := backend.grants[0]
			backend.mu.Unlock()
			require.Equal(t, tc.want, g.Action)

			var raw struct {
				ID         string `json:"id"`
				ToolCallID string `json:"tool_call_id"`
			}
			require.NoError(t, json.Unmarshal(g.Permission, &raw))
			require.NotEmpty(t, raw.ID, "the original permission request must be echoed back")
			require.Equal(t, raw.ToolCallID, string(asked.ToolCall.ToolCallId))
			require.Equal(t, sid, asked.SessionId)
		})
	}
}

// cancelledTurn splits the trace's cancelled turn into the events before the
// cancel and the final message update that reports it.
//
// The run_complete Crush sends on a cancel, which comes just before that
// update, is part of what the cancel produces.
func (tr trace) cancelledTurn(t *testing.T) (before, atCancel trace) {
	t.Helper()
	start := len(tr.firstTurn(t, "end_turn"))
	for i := start; i < len(tr); i++ {
		d := string(tr[i])
		if strings.Contains(d, `"role":"assistant"`) && strings.Contains(d, `"reason":"canceled"`) {
			cut := i
			if c := tr.runComplete(t, start); c != -1 && c < i {
				cut = c
			}
			return tr[start:cut], tr[cut : i+1]
		}
	}
	require.FailNow(t, "trace has no cancelled turn")
	return nil, nil
}

func TestCancelStopsTurnAndReportsCancelled(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	before, atCancel := tr.cancelledTurn(t)
	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onCancel = atCancel
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	type outcome struct {
		resp acp.PromptResponse
		err  error
	}
	result := make(chan outcome, 1)
	go func() {
		resp, err := conn.Prompt(t.Context(), acp.PromptRequest{
			SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("write an essay")},
		})
		result <- outcome{resp, err}
	}()
	require.Eventually(t, func() bool { return len(ed.snapshot()) > 0 }, 2*time.Second, 10*time.Millisecond,
		"the turn must be streaming before it is cancelled")
	select {
	case <-result:
		require.FailNow(t, "prompt returned before cancel")
	default:
	}

	require.NoError(t, conn.Cancel(t.Context(), acp.CancelNotification{SessionId: sid}))

	select {
	case got := <-result:
		require.NoError(t, got.err)
		require.Equal(t, acp.StopReasonCancelled, got.resp.StopReason)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "prompt did not return after cancel")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	require.Equal(t, []string{string(sid)}, backend.cancels)
}

// A turn started by another client (the TUI) ends while this editor has no
// prompt in flight. That end must not complete the editor's next prompt.
func TestEarlierTurnByAnotherClientDoesNotEndNextPrompt(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	before, atCancel := tr.cancelledTurn(t)
	backend := newFakeCrush(tr.sessionID(t), before)
	backend.onCancel = atCancel
	ed := &editor{}
	var processed eventCounter
	conn := connect(t, backend, ed, processed.option())
	sid := start(t, conn)

	// Another client's turn runs to completion.
	turn := tr.firstTurn(t, "end_turn")
	caughtUp := processed.next(len(turn))
	for _, data := range turn {
		backend.events <- data
	}
	caughtUp(t)

	result := make(chan acp.PromptResponse, 1)
	go func() {
		resp, _ := conn.Prompt(t.Context(), acp.PromptRequest{
			SessionId: sid, Prompt: []acp.ContentBlock{acp.TextBlock("next")},
		})
		result <- resp
	}()

	select {
	case resp := <-result:
		require.FailNowf(t, "early return", "prompt returned %q before its own turn ended", resp.StopReason)
	case <-time.After(300 * time.Millisecond):
	}
}

const tcpPrompt = "Write a 300 word explanation of how TCP congestion control works. No tools."

func userChunks(ed *editor) []string {
	var out []string
	for _, u := range ed.snapshot() {
		if u.UserMessageChunk != nil && u.UserMessageChunk.Content.Text != nil {
			out = append(out, u.UserMessageChunk.Content.Text.Text)
		}
	}
	return out
}

func TestUserMessageFromAnotherClientIsForwarded(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), nil)
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)

	// The TUI user types a prompt; the editor sent nothing.
	for _, data := range tr.firstTurn(t, "end_turn") {
		backend.events <- data
	}

	require.Eventually(t, func() bool { return len(userChunks(ed)) > 0 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{tcpPrompt}, userChunks(ed))
}

func TestEditorsOwnPromptIsNotEchoedBack(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	ed := &editor{}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, tcpPrompt)

	require.Empty(t, userChunks(ed), "the editor already shows what the user typed")
}

// toolDetails returns the most recent title, raw input and locations the
// editor received for a tool call.
func toolDetails(ed *editor, id acp.ToolCallId) (title string, rawInput string, locs []acp.ToolCallLocation) {
	for _, u := range ed.snapshot() {
		upd := u.ToolCallUpdate
		if upd == nil || upd.ToolCallId != id {
			continue
		}
		if v, ok := upd.Title.Value(); ok {
			title = v
		}
		if v, ok := upd.RawInput.Value(); ok {
			rawInput = string(v)
		}
		if v, ok := upd.Locations.Value(); ok {
			locs = v
		}
	}
	return title, rawInput, locs
}

func TestBashCallShowsCrushsDescriptionAndInput(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "run it")

	var id acp.ToolCallId
	for _, u := range ed.snapshot() {
		if u.ToolCall != nil {
			id = u.ToolCall.ToolCallId
		}
	}
	require.NotEmpty(t, id)
	title, raw, _ := toolDetails(ed, id)
	require.Equal(t, "Write hello to out.txt", title)
	require.JSONEq(t,
		`{"command":"echo hello > out.txt","description":"Write hello to out.txt"}`, raw)
}

func TestFileToolCallPointsAtTheFile(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	ed := &editor{}
	conn := connect(t, backend, ed)
	start(t, conn)

	input, err := json.Marshal(map[string]any{"file_path": "/work/proj/main.go"})
	require.NoError(t, err)
	event, err := json.Marshal(map[string]any{
		"type": "message",
		"payload": map[string]any{"type": "updated", "payload": map[string]any{
			"id": "m1", "role": "assistant", "session_id": "sess-1",
			"parts": []any{map[string]any{"type": "tool_call", "data": map[string]any{
				"id": "c1", "name": "view", "input": string(input), "finished": true,
			}}},
		}},
	})
	require.NoError(t, err)
	backend.events <- event

	require.Eventually(t, func() bool {
		title, _, _ := toolDetails(ed, "c1")
		return title != ""
	}, 2*time.Second, 10*time.Millisecond)
	title, _, locs := toolDetails(ed, "c1")
	require.Equal(t, "View /work/proj/main.go", title)
	require.Equal(t, []acp.ToolCallLocation{{Path: "/work/proj/main.go"}}, locs)
}

func TestEachSessionOpensCrushInItsOwnDirectory(t *testing.T) {
	t.Parallel()
	backends := map[string]*fakeCrush{
		"/work/a": newFakeCrush("sess-a", nil),
		"/work/b": newFakeCrush("sess-b", nil),
	}
	var mu sync.Mutex
	var opened []string
	open := func(_ context.Context, cwd string) (bridge.Backend, error) {
		mu.Lock()
		defer mu.Unlock()
		opened = append(opened, cwd)
		b, ok := backends[cwd]
		if !ok {
			return nil, fmt.Errorf("unexpected directory %q", cwd)
		}
		return b, nil
	}
	conn := connectWith(t, open, &editor{})
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)

	sidA := newSession(t, conn, "/work/a")
	sidB := newSession(t, conn, "/work/b")
	require.Equal(t, acp.SessionId("sess-a"), sidA)
	require.Equal(t, acp.SessionId("sess-b"), sidB)

	// A prompt reaches the workspace of its own session only.
	go func() {
		_, _ = conn.Prompt(t.Context(), acp.PromptRequest{SessionId: sidB, Prompt: []acp.ContentBlock{acp.TextBlock("hi")}})
	}()
	require.Eventually(t, func() bool {
		backends["/work/b"].mu.Lock()
		defer backends["/work/b"].mu.Unlock()
		return len(backends["/work/b"].prompts) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Empty(t, backends["/work/a"].prompts)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"/work/a", "/work/b"}, opened)
}

func TestSessionsInOneDirectoryShareAWorkspace(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("", nil)
	backend.ids = []string{"sess-1", "sess-2"}
	var mu sync.Mutex
	var opened int
	open := func(context.Context, string) (bridge.Backend, error) {
		mu.Lock()
		defer mu.Unlock()
		opened++
		return backend, nil
	}
	conn := connectWith(t, open, &editor{})
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)

	newSession(t, conn, "/work/a")
	newSession(t, conn, "/work/a")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, opened, "one workspace and one event stream per directory")
}

// logCapture collects structured log output from the bridge.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) logger() *slog.Logger {
	return diag.NewLogger(c, slog.LevelDebug)
}

// find returns the first record with the given message, or nil.
func (c *logCapture) find(t *testing.T, msg string) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for line := range bytes.Lines(c.buf.Bytes()) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal(line, &rec))
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

// records returns every record captured so far.
func (c *logCapture) records(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for line := range bytes.Lines(c.buf.Bytes()) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal(line, &rec))
		out = append(out, rec)
	}
	return out
}

// count is how many records carry the message.
func (c *logCapture) count(t *testing.T, msg string) int {
	t.Helper()
	n := 0
	for _, rec := range c.records(t) {
		if rec["msg"] == msg {
			n++
		}
	}
	return n
}

func (c *logCapture) await(t *testing.T, msg string) map[string]any {
	t.Helper()
	var rec map[string]any
	require.Eventually(t, func() bool {
		rec = c.find(t, msg)
		return rec != nil
	}, 2*time.Second, 10*time.Millisecond, "no log record %q", msg)
	return rec
}

func TestMalformedCrushEventIsLoggedAndSkipped(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), nil)
	logs := &logCapture{}
	ed := &editor{}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	start(t, conn)

	backend.events <- []byte(`{this is not json`)
	for _, data := range tr.firstTurn(t, "end_turn") {
		backend.events <- data
	}

	rec := logs.await(t, "crush event not translated")
	require.Equal(t, "WARN", rec["level"])
	require.NotEmpty(t, rec["error"])
	require.Eventually(t, func() bool { return len(ed.snapshot()) > 0 }, 2*time.Second, 10*time.Millisecond,
		"events after the bad one must still be delivered")
}

func TestFailedPermissionGrantIsLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	backend.grantErr = errors.New("permission already resolved")
	logs := &logCapture{}
	ed := &editor{onPermission: allow}
	conn := connect(t, backend, ed, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, "run it")

	rec := logs.await(t, "permission grant failed")
	require.Equal(t, "WARN", rec["level"])
	require.Equal(t, "allow", rec["action"])
	require.Equal(t, "bash", rec["tool"])
	require.Contains(t, rec["error"], "already resolved")
}

func TestSessionAndPromptLifecycleAreLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, tcpPrompt)

	created := logs.await(t, "session created")
	require.Equal(t, "INFO", created["level"])
	require.Equal(t, string(sid), created["session_id"])
	require.Equal(t, "/work/proj", created["cwd"])

	begun := logs.await(t, "prompt started")
	require.NotContains(t, begun, "session_id", "the acp.in span start carries the session")

	// The outcome and duration are on the prompt span's end record; see
	// TestPromptEndRecordCarriesTheModelThatRanTheTurn.
	for _, rec := range logs.records(t) {
		require.NotEqual(t, "prompt finished", rec["msg"])
		if rec["msg"] != "span.end" {
			require.NotContains(t, rec, "duration", "record %v", rec["msg"])
			require.NotContains(t, rec, "duration_ms", "record %v", rec["msg"])
		}
	}
}

func TestPromptRecordsDoNotRepeatTheSessionID(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "long-text-cancel.sse")
	backend := newFakeCrush(tr.sessionID(t), tr.firstTurn(t, "end_turn"))
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, tcpPrompt)

	logs.await(t, "prompt started")
	for _, rec := range logs.records(t) {
		if msg, _ := rec["msg"].(string); strings.HasPrefix(msg, "prompt ") {
			require.NotContains(t, rec, "session_id", "record %q", msg)
		}
	}
}

func TestPermissionDecisionIsLogged(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	logs := &logCapture{}
	conn := connect(t, backend, &editor{onPermission: choose(acp.PermissionOptionKindRejectOnce)},
		bridge.WithLogger(logs.logger()))
	sid := start(t, conn)

	prompt(t, conn, sid, "run it")

	rec := logs.await(t, "permission decided")
	require.Equal(t, "INFO", rec["level"])
	require.Equal(t, "deny", rec["action"])
	require.Equal(t, "bash", rec["tool"])
	require.Equal(t, string(sid), rec["session_id"])
}

func TestEndOfTheCrushEventStreamIsLogged(t *testing.T) {
	t.Parallel()
	backend := newFakeCrush("sess-1", nil)
	logs := &logCapture{}
	conn := connect(t, backend, &editor{}, bridge.WithLogger(logs.logger()))
	start(t, conn)

	backend.drop()

	rec := logs.await(t, "crush event stream closed")
	require.Equal(t, "WARN", rec["level"])
	require.Equal(t, "/work/proj", rec["cwd"])
}

func TestPermissionRequestShowsTheCommandToBeRun(t *testing.T) {
	t.Parallel()
	tr := loadTrace(t, "bash-permission.sse")
	backend := newFakeCrush(tr.sessionID(t), tr)
	requests := make(chan acp.RequestPermissionRequest, 1)
	ed := &editor{onPermission: func(ctx context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		requests <- r
		return allow(ctx, r)
	}}
	conn := connect(t, backend, ed)
	sid := start(t, conn)

	prompt(t, conn, sid, "run it")

	var asked acp.RequestPermissionRequest
	select {
	case asked = <-requests:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the editor was never asked for permission")
	}
	raw, ok := asked.ToolCall.RawInput.Value()
	require.True(t, ok, "the request must say what will run")
	require.JSONEq(t, `{
		"description": "Write hello to out.txt", "command": "echo hello > out.txt",
		"working_dir": "", "run_in_background": false, "auto_background_after": 0
	}`, string(raw))
	status, ok := asked.ToolCall.Status.Value()
	require.True(t, ok)
	require.Equal(t, acp.ToolCallStatusPending, status)
	content, ok := asked.ToolCall.Content.Value()
	require.True(t, ok)
	require.Len(t, content, 1)
	require.Equal(t, "echo hello > out.txt", content[0].Content.Content.Text.Text)
}

func TestACPLibraryDiagnosticsUseTheStructuredLogger(t *testing.T) {
	t.Parallel()
	logs := &logCapture{}
	toAgentR, toAgentW := io.Pipe()
	toEditorR, toEditorW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Serve(t.Context(), func(context.Context, string) (bridge.Backend, error) {
			return newFakeCrush("sess-1", nil), nil
		}, toAgentR, toEditorW, bridge.WithLogger(logs.logger()))
	}()
	conn := acp.NewClientSideConnection(&editor{}, toAgentW, toEditorR)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	_, err := conn.Initialize(t.Context(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)

	require.NoError(t, toAgentW.Close()) // the editor goes away

	rec := logs.await(t, "connection closed")
	require.Equal(t, "INFO", rec["level"])
	<-done
	_ = toEditorW.Close()
}

// feedEvent parses one event and feeds it to tr, as the bridge does.
func feedEvent(tr *translate.Translator, data []byte) ([]translate.Update, error) {
	var p crushevent.Parser
	ev, err := p.Parse(data)
	if err != nil {
		return nil, err
	}
	return tr.Feed(&ev)
}
