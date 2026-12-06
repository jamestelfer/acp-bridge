package subagent

import "github.com/jamestelfer/acp-bridge/internal/crushevent"

func observe(t *Tracker, data []byte) []string {
	var p crushevent.Parser
	ev, err := p.Parse(data)
	if err != nil {
		return nil
	}
	return t.Observe(&ev)
}

func observeStored(t *Tracker, raw []byte) []string {
	m, err := crushevent.ParseMessage(raw)
	if err != nil {
		return nil
	}
	return t.ObserveStored(m)
}
