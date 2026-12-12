package bridge_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/bridge"
)

// answerHold holds a response that carries a session's options after it has them
// and before it is written.
type answerHold struct {
	mu   sync.Mutex
	next func()
}

func (h *answerHold) option() bridge.Option {
	return bridge.WithConfigAnswering(func() {
		h.mu.Lock()
		next := h.next
		h.next = nil
		h.mu.Unlock()
		if next != nil {
			next()
		}
	})
}

// hold holds the next such response. entered is closed once it has its options,
// and it is not written until release is called. Later ones are not held.
func (h *answerHold) hold(t *testing.T) (entered <-chan struct{}, release func()) {
	t.Helper()
	reached, gate := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next = func() {
		close(reached)
		<-gate
	}
	return reached, release
}

// lineTo returns the response to request id, skipping the lines before it.
func (r *rawBridge) lineTo(id int) string {
	r.t.Helper()
	for {
		line := r.next()
		if l := parseRaw(r.t, line); l.ID != nil && *l.ID == id {
			return line
		}
	}
}

const (
	defaultModel   = `"currentValue":"openai/gpt-5"`
	elsewhereModel = "anthropic/claude-sonnet-4-6" // as pinElsewhere pins
)

// Another client changes a session's model after a response has read it, and a mode
// change that response already carries shows the new model before the response is
// written. The response puts the old model back in the editor, so the new one is
// sent again after it: the editor ends on the model Crush will use.
func TestAModelShownBeforeAResponseWithAnOlderOneIsSentAgainAfterIt(t *testing.T) {
	t.Parallel()
	const attach = `{"jsonrpc":"2.0","id":100,"method":%q,"params":{"sessionId":"sess-1","cwd":"/work/proj","mcpServers":[]}}`
	const set = `{"jsonrpc":"2.0","id":100,"method":"session/set_config_option","params":{"sessionId":"sess-1","configId":%q,"value":%q}}`
	for name, request := range map[string]string{
		"session/load":   fmt.Sprintf(attach, "session/load"),
		"session/resume": fmt.Sprintf(attach, "session/resume"),
		"model":          fmt.Sprintf(set, "model", "openai/gpt-5"),
		"thought_level":  fmt.Sprintf(set, "thought_level", "high"),
		"mode":           fmt.Sprintf(set, "mode", "plan"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := withReasoningModels(newFakeCrush("", nil))
			publish, never := make(chan struct{}), make(chan struct{})
			letPublish := sync.OnceFunc(func() { close(publish) })
			var answer answerHold
			r := startRawSessions(t, backend, []string{"/work/proj", "/work/proj"}, answer.option(),
				bridge.WithModePublishing(func(seq uint64, done bool) {
					switch {
					case done:
					case seq == 1:
						<-publish
					default:
						<-never // the request's own mode change: only the first shows the model
					}
				}))
			t.Cleanup(func() { letPublish(); close(never) })
			r.sendSetMode(101, "sess-2", "plan")
			r.responseTo(101) // the change is made and not yet published
			entered, letAnswer := answer.hold(t)
			r.send(request)
			receive(t, entered, "the response never had its options")

			pinElsewhere(backend, "sess-1")
			letPublish()
			require.Equal(t, elsewhereModel, r.nextConfig("sess-1")["model"], "the update overtakes the response")
			letAnswer()

			line := r.lineTo(100)
			require.Contains(t, line, defaultModel)
			require.Contains(t, line, `"currentValue":"plan"`)
			opts := r.nextConfig("sess-1") // fails the test when nothing more arrives
			assert.Equal(t, elsewhereModel, opts["model"])
			assert.Equal(t, "plan", opts["mode"])
		})
	}
}

// The responses to two changes of one session's model can be written in the other
// order. The editor still ends on the model Crush was given last.
func TestAModelResponseWrittenLateIsFollowedByTheLaterModel(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	var answer answerHold
	r := startRawSessions(t, backend, []string{"/work/proj"}, answer.option())
	entered, letAnswer := answer.hold(t)
	set := func(id int, model string) {
		r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/set_config_option","params":{"sessionId":"sess-1","configId":"model","value":%q}}`, id, model))
	}
	set(100, "openai/gpt-5")
	receive(t, entered, "the first response never had its options")
	set(101, elsewhereModel)
	require.Contains(t, r.lineTo(101), fmt.Sprintf(`"currentValue":%q`, elsewhereModel))
	letAnswer()

	require.Contains(t, r.lineTo(100), defaultModel)
	assert.Equal(t, elsewhereModel, r.nextConfig("sess-1")["model"])
}

// A model changed elsewhere, then found by the publication of the session's own
// mode change, is sent once, after the response that carries the older model.
func TestAModelFoundWhileTheOriginsResponseWaitsIsSentOnceAfterIt(t *testing.T) {
	t.Parallel()
	backend := withReasoningModels(newFakeCrush("", nil))
	publish, published, shown := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	letPublish := sync.OnceFunc(func() { close(publish) })
	var answer answerHold
	r := startRawSessions(t, backend, []string{"/work/proj"}, answer.option(),
		bridge.WithCommandsAdvertised(func(string) { shown <- struct{}{} }),
		bridge.WithModePublishing(func(_ uint64, done bool) {
			if done {
				close(published)
				return
			}
			<-publish
		}))
	t.Cleanup(letPublish)
	receive(t, shown, "session/new was never followed up") // showing it sends options too
	entered, letAnswer := answer.hold(t)
	r.sendSetModeOption(100, "sess-1", "plan")
	receive(t, entered, "the response never had its options")

	pinElsewhere(backend, "sess-1")
	letPublish()
	receive(t, published, "the mode change was never published")
	letAnswer()

	for _, l := range r.responseTo(100) {
		assert.NotEqual(t, "config_option_update", l.Params.Update.Kind, "the options wait for the response")
	}
	assert.Equal(t, elsewhereModel, r.nextConfig("sess-1")["model"])
	r.sendSetMode(101, "sess-1", "nowhere")
	for _, l := range r.responseTo(101) {
		assert.NotEqual(t, "config_option_update", l.Params.Update.Kind, "the options are sent once")
	}
}
