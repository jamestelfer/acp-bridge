// Package fakecrush is a stand-in for the Crush server, for tests.
//
// Handler serves the small part of the Crush HTTP API the bridge uses.
// MaybeRunAsServer lets a test binary act as the `crush` executable: spawn
// os.Args[0] with CRUSH_FAKE_SERVER set and call MaybeRunAsServer first in
// TestMain.
package fakecrush

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jamestelfer/acp-bridge/internal/crushserver"
)

// EnvMode selects how a re-executed test binary behaves as `crush server`:
// "serve" (default when set), "exit" (fail immediately), "silent" (run but
// never listen) or "wrapped" (run the "serve" server as a child, and exit with
// it, as an npm-installed crush does).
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
	// OnSteer is called with the session and text of each message a client adds
	// to a running turn, or would have: a prompt without a run ID.
	OnSteer func(sessionID, prompt string)
	// OnRelease is called with the client ID of each client that gives up
	// its hold on the workspace.
	OnRelease func(clientID string)
	// OnSessionModel is called with each model a client pins a session to.
	OnSessionModel func(sessionID string, model Model)
	// OnSubscribe is called with the client ID of each event-stream
	// subscription. The stream ends when the returned channel closes, as a
	// server that drops a slow client ends it; a nil channel never closes.
	OnSubscribe func(clientID string) <-chan struct{}
	// Large is the workspace's large model, which a session that is not
	// pinned runs on, as in Crush. Without one, an unpinned session runs on
	// none.
	Large Model
	// Stateful makes the server keep the sessions clients create, list them,
	// and forget the ones they delete, with an ID of its own for each. Without
	// it the server has one session, "sess-1", which is never gone: a bridge
	// started against it deletes it at exit every time.
	Stateful bool
	// Skills is the workspace's skill catalog, and SkillContent each skill's
	// SKILL.md by skill ID; reading any other skill answers 404.
	Skills       []Skill
	SkillContent map[string]string
	// MCPPrompts are the prompts of the workspace's MCP servers, and
	// MCPExpanded each one's text by client_id:prompt_id; expanding any other
	// answers 404.
	MCPPrompts  []MCPPrompt
	MCPExpanded map[string]string
	// OnSummarize is called with each session a client compacts.
	OnSummarize func(sessionID string)
	// Workspaces are workspaces already open on the server, returned by
	// GET /v1/workspaces. Each carries the sessions GET …/{id}/sessions serves.
	Workspaces []Workspace
}

// Workspace is an open workspace on the fake server, as GET /v1/workspaces
// returns it, with the sessions GET /v1/workspaces/{id}/sessions serves.
type Workspace struct {
	ID       string    `json:"id"`
	Path     string    `json:"path"`
	Sessions []Session `json:"-"`
}

// Session is a stored session as GET /v1/workspaces/{id}/sessions returns it.
type Session struct {
	ID           string `json:"id"`
	ParentID     string `json:"parent_session_id,omitzero"`
	Title        string `json:"title,omitzero"`
	MessageCount int64  `json:"message_count"`
	UpdatedAt    int64  `json:"updated_at,omitzero"`
}

// Skill is one entry of a skill catalog, as GET …/skills lists it.
type Skill struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Label         string `json:"label"`
	Source        string `json:"source"`
	UserInvocable bool   `json:"user_invocable"`
}

// MCPPrompt is one MCP prompt, as GET …/mcp/prompts lists it.
type MCPPrompt struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitzero"`
	Description string `json:"description,omitzero"`
	PromptID    string `json:"prompt_id"`
	ClientID    string `json:"client_id"`
}

