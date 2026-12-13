package crush_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jamestelfer/acp-bridge/internal/crush"
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// request is one recorded call to the fake Crush server.
type request struct {
	Method string
	Path   string
	Query  map[string]string
	Body   map[string]any
}

// fakeServer records requests and replies from a handler table.
type fakeServer struct {
	*httptest.Server

	mu       sync.Mutex
	requests []request
}

func newFakeServer(t *testing.T, routes map[string]http.HandlerFunc) *fakeServer {
	t.Helper()

	f := &fakeServer{}
	mux := http.NewServeMux()
	for pattern, h := range routes {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.record(r)
			h(w, r)
		})
	}
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) record(r *http.Request) {
	rec := request{Method: r.Method, Path: r.URL.Path, Query: map[string]string{}}
	for k, v := range r.URL.Query() {
		rec.Query[k] = v[0]
	}
	if body, _ := io.ReadAll(r.Body); len(body) > 0 {
		_ = json.Unmarshal(body, &rec.Body)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, rec)
}

func (f *fakeServer) first() request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[0]
}

func (f *fakeServer) last() request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, v)
}

func TestOpenWorkspaceRegistersProjectWithClientID(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "ws-1", "path": "/work/proj"})
		},
	})

	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)

	require.Equal(t, "ws-1", ws.ID())
	req := srv.first()
	require.Equal(t, "/v1/workspaces", req.Path)
	require.Equal(t, "/work/proj", req.Body["path"])
	require.Regexp(t, uuidRE, req.Body["client_id"], "Crush rejects client IDs that are not UUIDs")
}

// openWithInit opens a workspace against a fake whose POST /agent/init is
// served by init.
func openWithInit(t *testing.T, init http.HandlerFunc) (*crush.Workspace, *fakeServer, error) {
	t.Helper()

	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "ws-1"})
		},
		"POST /v1/workspaces/ws-1/agent/init": init,
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	return ws, srv, err
}

func TestOpenWorkspaceAsksForAnInteractiveAgent(t *testing.T) {
	// Crush after v0.104.0 builds no agent until a client asks for one.
	ws, srv, err := openWithInit(t, func(http.ResponseWriter, *http.Request) {})
	require.NoError(t, err)
	require.NotNil(t, ws)

	reqs := srv.all()
	require.Len(t, reqs, 2)
	assert.Equal(t, "/v1/workspaces", reqs[0].Path)
	assert.Equal(t, request{
		Method: http.MethodPost, Path: "/v1/workspaces/ws-1/agent/init",
		Query: map[string]string{}, Body: map[string]any{"interactive": true},
	}, reqs[1])
}

func TestOpenWorkspaceIgnoresAServerWithoutAgentInit(t *testing.T) {
	ws, _, err := openWithInit(t, crushError(http.StatusNotFound, "404 page not found"))

	require.NoError(t, err)
	assert.Equal(t, "ws-1", ws.ID())
}

func TestOpenWorkspaceWithoutAProviderStillOpens(t *testing.T) {
	// Crush cannot build an agent without a usable provider, and refuses the
	// prompt later with ErrNoProvider, which the bridge explains.
	ws, _, err := openWithInit(t, crushError(http.StatusInternalServerError, "coder agent configuration is missing"))

	require.NoError(t, err)
	assert.Equal(t, "ws-1", ws.ID())
}

func TestOpenWorkspaceFailsWhenAgentInitFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{"forbidden", http.StatusForbidden, "forbidden"},
		{"server error", http.StatusInternalServerError, "failed to create coordinator"},
		{"bad gateway", http.StatusBadGateway, "upstream gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _, err := openWithInit(t, crushError(tc.status, tc.message))

			require.Error(t, err)
			assert.Nil(t, ws)
			assert.Contains(t, err.Error(), "open workspace: init agent: POST /workspaces/ws-1/agent/init")
			assert.Contains(t, err.Error(), http.StatusText(tc.status))
			assert.Contains(t, err.Error(), tc.message)
			require.NotErrorIs(t, err, crush.ErrNotFound)
			require.NotErrorIs(t, err, crush.ErrNoProvider)
		})
	}
}

