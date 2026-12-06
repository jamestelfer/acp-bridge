// Package fakecrush is a stand-in for the Crush server, for tests.
//
// Handler serves the small part of the Crush HTTP API the bridge uses.
// MaybeRunAsServer lets a test binary act as the `crush` executable: spawn
// os.Args[0] with CRUSH_FAKE_SERVER set and call MaybeRunAsServer first in
// TestMain.
package fakecrush

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
)

// EnvMode selects how a re-executed test binary behaves as `crush server`:
// "serve" (default when set), "exit" (fail immediately) or "silent" (run but
// never listen).
const EnvMode = "CRUSH_FAKE_SERVER"

// EnvSlowStartIfExists names a file; while it exists, a fake server takes
// slowStart to begin listening.
const EnvSlowStartIfExists = "CRUSH_FAKE_SLOW_START_IF_EXISTS"

const slowStart = 30 * time.Second

// Hooks configure the fake server and report what a client asks it to do.
// Nil hooks are skipped.
type Hooks struct {
	// Version is the Crush version reported when a workspace opens;
	// FakeVersion when empty.
	Version string
	// OnOpen is called with the path of each workspace the client opens.
	OnOpen func(path string)
	// OnInitAgent is called with the interactivity a client asks for each
	// time it initialises the workspace's agent.
	OnInitAgent func(interactive bool)
	// Forgotten reports whether the server has forgotten the workspace, as
	// one that restarted has: event subscriptions answer 404 while it
	// returns true.
	Forgotten func() bool
	// OnDelete is called with the ID of each session the client deletes.
	OnDelete func(sessionID string)
	// OnPrompt is called with the session and text of each prompt a client sends.
	OnPrompt func(sessionID, prompt string)
	// OnRelease is called with the client ID of each client that gives up
	// its hold on the workspace.
	OnRelease func(clientID string)
	// OnSessionModel is called with each model a client pins a session to.
	OnSessionModel func(sessionID string, model Model)
	// OnSubscribe is called with the client ID of each event-stream
	// subscription. The stream ends when the returned channel closes, as a
	// server that drops a slow client ends it; a nil channel never closes.
	OnSubscribe func(clientID string) <-chan struct{}
}

// HoldPrompt in a prompt makes the fake start a run that never ends.
const HoldPrompt = "HOLD"

// subscribers are the open event streams of a fake server.
type subscribers struct {
	mu   sync.Mutex
	list map[chan []byte]struct{}
}

func (s *subscribers) add() (events <-chan []byte, remove func()) {
	ch := make(chan []byte, 16)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list == nil {
		s.list = map[chan []byte]struct{}{}
	}
	s.list[ch] = struct{}{}
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.list, ch)
	}
}

func (s *subscribers) publish(event []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.list {
		select {
		case ch <- event:
		default: // a stream that is not reading misses it
		}
	}
}

// Model names a model as Crush's config.SelectedModel does.
type Model struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// FakeVersion is the Crush version the fake reports by default.
const FakeVersion = "v9.9.9-fake"