// HoldPrompt in a prompt makes the fake start a run that ends only when the
// session is cancelled. The session is busy until then.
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
	Provider         string         `json:"provider"`
	Model            string         `json:"model"`
	ReasoningEffort  string         `json:"reasoning_effort,omitzero"`
	Think            bool           `json:"think,omitzero"`
	MaxTokens        int64          `json:"max_tokens,omitzero"`
	Temperature      *float64       `json:"temperature,omitzero"`
	TopP             *float64       `json:"top_p,omitzero"`
	TopK             *int64         `json:"top_k,omitzero"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitzero"`
	PresencePenalty  *float64       `json:"presence_penalty,omitzero"`
	ProviderOptions  map[string]any `json:"provider_options,omitempty"`
}

// FakeVersion is the Crush version the fake reports by default.
const FakeVersion = "v9.9.9-fake"

// Server is the fake server. It holds what Crush keeps in memory, which a
// restart loses.
type Server struct {
	http.Handler

	mu        sync.Mutex
	pins      map[string]Model
	mainAgent string   // the workspace's main agent; empty is coder
	sessions  []string // in creation order, when Hooks.Stateful
	created   int
	forgotten bool // restarted, and not opened since
	subs      subscribers
	held      map[string]string // the run ID of each session's held run
}

// Restart makes the server restart as Crush does: it forgets the workspace
// until a client opens it again, and the session pins and main agent it held in
// memory.
// Stored sessions survive.
func (s *Server) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgotten = true
	clear(s.pins)
	clear(s.held)
	s.mainAgent = ""
}

// Handler returns an http.Handler for the fake server.
func Handler(hooks Hooks) http.Handler { return NewServer(hooks) }

// NewServer returns the fake server.
func NewServer(hooks Hooks) *Server {
	s := &Server{pins: map[string]Model{}, held: map[string]string{}}
	mux := http.NewServeMux()
	s.Handler = mux
	s.workspaceRoutes(mux, hooks)
	s.agentRoutes(mux, hooks)
	s.sessionRoutes(mux, hooks)
	commandRoutes(mux, hooks)
	return s
}

// Publish sends one event, its data field as given, to every open event
// stream.
func (s *Server) Publish(data []byte) { s.subs.publish(data) }

// commandRoutes serves compaction, skills and MCP prompts.
func commandRoutes(mux *http.ServeMux, hooks Hooks) {
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent/sessions/{sid}/summarize", func(_ http.ResponseWriter, r *http.Request) {
		if hooks.OnSummarize != nil {
			hooks.OnSummarize(r.PathValue("sid"))
		}
	})
	mux.HandleFunc("GET /v1/workspaces/ws-1/skills", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, append([]Skill{}, hooks.Skills...))
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/skills/read", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SkillID string `json:"skill_id"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		content, ok := hooks.SkillContent[body.SkillID]
		if !ok {
			http.Error(w, `{"message":"skill not found"}`, http.StatusNotFound)
			return
		}
		name := ""
		for _, sk := range hooks.Skills {
			if sk.ID == body.SkillID {
				name = sk.Name
			}
		}
		_ = json.MarshalWrite(w, map[string]any{"content": []byte(content), "result": map[string]string{"name": name}})
	})
	mux.HandleFunc("GET /v1/workspaces/ws-1/mcp/prompts", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, append([]MCPPrompt{}, hooks.MCPPrompts...))
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/mcp/get-prompt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientID string `json:"client_id"`
			PromptID string `json:"prompt_id"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		text, ok := hooks.MCPExpanded[body.ClientID+":"+body.PromptID]
		if !ok {
			http.Error(w, `{"message":"prompt not found"}`, http.StatusNotFound)
			return
		}
		_ = json.MarshalWrite(w, map[string]string{"prompt": text})
	})
}

// workspaceRoutes serves opening, releasing and subscribing to the workspace.
func (s *Server) workspaceRoutes(mux *http.ServeMux, hooks Hooks) {
	reported := cmp.Or(hooks.Version, FakeVersion)
	mux.HandleFunc("GET /v1/health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /_fake/env", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, os.Getenv(r.URL.Query().Get("name"))) //nolint:gosec // test fake; plain text, not HTML
	})
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, append([]Workspace{}, hooks.Workspaces...))
	})
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path string `json:"path"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		s.mu.Lock()
		s.forgotten = false
		s.mu.Unlock()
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
		s.mu.Lock()
		forgotten := s.forgotten
		s.mu.Unlock()
		if forgotten || (hooks.Forgotten != nil && hooks.Forgotten()) {
			http.Error(w, `{"message":"workspace not found"}`, http.StatusNotFound)
			return
		}
		var drop <-chan struct{}
		if hooks.OnSubscribe != nil {
			drop = hooks.OnSubscribe(r.URL.Query().Get("client_id"))
		}
		// Subscribe before the headers go out: a client that sees the stream open
		// may publish at once, and an event sent before the subscription is missed.
		events, unsubscribe := s.subs.add()
		defer unsubscribe()
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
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
}

