package subagent_test

import (
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
)

// observe parses one event and gives it to t, as the bridge does. An event
// that does not parse changes nothing.
func observe(t *subagent.Tracker, data []byte) []string {
	var p crushevent.Parser
	ev, err := p.Parse(data)
	if err != nil {
		return nil
	}
	return t.Observe(&ev)
}

func observeStored(t *subagent.Tracker, raw []byte) []string {
	m, err := crushevent.ParseMessage(raw)
	if err != nil {
		return nil
	}
	return t.ObserveStored(m)
}
