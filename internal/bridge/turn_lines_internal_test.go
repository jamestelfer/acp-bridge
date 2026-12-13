package bridge

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// takeNow takes a turn that must be up already.
func takeNow(t *testing.T, m *turnLines, key, line string) (finish func()) {
	t.Helper()
	m.mu.Lock()
	turn := m.unused[key]
	m.mu.Unlock()
	if turn != nil {
		select {
		case <-turn.up:
		default:
			require.FailNow(t, "the turn is not up")
		}
	}
	finish, err := m.take(t.Context(), key, line)
	require.NoError(t, err)
	return finish
}

func TestTurnLinesFollowArrivalNotTheHandlers(t *testing.T) {
	t.Parallel()
	m := turnLines{wait: time.Minute}
	m.arrived("k1", "/a")
	m.arrived("k2", "/a")

	later, cancel := context.WithCancel(t.Context())
	cancel() // k2's handler runs first: it finds k1 ahead of it, and gives up
	_, err := m.take(later, "k2", "/a")
	require.ErrorIs(t, err, context.Canceled)

	takeNow(t, &m, "k1", "/a")()
	assert.Empty(t, m.byLine)
	assert.Empty(t, m.unused)
}

// A request answered before its handler ran, as after $/cancel_request, holds
// up nothing.
func TestARetiredTurnLetsTheNextOneThrough(t *testing.T) {
	t.Parallel()
	m := turnLines{wait: time.Minute}
	m.arrived("k1", "/a")
	m.arrived("k2", "/a")
	m.arrived("k3", "/a")

	m.retire("k2") // not under way: k1 keeps its turn
	m.retire("k1")
	finish := takeNow(t, &m, "k3", "/a")
	m.retire("k3") // taken: its handler finishes it
	assert.Len(t, m.byLine["/a"], 1)
	finish()
	finish() // harmless
	assert.Empty(t, m.byLine)
	assert.Empty(t, m.unused)
}

func TestAnUnstampedRequestJoinsTheLineAtItsHandler(t *testing.T) {
	t.Parallel()
	m := turnLines{wait: time.Minute}
	m.arrived("", "/a")
	assert.Empty(t, m.byLine)
	takeNow(t, &m, "", "/a")()
	assert.Empty(t, m.byLine)
}

// A steer that came after newer ones would overrule them.
func TestALateRequestIsRefusedWhereItsPlaceMatters(t *testing.T) {
	t.Parallel()
	m := turnLines{wait: time.Minute, refuseLate: true}

	_, err := m.take(t.Context(), "lapsed", "/a")

	require.ErrorIs(t, err, errTurnLapsed)
	assert.Empty(t, m.byLine)
	takeNow(t, &m, "", "/a")() // one that was never given a turn still gets one
}

// A line the library drops gets a turn but no handler and no answer. The turn
// lapses, and a handler that runs after all joins the end of the line.
func TestATurnNobodyTakesLapses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var lapsed []string
		m := turnLines{wait: time.Second, lapsed: func(line string) { lapsed = append(lapsed, line) }}
		m.arrived("lost", "/a")
		m.arrived("k2", "/a")

		began := time.Now()
		finish, err := m.take(t.Context(), "k2", "/a")
		require.NoError(t, err)
		assert.Equal(t, time.Second, time.Since(began))

		time.Sleep(time.Minute) // a turn that was taken does not lapse
		synctest.Wait()         // the timers' callbacks have returned
		assert.Len(t, m.byLine["/a"], 1)
		assert.Equal(t, []string{"/a"}, lapsed)
		finish()
		takeNow(t, &m, "lost", "/a")()
		assert.Empty(t, m.byLine)
		assert.Empty(t, m.unused)
	})
}
