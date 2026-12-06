package translate_test

import (
	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// feed parses one event and feeds it to tr, as the bridge does. A parse error
// is returned as Feed's own errors are.
func feed(tr *translate.Translator, data []byte) ([]translate.Update, error) {
	var p crushevent.Parser
	ev, err := p.Parse(data)
	if err != nil {
		return nil, err
	}
	return tr.Feed(&ev)
}

// feedMessage parses one stored message and feeds it to tr.
func feedMessage(tr *translate.Translator, raw []byte) ([]translate.Update, error) {
	m, err := crushevent.ParseMessage(raw)
	if err != nil {
		return nil, err
	}
	return tr.FeedMessage(m)
}