// agentRoutes serves the agent: a prompt, the main agent, and a session's model
// and busy state.
func (s *Server) agentRoutes(mux *http.ServeMux, hooks Hooks) {
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent", s.promptRoute(hooks))
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent/sessions/{sid}/cancel", s.cancelRoute)
	mux.HandleFunc("GET /v1/workspaces/ws-1/agent", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		agent := cmp.Or(s.mainAgent, "coder")
		s.mu.Unlock()
		_ = json.MarshalWrite(w, map[string]any{"is_ready": true, "is_busy": false, "main_agent": agent})
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/agent/main", func(_ http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID string `json:"agent_id"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		s.mu.Lock()
		s.mainAgent = body.AgentID
		s.mu.Unlock()
	})
	// A session that is not pinned runs on the large model the hooks name, as
	// in Crush; without one it runs on none, as in a workspace without an
	// agent.
	mux.HandleFunc("GET /v1/workspaces/ws-1/agent/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("sid")
		s.mu.Lock()
		pin, ok := s.pins[sid]
		_, busy := s.held[sid]
		s.mu.Unlock()
		if !ok {
			pin = hooks.Large
		}
		_ = json.MarshalWrite(w, map[string]any{
			"id": sid, "is_busy": busy, "model": map[string]string{"id": pin.Model}, "model_cfg": pin,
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
		s.mu.Lock()
		s.pins[r.PathValue("sid")] = body.Model
		s.mu.Unlock()
		if hooks.OnSessionModel != nil {
			hooks.OnSessionModel(r.PathValue("sid"), body.Model)
		}
	})
}

// sessionRoutes serves the sessions a client creates, lists and deletes.
func (s *Server) sessionRoutes(mux *http.ServeMux, hooks Hooks) {
	mux.HandleFunc("POST /v1/workspaces/ws-1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		id := "sess-1"
		if hooks.Stateful {
			s.mu.Lock()
			s.created++
			id = fmt.Sprintf("sess-%d", s.created)
			s.sessions = append(s.sessions, id)
			s.mu.Unlock()
		}
		_ = json.MarshalWrite(w, map[string]string{"id": id})
	})
	mux.HandleFunc("POST /v1/workspaces/ws-1/current-session", func(http.ResponseWriter, *http.Request) {})
	// sess-1 never holds messages, so a bridge deletes it when it exits.
	mux.HandleFunc("GET /v1/workspaces/{wid}/sessions", func(w http.ResponseWriter, r *http.Request) {
		wid := r.PathValue("wid")
		for _, ws := range hooks.Workspaces {
			if ws.ID == wid {
				_ = json.MarshalWrite(w, append([]Session{}, ws.Sessions...))
				return
			}
		}
		if wid != "ws-1" {
			http.Error(w, `{"message":"workspace not found"}`, http.StatusNotFound)
			return
		}
		if !hooks.Stateful {
			_, _ = w.Write([]byte(`[{"id":"sess-1","message_count":0}]`))
			return
		}
		s.mu.Lock()
		list := make([]map[string]any, 0, len(s.sessions))
		for _, id := range s.sessions {
			list = append(list, map[string]any{"id": id, "message_count": 0})
		}
		s.mu.Unlock()
		_ = json.MarshalWrite(w, list)
	})
	mux.HandleFunc("GET /v1/workspaces/ws-1/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		if hooks.Stateful && !s.stores(r.PathValue("sid")) {
			noSession(w)
			return
		}
		_ = json.MarshalWrite(w, map[string]any{"id": r.PathValue("sid"), "message_count": 0})
	})
	mux.HandleFunc("DELETE /v1/workspaces/ws-1/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		if hooks.Stateful && !s.stores(r.PathValue("sid")) {
			noSession(w)
			return
		}
		s.mu.Lock()
		s.sessions = slices.DeleteFunc(s.sessions, func(id string) bool { return id == r.PathValue("sid") })
		s.mu.Unlock()
		if hooks.OnDelete != nil {
			hooks.OnDelete(r.PathValue("sid"))
		}
	})
}

