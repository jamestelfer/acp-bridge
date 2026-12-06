package bridge_test

import (
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// initializeEnds are the end records of the initialize spans in rec, in order.
func initializeEnds(rec *diagtest.Capture) []diagtest.Record {
	var out []diagtest.Record
	for _, r := range rec.Records() {
		if r.Msg() == "span.end" && r["elicitation_form"] != nil {
			out = append(out, r)
		}
	}
	return out
}

var allCaps = acp.ClientCapabilities{
	Elicitation: &acp.ElicitationCapabilities{Form: &acp.ElicitationFormCapabilities{}},
	Session: &acp.ClientSessionCapabilities{
		Compaction:    &acp.CompactionCapabilities{},
		ConfigOptions: &acp.SessionConfigOptionsCapabilities{Boolean: &acp.BooleanConfigOptionCapabilities{}},
	},
	Subagents: &acp.SubagentCapabilities{},
}

// The four gates the editor offered are on the initialize span's end record.
func TestInitializeRecordsTheFourGatesOnItsSpan(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		caps                                           acp.ClientCapabilities
		form, compaction, configBoolean, subagentsWant bool
	}{
		"none":     {acp.ClientCapabilities{}, false, false, false, false},
		"all four": {allCaps, true, true, true, true},
		"only compaction": {acp.ClientCapabilities{Session: &acp.ClientSessionCapabilities{Compaction: &acp.CompactionCapabilities{}}},
			false, true, false, false},
		"config options without boolean": {acp.ClientCapabilities{Session: &acp.ClientSessionCapabilities{
			ConfigOptions: &acp.SessionConfigOptionsCapabilities{}}}, false, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, rec := diagServe(t, newFakeCrush("s1", nil), &editor{})

			initWith(t, conn, c.caps)

			ends := initializeEnds(rec)
			require.Len(t, ends, 1)
			assert.Equal(t, c.form, ends[0]["elicitation_form"])
			assert.Equal(t, c.compaction, ends[0]["session_compaction"])
			assert.Equal(t, c.configBoolean, ends[0]["config_boolean"])
			assert.Equal(t, c.subagentsWant, ends[0]["subagents"])
			assert.Nil(t, ends[0]["initialize_repeated"])
		})
	}
}

// A second initialize changes nothing: it warns, and its span says so and
// shows the first one's gates.
func TestSecondInitializeKeepsTheFirstCapabilities(t *testing.T) {
	t.Parallel()
	logs := &logCapture{}
	conn, rec := diagServe(t, newFakeCrush("s1", nil), &editor{}, bridge.WithLogger(logs.logger()))
	initWith(t, conn, allCaps)

	initWith(t, conn, acp.ClientCapabilities{})

	ends := initializeEnds(rec)
	require.Len(t, ends, 2)
	assert.Nil(t, ends[0]["initialize_repeated"])
	assert.Equal(t, true, ends[1]["initialize_repeated"])
	assert.Equal(t, true, ends[1]["elicitation_form"], "the first initialize's gates stay in effect")
	assert.Equal(t, true, ends[1]["subagents"])
	assert.Equal(t, "WARN", logs.await(t, "initialize repeated; the first one's capabilities stay in effect")["level"])
}

// The strategy is chosen for each batch from what the first initialize offered:
// a repeat that offers no form does not take the form away.
func TestRepeatedInitializeDoesNotTakeTheFormStrategyAway(t *testing.T) {
	t.Parallel()
	ed := newFormEditor(accept(map[string]acp.ElicitationContentValue{
		"q0": str("fr"), "q0_custom": str("a smile"), "q1": str("yes"), "q2": str("Ada"),
	}), nil)
	ed.onPermission = allow
	backend := questionBackend(t)
	conn := connect(t, backend, ed.editor)
	sid := initWith(t, conn, formCaps)
	initWith(t, conn, acp.ClientCapabilities{})

	prompt(t, conn, sid, questionPrompt)

	assert.EqualValues(t, 1, ed.elicited.Load(), "the batch was asked as a form")
	assert.Len(t, backend.answeredBatches(), 1)
}

// Without an initialize there are no optional capabilities: a batch goes to
// chat and the editor is not asked a form.
func TestBatchIsAskedInChatBeforeAnyInitialize(t *testing.T) {
	t.Parallel()
	ed := newFormEditor(accept(nil), nil)
	ed.onPermission = allow
	backend := questionBackend(t)
	conn := connect(t, backend, ed.editor)
	sid := newSession(t, conn, "/work/proj") // no initialize

	prompt(t, conn, sid, questionPrompt)

	assert.Zero(t, ed.elicited.Load())
	assert.Len(t, backend.answeredBatches(), 1, "answered in chat, empty, with a note")
}

// A question handler the agent was given decides the batch even when the
// editor offered a form: the form strategy is only the default.
func TestQuestionHandlerOverridesAnOfferedForm(t *testing.T) {
	t.Parallel()
	ed := newFormEditor(accept(nil), nil)
	ed.onPermission = allow
	backend := questionBackend(t)
	conn := connect(t, backend, ed.editor, bridge.WithQuestionHandler(bridge.ChatFallbackQuestionHandler{}))
	sid := initWith(t, conn, formCaps)

	prompt(t, conn, sid, questionPrompt)

	assert.Zero(t, ed.elicited.Load(), "the editor is not asked a form")
	assert.Len(t, backend.answeredBatches(), 1, "the handler answered the batch")
}
