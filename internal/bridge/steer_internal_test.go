package bridge

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crushevent"
)

func userMessageOf(id, text string, hidden bool) *crushevent.Message {
	return &crushevent.Message{ID: id, Role: "user", Parts: []crushevent.Part{{Type: "text", Text: &crushevent.Text{Text: text, Hidden: hidden}}}}
}

// steerablePrompt is a prompt whose own run is under way.
func steerablePrompt(t *testing.T, a *Agent, s *session) *prompt {
	t.Helper()
	p := begin(t, a, s, "hello", "run-1")
	s.promptPosted(p)
	s.noteUserMessage(userMessageOf("u1", "hello", false))
	return p
}

// busyReader is a Backend that only answers whether a session is busy.
type busyReader struct {
	Backend
	busy func() bool
}

func (b busyReader) SessionBusy(context.Context, string) (bool, error) { return b.busy(), nil }

// A steer that Crush takes after it was asked whether the session is busy, and
// before the prompt ends on the answer, has a run the answer does not show.
func TestASteerSentDuringTheBusyCheckKeepsThePromptHeld(t *testing.T) {
	t.Parallel()
	for name, sentBefore := range map[string]bool{"sent during the check": false, "on its way before the check": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, s := turnAgent(), &session{cwd: "/p"}
			p := steerablePrompt(t, a, s)
			send := func() {
				_, m := s.beginSteer("use tabs", false)
				require.NotNil(t, m)
				if !sentBefore {
					s.steerSent(p, m, true)
				}
			}
			a.workspaces = map[string]*workspace{"/p": {be: busyReader{busy: func() bool { // idle when asked
				if !sentBefore {
					send()
				}
				return false
			}}}}
			if sentBefore {
				send()
			}
			checks := 0

			_, done := a.confirmIdle(t.Context(), s, p, true, &checks)

			assert.False(t, done)
			assert.True(t, s.status().steerable(), "it still takes steers")
		})
	}
}

func TestAPromptThatSettledTakesNoMoreSteers(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{cwd: "/p"}
	p := steerablePrompt(t, a, s)
	a.workspaces = map[string]*workspace{"/p": {be: busyReader{busy: func() bool { return false }}}}
	checks := 0

	_, done := a.confirmIdle(t.Context(), s, p, true, &checks)

	require.True(t, done)
	turn, _ := s.beginSteer("too late", true)
	assert.Nil(t, turn)
}

// A Crush that never answers a steer does not hold up a cancel for ever.
func TestClosingSteersWaitsForAtMostSteerWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, s := turnAgent(), &session{}
		p := steerablePrompt(t, a, s)
		_, m := s.beginSteer("use tabs", false)
		require.NotNil(t, m)

		began := time.Now()
		a.closeSteers(t.Context(), s, p)
		assert.Equal(t, a.timing.SteerWait, time.Since(began))

		s.steerSent(p, m, true)
		a.closeSteers(t.Context(), s, p)
		assert.Equal(t, a.timing.SteerWait, time.Since(began), "Crush has answered, so there is nothing to wait for")
	})
}

func TestASteerIsReadOnceAndOnlyItsOwnHiddenMessageCounts(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := steerablePrompt(t, a, s)
	_, first := s.beginSteer("again", false)
	s.steerSent(p, first, true)
	_, second := s.beginSteer("again", false)
	s.steerSent(p, second, true)

	assert.Nil(t, s.noteUserMessage(userMessageOf("x1", "again", false)), "not hidden: another client's")
	assert.Nil(t, s.noteUserMessage(userMessageOf("x2", "something else", true)), "Crush hides messages of its own")
	assert.Same(t, first, s.noteUserMessage(userMessageOf("u2", "again", true)))
	assert.Nil(t, s.noteUserMessage(userMessageOf("u2", "again", true)), "the same message, updated")
	assert.True(t, s.steersWaiting(p))
	assert.Same(t, second, s.noteUserMessage(userMessageOf("u3", "again", true)))
	assert.False(t, s.steersWaiting(p))
	assert.Equal(t, rootOwn, s.status().Root, "they joined the prompt's own turn")
}

func TestARefusedSteerIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := steerablePrompt(t, a, s)
	_, m := s.beginSteer("use tabs", false)

	s.steerSent(p, m, false)

	assert.False(t, s.steersWaiting(p))
}
