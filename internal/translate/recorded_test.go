package translate_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/translate"
)

// scriptTraces are recorded by scripts/record-trace against a real Crush
// server, one per transport the script supports.
var scriptTraces = []string{"http-bash-allow.sse", "unix-bash-deny.sse", "question-batch.sse"}

// eventHead is the envelope every Crush SSE event shares.
type eventHead struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string `json:"type"`
		Payload struct {
			ID        string `json:"id"`
			SessionID string `json:"session_id"`
		} `json:"payload"`
	} `json:"payload"`
}

func TestScriptTracesOpenWithTheSessionBeingCreated(t *testing.T) {
	for _, name := range scriptTraces {
		t.Run(name, func(t *testing.T) {
			events := replay(t, name)
			require.NotEmpty(t, events)

			// The script subscribes before it creates the session, as the
			// bridge does, so the stream starts with the session's creation.
			var first, second eventHead
			require.NoError(t, json.Unmarshal(events[0], &first))
			assert.Equal(t, "session", first.Type)
			assert.Equal(t, "created", first.Payload.Type)

			require.Greater(t, len(events), 1)
			require.NoError(t, json.Unmarshal(events[1], &second))
			assert.Equal(t, "client_session", second.Type)
			assert.Equal(t, first.Payload.Payload.ID, second.Payload.Payload.SessionID)
		})
	}
}

func TestEveryTraceReplays(t *testing.T) {
	names, err := filepath.Glob(filepath.Join("..", "..", "testdata", "*.sse"))
	require.NoError(t, err)
	require.NotEmpty(t, names)

	for _, path := range names {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			tr := translate.New()
			for _, data := range replay(t, name) {
				updates, err := feed(tr, data)
				require.NoError(t, err)
				for _, u := range updates {
					if u.Kind == translate.CommandsChanged {
						continue // the workspace's commands, not a session's
					}
					assert.NotEmpty(t, u.SessionID, "update kind %d has no session", u.Kind)
				}
			}
			assert.NotEmpty(t, stopReasons(t, name), "trace has no turn end")
		})
	}
}

func TestHTTPTraceTurnEndsOnce(t *testing.T) {
	assert.Equal(t, []string{"end_turn"}, stopReasons(t, "http-bash-allow.sse"))
}

func TestUnixTraceEndsEachPrompt(t *testing.T) {
	assert.Equal(t, []string{"end_turn", "end_turn"}, stopReasons(t, "unix-bash-deny.sse"))
}

func TestUpdateStreamForHTTPRecordedTurn(t *testing.T) {
	snaps.MatchJSON(t, streamOf(t, "http-bash-allow.sse"))
}

func TestUpdateStreamForUnixRecordedTurns(t *testing.T) {
	snaps.MatchJSON(t, streamOf(t, "unix-bash-deny.sse"))
}

func TestQuestionTraceTurnEndsOnce(t *testing.T) {
	assert.Equal(t, []string{"end_turn"}, stopReasons(t, "question-batch.sse"))
}

func TestUpdateStreamForQuestionTurn(t *testing.T) {
	snaps.MatchJSON(t, streamOf(t, "question-batch.sse"))
}

// The single-pass parser reads an event's type before its payload, and a
// part's type before its data; it falls back to a second pass when they come
// the other way round. Every recorded event has them in the fast order, so a
// Crush release that reorders them shows here instead of as a slow parse.
func TestRecordedEventsNameTypeBeforePayload(t *testing.T) {
	var names []string
	for _, glob := range []string{"*.sse", "subagents/*.sse"} {
		m, err := filepath.Glob(filepath.Join("..", "..", "testdata", glob))
		require.NoError(t, err)
		names = append(names, m...)
	}
	require.NotEmpty(t, names)

	for _, path := range names {
		rel, err := filepath.Rel(filepath.Join("..", "..", "testdata"), path)
		require.NoError(t, err)
		for i, data := range replay(t, filepath.ToSlash(rel)) {
			var ev struct {
				Type    string `json:"type"`
				Payload struct {
					Type    string `json:"type"`
					Payload struct {
						Parts []struct {
							Type string `json:"type"`
						} `json:"parts"`
					} `json:"payload"`
				} `json:"payload"`
			}
			require.NoError(t, json.Unmarshal(data, &ev))
			assert.True(t, typeFirst(t, data), "%s event %d: type after payload at the outer level", rel, i)
			assert.True(t, typeFirstInside(t, data, "payload"), "%s event %d: type after payload in the inner envelope", rel, i)
			if ev.Type == "message" {
				assert.True(t, partsTypeFirst(t, data), "%s event %d: a part's data comes before its type", rel, i)
			}
		}
	}
}

// keyOrder returns the member names of the JSON object at the decoder's
// position, in order, and skips their values.
func keyOrder(t *testing.T, dec *jsontext.Decoder, visit func(name string)) {
	t.Helper()
	tok, err := dec.ReadToken()
	require.NoError(t, err)
	require.EqualValues(t, '{', tok.Kind())
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		require.NoError(t, err)
		visit(name.String())
	}
	_, err = dec.ReadToken()
	require.NoError(t, err)
}

// typeFirst reports whether the outer object names "type" before "payload".
func typeFirst(t *testing.T, data []byte) bool {
	t.Helper()
	return typeBefore(t, jsontext.NewDecoder(bytes.NewReader(data)))
}

// typeBefore reports whether the object at the decoder's position names "type"
// before "payload", leaving the decoder after the object.
func typeBefore(t *testing.T, dec *jsontext.Decoder) bool {
	t.Helper()
	sawPayload, ok := false, true
	keyOrder(t, dec, func(name string) {
		switch name {
		case "type":
			ok = ok && !sawPayload
		case "payload":
			sawPayload = true
		}
		require.NoError(t, dec.SkipValue())
	})
	return ok
}

// typeFirstInside reports whether the object that member of the outer object
// holds names "type" before "payload".
func typeFirstInside(t *testing.T, data []byte, member string) bool {
	t.Helper()
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	ok := true
	keyOrder(t, dec, func(name string) {
		if name == member {
			ok = typeBefore(t, dec)
			return
		}
		require.NoError(t, dec.SkipValue())
	})
	return ok
}

// partsTypeFirst reports whether every part of a message event names "type"
// before "data".
func partsTypeFirst(t *testing.T, data []byte) bool {
	t.Helper()
	var ev struct {
		Payload struct {
			Payload struct {
				Parts []jsontext.Value `json:"parts"`
			} `json:"payload"`
		} `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(data, &ev))
	for _, part := range ev.Payload.Payload.Parts {
		dec := jsontext.NewDecoder(bytes.NewReader(part))
		sawData, ok := false, true
		keyOrder(t, dec, func(name string) {
			switch name {
			case "type":
				ok = ok && !sawData
			case "data":
				sawData = true
			}
			require.NoError(t, dec.SkipValue())
		})
		if !ok {
			return false
		}
	}
	return true
}
