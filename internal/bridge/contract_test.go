package bridge_test

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/fakecrush"
)

// The bridge's tests run against two stand-ins for Crush: fakeCrush, a Backend
// scripted from recorded traces, and crush.Workspace over fakecrush, which the
// start-up and lifecycle tests use. They must answer alike, or a test that
// passes on one says nothing of the other. These scenarios are the answers the
// two share, as Crush v0.105.0 gives them. They do not cover a session Crush
// does not know: real Crush answers 500 there, not 404 (#188), and neither
// fake does.

// contractFake is one stand-in, opened on a project.
type contractFake struct {
	// backend is what the bridge talks to.
	backend bridge.Backend
	// restart makes the server restart: it forgets the workspace and the pins
	// it held in memory, and keeps the stored sessions.
	restart func()
	// reopen opens the workspace again after a restart.
	reopen func(t *testing.T) bridge.Backend
}

var (
	contractLarge = crush.ModelRef{Provider: "prov", Model: "large-1"}
	contractOther = crush.ModelRef{Provider: "prov", Model: "other-2"}
)

// refOf is the pin that names the model a session runs on.
func refOf(m crush.Model) crush.ModelRef { return crush.ModelRef{Provider: m.Provider, Model: m.ID} }

func newContractFakeCrush(t *testing.T) *contractFake {
	t.Helper()
	f := newFakeCrush("sess-1", nil)
	f.ids = []string{"sess-1", "sess-2", "sess-3", "sess-4"}
	f.models = crush.Models{
		Current:   contractLarge,
		Available: []crush.Model{{Provider: "prov", ID: "large-1"}, {Provider: "prov", ID: "other-2"}},
	}
	return &contractFake{
		backend: f,
		restart: f.restart,
		reopen:  func(*testing.T) bridge.Backend { return f.open() },
	}
}

func newContractWorkspace(t *testing.T) *contractFake {
	t.Helper()
	server := fakecrush.NewServer(fakecrush.Hooks{
		Stateful: true,
		Large:    fakecrush.Model{Provider: contractLarge.Provider, Model: contractLarge.Model},
	})
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	client := crush.New(srv.URL)
	open := func(t *testing.T) bridge.Backend {
		t.Helper()
		w, err := client.OpenWorkspace(t.Context(), "/work/proj")
		require.NoError(t, err)
		return w
	}
	return &contractFake{backend: open(t), restart: server.Restart, reopen: open}
}

func TestCrushStandInsAnswerAlike(t *testing.T) {
	t.Parallel()
	fakes := map[string]func(*testing.T) *contractFake{
		"fakeCrush":                      newContractFakeCrush,
		"crush.Workspace over fakecrush": newContractWorkspace,
	}
	scenarios := map[string]func(*testing.T, *contractFake){
		"a session created is listed, without messages": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			listed, err := c.backend.Sessions(t.Context())

			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, id, listed[0].ID)
			assert.Zero(t, listed[0].MessageCount)
		},
		"a session deleted is no longer listed": func(t *testing.T, c *contractFake) {
			first, err := c.backend.NewSession(t.Context(), "one")
			require.NoError(t, err)
			second, err := c.backend.NewSession(t.Context(), "two")
			require.NoError(t, err)
			require.NotEqual(t, first, second)

			require.NoError(t, c.backend.DeleteSession(t.Context(), first))

			listed, err := c.backend.Sessions(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, second, listed[0].ID)
		},
		"a model pinned to a session is the session's model": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			require.NoError(t, c.backend.SetSessionModel(t.Context(), id, contractOther))

			got, err := c.backend.SessionModel(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, contractOther, refOf(got))
		},
		"a session that is not pinned runs on the large model, and a pin leaves the others alone": func(t *testing.T, c *contractFake) {
			pinned, err := c.backend.NewSession(t.Context(), "pinned")
			require.NoError(t, err)
			free, err := c.backend.NewSession(t.Context(), "free")
			require.NoError(t, err)
			require.NoError(t, c.backend.SetSessionModel(t.Context(), pinned, contractOther))

			got, err := c.backend.SessionModel(t.Context(), free)

			require.NoError(t, err)
			assert.Equal(t, contractLarge, refOf(got))
		},
		"a session with no run in flight is not busy": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)

			busy, err := c.backend.SessionBusy(t.Context(), id)

			require.NoError(t, err)
			assert.False(t, busy)
		},
		"after a restart the workspace is not found until it is opened, and the pins are gone": func(t *testing.T, c *contractFake) {
			id, err := c.backend.NewSession(t.Context(), "title")
			require.NoError(t, err)
			require.NoError(t, c.backend.SetSessionModel(t.Context(), id, contractOther))

			c.restart()

			_, err = c.backend.Events(t.Context())
			require.ErrorIs(t, err, crush.ErrNotFound)
			reopened := c.reopen(t)
			got, err := reopened.SessionModel(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, contractLarge, refOf(got), "the pin did not survive")
			listed, err := reopened.Sessions(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1, "the stored session did")
		},
	}
	for fakeName, newFake := range fakes {
		for scenario, run := range scenarios {
			t.Run(fakeName+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				run(t, newFake(t))
			})
		}
	}
}