// Handler returns an http.Handler for the fake server.
func Handler(hooks Hooks) http.Handler {
	reported := cmp.Or(hooks.Version, FakeVersion)
	var mu sync.Mutex
	pins := map[string]Model{}
	subs := &subscribers{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /_fake/env", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, os.Getenv(r.URL.Query().Get("name"))) //nolint:gosec // test fake; plain text, not HTML
	})
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path string `json:"path"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		if hooks.OnOpen != nil {
			hooks.OnOpen(body.Path)
		}
		_ = json.MarshalWrite(w, map[string]string{"id": "ws-1", "version": reported})
	})
	mux.HandleFunc("DELETE /v1/workspaces/ws-1", func(_ http.ResponseWriter, r *http.Request) {
		if hooks.OnRelease != nil {
			hooks.OnRelease(r.URL.Query().Get("client_id"))
		}
	})
	// Crush after v0.104.0 builds the agent only when a client asks; earlier
	// versions answer the same way with the agent already built.
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent/init", func(_ http.ResponseWriter, r *http.Request) {
		var body struct {
			Interactive bool `json:"interactive"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		if hooks.OnInitAgent != nil {
			hooks.OnInitAgent(body.Interactive)
		}
	})
	mux.HandleFunc("GET /v1/workspaces/ws-1/events", func(w http.ResponseWriter, r *http.Request) {
		if hooks.Forgotten != nil && hooks.Forgotten() {
			http.Error(w, `{"message":"workspace not found"}`, http.StatusNotFound)
			return
		}
		var drop <-chan struct{}
		if hooks.OnSubscribe != nil {
			drop = hooks.OnSubscribe(r.URL.Query().Get("client_id"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		events, unsubscribe := subs.add()
		defer unsubscribe()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-drop:
				return
			case data := <-events:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
				w.(http.Flusher).Flush()
			}
		}
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent", promptRoute(hooks, subs))
	// The fake has no models of its own, so a session it has not pinned runs
	// on none, as one in a workspace without an agent does.
	mux.HandleFunc("GET /v1/workspaces/ws-1/agent/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("sid")
		mu.Lock()
		pin := pins[sid]
		mu.Unlock()
		_ = json.MarshalWrite(w, map[string]any{
			"id": sid, "is_busy": false, "model": map[string]string{"id": pin.Model}, "model_cfg": pin,
		})
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent/sessions/{sid}/model", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model Model `json:"model"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil || body.Model.Model == "" {
			http.Error(w, `{"message":"failed to decode request"}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		pins[r.PathValue("sid")] = body.Model
		mu.Unlock()
		if hooks.OnSessionModel != nil {
			hooks.OnSessionModel(r.PathValue("sid"), body.Model)
		}
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sess-1"}`))
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/current-session", func(http.ResponseWriter, *http.Request) {})
	// sess-1 never holds messages, so a bridge deletes it when it exits.
	mux.HandleFunc("GET /v1/workspaces/ws-1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"sess-1","message_count":0}]`))
	})
	mux.HandleFunc("DELETE /v1/workspaces/ws-1/sessions/{sid}", func(_ http.ResponseWriter, r *http.Request) {
		if hooks.OnDelete != nil {
			hooks.OnDelete(r.PathValue("sid"))
		}
	})
	return mux
}

// promptRoute answers a prompt at once, with its run's run_complete on the
// event streams, unless the prompt contains HoldPrompt: that run never ends.
func promptRoute(hooks Hooks, subs *subscribers) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionID string `json:"session_id"`
			Prompt    string `json:"prompt"`
			RunID     string `json:"run_id"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			http.Error(w, `{"message":"failed to decode request"}`, http.StatusBadRequest)
			return
		}
		if hooks.OnPrompt != nil {
			hooks.OnPrompt(body.SessionID, body.Prompt)
		}
		if strings.Contains(body.Prompt, HoldPrompt) {
			return
		}
		event, _ := json.Marshal(map[string]any{"type": "run_complete", "payload": map[string]any{
			"type": "updated", "payload": map[string]string{
				"session_id": body.SessionID, "run_id": body.RunID, "message_id": "msg-" + body.RunID, "text": "done",
			},
		}})
		subs.publish(event)
	}
}

// MaybeRunAsServer turns the process into a fake `crush server` when EnvMode
// is set, and never returns in that case. Otherwise it does nothing.
func MaybeRunAsServer() {
	mode := os.Getenv(EnvMode)
	if mode == "" {
		return
	}

	switch mode {
	case "exit":
		fmt.Fprintln(os.Stderr, "fake crush: refusing to start")
		os.Exit(3)
	case "silent":
		time.Sleep(time.Minute)
		os.Exit(0)
	}

	if flag := os.Getenv(EnvSlowStartIfExists); flag != "" {
		if _, err := os.Stat(flag); err == nil { //nolint:gosec // a test knob, set by the test that runs this binary
			time.Sleep(slowStart)
		}
	}
	network, addr := hostArg(os.Args[1:])
	ln, err := listen(network, addr)
	if err != nil {
		// Like Crush, a server that finds its address taken gives up.
		fmt.Fprintln(os.Stderr, "fake crush:", err)
		os.Exit(1)
	}
	logFile := openLog(network, addr)
	exit := func() {
		_ = ln.Close() // removes a Unix socket file
		if logFile != nil {
			_ = logFile.Close()
		}
		os.Exit(0)
	}

	mux := http.NewServeMux()
	// A test reads deletions from the bridge's log of the child's output.
	mux.Handle("/", Handler(Hooks{
		OnDelete: func(sid string) { fmt.Fprintln(os.Stderr, "fake crush: deleted session", sid) },
		OnPrompt: func(sid, _ string) { fmt.Fprintln(os.Stderr, "fake crush: prompt in session", sid) },
	}))
	mux.HandleFunc("GET /_fake/pid", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, os.Getpid())
	})
	mux.HandleFunc("POST /_fake/exit", func(http.ResponseWriter, *http.Request) {
		fmt.Fprintln(os.Stderr, "fake crush: exiting")
		go func() {
			time.Sleep(50 * time.Millisecond)
			exit()
		}()
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		<-stop
		exit()
	}()
	fmt.Fprintln(os.Stderr, "fake crush: listening on", network, addr)
	if err := srv.Serve(ln); err != nil {
		fmt.Fprintln(os.Stderr, "fake crush:", err)
		os.Exit(1)
	}
}

// safeName matches the characters Crush replaces to name a server's cache
// directory (Crush 0.102.0, internal/cmd/root.go safeNameRegexp).
var safeName = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// openLog opens the server log where Crush keeps it,
// $CRUSH_CACHE_DIR/server-<safe host>/crush.log, and holds it open as Crush
// does. It writes nothing unless a test sets CRUSH_CACHE_DIR, so the fake
// never touches the real cache.
func openLog(network, addr string) *os.File {
	cache := os.Getenv("CRUSH_CACHE_DIR")
	if cache == "" {
		return nil
	}
	dir := filepath.Join(cache, "server-"+safeName.ReplaceAllString(network+"://"+addr, "_"))
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // test fake; the test chooses the directory
		fmt.Fprintln(os.Stderr, "fake crush:", err)
		os.Exit(1)
	}
	f, err := os.OpenFile(filepath.Join(dir, "crush.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // test fake; the test chooses the directory
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake crush:", err)
		os.Exit(1)
	}
	_, _ = fmt.Fprintln(f, `{"msg":"Starting Crush server..."}`)
	return f
}

// hostArg returns the listen address from `--host <url>` in args. Without
// one, the fake listens where Crush's default server does. Like Crush, it
// takes everything after a socket or pipe URL's "://" as the address, so a
// pipe may be written with backslashes.
func hostArg(args []string) (network, addr string) {
	for i, a := range args {
		if a == "--host" && i+1 < len(args) {
			scheme, rest, _ := strings.Cut(args[i+1], "://")
			switch scheme {
			case "unix", "npipe":
				return scheme, rest
			}
			u, err := url.Parse(args[i+1])
			if err != nil {
				break
			}
			return "tcp", u.Host
		}
	}
	scheme, rest, _ := strings.Cut(crushserver.SharedURL(crushserver.DefaultSocket()), "://")
	return scheme, rest
}
