package subagent_test

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/subagent"
)

// quiet is ADR 15's quiet period, in seconds: the held work must look
// finished for this long before the REST check.
const quiet = 0.4

// promptAt is a prompt the recorder sent, and the run ID it carried.
type promptAt struct {
	at    float64
	runID string
}

// pollAt is one REST is_busy answer the recorder read.
type pollAt struct {
	at   float64
	sid  string
	busy bool
}

// recording is a spike trace with the recorder's timings.
type recording struct {
	events  [][]byte
	times   []float64 // by event index; NaN when the trace has no timings
	prompts []promptAt
	polls   []pollAt
	root    string
}

func loadRecording(t *testing.T, name string) recording {
	t.Helper()
	dir := filepath.Join("..", "..", "testdata", "subagents")
	var rec recording
	for line := range lines(t, filepath.Join(dir, name)) {
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			rec.events = append(rec.events, []byte(strings.TrimSpace(data)))
		}
	}
	rec.times = make([]float64, len(rec.events))
	for i := range rec.times {
		rec.times[i] = math.NaN()
	}
	if _, err := os.Stat(filepath.Join(dir, name+".times")); err == nil {
		for line := range lines(t, filepath.Join(dir, name+".times")) {
			rec.readTiming(line)
		}
	}
	if rec.root == "" {
		rec.root = firstRoot(t, rec.events)
	}
	return rec
}

// lines returns the lines of a file.
func lines(t *testing.T, path string) func(func(string) bool) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	return func(yield func(string) bool) {
		for sc.Scan() {
			if !yield(sc.Text()) {
				return
			}
		}
		require.NoError(t, sc.Err())
	}
}

// readTiming reads one row of a .times file: the receive time of an event,
// or the recorder's root, prompts and REST polls.
func (r *recording) readTiming(line string) {
	cols := strings.Split(line, "\t")
	if len(cols) < 4 {
		return
	}
	at, err := strconv.ParseFloat(strings.TrimSpace(cols[0]), 64)
	if err != nil {
		return
	}
	if n, err := strconv.Atoi(cols[1]); err == nil && n >= 1 && n <= len(r.times) {
		r.times[n-1] = at
		return
	}
	switch {
	case cols[2] == "root" && r.root == "":
		r.root = cols[4]
	case cols[2] == "prompt" && len(cols) > 5:
		runID := ""
		if rest, ok := strings.CutPrefix(cols[5], "run_id="); ok {
			runID, _, _ = strings.Cut(rest, " ")
			if runID == "-" {
				runID = ""
			}
		}
		r.prompts = append(r.prompts, promptAt{at, runID})
	case cols[2] == "poll" && cols[3] == "busy" && len(cols) > 5:
		r.polls = append(r.polls, pollAt{at, cols[4], cols[5] == "True"})
	}
}

