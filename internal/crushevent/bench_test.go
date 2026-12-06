package crushevent_test

import (
	"testing"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// BenchmarkLivePath is what the bridge does with each event of a stream, minus
// the editor: parse it, translate it, and give it to the tracker. Each pass
// starts a Translator and a Tracker, as a stream does. ns/op is per pass over
// the whole trace; the events/op metric turns it into per event.
func BenchmarkLivePath(b *testing.B) {
	for _, name := range []string{"long-text-cancel.sse", "subagents/two-children.sse", "subagents/grandchild-fetch.sse"} {
		events := traceEvents(b)[traceFile(name)]
		b.Run(name, func(b *testing.B) {
			var p crushevent.Parser
			b.ReportAllocs()
			for b.Loop() {
				tr := translate.New()
				tracker := subagent.NewTracker(subagent.NewTree())
				for _, data := range events {
					ev, err := p.Parse(data)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := tr.Feed(&ev); err != nil {
						b.Fatal(err)
					}
					tracker.Observe(&ev)
				}
			}
			b.ReportMetric(float64(len(events)), "events/op")
		})
	}
}
