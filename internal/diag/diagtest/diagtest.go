// Package diagtest captures diagnostic records in tests and fails the test
// when they break the harness's invariants.
package diagtest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jamestelfer/acp-bridge/internal/diag"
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

// Tree renders the captured spans as a nested JSON document for snapshots: each
// span with its operation, domain identifiers, outcome, links, the wire records
// on it and its children, and each record that belongs to no span. Trace and
// span IDs are left out, so the tree is the same on every run.
func (c *Capture) Tree() []byte {
	b := &treeBuilder{nodes: map[string]*treeNode{}, ops: map[string]string{}}
	for _, r := range c.Records() {
		b.add(r)
	}
	var roots []*treeNode
	for _, n := range b.order {
		if p := b.nodes[n.parent]; p != nil && n.parent != "" {
			p.children = append(p.children, n)
		} else {
			roots = append(roots, n)
		}
	}
	spans := make([]any, len(roots))
	for i, n := range roots {
		spans[i] = n.render()
	}
	out, _ := json.Marshal(append(spans, b.orphans...), json.Deterministic(true))
	return out
}

type treeNode struct {
	fields   map[string]any
	wire     []string
	linked   []string
	children []*treeNode
	parent   string
}

type treeBuilder struct {
	nodes   map[string]*treeNode
	ops     map[string]string
	order   []*treeNode
	orphans []any
}

var (
	skipStart = map[string]bool{"time": true, "level": true, "msg": true, "trace_id": true, "span_id": true,
		"parent_span_id": true, "links": true}
	skipEnd = map[string]bool{"time": true, "level": true, "msg": true, "trace_id": true, "span_id": true,
		"duration_ms": true, "op": true}
)

func (b *treeBuilder) add(r Record) {
	id := r.String("span_id")
	switch r.Msg() {
	case "span.start":
		n := &treeNode{fields: map[string]any{}, parent: r.String("parent_span_id")}
		for k, v := range r {
			if !skipStart[k] {
				n.fields[k] = v
			}
		}
		b.nodes[id], b.ops[id] = n, r.String("op")
		n.linked = append(n.linked, linkOps(r["links"], b.ops)...)
		b.order = append(b.order, n)
	case "span.link":
		if n := b.nodes[id]; n != nil {
			n.linked = append(n.linked, linkOps(r["links"], b.ops)...)
		}
	case "span.end":
		if n := b.nodes[id]; n != nil {
			for k, v := range r {
				if !skipEnd[k] {
					n.fields["end."+k] = v
				}
			}
		}
	case "wire":
		if n := b.nodes[id]; n != nil {
			n.wire = append(n.wire, wireSummary(r))
		} else {
			b.orphans = append(b.orphans, map[string]any{"record": "wire " + wireSummary(r)})
		}
	default:
		if r["one_record_trace"] == true {
			b.orphans = append(b.orphans, map[string]any{"record": r.Msg()})
		}
	}
}

func (n *treeNode) render() map[string]any {
	out := maps.Clone(n.fields)
	if len(n.wire) > 0 {
		out["wire"] = runLength(streamsApart(n.wire))
	}
	if len(n.linked) > 0 {
		out["links"] = n.linked
	}
	if len(n.children) > 0 {
		kids := make([]any, len(n.children))
		for i, ch := range n.children {
			kids[i] = ch.render()
		}
		out["children"] = kids
	}
	return out
}

func linkOps(raw any, ops map[string]string) []string {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, l := range list {
		if m, ok := l.(map[string]any); ok {
			id, _ := m["span_id"].(string)
			if op := ops[id]; op != "" {
				out = append(out, op)
			} else {
				out = append(out, "?")
			}
		}
	}
	return out
}

func wireSummary(r Record) string {
	s := r.String("protocol") + " " + r.String("direction")
	if p, ok := r["payload"].(map[string]any); ok {
		switch {
		case p["method"] != nil:
			s += " " + p["method"].(string)
		case p["error"] != nil:
			s += " error response"
		case p["result"] != nil:
			s += " response"
		case p["type"] != nil:
			s += " " + p["type"].(string)
			if inner, ok := p["payload"].(map[string]any); ok {
				if t, ok := inner["type"].(string); ok {
					s += "." + t
				}
			}
		}
	}
	if u := r.String("unattributed"); u != "" {
		s += " (unattributed: " + u + ")"
	}
	return s
}

// streamsApart lists the Crush event records first and the ACP records after,
// each in its own order. The bridge writes to the editor on its own goroutine,
// so where an ACP record falls among the Crush events is not fixed; the order
// within each stream is.
func streamsApart(wire []string) []string {
	var crush, acp []string
	for _, w := range wire {
		if strings.HasPrefix(w, "crush_sse ") {
			crush = append(crush, w)
		} else {
			acp = append(acp, w)
		}
	}
	return append(crush, acp...)
}

// runLength folds consecutive equal entries into "entry x N".
func runLength(items []string) []string {
	var out []string
	for i := 0; i < len(items); {
		j := i
		for j < len(items) && items[j] == items[i] {
			j++
		}
		if n := j - i; n > 1 {
			out = append(out, items[i]+" x"+strconv.Itoa(n))
		} else {
			out = append(out, items[i])
		}
		i = j
	}
	return out
}
