package bridge

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/diag"
	"github.com/jamestelfer/acp-bridge/internal/subagent"
)

// A held prompt that does not return, because it is stuck sending to the
// editor, does not keep the prompt that takes over waiting past HandOffWait.
// No editor double can hold a prompt there, so the held prompt is built by hand.
func TestHandOffGivesUpOnAHeldPromptThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := &Agent{
		log:    diag.NewLogger(&logs, slog.LevelDebug),
		timing: defaultTiming(),
		work:   subagent.NewTracker(subagent.NewTree()),
	}
	a.streams.init(a, nil)
	a.timing.HandOffWait = 50 * time.Millisecond
	s := &session{}
	h, err := a.beginHold(s, "root", "hello", "run-1")
	require.NoError(t, err)
	a.recordFinish(t.Context(), s, "root", finishOf("m1"))
	a.runCompleted(t.Context(), s, "root", completeOf("run-1", "m1"))
	select {
	case <-h.notify:
	default:
	}

	began := time.Now()
	a.handOff(t.Context(), s)

	select {
	case <-h.notify:
	default:
		assert.Fail(t, "the held prompt was not told to hand off")
	}
	assert.Equal(t, phaseAnswering, s.status().Phase)
	assert.GreaterOrEqual(t, time.Since(began), 50*time.Millisecond)
	assert.Less(t, time.Since(began), time.Second)
	assert.Contains(t, logs.String(), "held prompt did not answer before the new prompt")
}
