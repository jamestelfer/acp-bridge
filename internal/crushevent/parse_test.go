package crushevent_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
)

// traceFile is the path traceEvents keys a trace of testdata by.
func traceFile(name string) string {
	return filepath.Join("..", "..", "testdata", filepath.FromSlash(name))
}

// traceEvents returns the data field of every event of every recorded trace.
func traceEvents(t testing.TB) map[string][][]byte {
	t.Helper()
	var files []string
	for _, glob := range []string{"*.sse", "subagents/*.sse"} {
		m, err := filepath.Glob(filepath.Join("..", "..", "testdata", glob))
		require.NoError(t, err)
		files = append(files, m...)
	}
	require.NotEmpty(t, files)
	out := map[string][][]byte{}
	for _, name := range files {
		f, err := os.Open(name)
		require.NoError(t, err)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				out[name] = append(out[name], []byte(strings.TrimSpace(data)))
			}
		}
		require.NoError(t, sc.Err())
		require.NoError(t, f.Close())
	}
	return out
}

// The permission payload Grant sends back is the bytes Crush sent.
func TestPermissionRawIsThePayloadAsReceived(t *testing.T) {
	var p crushevent.Parser
	seen := 0
	for name, evs := range traceEvents(t) {
		for i, data := range evs {
			var env struct {
				Type    string `json:"type"`
				Payload struct {
					Payload jsontext.Value `json:"payload"`
				} `json:"payload"`
			}
			require.NoError(t, json.Unmarshal(data, &env))
			if env.Type != "permission_request" {
				continue
			}
			ev, err := p.Parse(data)
			require.NoError(t, err)
			assert.Equal(t, string(env.Payload.Payload), string(ev.Permission.Raw), "%s event %d", name, i)
			seen++
		}
	}
	assert.Positive(t, seen)
}

const (
	runComplete        = `{"session_id":"s1","run_id":"r1","message_id":"m1","cancelled":true}`
	runCompleteInOrder = `{"type":"run_complete","payload":{"type":"created","payload":` + runComplete + `}}`
)

// The same event, whichever order its objects name their members in.
func TestPayloadBeforeTypeIsTheSameEvent(t *testing.T) {
	var p crushevent.Parser
	want, err := p.Parse([]byte(runCompleteInOrder))
	require.NoError(t, err)
	require.NotNil(t, want.RunComplete)

	for name, data := range map[string]string{
		"outer payload first": `{"payload":{"type":"created","payload":` + runComplete + `},"type":"run_complete"}`,
		"inner payload first": `{"type":"run_complete","payload":{"payload":` + runComplete + `,"type":"created"}}`,
		"both payload first":  `{"payload":{"payload":` + runComplete + `,"type":"created"},"type":"run_complete"}`,
		"unknown member":      `{"x":[1,{"y":2}],"type":"run_complete","payload":{"z":null,"type":"created","payload":` + runComplete + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := p.Parse([]byte(data))

			require.NoError(t, err)
			assert.Equal(t, want.Type, got.Type)
			assert.Equal(t, want.Change, got.Change)
			assert.Equal(t, want.RunComplete, got.RunComplete)
			assert.Equal(t, want.Keys(), got.Keys())
		})
	}
}

func TestPermissionRawSurvivesPayloadBeforeType(t *testing.T) {
	payload := `{"id":"p1","session_id":"s1","tool_call_id":"c1","tool_name":"bash","params":{"command":"ls"}}`
	var p crushevent.Parser

	ev, err := p.Parse([]byte(`{"payload":{"type":"created","payload":` + payload + `},"type":"permission_request"}`))

	require.NoError(t, err)
	assert.JSONEq(t, payload, string(ev.Permission.Raw))
	assert.Equal(t, "p1", ev.Permission.ID)
	assert.JSONEq(t, `{"command":"ls"}`, string(ev.Permission.Params))
}

func messageEvent(parts string) []byte {
	return []byte(`{"type":"message","payload":{"type":"updated","payload":{"id":"m1","session_id":"s1","role":"assistant","parts":[` + parts + `]}}}`)
}

