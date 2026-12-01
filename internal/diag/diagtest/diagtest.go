// Package diagtest captures diagnostic records in tests and fails the test
// when they break the harness's invariants.
package diagtest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/jamestelfer/crush-acp-bridge/internal/diag"
)

// Record is one diagnostic line.
type Record map[string]any

// Msg is the record kind or log message.
func (r Record) Msg() string { s, _ := r["msg"].(string); return s }

// String returns a string field, or "".
func (r Record) String(key string) string { s, _ := r[key].(string); return s }

// Capture collects the records logged through its context.
type Capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *Capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// New returns a context that logs to the returned Capture at debug level. When
// the test ends it fails if the records show:
//   - a record without trace context;
//   - a span that was started without a parent where one was required;
//   - a span started with the zero Op;
//   - a span that was started and never ended.
//
// A record logged with no span, which becomes a one-record trace, is allowed.
func New(t testing.TB) (context.Context, *Capture) {
	t.Helper()
	ctx, c := NewUnchecked(t)
	t.Cleanup(func() {
		t.Helper()
		for _, problem := range c.Problems() {
			t.Error(problem)
		}
	})
	return ctx, c
}

// NewUnchecked is New without the checks, for tests of the harness itself that
// provoke the violations on purpose.
func NewUnchecked(t testing.TB) (context.Context, *Capture) {
	t.Helper()
	c := &Capture{}
	return diag.WithLogger(t.Context(), diag.NewLogger(c, slog.LevelDebug)), c
}

// Records returns every record captured so far.
func (c *Capture) Records() []Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Record
	for line := range strings.SplitSeq(c.buf.String(), "\n") {
		if line == "" {
			continue
		}
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			r = Record{"msg": "unparseable", "line": line}
		}
		out = append(out, r)
	}
	return out
}

// Find returns the records whose message is msg.
func (c *Capture) Find(msg string) []Record {
	var out []Record
	for _, r := range c.Records() {
		if r.Msg() == msg {
			out = append(out, r)
		}
	}
	return out
}

// Problems lists the invariant violations in the captured records.
func (c *Capture) Problems() []string {
	var problems []string
	open := map[string]string{}
	for _, r := range c.Records() {
		trace, span := r.String("trace_id"), r.String("span_id")
		if trace == "" || span == "" {
			problems = append(problems, "record without trace context: "+r.Msg())
			continue
		}
		switch r.Msg() {
		case "span.start":
			if r["unparented"] == true {
				problems = append(problems, "unparented span: "+r.String("op"))
			}
			if r["unknown_op"] == true {
				problems = append(problems, "span with an unknown op")
			}
			open[span] = r.String("op")
		case "span.end":
			delete(open, span)
		}
	}
	for _, op := range open {
		problems = append(problems, "span started and never ended: "+op)
	}
	return problems
}

// WireDuplicates lists non-empty wire payloads recorded more than once in the
// same trace, on any span, with the same protocol, direction, HTTP method and
// path. Each payload is recorded once, so a test that drives one exchange
// through several recording points, such as a parent and its child span, calls
// this to catch a double record.
func (c *Capture) WireDuplicates() []string {
	seen := map[string]int{}
	var dups []string
	for _, r := range c.Records() {
		if r.Msg() != "wire" {
			continue
		}
		payload, err := json.Marshal(r["payload"], json.Deterministic(true))
		if err != nil {
			continue
		}
		if p, ok := r["payload"].(string); ok && p == "" {
			continue
		}
		key := r.String("trace_id") + " " + r.String("protocol") + " " + r.String("direction") + " " +
			r.String("http.method") + " " + r.String("http.path") + " " + string(payload)
		seen[key]++
		if seen[key] == 2 {
			dups = append(dups, key)
		}
	}
	return dups
}

// OpenChildrenAtParentEnd lists spans still open when their parent ended. A
// child may legitimately outlive a parent that only set it up, so this is not
// part of Problems; a test of work that must finish inside its parent calls it.
func (c *Capture) OpenChildrenAtParentEnd() []string {
	parent := map[string]string{}
	op := map[string]string{}
	open := map[string]bool{}
	var found []string
	for _, r := range c.Records() {
		span := r.String("span_id")
		switch r.Msg() {
		case "span.start":
			parent[span] = r.String("parent_span_id")
			op[span] = r.String("op")
			open[span] = true
		case "span.end":
			delete(open, span)
			for child := range open {
				if parent[child] == span {
					found = append(found, op[child]+" still open when "+op[span]+" ended")
				}
			}
		}
	}
	return found
}
