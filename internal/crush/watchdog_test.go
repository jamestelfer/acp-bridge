package crush_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
	"github.com/jamestelfer/acp-bridge/internal/diag/diagtest"
)

// quietStream serves a Crush whose event stream sends its headers and then
// nothing, until send closes; /health answers as health says.
func quietStream(t *testing.T, health func(http.ResponseWriter, *http.Request)) (srv *httptest.Server, send chan struct{}, probes *atomic.Int32) {
	t.Helper()
	send = make(chan struct{})
	probes = new(atomic.Int32)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
		case r.URL.Path == "/v1/health":
			probes.Add(1)
			health(w, r)
		case strings.HasSuffix(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-send:
				_, _ = w.Write([]byte("data: {\"type\":\"late\"}\n\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, send, probes
}

// A stream that goes quiet while Crush does not answer its health check is
// ended, with the reason on its span, within the idle time plus the ping's.
func TestSilentStreamEndsWhenTheHealthCheckFails(t *testing.T) {
	srv, _, probes := quietStream(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) })
	ctx, rec := diagtest.NewUnchecked(t)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(ctx, "/p")
	require.NoError(t, err)
	c.SetStreamIdle(50 * time.Millisecond)
	events, err := ws.Events(ctx)
	require.NoError(t, err)

	began := time.Now()
	select {
	case _, open := <-events:
		assert.False(t, open, "the stream ends")
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the silent stream never ended")
	}

	assert.Less(t, time.Since(began), time.Second)
	assert.Positive(t, probes.Load())
	require.Eventually(t, func() bool {
		for _, r := range rec.Records() {
			if r.Msg() == "span.end" && strings.Contains(r.String("error"), "event stream idle") {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "the stream's span records why it ended")
}

// A health check that itself hangs is bound by the call wait, so the stream
// still ends within the idle time plus that wait.
func TestSilentStreamEndsWhenTheHealthCheckHangs(t *testing.T) {
	release := make(chan struct{})
	srv, _, _ := quietStream(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetWaits(50*time.Millisecond, time.Minute, time.Minute)
	c.SetStreamIdle(50 * time.Millisecond)
	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	began := time.Now()
	select {
	case _, open := <-events:
		assert.False(t, open)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the silent stream never ended")
	}

	assert.Less(t, time.Since(began), time.Second)
}

// A quiet stream whose server answers its health check stays open, however
// many idle times pass, and still delivers.
func TestSilentStreamStaysOpenWhileTheServerAnswers(t *testing.T) {
	srv, send, probes := quietStream(t, func(http.ResponseWriter, *http.Request) {})
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetStreamIdle(40 * time.Millisecond)
	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	require.Eventually(t, func() bool { return probes.Load() >= 3 }, 2*time.Second, 10*time.Millisecond,
		"the server is asked again after each idle time")
	close(send)

	select {
	case data, open := <-events:
		require.True(t, open, "the stream is still open")
		assert.JSONEq(t, `{"type":"late"}`, string(data))
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the stream did not deliver after the quiet")
	}
}

// A stream that keeps speaking is never asked about.
func TestBusyStreamIsNotProbed(t *testing.T) {
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
		case r.URL.Path == "/v1/health":
			probes.Add(1)
		case strings.HasSuffix(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; i < 20 && r.Context().Err() == nil; i++ {
				_, _ = w.Write([]byte(": keepalive\n\n"))
				w.(http.Flusher).Flush()
				time.Sleep(10 * time.Millisecond)
			}
		}
	}))
	t.Cleanup(srv.Close)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetStreamIdle(100 * time.Millisecond)
	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	for range events {
	}

	assert.Zero(t, probes.Load(), "comment lines count as the stream speaking")
}

// A stream that speaks once and then falls silent is found within one idle
// time of its last line plus the ping, not two: the timer set while it was
// speaking must not wait a full idle time again.
func TestStreamThatSpeaksThenGoesSilentIsFoundWithinOneIdleTime(t *testing.T) {
	const idle = 200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
		case r.URL.Path == "/v1/health":
			http.Error(w, "down", http.StatusServiceUnavailable)
		case strings.HasSuffix(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush() // the headers go now; the line comes later
			time.Sleep(idle / 4)     // the first idle timer fires after the line below
			_, _ = w.Write([]byte("data: {\"type\":\"once\"}\n\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetStreamIdle(idle)
	began := time.Now()
	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	data, open := <-events
	require.True(t, open)
	assert.JSONEq(t, `{"type":"once"}`, string(data))
	select {
	case _, open := <-events:
		assert.False(t, open)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the silent stream never ended")
	}

	assert.Less(t, time.Since(began), 350*time.Millisecond, "one idle time after the line at 50 ms, plus the ping (about 307 ms here); a full idle time again ends at about 456 ms")
}

// A caller that stops the stream while a failing health check is in flight
// stopped it: the span does not blame the server. The race is between the
// stream ending and the watchdog noting the failed probe, so it is run many
// times.
func TestStoppingAStreamDuringAFailingProbeIsNotReportedAsIdle(t *testing.T) {
	srv, _, probes := quietStream(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // the probe is in flight until the caller stops the stream
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	ctx, rec := diagtest.NewUnchecked(t)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(ctx, "/p")
	require.NoError(t, err)
	c.SetStreamIdle(5 * time.Millisecond)

	for range 40 {
		before := probes.Load()
		streamCtx, stop := context.WithCancel(ctx)
		events, err := ws.Events(streamCtx)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return probes.Load() > before }, 2*time.Second, time.Millisecond, "the probe is in flight")
		stop()
		select {
		case _, open := <-events:
			assert.False(t, open)
		case <-time.After(2 * time.Second):
			require.FailNow(t, "the stopped stream never ended")
		}
	}

	time.Sleep(50 * time.Millisecond) // the last span's end record
	for _, r := range rec.Records() {
		assert.NotContains(t, r.String("error"), "event stream idle", "a stream the caller stopped is not an idle one")
	}
}