// firstRoot is the first session the trace created with no parent.
func firstRoot(t *testing.T, events [][]byte) string {
	t.Helper()
	for _, data := range events {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				Payload struct {
					ID     string `json:"id"`
					Parent string `json:"parent_session_id"`
				} `json:"payload"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(data, &ev))
		if ev.Type == "session" && ev.Payload.Payload.Parent == "" && ev.Payload.Payload.ID != "" {
			return ev.Payload.Payload.ID
		}
	}
	require.FailNow(t, "trace has no root session")
	return ""
}

// busyAt is the last is_busy the recorder polled for sid at or before at.
func (r *recording) busyAt(sid string, at float64) bool {
	busy := false
	for _, p := range r.polls {
		if p.sid == sid && p.at <= at {
			busy = p.busy
		}
	}
	return busy
}

// runCompleteOf reads the session and run ID of a run_complete event.
func runCompleteOf(data []byte) (sid, runID string, ok bool) {
	var ev struct {
		Type    string `json:"type"`
		Payload struct {
			Payload struct {
				SessionID string `json:"session_id"`
				RunID     string `json:"run_id"`
			} `json:"payload"`
		} `json:"payload"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type != "run_complete" {
		return "", "", false
	}
	return ev.Payload.Payload.SessionID, ev.Payload.Payload.RunID, true
}

// replayed is how one held prompt of a replay ended.
type replayed struct {
	prompt int    // 1-based
	how    string // "idle", "handed off" or "unsettled"
	event  int    // for idle: the event after which the work looked finished
	checks int    // REST checks that found work still running
}

func (o replayed) String() string {
	if o.how == "idle" {
		return fmt.Sprintf("%d idle %d", o.prompt, o.event)
	}
	return fmt.Sprintf("%d %s", o.prompt, o.how)
}

// replayer applies ADR 15's idle rule to a recording as the bridge does: the
// prompt's own run has ended, the tracker shows the work finished, and it has
// stayed so, with no change to the hold's work, for the quiet period; then
// REST is_busy, answered from the recorder's polls, re-arms the period while
// any held session is busy.
type replayer struct {
	rec     recording
	tracker *subagent.Tracker
	hold    *subagent.Hold
	runID   string
	ownDone bool
	out     []replayed
	prompt  int

	pending bool    // the work looks finished and the quiet period runs
	since   float64 // when the quiet period started
	event   int     // the event after which the work first looked finished
	checks  int
}

func (r *replayer) begin(runID string) {
	r.prompt++
	r.hold, r.runID, r.ownDone, r.pending, r.checks = r.tracker.Begin(r.rec.root), runID, false, false, 0
}

func (r *replayer) end(how string) {
	r.out = append(r.out, replayed{prompt: r.prompt, how: how, event: r.event, checks: r.checks})
	r.tracker.End(r.hold)
	r.hold = nil
}

// feed observes event i and re-evaluates the hold.
func (r *replayer) feed(i int, at float64) {
	data := r.rec.events[i]
	roots := observe(r.tracker, data)
	if sid, runID, ok := runCompleteOf(data); ok && sid == r.rec.root && runID == r.runID {
		r.ownDone = true
	}
	if r.hold == nil {
		return
	}
	idle, _ := r.tracker.Idle(r.hold)
	switch {
	case !r.ownDone || !idle:
		r.pending = false
	case !r.pending:
		r.pending, r.since, r.event = true, at, i+1
	case len(roots) > 0:
		r.since = at // a change to the hold's work restarts the quiet period
	}
}

// wait lets the quiet period run until next, the time of the next event.
func (r *replayer) wait(next float64) {
	for r.hold != nil && r.pending && r.since+quiet <= next {
		check := r.since + quiet
		busy := false
		for _, sid := range r.tracker.Sessions(r.hold) {
			busy = busy || r.rec.busyAt(sid, check)
		}
		if !busy {
			r.end("idle")
			return
		}
		r.checks++
		r.since = check
	}
}

func replay(t *testing.T, rec recording) []replayed {
	t.Helper()
	r := &replayer{rec: rec, tracker: subagent.NewTracker(subagent.NewTree())}
	first := ""
	if len(rec.prompts) > 0 {
		first = rec.prompts[0].runID
	}
	r.begin(first)
	next := 1
	for i := range rec.events {
		at := rec.times[i]
		// A later prompt with a run ID is a second session/prompt on the held
		// session: it answers the held prompt and is held in turn. One with
		// none was sent before #119 and is replayed as another client's.
		for next < len(rec.prompts) && rec.prompts[next].runID != "" && !math.IsNaN(at) && rec.prompts[next].at <= at {
			if r.hold != nil {
				r.end("handed off")
			}
			r.begin(rec.prompts[next].runID)
			next++
		}
		r.feed(i, at)
		switch {
		case math.IsNaN(at) && i+1 < len(rec.events):
			continue // no timings: the quiet period runs only after the last event
		case math.IsNaN(at):
			r.since = math.Inf(-1)
			r.wait(math.Inf(1))
		case i+1 < len(rec.events):
			r.wait(rec.times[i+1])
		default:
			r.wait(math.Inf(1))
		}
	}
	if r.hold != nil {
		_, why := r.tracker.Idle(r.hold)
		t.Logf("prompt %d unsettled: own run ended %v; %s", r.prompt, r.ownDone, why)
		r.end("unsettled")
	}
	return r.out
}

// Every recorded trace that dispatches, backgrounds or reopens a subagent,
// replayed with the recorder's timings and REST polls, ends its hold at the
// end of the work its prompt started (08 Q11, the v2 replay table), plus
// controls that start no held child.
func TestReplayedTracesSettleAtTheEndOfTheirWork(t *testing.T) {
	cases := []struct {
		trace string
		want  []string // "<prompt> idle <event>", "<prompt> handed off" or "<prompt> unsettled"
		why   string
	}{
		{"dispatch-write.sse", []string{"1 idle 63"}, "the report turn's run_complete"},
		{"two-children.sse", []string{"1 idle 70"}, "after the second report, queued behind the first report turn (Q1)"},
		{"child-denied.sse", []string{"1 idle 38"}, "the report turn after a denied child (Q3)"},
		{"agent-stop.sse", []string{"1 idle 53"}, "the Stopped report paid the debt; the turn that stopped it ended"},
		{"child-cancelled.sse", []string{"1 idle 31"}, "the Stopped report, which starts no turn (Q3)"},
		{"nested.sse", []string{"1 idle 31"}, "the report turn's run_complete"},
		{"collide-report-turn.sse", []string{"1 idle 51"}, "the queued user turn runs inside the hold (no run_id)"},
		{"parent-cancelled.sse", []string{"1 idle 58"}, "the child outlived the parent's cancel and reported (Q4)"},
		{"parent-then-child-cancelled.sse", []string{"1 idle 36"}, "the cancelled child's Stopped report (Q4)"},
		{"child-error-provider.sse", []string{"1 idle 28"}, "the own run's run_complete, after the failed child's report turn (Q3)"},
		{"fetch-background.sse", []string{"1 idle 52"}, "the fetch child ends at its finish, with no run_complete (Q1)"},
		{"grandchild-fetch.sse", []string{"1 idle 73"}, "the child woken by its grandchild's report owes nothing (Q2)"},
		{"agent-send.sse", []string{"1 idle 48"}, "agent_send reopened the child, which reported again (Q1)"},
		{"model-gemini-3-flash-preview-two-children.sse", []string{"1 idle 73"}, "the second report folded into the first report turn (Q2)"},
		{"model-gemini-4-neon-two-children.sse", []string{"1 idle 81"}, "the second report queued (Q2)"},
		{"collide-child-running.sse", []string{"1 handed off", "2 idle 31"}, "the second prompt's own run_complete (Q6)"},
		{"collide-report-fold.sse", []string{"1 idle 53"}, "the user's prompt folded into the report turn (Q6)"},
		{"collide-report-turn-runid.sse", []string{"1 handed off", "2 idle 54"}, "the second prompt's own run_complete (Q6)"},
		{"collide-report-fold-runid.sse", []string{"1 handed off", "2 idle 57"}, "the second prompt's own run_complete (Q6)"},
		{"child-permission-unanswered.sse", []string{"1 unsettled"}, "the child waits on a permission for the whole trace (Q5)"},
		{"main-background-bash-report.sse", []string{"1 idle 19"}, "a background job's report is not held for (Q7)"},
		{"main-headless-agent.sse", []string{"1 idle 44"}, "an inline child owes no report (Q7)"},
		{"child-error.sse", []string{"1 idle 16"}, "the dispatch was refused, so no child exists"},
	}
	for _, c := range cases {
		t.Run(strings.TrimSuffix(c.trace, ".sse"), func(t *testing.T) {
			got := replay(t, loadRecording(t, c.trace))
			short := make([]string, len(got))
			for i, o := range got {
				short[i] = o.String()
				t.Logf("%s (%d REST checks found work running)", o, o.checks)
			}
			assert.Equal(t, c.want, short, c.why)
		})
	}
}
