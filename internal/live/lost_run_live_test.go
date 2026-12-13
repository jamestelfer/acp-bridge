//go:build live

package live_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

// TestLostRun checks, against a real Crush, how a prompt ends whose run ends
// while the event stream is down (#127), and that one Crush still holds is not
// ended. The model is a local script, so it needs no credentials and no tokens,
// and it always starts its own Crush servers. Each case takes about 130 seconds,
// most of it timing.LostRunQuiet; they run in parallel.
func TestLostRun(t *testing.T) {
	// Another client's turn runs first and the editor's prompt queues behind it.
	// The other client cancels while the stream is down, which drops the queue.
	t.Run("queued_prompt_cancelled_in_the_gap", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.promptInAGap(t, func() {
			require.NoError(t, l.other.Cancel(t.Context(), l.sid))
			l.awaitIdle(t)
		})
		l.assertLost(t, done)
	})

	// The turn ahead fails while the stream is down. Crush leaves the prompt in
	// its queue and the session idle, and would run it after the next prompt.
	t.Run("turn_ahead_fails_in_the_gap", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.promptInAGap(t, func() {
			l.model.end(http.StatusBadRequest)
			l.awaitIdle(t)
		})
		l.assertLost(t, done)

		resp, err := l.bridge.conn.Prompt(t.Context(), acp.PromptRequest{SessionId: acp.SessionId(l.sid), Prompt: []acp.ContentBlock{acp.TextBlock("NEXT")}})
		require.NoError(t, err)
		assert.Equal(t, acp.StopReasonEndTurn, resp.StopReason)
		l.awaitIdle(t)
		assert.NotContains(t, l.model.asked(), "QUEUED", "the prompt reported as failed never runs")
	})

	// Crush reports the session idle while the hook of the turn ahead runs, with
	// the prompt still queued. The prompt waits, and answers with its own reply.
	t.Run("queued_prompt_waits_out_a_turn_end_hook", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, `,"hooks":{"TurnEnd":[{"command":"sleep 25"}]}`)
		done := l.promptInAGap(t, func() {
			l.model.end(http.StatusOK)
			l.awaitIdle(t)
		})
		r := awaitLostRun(t, done)
		require.NoError(t, r.err)
		assert.Equal(t, acp.StopReasonEndTurn, r.resp.StopReason)
		assert.Contains(t, l.bridge.ed.text(), "reply to QUEUED")
	})

	// The prompt's own run ends on a tool call while the stream is down. Crush
	// stores the tool's result after the finish, and the prompt still ends as the
	// run did.
	t.Run("own_run_ends_on_a_tool_call_in_the_gap", func(t *testing.T) {
		t.Parallel()
		l := startLostRun(t, "")
		done := l.promptAsync(t, "AHEAD CUTOFF")
		require.Eventually(t, func() bool { return strings.Contains(l.model.asked(), "CUTOFF") }, 30*time.Second, 50*time.Millisecond)
		open := l.proxy.gap()
		l.model.end(http.StatusOK)
		l.awaitIdle(t)
		open()
		r := awaitLostRun(t, done)
		require.NoError(t, r.err)
		assert.Equal(t, acp.StopReasonMaxTokens, r.resp.StopReason)
		assert.Contains(t, l.bridge.ed.text(), "reply to CUTOFF")
	})
}

type lostRun struct {
	model  *scriptedModel
	proxy  *gapProxy
	bridge *smokeBridge
	other  *crush.Workspace // another client of the same session
	cwd    string
	sid    string
}

type lostRunResult struct {
	resp acp.PromptResponse
	err  error
}

