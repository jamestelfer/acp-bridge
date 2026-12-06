package bridge

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/jamestelfer/acp-bridge/internal/diag"
)

// A held prompt that does not return, because it is stuck sending to the
// editor, does not keep the prompt that takes over waiting past HandOffWait.
// No editor double can hold a prompt there, so the held prompt is built by hand.
func TestHandOffGivesUpOnAHeldPromptThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := &Agent{log: diag.NewLogger(&logs, slog.LevelDebug), timing: defaultTiming()}
	a.timing.HandOffWait = 50 * time.Millisecond
	s := &session{phase: phaseHeld}
	h := &prompt{s: s, handOff: make(chan struct{}), done: make(chan struct{})}
	s.prompt = h

	began := time.Now()
	a.handOff(t.Context(), s)

	select {
	case <-h.handOff:
	default:
		assert.Fail(t, "the held prompt was not told to hand off")
	}
	assert.GreaterOrEqual(t, time.Since(began), 50*time.Millisecond)
	assert.Less(t, time.Since(began), time.Second)
	assert.Contains(t, logs.String(), "held prompt did not answer before the new prompt")
}
