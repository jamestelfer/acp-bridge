package bridge

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
	"github.com/jamestelfer/acp-bridge/internal/turn"
)

func userMessageOf(id, text string, hidden bool) *crushevent.Message {
	return &crushevent.Message{
		ID:        id,
		SessionID: "root",
		Role:      "user",
		Parts:     []crushevent.Part{{Type: "text", Text: &crushevent.Text{Text: text, Hidden: hidden}}},
	}
}

// steerablePrompt is a prompt whose own run is under way.
func steerablePrompt(t *testing.T, a *Agent, s *session) *prompt {
	t.Helper()
	if a.sessions == nil {
		a.sessions = map[string]*session{}
	}
	a.sessions["root"] = s
	p := begin(t, a, s, "hello", "run-1")
	s.promptPosted(p)
	a.noteUserMessage(t.Context(), userMessageOf("u1", "hello", false))
	a.work.SetBusy("root", true)
	return p
}

// The editor's answer is about the turn the steer was checked against, and the
// next prompt may have replaced that while the model's capabilities were read.
func TestASteerDoesNotJoinALaterPrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	checked := steerablePrompt(t, a, s)
	a.noteRootTurnEnded(t.Context(), s, "root", "m1", turnEnd{})
	later := begin(t, a, s, "next", "run-2")
	s.promptPosted(later)
	a.noteUserMessage(t.Context(), userMessageOf("u9", "next", false))
	require.True(t, a.status("root", s).steerable())

	_, ok := s.beginSteer(checked, "use tabs", true)

	assert.False(t, ok)
}

// A Crush that never answers a steer does not hold up a cancel for ever.
func TestClosingSteersWaitsForAtMostSteerWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, s := turnAgent(), &session{}
		p := steerablePrompt(t, a, s)
		steerID, ok := s.beginSteer(p, "use tabs", true)
		require.True(t, ok)

		began := time.Now()
		a.awaitSteersSent(t.Context(), s.steerIdleChan())
		assert.Equal(t, a.timing.SteerWait, time.Since(began))

		a.steerSent(t.Context(), s, "root", p, steerID, true)
		a.awaitSteersSent(t.Context(), s.steerIdleChan())
		assert.Equal(t, a.timing.SteerWait, time.Since(began), "Crush has answered, so there is nothing to wait for")
	})
}

func TestASteerIsReadOnceAndOnlyItsOwnMessageCounts(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := steerablePrompt(t, a, s)
	first, ok := s.beginSteer(p, "again", true)
	require.True(t, ok)
	a.steerSent(t.Context(), s, "root", p, first, true)
	second, ok := s.beginSteer(p, "again", true)
	require.True(t, ok)
	a.steerSent(t.Context(), s, "root", p, second, true)
	third, ok := s.beginSteer(p, "again", true)
	require.True(t, ok)

	a.noteUserMessage(t.Context(), userMessageOf("u2", "again", false))
	assert.True(t, s.takeSent("again", "u2"))
	a.noteUserMessage(t.Context(), userMessageOf("u2", "again", false))
	a.noteUserMessage(t.Context(), userMessageOf("u3", "again", false))
	assert.True(t, s.takeSent("again", "u3"))
	assert.Equal(t, rootOwn, s.status().Root, "they joined the prompt's own turn")

	a.steerSent(t.Context(), s, "root", p, third, true)
	a.noteUserMessage(t.Context(), userMessageOf("x1", "again", true))
	assert.False(t, s.takeSent("again", "x1"), "hidden: another client's")
	a.noteUserMessage(t.Context(), userMessageOf("x2", "something else", false))
	assert.Equal(t, rootOther, s.status().Root, "it may be another client's turn by now")
}

// session/cancel stops steers and a failed lost-run cancel does not reopen them.
func TestACancelledPromptDoesNotTakeSteersAgain(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	steerablePrompt(t, a, s)
	a.stepTurn(t.Context(), s, "root", turn.EventContextCancelled{}, stepOpts{})

	assert.False(t, a.status("root", s).steerable())
}