// startLostRun starts a Crush with a scripted model, and a bridge behind a
// proxy that can hold the event stream closed. extra is added to the config.
func startLostRun(t *testing.T, extra string) *lostRun {
	t.Helper()
	l := &lostRun{model: newScriptedModel(t)}
	home := t.TempDir()
	cfgDir, dataDir, cacheDir := filepath.Join(home, "config"), filepath.Join(home, "data"), filepath.Join(home, "cache")
	cwd := filepath.Join(home, "proj")
	for _, d := range []string{filepath.Join(cfgDir, "crush"), dataDir, cacheDir, cwd} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	l.cwd = cwd
	registerProject(cwd)
	cfg := fmt.Sprintf(`{"models":{"large":{"provider":"script","model":"script"},"small":{"provider":"script","model":"script"}},
		"providers":{"script":{"type":"openai-compat","base_url":%q,"api_key":"none",
		"models":[{"id":"script","name":"Script","context_window":100000,"default_max_tokens":1000}]}}%s}`, l.model.server.URL+"/v1", extra)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "crush", "crush.json"), []byte(cfg), 0o644))

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverURL := "http://" + ln.Addr().String()
	require.NoError(t, ln.Close())
	out := &syncBuffer{}
	cmd := exec.CommandContext(t.Context(), "crush", "server", "--host", serverURL)
	cmd.Env = append(isolatedNoCredsEnv(home, cfgDir, dataDir, cacheDir), "CRUSH_SERVER_IDLE_TIMEOUT=86400")
	cmd.Stdout, cmd.Stderr = out, out
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("crush server output:\n%s", out.String())
		}
	})
	client := crush.New(serverURL)
	require.Eventually(t, func() bool { return client.Ping(t.Context()) == nil }, 15*time.Second, 100*time.Millisecond)

	l.proxy = newGapProxy(t, serverURL)
	l.bridge = startSmokeBridge(t, t.Context(), smokeConfig{args: []string{"--crush-url", l.proxy.server.URL}})
	sess, err := l.bridge.conn.NewSession(t.Context(), acp.NewSessionRequest{Cwd: cwd, McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	l.sid = string(sess.SessionId)
	l.other, err = client.OpenWorkspace(t.Context(), cwd)
	require.NoError(t, err)
	_, err = l.other.Events(t.Context())
	require.NoError(t, err)
	return l
}

// promptAsync sends text as the editor's prompt.
func (l *lostRun) promptAsync(t *testing.T, text string) <-chan lostRunResult {
	t.Helper()
	done := make(chan lostRunResult, 1)
	go func() {
		resp, err := l.bridge.conn.Prompt(t.Context(), acp.PromptRequest{
			SessionId: acp.SessionId(l.sid), Prompt: []acp.ContentBlock{acp.TextBlock(text)},
		})
		done <- lostRunResult{resp, err}
	}()
	return done
}

// promptInAGap queues the editor's prompt behind another client's turn, then
// runs during with the bridge's event stream down.
func (l *lostRun) promptInAGap(t *testing.T, during func()) <-chan lostRunResult {
	t.Helper()
	require.NoError(t, l.other.Prompt(t.Context(), l.sid, crush.Prompt{Text: "AHEAD", RunID: "ahead"}))
	require.Eventually(t, func() bool { return strings.Contains(l.model.asked(), "AHEAD") }, 30*time.Second, 50*time.Millisecond,
		"the turn ahead started")
	done := l.promptAsync(t, "QUEUED")
	select {
	case <-l.proxy.prompted:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the prompt did not reach crush")
	}
	time.Sleep(time.Second) // Crush queues the prompt just after it answers
	open := l.proxy.gap()
	during()
	open()
	return done
}

// awaitIdle waits until Crush reports nothing running in the session.
func (l *lostRun) awaitIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		busy, err := l.other.SessionBusy(t.Context(), l.sid)
		return err == nil && !busy
	}, 30*time.Second, 50*time.Millisecond)
}

func (l *lostRun) assertLost(t *testing.T, done <-chan lostRunResult) {
	t.Helper()
	began := time.Now()
	r := awaitLostRun(t, done)
	reqErr, ok := errors.AsType[*acp.RequestError](r.err)
	require.True(t, ok, "got %+v, %v", r.resp, r.err)
	t.Logf("after %s the editor sees: %s", time.Since(began).Round(time.Second), reqErr.Message)
	assert.Contains(t, reqErr.Message, "crush is no longer running this prompt")
	assert.NotContains(t, l.model.asked(), "QUEUED")
}