func TestOpenWorkspaceFailsWhenAgentInitLosesTheConnection(t *testing.T) {
	ws, _, err := openWithInit(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, hijackErr := http.NewResponseController(w).Hijack()
		if hijackErr == nil {
			_ = conn.Close()
		}
	})

	require.Error(t, err)
	assert.Nil(t, ws)
	assert.Contains(t, err.Error(), "open workspace: init agent")
}

// openFake returns a workspace opened against a fake with the given extra routes.
func openFake(t *testing.T, routes map[string]http.HandlerFunc) (*crush.Workspace, *fakeServer) {
	t.Helper()

	routes["POST /v1/workspaces"] = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"id": "ws-1"})
	}
	withAgentInit(routes)
	srv := newFakeServer(t, routes)
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	require.NoError(t, err)
	return ws, srv
}

// withAgentInit serves POST /agent/init for ws-1 as Crush does when it builds
// the agent, unless routes already serve it.
func withAgentInit(routes map[string]http.HandlerFunc) {
	const initRoute = "POST /v1/workspaces/ws-1/agent/init"
	if _, ok := routes[initRoute]; !ok {
		routes[initRoute] = func(http.ResponseWriter, *http.Request) {}
	}
}

func TestNewSessionReturnsServerAssignedID(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/sessions": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "sess-9", "title": "acp"})
		},
	})

	id, err := ws.NewSession(t.Context(), "acp")
	require.NoError(t, err)

	require.Equal(t, "sess-9", id)
	require.Equal(t, "acp", srv.last().Body["title"])
}

func TestSetCurrentSessionIdentifiesTheClient(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/current-session": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, ws.SetCurrentSession(t.Context(), "sess-9"))

	req := srv.last()
	require.Equal(t, "sess-9", req.Body["session_id"])
	require.Regexp(t, uuidRE, req.Query["client_id"],
		"permission prompts are only delivered to the client viewing the session")
}

func TestPromptSendsTextToSession(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})

	require.NoError(t, ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello"}))

	req := srv.last()
	require.Equal(t, "sess-9", req.Body["session_id"])
	require.Equal(t, "hello", req.Body["prompt"])
	assert.NotContains(t, req.Body, "hidden_user_message")
	assert.NotContains(t, req.Body, "attachments", "a text-only prompt sends no attachments")
}

func TestPromptSendsItsRunID(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})

	require.NoError(t, ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello", RunID: "run-1"}))

	assert.Equal(t, "run-1", srv.last().Body["run_id"], "Crush echoes the run ID on the run's run_complete")
}

func TestEveryPromptCarriesAFreshRunID(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})

	require.NoError(t, ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "one"}))
	first := srv.last().Body["run_id"]
	require.NoError(t, ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "two"}))
	second := srv.last().Body["run_id"]

	assert.Regexp(t, uuidRE, first)
	assert.Regexp(t, uuidRE, second)
	assert.NotEqual(t, first, second)
}

func TestNewRunIDIsAFreshUUID(t *testing.T) {
	a, b := crush.NewRunID(), crush.NewRunID()

	assert.Regexp(t, uuidRE, a)
	assert.NotEqual(t, a, b)
}

func TestPromptSendsAttachmentsAsCrushEncodesThem(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})

	require.NoError(t, ws.Prompt(t.Context(), "sess-9", crush.Prompt{
		Text: "what is this?",
		Attachments: []crush.Attachment{
			{FilePath: "/work/proj/logo.png", FileName: "logo.png", MimeType: "image/png", Content: []byte("PNG")},
		},
	}))

	require.Equal(t, []any{map[string]any{
		"file_path": "/work/proj/logo.png",
		"file_name": "logo.png",
		"mime_type": "image/png",
		"content":   "UE5H", // Crush's proto.Attachment carries content as standard base64
	}}, srv.last().Body["attachments"])
}