// A tool_result whose data has the wrong shape is that part's error: the other
// parts of the message are still read, and Keys skips only that part.
func TestMalformedToolResultIsThePartsErrorOnly(t *testing.T) {
	var p crushevent.Parser

	ev, err := p.Parse(messageEvent(
		`{"type":"text","data":{"text":"hello"}},` +
			`{"type":"tool_result","data":{"tool_call_id":5,"content":"x"}},` +
			`{"type":"tool_call","data":{"id":"c2","name":"bash","finished":true,"input":"{}"}}`))

	require.NoError(t, err)
	parts := ev.Message.Parts
	require.Len(t, parts, 3)
	assert.Equal(t, "hello", parts[0].Text.Text)
	require.Error(t, parts[1].Err)
	assert.Nil(t, parts[1].ToolResult)
	assert.Equal(t, "tool_result", parts[1].Type)
	assert.Equal(t, "c2", parts[2].ToolCall.ID)
	assert.Equal(t, []string{"c2"}, ev.Keys().ToolCallIDs)
}

func TestPartDataBeforeTypeIsTheSamePart(t *testing.T) {
	var p crushevent.Parser

	ev, err := p.Parse(messageEvent(`{"data":{"text":"hi","hidden":true},"type":"text"}`))

	require.NoError(t, err)
	require.Len(t, ev.Message.Parts, 1)
	assert.Equal(t, &crushevent.Text{Text: "hi", Hidden: true}, ev.Message.Parts[0].Text)
}

func TestUnknownPartTypesAndMembersAreSkipped(t *testing.T) {
	var p crushevent.Parser

	ev, err := p.Parse(messageEvent(
		`{"type":"image","data":{"blob":[1,2,3]},"extra":true},{"type":"text","data":{"text":"after"}}`))

	require.NoError(t, err)
	require.Len(t, ev.Message.Parts, 2)
	assert.Equal(t, "image", ev.Message.Parts[0].Type)
	assert.Equal(t, "after", ev.Message.Parts[1].Text.Text)
}

