# Design: retained client capabilities and directory-wide routing

Status: design proposal for recommended change 2 of [01](01-review-findings.md#7-recommended-changes); not implemented. Decisions taken on 2026-12-05 are recorded under [Open questions](#open-questions). Accessed 2026-12-05. Bridge state: `origin/main` after PR [#176](https://github.com/jamestelfer/acp-bridge/pull/176), acp-go-sdk v0.20.0, Crush v0.105.0 minimum. Crush source was read at v0.103.0, the only version in the local module cache. Tracking issue: [#177](https://github.com/jamestelfer/acp-bridge/issues/177).

Marks, as in [`../acp-subagents-background/`](../acp-subagents-background/00-index.md): **Confirmed** means the source at the cited line or a recorded trace shows it. **Inferred** means it follows from confirmed behaviour, but no run showed it. **Unverified** means it was not checked. Nothing in this document was run; line numbers refer to the tree above.

## Summary

- **Capabilities.** `Initialize` reduces `acp.ClientCapabilities` to an immutable `clientCaps` value with one boolean per gate the bridge uses: `elicitation.form`, `session.compaction` (#156), `session.configOptions.boolean` (#160) and `subagents` (#149). The value is stored once in an `atomic.Pointer`. The first `initialize` wins. Before `initialize`, the zero value applies, and every rendering is the one that works for any ACP v1 editor.
- **Gating happens at the decision point.** Each renderer that has alternatives reads the caps it is handed: the question strategy, the per-kind emit functions called from `forward`, and `configOptions`. There is no generic filter in `forward`, because every gate chooses between two renderings rather than dropping an update. The question strategy stops being swapped in `Initialize` and is chosen from caps when a batch is asked.
- **Scope is a property of the update kind.** The translator gains a `Scope` column in a kind table (`SessionScope` or `WorkspaceScope`), so `Update` gains no routing field and `Feed` keeps its signature. This is the first column of change 3's per-kind table.
- **One route for directory-wide updates.** `follow` sends workspace-scoped updates to `forwardWorkspace(cwd, w, u)`. That function publishes a value into a per-directory last-value cache (`dirState`), guarded by `trMu`, and fans it out to the editor-visible root sessions in the directory, in session-ID order.
- **Late sessions.** A session receives directory values only once the editor knows it: after the `session/new` response is written (a new writer-tap hook), or during `session/load` and `session/resume`. At that point it is sent each cached value it has not seen. A per-session generation map makes each value reach each session once.
- **First consumer, with no ACP change.** The hand-rolled `current_mode_update` fan-out in `SetSessionMode` (`modes.go:69-76`) moves onto the route. This fixes an Inferred race: a mode change during another session's `session/new` can reach that session before its response, and leave it showing the wrong mode.
- **Migration.** Three PRs: caps, then the bridge route with the mode fan-out, then the translator scope with `permission_mode_changed`. PR 3 ships as the first PR of #157 (open question 2). Snapshot churn is one diagnostics snapshot file (4 records) in PR 1, and none in PRs 2 and 3.
- **Parse count.** This change does not reduce parses of session events. It adds one inner decode, only for the directory-wide event types it translates; `mcp_event` is 108 of the 1,859 recorded events (5.8%). Parse reduction is change 4; see [03](03-event-parsing.md).

## 1. Current state

| # | Finding | Evidence | Mark |
|---|---|---|---|
| 1 | `Initialize` reads only `Elicitation.Form`. It installs `elicitationQuestionHandler` under `a.mu` when the form is offered, and keeps the chat fallback otherwise | `bridge.go:376-381`, `questions.go:138-148`; default set in `Serve`, `bridge.go:97` | Confirmed |
| 2 | The full capabilities are marshalled onto the `initialize` span's end record and then dropped | `editor.go:87-101` | Confirmed |
| 3 | A second `initialize` with the form switches to elicitation. One without the form leaves the earlier handler in place | `bridge.go:377-381` (no else branch) | Confirmed |
| 4 | The SDK dispatches each inbound request on its own goroutine, and does not enforce `initialize` first. All writes share one `writeMu` | acp-go-sdk `connection.go:481`, `:713-725`; `agent_gen.go:42-50` | Confirmed |
| 5 | `configOptions(models)` takes no capabilities. Its two callers are `sessionConfig` and `SetSessionConfigOption` | `models.go:35`, `:98`, `:139` | Confirmed |
| 6 | The capability types the gates need exist in v0.20.0: `ClientCapabilities.Session` (`Compaction`, `ConfigOptions.Boolean`), `.Elicitation.Form`, and `.Subagents` | acp-go-sdk `types_gen.go:987-1040`, `:1217-1247`, `:2972-2991`, `:8980-8994`, `:12594-12599` | Confirmed |
| 7 | `Feed` returns nothing for event types it does not know, which include `skills_event`, `mcp_event`, `permission_mode_changed`, `config_changed` and `update_available` | `translate.go:268-283` | Confirmed |
| 8 | An update with no `SessionID` would reach `forward`, miss `a.sessions`, fall into `forwardChild`, and be dropped when `rootOf("")` finds no root | `bridge.go:1145-1149`, `child.go:37-43`, `subagent/tree.go:83-90` | Confirmed |
| 9 | `forward` has no `cwd`. `follow` has it and holds the directory's `trMu` while it translates and forwards each event | `bridge.go:748-776` | Confirmed |
| 10 | The diagnostics label these events `event names no session` | `turns.go:113-114`; `KeysOf` decodes the inner payload looking for `session_id`, `keys.go:84-89` | Confirmed |
| 11 | Crush delivers every event without a session ID to every client of the workspace. Only permission and question events are scoped to the viewer | Crush v0.103.0 `internal/server/events.go:252-312` | Confirmed (source) |
| 12 | Payloads: `skills_event` carries `{states: [{name, path, state, error}]}`; `mcp_event` carries `{type, name, state, tool_count, prompt_count, …}`; `permission_mode_changed` carries `{mode}` (`normal`, `yolo`, `sysadmin`) | Crush v0.103.0 `internal/proto/skills.go:18-28`, `mcp.go:66-98`, `proto.go:19-24,421-423` | Confirmed (source) |
| 13 | Recorded traces hold 108 `mcp_event` lines (all `state_changed`), in 3 top-level traces and 22 subagent traces, out of 1,859 `data:` lines. They hold no `skills_event` and no `permission_mode_changed` | `rg` over `testdata/**/*.sse` | Confirmed |
| 14 | `SetSessionMode` already fans out by hand. It sends `current_mode_update` to every other session in `sessionsIn(cwd)`, using the handler's context and without `trMu` | `modes.go:64-76` | Confirmed |
| 15 | `attach` adds the session to `a.sessions` before `NewSession` builds and returns its response, and reads the mode it returns under `a.mu` | `bridge.go:451-461`, `:422-446` | Confirmed |
| 16 | So a `session/set_mode` from session A, between B's `attach` and the write of B's response, sends B a `current_mode_update` before the editor knows B's ID. If B's `attach` read the old mode, B's response then carries the old mode | Follows from 14 and 15; not reproduced | Inferred |
| 17 | `a.sessions` holds only sessions the editor attached. Children are reached through `rootOf` | `bridge.go:458`, `child.go:107` | Confirmed |

## 2. Client capabilities

### 2.1 Type

The bridge needs answers, not the SDK's pointer tree. One function does all the nil-chasing, and the stored value is comparable and copyable.

```go
// clientCaps is what the editor advertised in initialize, reduced to the
// choices the bridge makes on it. The zero value is an editor that advertised
// nothing. The bridge assumes it until initialize, and each choice it then
// makes is the one any ACP v1 editor accepts.
type clientCaps struct {
	elicitationForm bool // elicitation.form
	compaction      bool // session.compaction (#156)
	booleanConfig   bool // session.configOptions.boolean (#160)
	subagents       bool // subagents (#149)
}

func capsOf(c acp.ClientCapabilities) clientCaps {
	s := c.Session
	return clientCaps{
		elicitationForm: c.Elicitation != nil && c.Elicitation.Form != nil,
		compaction:      s != nil && s.Compaction != nil,
		booleanConfig:   s != nil && s.ConfigOptions != nil && s.ConfigOptions.Boolean != nil,
		subagents:       c.Subagents != nil,
	}
}

// ElicitationForm reports whether a question batch may be asked as one
// elicitation/create form.
func (c clientCaps) ElicitationForm() bool { return c.elicitationForm }

// Compaction reports whether compaction_update and compaction_summary_chunk
// may be sent.
func (c clientCaps) Compaction() bool { return c.compaction }

// BooleanConfig reports whether a session config option may have type boolean.
func (c clientCaps) BooleanConfig() bool { return c.booleanConfig }

// Subagents reports whether child sessions may be exposed as ACP sessions,
// announced with subagent_update.
func (c clientCaps) Subagents() bool { return c.subagents }

// attrs records the negotiation on the initialize span.
func (c clientCaps) attrs() []slog.Attr {
	return []slog.Attr{
		slog.Bool("elicitation_form", c.elicitationForm),
		slog.Bool("session_compaction", c.compaction),
		slog.Bool("config_boolean", c.booleanConfig),
		slog.Bool("subagents", c.subagents),
	}
}
```

An accessor is added only with a caller, because `.golangci.yaml` enables `unused`. In PR 1, `attrs` calls all four. #156, #160 and #149 then add real gating callers. Capabilities the bridge never acts on (`fs`, `terminal`, `plan`, `session.notices`, `session.promptSuggestions`, `elicitation.url`) get no field. The full JSON stays on the span through `recordNegotiation`, as it does today.

### 2.2 Capture and lifetime

```go
type Agent struct {
	// …
	// caps is what the first initialize negotiated; nil before it. Never
	// replaced once set.
	caps atomic.Pointer[clientCaps]
	// elicit asks question batches as forms. Built in Serve once the editor
	// connection exists.
	elicit *elicitationQuestionHandler
	// questions, when set by an option, replaces the strategy caps choose.
	questions questionHandler
}

func (a *Agent) clientCaps() clientCaps {
	if c := a.caps.Load(); c != nil {
		return *c
	}
	return clientCaps{}
}

func (a *Agent) Initialize(ctx context.Context, req acp.InitializeRequest) (acp.InitializeResponse, error) {
	ctx = a.adopt(ctx, req.Meta)
	offered := capsOf(req.ClientCapabilities)
	repeated := !a.caps.CompareAndSwap(nil, &offered)
	if repeated {
		a.log.WarnContext(ctx, "initialize repeated; the capabilities first negotiated stay in effect")
	}
	a.recordNegotiation(ctx, req, a.clientCaps(), repeated)
	return acp.InitializeResponse{ /* unchanged */ }, nil
}
```

| Case | Behaviour | Rationale |
|---|---|---|
| Request before `initialize` | Zero caps: chat fallback for questions, and the ungated rendering everywhere else | Same as today for questions (`bridge.go:97`). The SDK does not refuse such requests (finding 4) |
| `initialize` pipelined with `session/new` | `session/new` can run first, on its own goroutine, and see zero caps. That session's response uses the conservative rendering | Finding 4. Clients normally await `initialize`. **Inferred** that none of Paseo, `acpx` and Zed pipeline; **Unverified** |
| Second `initialize` | Returns the same response. Caps stay as the first call set them. A warning is logged, and `initialize.repeated=true` is recorded on its span | Responses already sent (config options, a form already shown) cannot be withdrawn, so changing gates mid-connection leaves sessions inconsistent. Rejecting the call would change the ACP surface (open question 1) |

**Concurrency: `atomic.Pointer` over a field under `a.mu`.** Caps are read once per forwarded update, at every question batch and in every config-options build. `a.mu` already has 28 lock sites ([01 §3](01-review-findings.md#3-structures-and-locking)). `forward` runs under `trMu`, so reading caps under `a.mu` there would add a `trMu → a.mu` acquisition per update. An immutable value behind an atomic pointer needs no lock order. `CompareAndSwap(nil, …)` gives first-wins without a lock. `sync.Once` was rejected: readers before `initialize` cannot go through the `Once` without blocking, and reading the field outside it is a data race.

### 2.3 Where gates apply

| Gate | Accessor | Decision point | Choice made | Lands with |
|---|---|---|---|---|
| `elicitation.form` | `ElicitationForm` | `questionHandler()` at `askQuestions` (`questions.go:71`) | Form, or chat fallback | PR 1 |
| `session.compaction` | `Compaction` | The compaction kind's emit function, called from `forward`. Replay (`sessions.go:66`) and catch-up (`bridge.go:921`) go through `forward`, so they gate identically | `compaction_update` and summary chunks, or the owner-chosen fallback (#156 open question) | #156 |
| `session.configOptions.boolean` | `BooleanConfig` | `configOptions(models, caps)` (`models.go:35`); callers `models.go:98`, `:139` | `boolean`, or a two-value `select` | #160 |
| `subagents` | `Subagents` | `Prompt` before `beginHold` (`bridge.go:488`), and `forward`'s child branch (`bridge.go:1146-1149`) | Native child session, or hold-and-project | #149 |

**At the decision point, not in `forward`, and not at construction.**

- A filter in `forward` can only drop updates. Every gate above chooses between two renderings. Two of the four decision points, `configOptions` and the question strategy, are not in `forward` at all.
- Binding renderers at construction does not fit either. `Serve` builds `Agent` before `initialize` arrives, so binding would need a second, mutable renderer table set by `initialize`. That table has the same concurrency problem as the caps, and still needs a before-`initialize` state.
- So `forward` loads caps once per update and passes them to the emit function that needs them. Under change 3, the per-kind emit signature takes them as a parameter.

The cost is one atomic load per update, against about 200 µs of processing per update ([01 §5](01-review-findings.md#5-performance)).

### 2.4 Question strategy

```go
func (a *Agent) questionHandler() questionHandler {
	switch {
	case a.questions != nil: // tests: WithQuestionHandler
		return a.questions
	case a.clientCaps().ElicitationForm():
		return a.elicit
	default:
		return chatFallbackQuestionHandler{}
	}
}
```

- `setQuestionHandler` goes, along with the `a.mu` sections in `questionHandler` (`questions.go:138-148`): 2 of the 28 lock sites.
- `a.questions` is written only by options, before the gate opens (`bridge.go:104-115`). `a.elicit` is built after `a.editor` is set (`bridge.go:114`) and before `close(gate)`. Both are therefore published to handlers by the channel close.
- One behaviour changes. A test's `WithQuestionHandler` now wins over an editor that offers the form. No current test combines the two (`event_routing_test.go:399-534` and `questions_test.go:263-349` use `start`, which advertises nothing). **Confirmed.**

## 3. Directory-wide route

### 3.1 Where scope lives

| Option | `Update` | Illegal states | `Feed` signature | Fit with change 3's table | Cost at call sites |
|---|---|---|---|---|---|
| A. `Scope` field on `Update` | 33 → 34 fields | Session scope with no `SessionID`, or workspace scope with one | Unchanged | Duplicates what the kind already says | Every producer must set it |
| B. Separate `WorkspaceUpdate` type | Unchanged; new type | None | Returns two slices, or a result struct. `follow` and the translate tests change | The table needs two entry shapes | The order between the two slices needs a rule |
| **C. Scope as a kind property (proposed)** | Unchanged for routing; one payload field per value-carrying kind | None. `TestEveryTraceReplays` enforces that `SessionID == ""` exactly when the kind is workspace-scoped | Unchanged | One column of the table | One branch in `follow` |

A Crush event type is either session-scoped or workspace-scoped, never both (finding 12), so scope is fixed per kind. Option C turns `kindNames` (`translate.go:62-78`) into the start of change 3's table:

```go
// Scope says what an update concerns.
type Scope uint8

const (
	// SessionScope updates concern the session SessionID names.
	SessionScope Scope = iota
	// WorkspaceScope updates concern the whole directory the event stream
	// serves; SessionID is empty.
	WorkspaceScope
)

type kindInfo struct {
	name  string
	scope Scope
	// change 3 adds the bridge-side columns: decode, dedup, child policy,
	// emit, restore and catch-up.
}

var kinds = [...]kindInfo{
	MessageChunk: {name: "message_chunk"},
	// … the other 14 existing kinds, all SessionScope …
	PermissionModeChanged: {name: "permission_mode_changed", scope: WorkspaceScope},
}

func (k Kind) String() string { /* kinds[k].name, or kind(%d) */ }
func (k Kind) Scope() Scope   { /* kinds[k].scope, or SessionScope */ }
```

`Update` grows only by payload. PR 3 adds `PermissionMode string`. Signal kinds (#157's `SkillsChanged` and `MCPChanged`) need no field. If change 3 replaces the union with per-kind payload types, these become two more payloads.

### 3.2 Translator

```go
// in Feed (translate.go:268)
case "permission_mode_changed":
	return t.permissionMode(env.Payload.Payload)

// permissionMode reports the workspace's permission mode when it changed. The
// translator is per directory (workspace.tr), so one field is the dedup.
func (t *Translator) permissionMode(raw jsontext.Value) ([]Update, error) {
	var p struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode permission mode: %w", err)
	}
	if p.Mode == "" || p.Mode == t.mode {
		return nil, nil
	}
	t.mode = p.Mode
	return []Update{{Kind: PermissionModeChanged, PermissionMode: p.Mode}}, nil
}
```

- `FeedMessage`, `FeedPlan` and `FeedTitle` never produce workspace kinds. Replay (`sessions.go:57`), catch-up (`bridge.go:915`) and hold rebuild therefore need no change.
- `KeysOf` can return `Type` without decoding the payload for known workspace types. That saves the decode in `keys.go:84-89`, which never finds a `session_id` for these types.

### 3.3 Bridge state

```go
// dirSlot names one directory-wide value that every root session in the
// directory is shown.
type dirSlot uint8

const (
	slotMode dirSlot = iota + 1 // Crush's main agent, as current_mode_update
	// #157: slotCommands (available_commands_update)
	// #161: slotPermissionMode (rendering is an owner decision)
)

// dirValue is a slot's latest value. render makes the update for one root
// session; it runs under trMu and must do no I/O. told is the value in
// comparable form, so a session whose attach response already carried it is
// not sent it again.
type dirValue struct {
	gen    uint64
	told   any
	render func(caps clientCaps, s *session) (acp.SessionUpdate, bool)
}

// dirState is what concerns the whole directory, as last shown. Guarded by
// the workspace's trMu.
type dirState struct {
	gen  uint64
	last map[dirSlot]dirValue
}

type workspace struct {
	// … existing fields …
	trMu sync.Mutex
	tr   *translate.Translator
	dir  dirState // guarded by trMu
}

type session struct {
	// … existing fields …
	// Guarded by the directory's trMu. shown is set once the editor knows
	// the session. seen holds, for each directory slot, the generation the
	// session was last sent or told in its attach response.
	shown bool
	seen  map[dirSlot]uint64
}
```

`render` takes the session because some values render per session. #161's option 1 would send `config_option_update`, which carries the session's whole option list, including its model. The cache therefore holds a renderer closed over the value, not one finished `acp.SessionUpdate`.

### 3.4 Operations

```go
// publish records v as slot's value in cwd and sends it to each root session
// the editor knows there, in ID order. origin, when set, is the session whose
// own response carried the value. The caller holds w.trMu.
func (a *Agent) publish(ctx context.Context, cwd string, w *workspace, slot dirSlot, v dirValue, origin string) {
	w.dir.gen++
	v.gen = w.dir.gen
	w.dir.last[slot] = v
	caps := a.clientCaps()
	sessions := a.sessionsIn(cwd) // trMu → a.mu, the order follow already uses
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		s := sessions[id]
		switch {
		case id == origin:
			s.markSeen(slot, v.gen)
		case s.shown:
			a.sendDir(ctx, s, id, slot, v, caps)
		} // not yet shown: show sends it
	}
}

// show marks s as known to the editor and sends it each directory value it
// has not seen. The caller holds w.trMu.
func (a *Agent) show(w *workspace, id string, s *session) {
	s.shown = true
	caps := a.clientCaps()
	for _, slot := range slices.Sorted(maps.Keys(w.dir.last)) {
		if v := w.dir.last[slot]; s.seen[slot] < v.gen {
			ctx, _ := a.ctxFor(s, "", "")
			a.sendDir(ctx, s, id, slot, v, caps)
		}
	}
}

// told records that s's attach response carried value for slot. The caller
// holds w.trMu.
func (s *session) told(w *workspace, slot dirSlot, value any) {
	if v, ok := w.dir.last[slot]; ok && v.told == value {
		s.markSeen(slot, v.gen)
	}
}

// forwardWorkspace routes a translated update that concerns the whole
// directory. The caller holds w.trMu.
func (a *Agent) forwardWorkspace(cwd string, w *workspace, u *translate.Update) {
	switch u.Kind {
	case translate.PermissionModeChanged:
		a.log.InfoContext(a.streamCtx(w), "crush permission mode changed", "cwd", cwd, "mode", u.PermissionMode)
		// #161 publishes slotPermissionMode here once its rendering is decided.
	}
}
```

`follow` (`bridge.go:771-773`) gains one branch:

```go
for i := range updates {
	if updates[i].Kind.Scope() == translate.WorkspaceScope {
		a.forwardWorkspace(cwd, w, &updates[i])
		continue
	}
	a.forward(&updates[i])
}
```

The route excludes child sessions. Today `a.sessions` holds only attached roots (finding 17), so `sessionsIn` already excludes children. Under #149 children become sessions, and `publish` skips any session with a parent. Whether restricted child sessions should get directory values is open question 3.

The writer tap gains one hook, because it is the only code that sees a response line being written:

```go
// afterReply runs fn on its own goroutine once the successful response to
// the inbound request in ctx has been written to the editor. fn never runs
// when the request fails or the write fails.
func (t *acpTap) afterReply(ctx context.Context, fn func())
```

- `acpCall` gains `after []func()`, found through `bySpan` as `addEndAttrs` does (`acptap.go:310-320`).
- `tapWriter.Write` runs the hooks after `w.w.Write` succeeds for a response without an error (`acptap.go:411-415`). It runs them with `go`, because `Write` runs under the SDK's `writeMu` and `fn` sends.
- `Serve` stamps every inbound request with a span, so the call is always found. If it is not, `fn` runs at once, and a debug record notes the lost ordering. **Inferred**: only tests calling `Agent` methods directly can miss.

### 3.5 Routing sequences

A directory-wide Crush event:

```mermaid
sequenceDiagram
    participant C as crush server
    participant F as follow(cwd)
    participant T as w.tr (Translator)
    participant R as forwardWorkspace / publish
    participant E as editor
    C->>F: data: {"type":"permission_mode_changed",…}
    F->>F: w.trMu.Lock()
    F->>T: Feed(data)
    T-->>F: [Update{Kind: PermissionModeChanged, PermissionMode: "yolo"}]
    F->>R: Kind.Scope() == WorkspaceScope
    R->>R: dir.gen++ ; dir.last[slot] = v
    loop root sessions in cwd, by ID
        alt s.shown
            R->>E: session/update (render(caps, s))
        else not yet shown
            R->>R: skip; show() sends it later
        end
    end
    F->>F: w.trMu.Unlock()
```

`session/new` while another session changes mode:

```mermaid
sequenceDiagram
    participant E as editor
    participant N as NewSession(B)
    participant M as SetSessionMode(A)
    participant W as tap writer
    participant D as dirState (trMu)
    E->>N: session/new
    N->>N: attach: a.sessions[B], mode read = coder
    E->>M: session/set_mode A → plan
    M->>D: publish(slotMode, plan, origin A)
    D-->>D: B not shown: skipped
    N->>D: told(B, slotMode, coder): no match, seen stays 0
    N->>W: afterReply(show B); return response (modes: coder)
    W->>E: session/new response for B
    W-->>D: go show(B)
    D->>E: session/update B: current_mode_update plan
```

Today, finding 16 sends B the `plan` update before its response and then returns `coder`.

### 3.6 Ordering guarantees

1. **Per session, directory updates and session updates arrive in processing order.** `follow`, replay, `restorePlan`, catch-up, `publish` and `show` all send under the directory's `trMu`. **Inferred** from `bridge.go:754`, `sessions.go:47`, `:142`, `plan.go:85`.
2. **No session receives a directory update before the editor knows its ID.** `shown` is set only after the `session/new` response is written, or inside `session/load` and `session/resume`, whose IDs the editor supplied.
3. **No session receives an older value after a newer one.** `gen` only increases, and both `publish` and `show` run under `trMu`.
4. **Each value reaches each session at most once, with one exception.** Session-ID order is stable across a fan-out, but a fan-out is not atomic across sessions. The exception is an `attach` that reads `a.modes` after `SetSessionMode` writes it (`modes.go:64-66`) but before `publish` takes `trMu`. That session is sent the value its response already carried. `current_mode_update` replaces state, so the repeat is idempotent.
5. **Under change 4** (editor writes out of `trMu` through a per-directory ordered sender), `publish` and `show` enqueue on that sender, and guarantee 1 moves from the lock to the queue. The `gen`/`seen` bookkeeping stays where the sender's ordering decision is made.

### 3.7 Attach, load, resume and reconnect

| Event | Directory values |
|---|---|
| `session/new` | `told` for each slot the response carries (mode today). `afterReply` then runs `show` |
| `session/load` | `told(slotMode)`, then `show` at the end of `replay`, under the `trMu` it already holds (`sessions.go:47-70`), before the response, as history is |
| `session/resume` | `told(slotMode)`, then `show` in the `trMu` block that restores usage and plan (`sessions.go:142-145`) |
| Event before any session exists | Cached in `dirState`; each later session gets it from `show` |
| Resubscribe or reconnect | The cache survives, because `workspace` survives (`bridge.go:1109-1111`). Slots that Crush owns need a per-slot catch-up after `catchUpSessions` (`bridge.go:860`, `:1118`), as events in the gap are lost. `slotMode` is bridge-owned and restored by `connect` (`bridge.go:685-692`), so it needs none |
| Session teardown (#145, #147, change 1) | `shown` and `seen` live on the session and go with it. [04](04-design-session-ownership.md) owns that teardown |

### 3.8 How #157 would use it

#157 refreshes on `skills_event` and `mcp_event`. Neither carries the command list (finding 12), so each is a signal that needs a REST read: `GET …/skills` and `GET …/mcp/prompts`, both new `Backend` methods in #157's own scope. The read must not happen under `trMu` ([01 §5](01-review-findings.md#5-performance)):

```go
// #157, not part of this change.
case translate.SkillsChanged, translate.MCPChanged:
	a.refreshCommands(cwd, w) // under trMu: bump want; start a refresh if none runs

func (a *Agent) refreshCommands(cwd string, w *workspace) {
	w.commandsWant++
	if w.commandsBusy {
		return
	}
	w.commandsBusy = true
	go func() {
		for {
			w.trMu.Lock()
			want := w.commandsWant
			w.trMu.Unlock()
			list, err := a.backend(cwd).Commands(a.serveCtx) // no lock held
			w.trMu.Lock()
			if w.commandsWant == want {
				w.commandsBusy = false
				if err == nil && !sameCommands(w.dir.last[slotCommands], list) {
					a.publish(a.streamCtx(w), cwd, w, slotCommands, commandsValue(list), "")
				}
				w.trMu.Unlock()
				return
			}
			w.trMu.Unlock() // changed while reading: read again
		}
	}()
}
```

- **Seed.** `openWorkspace` calls `refreshCommands` once, because skills discovered before the subscription produce no event. Resubscribe and reconnect call it again as the slot's catch-up.
- **Async after attach.** #157 asks for `available_commands_update` after `session/new`, `session/load` and `session/resume` return. `show` covers `session/new`, and no attach waits on MCP startup. If the seed is still running, the cache is empty and the session is shown. When the read finishes, `publish` reaches it.
- **Snapshot churn.** `sameCommands` treats an empty list as equal to no value. `fakeCrush` returns no commands unless a test sets them, so the 108 recorded `mcp_event` lines produce no `available_commands_update`, and editor-view snapshots do not change. The translate snapshot of `todos-plan.sse` (`translate/snapshot_test.go:99`) gains one `mcp_changed` entry, from line 9 of the trace.
- **Test.** A synthetic `skills_event` via `backend.push` (`reconnect_test.go:88`), with `fakeCrush` serving two commands. Assert that two sessions in one directory each get one `available_commands_update`, and that a third session created afterwards gets it after its `session/new` response.

### 3.9 How #161 would use it

`permission_mode_changed` carries its value, so it needs no fetch. PR 3 already decodes and deduplicates it. Each owner option in #161 maps onto the route differently:

- **Option 1 (config option).** Adds `slotPermissionMode`. Its `render` builds the session's `config_option_update`. That needs the session's model list without I/O, so it depends on #159's per-session config record or a models cache (risk 6). The seed comes from `POST /v1/workspaces` or `GET /v1/workspaces/{id}` (`permission_mode`), a Crush field the bridge does not read today. That is #161's API decision.
- **Option 2 (fold into mode).** Renders through `slotMode`.
- **Option 3 (bridge-side per-session auto-grant).** Does not use the route at all.

## 4. Fit with the other changes

- **Change 1 ([04](04-design-session-ownership.md)).** `shown` and `seen` belong to the per-session owner. If 04's registry lands first, `publish` iterates its editor-visible roots for `cwd` in place of `sessionsIn`.
- **Change 3.** Workspace kinds use the same table. Their emit is "publish to a slot". Restore on load is the generic `show`, not a per-kind call. Catch-up is a per-slot refresh. Child policy does not apply. Caps reach every emit as a parameter.
- **Change 4 ([03](03-event-parsing.md)).** See guarantee 5. With one parse per event, workspace types skip `Observe`'s message decode and `KeysOf`'s session lookup.
- **Telemetry ([02](02-telemetry-abstraction.md)).** `afterReply` is product behaviour on the tap's writer side. If 02 moves span bookkeeping behind an observer, the hook stays with the writer, next to `awaitReplies`, the tap's other functional duty (`bridge.go:146-152`).

## 5. Migration

Each PR leaves the ACP surface and the Crush API calls unchanged.

| PR | Scope | Files | Tests | Snapshot impact |
|---|---|---|---|---|
| 1. Keep client capabilities | `clientCaps`, `capsOf`, `atomic.Pointer` on `Agent`; `Initialize` first-wins; `questionHandler()` chooses from caps; `setQuestionHandler` removed; `recordNegotiation(ctx, req, caps, repeated)` | `bridge/caps.go` (new), `bridge.go`, `questions.go`, `editor.go`, `export_test.go` | Unchanged: `questions_test.go` table (no elicitation, elicitation without form), `elicitation_flow_test.go` (`formCaps`). Extended: `TestNegotiatedCapabilitiesAreOnTheInitializeSpan` (`acp_trace_test.go:148`) asserts all four gate attributes for a Zed-shaped offer. New: a second `initialize` keeps the first caps, in both directions, observed by whether a question batch is elicited | `event_routing_test.snap`: 4 `initialize` end records gain `end.session_compaction`, `end.config_boolean` and `end.subagents` (12 lines) |
| 2. Directory route, bridge side | `dirSlot`, `dirValue`, `dirState`; `session.shown`/`seen`; `publish`, `show`, `told`; `acpTap.afterReply`; `SetSessionMode` fan-out (`modes.go:69-76`) moved onto `publish` under `trMu`; `told` and `show` wired into `NewSession`, `replay` and `ResumeSession` | `bridge.go`, `modes.go`, `sessions.go`, `acptap.go`, new `bridge/directory.go`; `bridge_test.go` (one `fakeCrush` hook) | Unchanged: `TestChoosingPlanSwitchesCrushAndEverySessionInTheDirectory` (`modes_test.go:51`). New, through the raw line harness (`startRaw`, `acp_trace_test.go:31`), with `fakeCrush.ids` for two sessions A and B. A new `fakeCrush` hook in `Models` runs during B's `session/new`, after `attach` (`sessionConfig`, `bridge.go:444`). It sends A's `session/set_mode plan`, then blocks until the test has read that response. On today's code, B's `current_mode_update` line precedes B's `session/new` response every time, because the fan-out finishes before `set_mode` answers. With the change, B's response line comes first, and B then gets exactly one `current_mode_update` naming `plan`. New: a session loaded after a mode change gets no `current_mode_update`, because its response carried the mode | None. No snapshot contains `current_mode_update` |
| 3. Translator workspace scope | `Scope`, the `kinds` table replacing `kindNames`, `Kind.Scope()`; `PermissionModeChanged` with per-translator dedup; `follow` branch; `forwardWorkspace` (Info log); `routeEvent` labels workspace events `workspace event` in place of `event names no session` | `translate/translate.go`, `translate/keys.go`, `bridge.go`, `turns.go`, `translate/snapshot_test.go` (`updateView` gains `permission_mode`) | `TestEveryTraceReplays` (`recorded_test.go:52-71`): the assertion becomes "`SessionID` is set if and only if the kind is session-scoped". New translate test: a repeated mode reports once; `normal → yolo → normal` reports three times. New bridge test: a synthetic `permission_mode_changed` via `backend.push` reaches no editor session (editor snapshot unchanged), is logged once, and its wire record carries the new label | None. No recorded trace contains `permission_mode_changed` (finding 13) |

PR 1 is independent. PR 3 depends on nothing in PR 2, but the follow-up issues need both. PR 3 ships as the first PR of #157 (open question 2), after PR 1.

## 6. Parse cost

Session-scoped events are unchanged, at about 7 parses per update ([01 §5](01-review-findings.md#5-performance); [03](03-event-parsing.md) has the count). For each translated workspace type, `Feed` adds one decode of the inner payload, and `KeysOf` can drop the one it does today (§3.2), so the net change is zero. #157 then adds `skills_event` and `mcp_event`. In the recorded traces, those are 108 of 1,859 events (5.8%).

## 7. Risks

1. **`session/set_mode` now waits for `trMu`.** `follow` holds `trMu` across editor writes and up to 4 parent-lookup GETs (5 s budget). A slow lookup froze `session/new` for 4.95 s ([01 §5](01-review-findings.md#5-performance)), and `session/set_mode` inherits the same exposure. Change 4 removes it. Until then, the cost is the price of guarantee 1.
2. **Product behaviour rides on the diagnostics tap.** `afterReply` makes the writer tap load-bearing for ordering. A refactor of the tap that drops it would reintroduce finding 16 silently. The PR 2 raw-harness test guards it.
3. **First-wins differs from today in one case.** `initialize` without the form, followed by one with it, used to switch to elicitation; it now stays on the chat fallback. No editor is known to initialise twice (**Unverified**).
4. **Idempotent repeat** under guarantee 4's window. Comparing rendered values instead of generations would remove it, at the cost of a deep compare per session per publish.
5. **Stale cache after a lost stream** for Crush-owned slots. Each such slot must supply a catch-up. PRs 2 and 3 add none, because `slotMode` is bridge-owned and the permission mode is not rendered.
6. **`render` must do no I/O under `trMu`.** Per-session renderings that need Crush data (#161 option 1) depend on #159's config record or a cache.
7. **PR 3's only consumer would be a log line.** It establishes the scope column and the test invariant, so that #157 and #161 add kinds rather than plumbing. Shipping it as the first PR of #157 (open question 2) gives it #157's commands as a real consumer.

## Open questions

1. **Second `initialize`.** Decided 2026-12-05: the first `initialize` wins; a repeat keeps the first caps and logs a warning. Rejecting the call would change the ACP surface, and taking the latest would change gates under responses already sent.
2. **PR 3 alone.** Decided 2026-12-05: PR 3 (translator workspace scope) ships as the first PR of #157, not alone, because alone its only consumer would be the permission-mode log line.
3. **Restricted child sessions.** Moved to #149: whether restricted child sessions receive directory-wide updates such as `available_commands_update` and `current_mode_update`. The ACP subagents text was not checked (**Unverified**).
4. **When `show` runs on load and resume.** Decided 2026-12-05: directory values reach a loaded or resumed session before its response, matching `restorePlan`; a new session gets them after its `session/new` response. This differs from #157's text, which says after the response for all three methods.
5. **Seeding the permission mode.** Moved to #161: whether the bridge reads Crush's current permission mode at workspace open to seed the slot. That is a new Crush field dependency (`permission_mode` on `POST /v1/workspaces`).

## References

- Review: [01-review-findings.md](01-review-findings.md), §1.1 causes 3 and 5, §7 change 2.
- Sibling documents: [02](02-telemetry-abstraction.md), [03](03-event-parsing.md), [04](04-design-session-ownership.md).
- Issues: [#149](https://github.com/jamestelfer/acp-bridge/issues/149), [#156](https://github.com/jamestelfer/acp-bridge/issues/156), [#157](https://github.com/jamestelfer/acp-bridge/issues/157), [#159](https://github.com/jamestelfer/acp-bridge/issues/159), [#160](https://github.com/jamestelfer/acp-bridge/issues/160), [#161](https://github.com/jamestelfer/acp-bridge/issues/161), [#177](https://github.com/jamestelfer/acp-bridge/issues/177).
- Bridge source: `internal/bridge/bridge.go`, `editor.go`, `questions.go`, `elicitation.go`, `models.go`, `modes.go`, `sessions.go`, `plan.go`, `child.go`, `turns.go`, `acptap.go`; `internal/translate/translate.go`, `keys.go`, `session.go`, `recorded_test.go`, `snapshot_test.go`.
- acp-go-sdk v0.20.0: `types_gen.go` (`ClientCapabilities`, `ClientSessionCapabilities`, `SessionConfigOptionsCapabilities`, `ElicitationCapabilities`, `SubagentCapabilities`), `connection.go` (request dispatch, `writeMu`).
- Crush v0.103.0: `internal/server/events.go` (`wrapEvent`, `deliverToClient`), `internal/proto/skills.go`, `internal/proto/mcp.go`, `internal/proto/proto.go`, `internal/pubsub/events.go`.
- Crush server reference: [`docs/reference/crush-server.md`](../../reference/crush-server.md).
