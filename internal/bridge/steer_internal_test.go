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
	a.work.SetBusy("root", true)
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
				m, _ := s.beginSteer(p, "use tabs", true)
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
			assert.True(t, a.status("root", s).steerable(), "it still takes steers")
		})
	}
}

// The editor's answer is about the turn the steer was checked against, and the
// next prompt may have replaced that while the model's capabilities were read.
func TestASteerDoesNotJoinALaterPrompt(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	checked := steerablePrompt(t, a, s)
	later := begin(t, a, s, "next", "run-2")
	s.promptPosted(later)
	s.noteUserMessage(userMessageOf("u9", "next", false))
	later.root = rootOwn
	require.True(t, a.status("root", s).steerable())

	_, ok := s.beginSteer(checked, "use tabs", true)

	assert.False(t, ok)
}

// Only checks that fail one after another end the wait for a steer.
func TestABusyAnswerStartsTheCountOfFailedChecksAgain(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{cwd: "/p"}
	p := steerablePrompt(t, a, s)
	m, _ := s.beginSteer(p, "use tabs", true)
	s.steerSent(p, m, true)
	a.workspaces = map[string]*workspace{"/p": {be: busyReader{busy: func() bool { return true }}}}
	for range maxUncheckedSteer - 1 {
		require.True(t, s.recheckSteer(p, true))
	}
	checks := 0

	_, done := a.confirmIdle(t.Context(), s, p, true, &checks)

	require.False(t, done)
	assert.True(t, s.recheckSteer(p, true))
}

func TestAPromptThatSettledTakesNoMoreSteers(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{cwd: "/p"}
	p := steerablePrompt(t, a, s)
	a.workspaces = map[string]*workspace{"/p": {be: busyReader{busy: func() bool { return false }}}}
	checks := 0

	_, done := a.confirmIdle(t.Context(), s, p, true, &checks)

	require.True(t, done)
	_, ok := s.beginSteer(p, "too late", true)
	assert.False(t, ok)
}

// A Crush that never answers a steer does not hold up a cancel for ever.
func TestClosingSteersWaitsForAtMostSteerWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, s := turnAgent(), &session{}
		p := steerablePrompt(t, a, s)
		m, _ := s.beginSteer(p, "use tabs", true)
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
	first, _ := s.beginSteer(p, "again", true)
	s.steerSent(p, first, true)
	second, _ := s.beginSteer(p, "again", true)
	s.steerSent(p, second, true)
	third, _ := s.beginSteer(p, "again", true)

	assert.Same(t, first, s.noteUserMessage(userMessageOf("u2", "again", true)))
	assert.Nil(t, s.noteUserMessage(userMessageOf("u2", "again", true)), "the same message, updated")
	assert.True(t, s.maySteerRun(p))
	assert.Same(t, second, s.noteUserMessage(userMessageOf("u3", "again", true)))
	assert.Equal(t, rootOwn, s.status().Root, "they joined the prompt's own turn")

	s.steerSent(p, third, true)
	assert.Nil(t, s.noteUserMessage(userMessageOf("x1", "again", false)), "not hidden: another client's")
	assert.Nil(t, s.noteUserMessage(userMessageOf("x2", "something else", true)), "another client's steer")
	assert.True(t, s.maySteerRun(p))
	assert.Equal(t, rootOther, s.status().Root, "it may be another client's turn by now")
}

func TestARefusedSteerIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := steerablePrompt(t, a, s)
	m, _ := s.beginSteer(p, "use tabs", true)

	s.steerSent(p, m, false)

	assert.False(t, s.maySteerRun(p))
}

// session/cancel can stop the steers while a lost run's cancel is failing.
func TestACancelledPromptDoesNotTakeSteersAgain(t *testing.T) {
	t.Parallel()
	a, s := turnAgent(), &session{}
	p := steerablePrompt(t, a, s)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.stopSteers(p)

	s.reopenSteers(ctx, p)

	assert.False(t, a.status("root", s).steerable())
}