func TestEventOfAnUnknownTypeNamesItsSessionOrNone(t *testing.T) {
	var p crushevent.Parser
	for name, c := range map[string]struct {
		data, session string
	}{
		"names a session":    {`{"type":"file","payload":{"type":"created","payload":{"session_id":"s9","path":"a"}}}`, "s9"},
		"names none":         {`{"type":"file","payload":{"type":"created","payload":{"path":"a"}}}`, ""},
		"payload not object": {`{"type":"update_available","payload":{"type":"created","payload":"v2"}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ev, err := p.Parse([]byte(c.data))

			require.NoError(t, err)
			assert.Equal(t, c.session, ev.Keys().SessionID)
		})
	}
}

func TestSessionEventKeysNameItsParent(t *testing.T) {
	var p crushevent.Parser

	ev, err := p.Parse([]byte(`{"type":"session","payload":{"type":"created","payload":{"id":"m1$$call_1","parent_session_id":"root","todos":[{"content":"a","status":"pending"}]}}}`))

	require.NoError(t, err)
	assert.Equal(t, crushevent.Keys{Type: "session", SessionID: "m1$$call_1", ParentSessionID: "root"}, ev.Keys())
	assert.Equal(t, "created", ev.Change)
	assert.Equal(t, []crushevent.Todo{{Content: "a", Status: "pending"}}, ev.Session.Todos)
}

func TestMalformedEventsAreErrors(t *testing.T) {
	var p crushevent.Parser
	for name, data := range map[string]string{
		"not json":            `nope`,
		"truncated":           `{"type":"message","payload":{"type":"created","payload":{"id":"m1"`,
		"not an object":       `[1,2]`,
		"message not object":  `{"type":"message","payload":{"type":"created","payload":7}}`,
		"permission bad type": `{"type":"permission_request","payload":{"type":"created","payload":{"id":3}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := p.Parse([]byte(data))

			assert.Error(t, err)
		})
	}
}

// A parser that failed on one event reads the next.
func TestParserIsReusableAfterAnError(t *testing.T) {
	var p crushevent.Parser
	_, err := p.Parse([]byte(`{"type":"message","payload":`))
	require.Error(t, err)

	ev, err := p.Parse([]byte(runCompleteInOrder))

	require.NoError(t, err)
	assert.Equal(t, "s1", ev.Keys().SessionID)
}

func TestParseMessageReadsAStoredMessage(t *testing.T) {
	raw := []byte(`{"id":"m1","session_id":"s1","role":"user","parts":[{"type":"text","data":{"text":"hi"}},{"type":"sub_agent_report","data":{"label":"l","output":"o","failed":true,"job":"j"}}]}`)

	m, err := crushevent.ParseMessage(raw)

	require.NoError(t, err)
	assert.Equal(t, "m1", m.ID)
	assert.Equal(t, "hi", m.Parts[0].Text.Text)
	assert.Equal(t, &crushevent.Report{Label: "l", Output: "o", Failed: true, Job: "j"}, m.Parts[1].Report)
}

func TestSummaryMessageIsMarkedInAnEventAndAStoredMessage(t *testing.T) {
	msg := `{"id":"m1","session_id":"s1","role":"assistant","is_summary_message":true,"parts":[]}`

	ev, err := new(crushevent.Parser).Parse([]byte(`{"type":"message","payload":{"type":"created","payload":` + msg + `}}`))
	require.NoError(t, err)
	stored, err := crushevent.ParseMessage([]byte(msg))
	require.NoError(t, err)

	assert.True(t, ev.Message.IsSummary)
	assert.Equal(t, "created", ev.Change)
	assert.True(t, stored.IsSummary)
}

func TestParseMessageIsolatesAPartOfTheWrongShape(t *testing.T) {
	raw := []byte(`{"id":"m1","session_id":"s1","role":"tool","parts":[` +
		`{"type":"tool_result","data":{"tool_call_id":{"x":1}}},` +
		`{"type":"tool_result","data":{"tool_call_id":"c1","name":"bash","content":"ok"}}]}`)
	var p crushevent.Parser

	m, err := p.ParseMessage(raw)

	require.NoError(t, err)
	require.Len(t, m.Parts, 2)
	require.Error(t, m.Parts[0].Err)
	assert.Equal(t, "c1", m.Parts[1].ToolResult.ToolCallID)

	_, err = p.ParseMessage(raw[:0:0])
	require.Error(t, err, "an empty message is an error, and the parser carries on")
	m, err = p.ParseMessage([]byte(`{"id":"m2","role":"user","parts":[]}`))
	require.NoError(t, err)
	assert.Equal(t, "m2", m.ID)
}

func TestSyntaxErrorInAPartEndsTheMessage(t *testing.T) {
	_, err := crushevent.ParseMessage([]byte(`{"id":"m1","parts":[{"type":"text","data":{"text":"a"`))

	assert.Error(t, err)
}

// The routing keys of every recorded event, summarised per trace. They were
// checked against the translate.KeysOf they replaced, event by event, before it
// was deleted.
func TestRecordedKeysAreStable(t *testing.T) {
	var p crushevent.Parser
	summary := map[string]string{}
	for name, evs := range traceEvents(t) {
		all := make([]crushevent.Keys, 0, len(evs))
		for _, data := range evs {
			ev, err := p.Parse(data)
			require.NoError(t, err)
			all = append(all, ev.Keys())
		}
		b, err := json.Marshal(all)
		require.NoError(t, err)
		sum := sha256.Sum256(b)
		summary[filepath.ToSlash(strings.TrimPrefix(name, filepath.Join("..", "..", "testdata")+string(filepath.Separator)))] =
			fmt.Sprintf("%d events, keys sha256 %x", len(all), sum[:8])
	}

	snaps.MatchJSON(t, summary)
}

// A part that is not an object is that part's error: the rest of the message is
// still read, in an event and in a stored message.
func TestPartThatIsNotAnObjectIsThePartsErrorOnly(t *testing.T) {
	for name, part := range map[string]string{"number": `5`, "string": `"x"`, "null": `null`, "array": `[1,2]`} {
		t.Run(name, func(t *testing.T) {
			var p crushevent.Parser
			tail := `{"type":"text","data":{"text":"after"}}`

			ev, err := p.Parse(messageEvent(part + "," + tail))
			require.NoError(t, err)
			require.Len(t, ev.Message.Parts, 2)
			require.Error(t, ev.Message.Parts[0].Err)
			assert.Equal(t, "after", ev.Message.Parts[1].Text.Text)

			m, err := p.ParseMessage([]byte(`{"id":"m1","parts":[` + part + `,` + tail + `]}`))
			require.NoError(t, err)
			require.Len(t, m.Parts, 2)
			require.Error(t, m.Parts[0].Err)
			assert.Equal(t, "after", m.Parts[1].Text.Text)
		})
	}
}

// Anything after the value is an error, as it was with json.Unmarshal; white
// space is not.
func TestDataAfterTheValueIsAnError(t *testing.T) {
	var p crushevent.Parser
	msg := `{"id":"m1","session_id":"s1","role":"user","parts":[]}`
	for name, c := range map[string]struct {
		event, message string
		ok             bool
	}{
		"white space":     {runCompleteInOrder + " \n", msg + "\n", true},
		"a second object": {runCompleteInOrder + `{}`, msg + `{}`, false},
		"a stray byte":    {runCompleteInOrder + `x`, msg + `x`, false},
		"a comma":         {runCompleteInOrder + `,`, msg + `,`, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, evErr := p.Parse([]byte(c.event))
			_, msgErr := p.ParseMessage([]byte(c.message))

			if c.ok {
				require.NoError(t, evErr)
				require.NoError(t, msgErr)
				return
			}
			require.Error(t, evErr)
			require.Error(t, msgErr)
		})
	}
}

// A tool result of the wrong shape still names its tool call, so the event is
// routed to the tool call's span as it was when the translator's own key
// reader (the code Event.Keys replaced) read it. These four cases gave the same
// IDs from both when the two were compared event by event; the expected IDs
// below are what they gave.
func TestMalformedToolResultKeepsItsToolCallID(t *testing.T) {
	var p crushevent.Parser
	for name, c := range map[string]struct {
		parts string
		want  []string
	}{
		"name is a number":    {`{"type":"tool_result","data":{"tool_call_id":"c1","name":0,"content":"x"}}`, []string{"c1"}},
		"id after the fault":  {`{"type":"tool_result","data":{"name":0,"tool_call_id":"c2"}}`, []string{"c2"}},
		"tool_call, bad flag": {`{"type":"tool_call","data":{"id":"c3","name":"bash","finished":"yes"}}`, []string{"c3"}},
		"two, one malformed": {`{"type":"tool_call","data":{"id":"c4","name":"bash"}},` +
			`{"type":"tool_result","data":{"tool_call_id":"c5","is_error":7}}`, []string{"c4", "c5"}},
	} {
		t.Run(name, func(t *testing.T) {
			ev, err := p.Parse(messageEvent(c.parts))

			require.NoError(t, err)
			assert.Equal(t, c.want, ev.Keys().ToolCallIDs)
		})
	}
}

// A part whose type is not a string is that part's error too.
func TestPartWithATypeThatIsNotAStringIsThePartsErrorOnly(t *testing.T) {
	for name, typ := range map[string]string{"number": `5`, "object": `{"x":1}`, "array": `[]`} {
		t.Run(name, func(t *testing.T) {
			var p crushevent.Parser
			part := `{"type":` + typ + `,"data":{"text":"x"}}`
			tail := `{"type":"text","data":{"text":"after"}}`

			ev, err := p.Parse(messageEvent(part + "," + tail))
			require.NoError(t, err)
			require.Len(t, ev.Message.Parts, 2)
			require.Error(t, ev.Message.Parts[0].Err)
			assert.Equal(t, "after", ev.Message.Parts[1].Text.Text)

			m, err := p.ParseMessage([]byte(`{"id":"m1","parts":[` + part + `,` + tail + `]}`))
			require.NoError(t, err)
			require.Len(t, m.Parts, 2)
			require.Error(t, m.Parts[0].Err)
		})
	}
}