func TestPromptWhileBusyReturnsErrBusy(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"busy"}`, http.StatusConflict)
		},
	})

	err := ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello"})

	require.ErrorIs(t, err, crush.ErrBusy)
}

// Crush folds a prompt into the running turn only when it carries no run ID.
func TestSteerSendsAMessageWithoutARunID(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})

	require.NoError(t, ws.Steer(t.Context(), "sess-9", crush.Prompt{
		Text: "use tabs", RunID: "ignored",
		Attachments: []crush.Attachment{{FilePath: "/a.txt", FileName: "a.txt", MimeType: "text/plain", Content: []byte("A")}},
	}))

	assert.Equal(t, map[string]any{
		"session_id": "sess-9", "prompt": "use tabs",
		"attachments": []any{map[string]any{"file_path": "/a.txt", "file_name": "a.txt", "mime_type": "text/plain", "content": "QQ=="}},
	}, srv.last().Body)
}

func TestUnansweredTellsALostAnswerFromARefusal(t *testing.T) {
	drop := false
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			if drop {
				panic(http.ErrAbortHandler) // the connection ends with no response
			}
			http.Error(w, `{"message":"no"}`, http.StatusInternalServerError)
		},
	})

	refused := ws.Steer(t.Context(), "sess-9", crush.Prompt{Text: "hello"})
	drop = true
	lost := ws.Steer(t.Context(), "sess-9", crush.Prompt{Text: "hello"})

	require.Error(t, refused)
	assert.False(t, crush.Unanswered(refused))
	require.Error(t, lost)
	assert.True(t, crush.Unanswered(lost), "%v", lost)
}

func TestCancelTargetsTheSession(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent/sessions/sess-9/cancel": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, ws.Cancel(t.Context(), "sess-9"))

	require.Equal(t, "/v1/workspaces/ws-1/agent/sessions/sess-9/cancel", srv.last().Path)
}

func TestGrantEchoesRequestWithChosenAction(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/permissions/grant": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"resolved": true})
		},
	})
	raw := []byte(`{"id":"perm-1","tool_name":"bash","params":{"command":"ls"}}`)

	resolved, err := ws.Grant(t.Context(), raw, crush.AllowForSession)
	require.NoError(t, err)
	assert.True(t, resolved)

	req := srv.last()
	require.Equal(t, "allow_session", req.Body["action"])
	require.Equal(t, map[string]any{
		"id": "perm-1", "tool_name": "bash", "params": map[string]any{"command": "ls"},
	}, req.Body["permission"])
}

// Crush takes the first answer to a permission request; a later one, such as
// another client's, resolves nothing.
func TestGrantReportsAnAnswerThatResolvedNothing(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/permissions/grant": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"resolved": false})
		},
	})

	resolved, err := ws.Grant(t.Context(), []byte(`{"id":"perm-1"}`), crush.Deny)

	require.NoError(t, err)
	assert.False(t, resolved)
}

func TestAnswerQuestionsSendsEachResponseAsCrushDecodesIt(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/questions/answer": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"resolved": true})
		},
	})
	yes := true

	resolved, err := ws.AnswerQuestions(t.Context(), "batch-1", []crush.QuestionAnswer{
		{QuestionID: "q-choice", SelectedIDs: []string{"en"}},
		{QuestionID: "q-yes", Yes: &yes},
		{QuestionID: "q-text", FillInText: "Ada"},
		{QuestionID: "q-skipped"},
	})
	require.NoError(t, err)
	assert.True(t, resolved)

	req := srv.last()
	assert.Equal(t, "batch-1", req.Body["batch_request_id"])
	assert.Equal(t, []any{
		map[string]any{"request_id": "q-choice", "selected_ids": []any{"en"}},
		map[string]any{"request_id": "q-yes", "yes": true},
		map[string]any{"request_id": "q-text", "fill_in_text": "Ada"},
		map[string]any{"request_id": "q-skipped"},
	}, req.Body["responses"])
}

func TestQuestionAnswerEncodesNotesAndOmitsEmptyFields(t *testing.T) {
	assert.Equal(t, "_question", crush.QuestionNoteKey)
	yes, no := true, false

	tests := map[string]struct {
		answer crush.QuestionAnswer
		want   string
	}{
		"notes": {
			crush.QuestionAnswer{QuestionID: "q", SelectedIDs: []string{"a"}, Notes: map[string]string{"a": "why", crush.QuestionNoteKey: "overall"}},
			`{"request_id":"q","selected_ids":["a"],"notes":{"_question":"overall","a":"why"}}`,
		},
		"fill in text": {crush.QuestionAnswer{QuestionID: "q", FillInText: "Ada"}, `{"request_id":"q","fill_in_text":"Ada"}`},
		"yes":          {crush.QuestionAnswer{QuestionID: "q", Yes: &yes}, `{"request_id":"q","yes":true}`},
		"no":           {crush.QuestionAnswer{QuestionID: "q", Yes: &no}, `{"request_id":"q","yes":false}`},
		"skipped":      {crush.QuestionAnswer{QuestionID: "q"}, `{"request_id":"q"}`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := json.Marshal(tc.answer, json.Deterministic(true))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

func TestCancelQuestionsNamesTheBatch(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/questions/cancel": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"resolved": false})
		},
	})

	resolved, err := ws.CancelQuestions(t.Context(), "batch-1")
	require.NoError(t, err)
	assert.False(t, resolved, "another client resolved the batch first")

	assert.Equal(t, map[string]any{"batch_request_id": "batch-1"}, srv.last().Body)
}

func TestEventsDeliversDataPayloadsInOrderThenCloses(t *testing.T) {
	trace, err := os.ReadFile(filepath.Join("..", "..", "testdata", "bash-permission.sse"))
	require.NoError(t, err)
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(trace)
		},
	})

	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	var got []string
	for data := range events {
		got = append(got, string(data))
	}

	var want []string
	for line := range strings.Lines(string(trace)) {
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			want = append(want, strings.TrimSpace(data))
		}
	}
	require.NotEmpty(t, want)
	require.Equal(t, want, got)
	require.Regexp(t, uuidRE, srv.last().Query["client_id"])
}

func TestEventsStopsWhenContextIsCancelled(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done() // hold the stream open
		},
	})
	ctx, cancel := context.WithCancel(t.Context())

	events, err := ws.Events(ctx)
	require.NoError(t, err)
	cancel()

	select {
	case _, ok := <-events:
		require.False(t, ok)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "event channel did not close after cancel")
	}
}

func TestPingSucceedsAgainstAHealthyServer(t *testing.T) {
	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"GET /v1/health": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, crush.New(srv.URL).Ping(t.Context()))
}

func TestPingFailsWhenNothingIsListening(t *testing.T) {
	err := crush.New("http://127.0.0.1:1").Ping(t.Context())

	require.Error(t, err)
}

func TestEventsForAWorkspaceTheServerForgotReturnsErrNotFound(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/events": http.NotFound,
	})

	_, err := ws.Events(t.Context())

	require.ErrorIs(t, err, crush.ErrNotFound)
}

func TestEventsResubscribesWithTheSameClientID(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/workspaces/ws-1/events": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream") // ends at once, as a dropped stream does
		},
	})

	first, err := ws.Events(t.Context())
	require.NoError(t, err)
	for range first {
	}
	opened := srv.last().Query["client_id"]
	_, err = ws.Events(t.Context())
	require.NoError(t, err)

	require.Equal(t, opened, srv.last().Query["client_id"])
}

func TestWorkspacePingChecksItsServer(t *testing.T) {
	ws, srv := openFake(t, map[string]http.HandlerFunc{
		"GET /v1/health": func(http.ResponseWriter, *http.Request) {},
	})

	require.NoError(t, ws.Ping(t.Context()))
	require.Equal(t, "/v1/health", srv.last().Path)
}

// crushError replies as Crush's server does to a failed request.
func crushError(status int, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.MarshalWrite(w, map[string]string{"message": message})
	}
}

func TestPromptWithoutAProviderReturnsErrNoProvider(t *testing.T) {
	// Crush 0.102.0 builds no agent when no provider has credentials, and
	// refuses every prompt with this error.
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": crushError(http.StatusBadRequest, "agent coordinator not initialized"),
	})

	err := ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello"})

	require.ErrorIs(t, err, crush.ErrNoProvider)
}

func TestFailedRequestCarriesCrushsMessage(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": crushError(http.StatusInternalServerError, "session sess-9 not found"),
	})

	err := ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "500 Internal Server Error")
	assert.Contains(t, err.Error(), "session sess-9 not found")
	assert.NotErrorIs(t, err, crush.ErrNoProvider)
}

// openVersion opens a workspace against a fake that reports Crush version v.
func openVersion(t *testing.T, v string) (*crush.Workspace, *fakeServer, error) {
	t.Helper()

	srv := newFakeServer(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"id": "ws-1", "version": v, "data_dir": "/work/.crush"})
		},
		"POST /v1/workspaces/ws-1/agent/init": func(http.ResponseWriter, *http.Request) {},
		"DELETE /v1/workspaces/ws-1":          func(http.ResponseWriter, *http.Request) {},
	})
	ws, err := crush.New(srv.URL).OpenWorkspace(t.Context(), "/work/proj")
	return ws, srv, err
}

func TestOpenWorkspaceAcceptsSupportedOrUnknownVersions(t *testing.T) {
	for _, v := range []string{
		"v0.105.0", "0.105.0", "v0.105.3", "v0.106.0", "v1.0.0",
		"v0.105.0-rc.1",               // a prerelease of the first supported release
		"v0.105.1-0.20261204-abcdef0", // a pseudo-version after it
		"devel", "",                   // a plain go build of Crush, or no version reported
		"v9.9.9-fake",
	} {
		t.Run(v, func(t *testing.T) {
			ws, srv, err := openVersion(t, v)
			require.NoError(t, err)
			assert.Equal(t, v, ws.CrushVersion())
			assert.Equal(t, "/work/.crush", ws.DataDir())
			assert.Equal(t, []string{"POST /v1/workspaces", "POST /v1/workspaces/ws-1/agent/init"}, calls(srv.all()))
		})
	}
}

func TestOpenWorkspaceRefusesCrushOlderThanTheMinimum(t *testing.T) {
	for _, v := range []string{"v0.104.0", "v0.102.0", "0.104.9", "v0.104.1-0.20261201-abcdef0"} {
		t.Run(v, func(t *testing.T) {
			ws, srv, err := openVersion(t, v)

			require.ErrorIs(t, err, crush.ErrUnsupportedVersion)
			assert.Nil(t, ws)
			require.ErrorContains(t, err, v)
			require.ErrorContains(t, err, crush.MinVersion)
			reqs := srv.all()
			assert.Equal(t, []string{"POST /v1/workspaces", "DELETE /v1/workspaces/ws-1"}, calls(reqs),
				"no agent is built, and the bridge's hold on the workspace is given up")
			assert.Equal(t, reqs[0].Body["client_id"], reqs[1].Query["client_id"], "only this client's hold")
		})
	}
}

// hanging serves a Crush that accepts connections and never answers, until the
// test ends.
func hanging(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv
}

// A REST call to a Crush that does not answer fails at callWait, naming it.
func TestRestCallToACrushThatDoesNotAnswerFailsWithinTheCallWait(t *testing.T) {
	srv := hanging(t)
	c := crush.New(srv.URL)
	c.SetWaits(50*time.Millisecond, time.Minute, time.Minute)

	began := time.Now()
	err := c.Ping(t.Context())

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "crush did not answer within 50ms")
	assert.Less(t, time.Since(began), time.Second)
}

// Opening a workspace has the open wait, not the call wait, which is shorter.
func TestOpeningAWorkspaceUsesTheOpenWait(t *testing.T) {
	srv := hanging(t)
	c := crush.New(srv.URL)
	c.SetWaits(time.Minute, 50*time.Millisecond, time.Minute)

	began := time.Now()
	_, err := c.OpenWorkspace(t.Context(), "/p")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "crush did not answer within 50ms")
	assert.Less(t, time.Since(began), time.Second)
}

// The agent init that follows the open is bound by the open wait too.
func TestAgentInitUsesTheOpenWait(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces" {
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
			return
		}
		<-release // agent/init, and the release after it
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	c := crush.New(srv.URL)
	c.SetWaits(time.Minute, 100*time.Millisecond, time.Minute)

	began := time.Now()
	_, err := c.OpenWorkspace(t.Context(), "/p")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(began), time.Second)
}

// A caller's deadline that is shorter than the call wait wins, and is not
// reported as Crush not answering.
func TestShorterCallerDeadlineWins(t *testing.T) {
	srv := hanging(t)
	c := crush.New(srv.URL)
	c.SetWaits(time.Minute, time.Minute, time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	began := time.Now()
	err := c.Ping(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotContains(t, err.Error(), "crush did not answer")
	assert.Less(t, time.Since(began), time.Second)
}

// The event stream's headers are bounded by streamHeaderWait.
func TestEventsHeadersFailWithinTheStreamHeaderWait(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
		case strings.HasSuffix(r.URL.Path, "/events"):
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetWaits(time.Minute, time.Minute, 50*time.Millisecond)

	began := time.Now()
	_, err = ws.Events(t.Context())

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "crush did not answer within 50ms")
	assert.Less(t, time.Since(began), time.Second)
}

// Once the headers have arrived the stream is not bound: a stream that stays
// quiet for longer than streamHeaderWait stays open and still delivers.
func TestEventStreamOutlivesTheStreamHeaderWait(t *testing.T) {
	send := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			_, _ = w.Write([]byte(`{"id":"ws-1","version":"v0.105.0"}`))
		case strings.HasSuffix(r.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-send:
				_, _ = w.Write([]byte("data: {\"type\":\"late\"}\n\n"))
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
			}
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	c := crush.New(srv.URL)
	ws, err := c.OpenWorkspace(t.Context(), "/p")
	require.NoError(t, err)
	c.SetWaits(time.Minute, time.Minute, 50*time.Millisecond)
	events, err := ws.Events(t.Context())
	require.NoError(t, err)

	time.Sleep(200 * time.Millisecond) // four times the header wait, with the stream silent
	close(send)

	select {
	case data := <-events:
		assert.JSONEq(t, `{"type":"late"}`, string(data))
	case <-time.After(2 * time.Second):
		require.FailNow(t, "the stream did not outlive the header wait")
	}
}

// A 409 keeps the reason Crush gave, and still matches ErrBusy.
func TestBusyErrorKeepsCrushsReason(t *testing.T) {
	ws, _ := openFake(t, map[string]http.HandlerFunc{
		"POST /v1/workspaces/ws-1/agent": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"workspace is closing"}`, http.StatusConflict)
		},
	})

	err := ws.Prompt(t.Context(), "sess-9", crush.Prompt{Text: "hello"})

	require.ErrorIs(t, err, crush.ErrBusy)
	var busy *crush.BusyError
	require.ErrorAs(t, err, &busy)
	assert.Equal(t, "workspace is closing", busy.Message)
	assert.Equal(t, "prompt: POST /workspaces/ws-1/agent: workspace is closing (409)", err.Error(), "a reason that is not busyness is not called busy")
}

func TestBusyErrorWithNoReasonSaysTheSessionIsBusy(t *testing.T) {
	err := &crush.BusyError{Method: "POST", Path: "/p"}

	assert.Equal(t, "POST /p: session is busy (409)", err.Error())
}