func awaitLostRun(t *testing.T, done <-chan lostRunResult) lostRunResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Minute):
		require.FailNow(t, "the prompt hung")
		return lostRunResult{}
	}
}

// gapProxy fronts a Crush server and can hold the event stream closed.
type gapProxy struct {
	server   *httptest.Server
	prompted chan struct{} // closed once Crush has accepted a prompt

	mu     sync.Mutex
	opened chan struct{} // closed while the stream may be open
	drop   context.CancelFunc
}

func newGapProxy(t *testing.T, upstream string) *gapProxy {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1
	p := &gapProxy{prompted: make(chan struct{}), opened: make(chan struct{})}
	close(p.opened)
	var once sync.Once
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			p.mu.Lock()
			opened := p.opened
			p.mu.Unlock()
			select {
			case <-opened:
			case <-r.Context().Done():
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			p.mu.Lock()
			p.drop = cancel
			p.mu.Unlock()
			r = r.WithContext(ctx)
			defer func() { _ = recover() }() // the reverse proxy aborts a dropped stream by panicking
		}
		rp.ServeHTTP(w, r)
		if strings.HasSuffix(r.URL.Path, "/agent") && r.Method == http.MethodPost {
			once.Do(func() { close(p.prompted) })
		}
	}))
	t.Cleanup(func() {
		p.server.CloseClientConnections()
		p.server.Close()
	})
	return p
}

// gap drops the stream and refuses another until open is called.
func (p *gapProxy) gap() (open func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened = make(chan struct{})
	p.drop()
	return sync.OnceFunc(func() { close(p.opened) })
}

// scriptedModel is an OpenAI-compatible provider that replies to a prompt with
// its text, and holds the reply to AHEAD until end. Its reply to CUTOFF stops in
// a tool call.
type scriptedModel struct {
	server *httptest.Server
	ended  chan int

	mu      sync.Mutex
	prompts []string
}

func newScriptedModel(t *testing.T) *scriptedModel {
	t.Helper()
	m := &scriptedModel{ended: make(chan int, 1)}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		last := ""
		for _, msg := range body.Messages {
			if msg.Role == "user" {
				last = fmt.Sprint(msg.Content)
			}
		}
		if len(body.Tools) == 0 {
			last = "title" // Crush names a session without offering tools
		} else {
			m.mu.Lock()
			m.prompts = append(m.prompts, last)
			m.mu.Unlock()
		}
		if strings.Contains(last, "AHEAD") {
			select {
			case status := <-m.ended:
				if status != http.StatusOK {
					http.Error(w, `{"error":{"message":"scripted failure"}}`, status)
					return
				}
			case <-r.Context().Done():
				return
			}
		}
		name := "AHEAD"
		for _, n := range []string{"QUEUED", "NEXT", "CUTOFF", "title"} {
			if strings.Contains(last, n) {
				name = n
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		choices := []string{
			`{"index":0,"delta":{"role":"assistant","content":"reply to ` + name + `"}}`,
			`{"index":0,"delta":{},"finish_reason":"stop"}`,
		}
		if name == "CUTOFF" { // the reply reaches the token limit in a tool call
			choices = slices.Insert(choices[:1], 1,
				`{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"ls","arguments":"{}"}}]}}`,
				`{"index":0,"delta":{},"finish_reason":"length"}`)
		}
		for _, choice := range choices {
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"script\",\"choices\":[%s]}\n\n", choice)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(func() {
		m.server.CloseClientConnections()
		m.server.Close()
	})
	return m
}

// end lets the turn ahead finish, or fail with an HTTP status.
func (m *scriptedModel) end(status int) { m.ended <- status }

// asked is the prompts the model was asked to answer, one per line.
func (m *scriptedModel) asked() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.prompts, "\n")
}