// stores reports whether a stateful server has the session.
func (s *Server) stores(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.sessions, id)
}

// noSession answers a request about an unknown session as Crush v0.105.0 does.
func noSession(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"message":"sql: no rows in result set"}`))
}

// promptRoute answers a prompt at once, with its run's run_complete on the
// event streams, unless the prompt contains HoldPrompt: that run is held. A
// prompt without a run ID joins a held run as Crush folds one in, as a user
// message with no run_complete; in an idle session it gets a run of its own,
// whose run_complete has no run ID.
func (s *Server) promptRoute(hooks Hooks) http.HandlerFunc {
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
		steer := body.RunID == ""
		if steer {
			if hooks.OnSteer != nil {
				hooks.OnSteer(body.SessionID, body.Prompt)
			}
		} else if hooks.OnPrompt != nil {
			hooks.OnPrompt(body.SessionID, body.Prompt)
		}
		hold := strings.Contains(body.Prompt, HoldPrompt)
		s.mu.Lock()
		_, running := s.held[body.SessionID]
		if hold && !running {
			s.held[body.SessionID] = body.RunID
		}
		s.mu.Unlock()
		if hold || steer {
			s.publish("message", "created", map[string]any{
				"id": "user-" + cmp.Or(body.RunID, "steer"), "session_id": body.SessionID, "role": "user",
				"parts": []any{map[string]any{"type": "text", "data": map[string]any{"text": body.Prompt}}},
			})
		}
		if hold {
			s.publish("message", "created", map[string]any{
				"id": "msg-" + body.RunID, "session_id": body.SessionID, "role": "assistant", "parts": []any{},
			})
		}
		if hold || running && body.RunID == "" {
			return
		}
		s.publish("run_complete", "updated", map[string]any{
			"session_id": body.SessionID, "run_id": body.RunID, "message_id": "msg-" + body.RunID, "text": "done",
		})
	}
}

// cancelRoute ends the session's held run, if it has one.
func (s *Server) cancelRoute(_ http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	s.mu.Lock()
	runID, running := s.held[sid]
	delete(s.held, sid)
	s.mu.Unlock()
	if running {
		s.publish("run_complete", "updated", map[string]any{"session_id": sid, "run_id": runID, "cancelled": true})
	}
}

// publish sends an event of the kind Crush wraps twice.
func (s *Server) publish(kind, change string, payload map[string]any) {
	event, _ := json.Marshal(map[string]any{"type": kind, "payload": map[string]any{"type": change, "payload": payload}})
	s.subs.publish(event)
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
	case "wrapped":
		runWrapped()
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
		// It sets the error out as Crush does.
		fmt.Fprintf(os.Stderr, "          \n   ERROR  \n          \n  Server error: failed to listen on %s: %v.     \n\n", addr, err)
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

// runWrapped runs this binary as a "serve" server in a child process, waits
// for it and exits.
func runWrapped() {
	cmd := exec.CommandContext(context.Background(), os.Args[0], os.Args[1:]...) //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), EnvMode+"=serve")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "fake crush: wrapped server:", err)
		os.Exit(1)
	}
	os.Exit(0)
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
