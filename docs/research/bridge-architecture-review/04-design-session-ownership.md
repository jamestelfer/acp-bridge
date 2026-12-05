# Design: one owner per session

Status: design proposal for recommended change 1 of the architecture review ([01](01-review-findings.md)), tracked by [#179](https://github.com/jamestelfer/acp-bridge/issues/179); not built. Decisions taken on 2026-12-05 are recorded under [Open questions](#open-questions). Written 2026-12-05 against `origin/main` at PR #176. Line numbers refer to that tree. It is an internal refactor: it changes neither the ACP surface the bridge advertises nor the Crush API calls it makes. Where a later feature needs such a change, it is listed under [Open questions](#open-questions) with the feature issue that owns it.

Marks: **Confirmed** means read in the source at PR #176 or in the pinned SDK. **Inferred** means it follows from that source, but no test or run showed it. **Unverified** means it was not checked.

## Summary

- Per-session state lives in 7 places. No type answers "is this session running, held, or waiting on the user?", and nothing can remove a session.
- The design adds an explicit turn state to `session`: a phase enum (`idle`, `external`, `running`, `held`, `cancelling`, `closed`) and a pending-ask set, guarded by one `session.mu`.
- The prompt-scoped fields (`sent`, `run`, `hold`, the end channel) move into a `prompt` value with a generation number. This removes 2 **Inferred** races in the hand-off path.
- `Agent.asking` and `Agent.batches` move into the session's ask set. Diagnostic spans follow state transitions; they stop holding state.
- `Agent.dropSession(id)` releases every owner. To make that possible, `subagent.Tree` gains a child index, `subagent.Tracker` gains `Forget`, and the Translator keys its 13 maps by session.
- The three roles of `a.sessions` get one named accessor each, so #149 can add child sessions without changing call sites twice.
- The migration takes 7 PRs. Each ships alone and is covered by the existing fakeCrush and trace tests. The new tests need 3 knobs: an injectable `handOffWait`, an editor double whose `SessionUpdate` blocks, and an editor permission handler that sees its request context.

## The problem in the code

### Seven owners of per-session state (**Confirmed**)

| Owner | Fields | Keyed by | Removed when |
|---|---|---|---|
| `Agent.sessions` | `*session` | session ID | never (`bridge.go:457-459`) |
| `session` turn fields | `turn` chan, `active`, `sent`/`ownMessage`, `run`, `hold` (`bridge.go:231-262`) | — | per prompt, by 5 deferred calls in `Prompt` (`bridge.go:489-502`) |
| `session.trace` | `turn`, `external`, `last`, `tools`, `asks` (`turns.go:19-28`) | tool call ID, ask key | by span ends |
| `Agent.asking` | `map[string]bool` (`bridge.go:198`) | permission or batch ID, no session | `doneAsking` (`bridge.go:1408`), `cancelBatches`/`dropBatch` (`questions.go:167-198`) |
| `Agent.batches` | `map[string]batchRun` with `sessionID` (`bridge.go:199`, `questions.go:28-33`) | batch ID | same |
| `subagent.Tracker` | `toolName`, `callMsg`, `callChild`, `labelChild`, `fetch`, `busy`, `holds` (`work.go:28-41`) | tool call ID, session ID, root | `holds` only, at `End` (`work.go:80-86`) |
| `subagent.Tree` | `parent` (`tree.go:43-46`) | session ID | never; no delete, no child index |

The per-directory `translate.Translator` holds 13 more maps (`translate.go:195-211`). 10 of them are keyed by message ID or tool call ID and carry no session. Only `usage`, `plans` and `titles` are keyed by session, and Crush's `session` `deleted` event prunes just those three (`session.go:31-35`).

### Turn state is implicit (**Confirmed**)

Five signals each say part of "where is the turn". No two are read together under one lock:

- `s.active` is set while a `Prompt` waits (`bridge.go:501-502`). It gates `session.end` (`bridge.go:300`), `catchUp` (`bridge.go:882`), `showsChild` (`child.go:163`) and `showReport` (`child.go:306`).
- `s.run` is the prompt's own Crush run (`run.go:24-34`). It settles on the matching `run_complete` plus finish (`run.go:60-101`).
- `s.hold` is the ADR 15 hold, from `beginHold` (`hold.go:125`) to `endHold` (`hold.go:142`). `heldPrompt` adds 4 channels, 3 `sync.Once` and its own mutex (`hold.go:46-61`).
- `s.trace.turn`/`external` is a diagnostic span, and the only record that **another client's** turn is under way. `routeEvent` starts it on the first turn-work event (`turns.go:126-128`). `endTurn` (`turns.go:404-425`) or a starting prompt (`editor.go:54-74`) ends it.
- `Tracker.busy[root]` is set for runs in flight from any client: an assistant message `created` sets it, `run_complete` clears it (`work.go:319-321`, `work.go:411-419`). REST `is_busy` overwrites it after a lost stream (`bridge.go:962`).

The pending asks of a session exist only as `s.trace.asks` (`turns.go:27`), a span map. Its `settling` flag (`turns.go:36-40`) is behaviour: it decides whether a turn end may abandon the ask. It is shared by pointer with the permission goroutine (`bridge.go:1392`) and the `settleRecorder` (`questions.go:99,106`).

### Locks (**Confirmed**)

A session has 6 mutexes: `trace.mu`, `sentMu`, `runMu`, `holdMu`, `viewsMu` and `announcedMu` (`bridge.go:252-275`, `turns.go:20`). `heldPrompt.mu` adds a seventh, and there are 5 atomics. Only one lock order is written down, for `trMu` (`docs/architecture.md`, "Locking and ownership"). The implicit orders are:

- `workspace.trMu` → `Agent.mu`, via `forward` → `a.session` (`bridge.go:1146`).
- `trMu` → `session.trace.mu`, via `ctxFor` (`turns.go:72`).
- `trMu` → `runMu` → `holdMu` → `heldPrompt.mu`, via `recordFinish` → `settleLocked` → `noteOwnEnd` (`run.go:60-72`, `run.go:136`, `hold.go:93-104`). The `finishGrace` timer takes the same chain without `trMu` (`run.go:94-100`).
- `Tracker.mu` → `Tree.mu`, via `holdOfLocked` (`work.go:265-271`).

### Two races in the hand-off path (**Inferred**)

`handOff` waits at most `handOffWait` (5 s) for the held prompt to return, then lets the new prompt go ahead anyway (`hold.go:167-179`). The SDK cancels the old prompt's context when the new one registers (ADR 15, "A second prompt"), so the old `Prompt` normally returns well within 5 s. It overruns only when blocked on something that ignores that context. One example is an editor write in `closeChildCalls` (`child.go:285-295`): `a.send` runs on the span context derived from the serve context, not on the request's (`bridge.go:1139-1143`, `turns.go:71-87`). When it does overrun, the two prompts overlap on session-scoped fields:

1. When the old `Prompt` returns, its defers run `s.active.Store(false)` and `s.setSent("")` (`bridge.go:497,502`). These clear the new prompt's flag and echo record. `session.end` then drops the new prompt's end (`bridge.go:300`), so the new prompt waits until cancel or the hold limit. The echo of its text is also shown twice.
2. Both prompts select on the shared `s.turn` channel (`bridge.go:520`, `hold.go:231`), so the old one can consume the new prompt's end. This needs the old prompt to be still before its select when the new one starts, for example in a `backend.Prompt` that ignores cancellation. The real client's POST honours its context, so this case is less likely than the first.

`finishRun` and `endHold` already guard with `s.run == r` and `s.hold == h` (`run.go:53`, `hold.go:145`). The other three fields have no such guard.

### Replay drives live state (**Inferred**)

`replay` sends stored messages through the same `forward` (`sessions.go:65-67`). A replayed `TurnEnded` therefore runs `cancelBatches` for the session, `endTurn` (abandoning open spans), `recordFinish` and `noteRootTurn` (`bridge.go:1171-1175`). If the session is loaded while a prompt in it is held, the replay can cancel a live question batch and overwrite the held prompt's stop reason. The stop-reason half is in [01](01-review-findings.md) §1.4. No surveyed client loads a session it is prompting on the same connection (`docs/research/acp-subagents-background/08-turn-policy-spike.md`, "Still open"), so this path is untested.

## Design

### Types

```go
// session is an ACP session this bridge has attached: created, loaded or
// resumed. It lives from attach until dropSession.
type session struct {
	id   string
	cwd  string
	kind sessionKind // root today; child once #149 lands

	// Lifecycle flags, as today. created is guarded by Agent.mu.
	created  bool
	prompted atomic.Bool
	loading  atomic.Bool

	mu   sync.Mutex // guards turn; see "Lock order"
	turn turn

	view display // rendering registries: views, childOpen, announced; own leaf lock

	window    atomic.Int64
	lastUsage atomic.Pointer[usage]
}

type sessionKind uint8

const (
	kindRoot  sessionKind = iota // a top-level Crush session the editor attached
	kindChild                    // reserved for #149: a subagent's session shown natively
)

// phase is where the session's turn is.
type phase uint8

const (
	phaseIdle       phase = iota // no turn this bridge knows of
	phaseExternal                // another client's turn is under way (today's crush.turn)
	phaseRunning                 // this editor's prompt waits for its own run
	phaseHeld                    // its own run ended; held for the work it started (ADR 15)
	phaseCancelling              // session/cancel or SDK cancellation; waiting up to cancelGrace
	phaseClosed                  // dropSession ran; every method is a no-op
)

// turn is the session's turn state. session.mu guards it.
type turn struct {
	phase   phase
	gens    uint64          // prompts begun in the session
	prompt  *prompt         // set in running, held and cancelling
	asks    map[string]*ask // pending permission requests and question batches, by askKey
	stale   bool            // the event stream dropped; cleared once catch-up ran for the session
	lastEnd turnEnd         // how the last turn ended
	spans   turnSpans       // opaque to this design: written only by the span observer (02)
}

// prompt is one session/prompt call. Everything a prompt owns hangs off it,
// so a later prompt in the same session can never clear it.
type prompt struct {
	gen      uint64
	text     string    // was session.sent
	echo     string    // was session.ownMessage
	posted   bool      // POST …/agent accepted
	run      promptRun // run.go's type, unchanged apart from its lock
	hold     *subagent.Hold // nil when the prompt is not held (#149)
	end      turnEnd   // how it ends if it ends now (was heldPrompt.end)
	ownEnded bool
	ownLast  string
	cancelled []string // held children session/cancel stopped

	ended    chan turnEnd  // cap 1; receives the own run's end or a stream loss (was session.turn)
	changed  chan struct{} // cap 1; held work may have changed (was heldPrompt.changed)
	handOff  chan struct{} // closed once; flags under session.mu replace the sync.Once fields
	cancel   chan struct{}
	done     chan struct{}
}

type askKind uint8

const (
	askPermission askKind = iota
	askQuestions
)

// ask is a permission request or question batch shown in this session.
type ask struct {
	kind       askKind
	id         string // permission or batch ID; "" for a request without one
	toolCallID string // as shown in this session (namespaced for a child)
	origin     string // the Crush session that asked: a child's ID when relayed through the root
	run        uint64 // registration number, so a failed run cannot drop a later one (was batchRun.run)
	cancel     context.CancelFunc // withdraws the editor request and stops the handler
	settling   bool   // the outcome is being sent to Crush (was openSpan.settling)
	span       askSpan // opaque handle owned by the span observer (02)
}
```

`display` merges `views`, `childOpen` and `announced` under one mutex. It is a leaf: nothing is called while it is held.

The `heldPrompt` fields fold into `prompt`, and `heldPrompt` is deleted. The `subagent.Hold` stays in the `subagent` package.

### State machine

The phase is one region. The pending asks are a second, orthogonal one: asks can be pending in any phase except `closed`. A relayed child permission arrives while the root is `held`, and another client's turn raises permissions in `external`.

```mermaid
stateDiagram-v2
    [*] --> Open: attach (session/new, load, resume)
    state Open {
        [*] --> Idle
        Idle --> External: turn work, no prompt
        External --> Idle: TurnEnded / stream ended
        Idle --> Running: beginPrompt
        External --> Running: beginPrompt (ends external turn)
        Running --> Held: own run settled, hold on
        Running --> Idle: own run failed / hold off / hand-off / stream lost on reconnect
        Running --> Cancelling: session/cancel / prompt ctx cancelled
        Held --> Idle: work idle and REST idle / limit / hand-off / stream lost on reconnect
        Held --> Cancelling: session/cancel / prompt ctx cancelled
        Cancelling --> Idle: own run ended and cancelled children idle / cancelGrace / editor gone / hand-off
        --
        [*] --> NoAsk
        NoAsk --> Awaiting: PermissionRequested / QuestionAsked
        Awaiting --> Awaiting: another ask / one of several settled
        Awaiting --> NoAsk: last ask settled
    }
    Open --> Closed: dropSession (from any phase)
    Closed --> [*]
```

Each transition has one method on `*session`. The method takes `s.mu`, changes `turn`, and returns an `effects` value. The caller runs the effects after unlocking: waking the prompt, cancelling ask contexts and notifying the span observer. This is the pattern `takeExternal`/`finishExternal` already uses (`turns.go:211-221`, `turns.go:279-289`).

| Event | Today (PR #176) | Method | From → to | Effects |
|---|---|---|---|---|
| `session/prompt` accepted | `startPrompt`, `beginHold`, `trackTurn`, `setSent`, `beginRun`, `active=true` (`bridge.go:484-506`) | `beginPrompt(text, runID, hold) (*prompt, error)` | idle, external → running; closed → error | external turn ends with "a prompt started" |
| POST `…/agent` returned 2xx | — | `posted(p)` | running | none |
| assistant finish (`TurnEnded`) | `recordFinish`, `noteRootTurn`, `endTurn`, `cancelBatches` (`bridge.go:1171-1175`) | `turnEnded(u)` | external → idle; running: may settle; held: records the later turn's end | question asks of the session settle |
| `run_complete` with the prompt's run ID | `runCompleted` (`run.go:76-101`) | `runCompleted(u)` | running → held (hold on, no error) or → idle (error, or `p.hold == nil`) | `p.ended <- end` |
| `finishGrace` fires | timer in `runCompleted` (`run.go:94-100`) | `settleGrace(p)` | as above | as above |
| catch-up finds the run's last stored finish | `settleStored` (`run.go:106-122`) | `settleStored(p, messageID)` | as above | as above |
| first turn-work event, no prompt | `startExternalTurn` from `routeEvent` (`turns.go:126-128`) | `externalWork()` | idle → external | observer starts `crush.turn` |
| held work changed | `pokeHolds` (`hold.go:153-161`) | `pokeHold()` | held | `p.changed` |
| hold confirmed idle, or limit | `awaitWork` returns (`hold.go:210-245`) | `finishPrompt(p, end)` | held → idle | `p.done` closed |
| new prompt arrives | `handOff` (`hold.go:167-179`) | `handOff() *prompt` | running, held, cancelling: marks the hand-off | closes `p.handOff`; waits `p.done` outside the lock |
| `session/cancel` | `cancelBatches`, `backend.Cancel`, `cancelHeld` (`bridge.go:565-578`, `hold.go:184-205`) | `cancel() (busyChildren []string)` | running, held → cancelling | question asks settle; `p.cancel` closed |
| SDK cancels the prompt ctx | `interrupted` (`hold.go:333-347`) | `interrupt(p)` | running, held → cancelling | none |
| cancel confirmed | `awaitCancelled` (`hold.go:355-373`) | `finishPrompt(p, cancelled)` | cancelling → idle | `p.done` |
| stream ended | `endExternalTurn` per session (`bridge.go:778-780`) | `streamEnded()` | external → idle; any: `stale = true` | observer abandons the external turn |
| resubscribe catch-up done | — | `caughtUp()` | `stale = false` | none |
| reconnect fallback | `failTurns` (`bridge.go:1034-1039`) | `streamLost()` | running, held, cancelling → idle | `p.ended <- errStreamLost`; observer abandons open spans |
| permission requested | `startAsking`, `startAsk` (`bridge.go:1301-1335`) | `addAsk(a) bool` | asks += (false when already pending: re-delivery) | observer starts the ask span |
| permission settled | `doneAsking`, `endAsk` (`bridge.go:1408-1409`) | `settleAsk(key, run, outcome)` | asks −= | observer ends the span |
| question asked, resolved, failed | `beginBatch`, `cancelBatches`, `dropBatch` (`questions.go:154-198`) | `addAsk` / `settleAsk` / `settleAsksWhere(pred)` | asks ± | cancels the batch ctx |
| tool call finished | `cancelBatches` by tool call, `endTool` (`bridge.go:1227,1245`) | `settleAsksWhere(toolCallID)` | asks −= | span abandoned "the tool call finished first" |
| `dropSession` | none | `close(reason)` | any → closed | see [Teardown](#teardown) |

`finishPrompt` acts only when `turn.prompt == p`. That generation check replaces the five deferred calls in `Prompt` and closes both hand-off races: an old prompt's late return cannot touch a newer prompt's fields. `p.ended` is per prompt, so the "discard a signal left over" drain (`bridge.go:503-506`) goes too.

Only the live paths call the state methods: `follow`, `catchUpTurn`, `rebuildHold`, the handlers and the ask goroutines. `forward` splits into `advance(s, u)` (state methods) and `render(s, u)` (editor sends). `replay` calls `render` only. This changes behaviour for the **Inferred** replay defect above, so it ships as its own PR (step 7).

### Queries

`s.status()` takes `s.mu` once and returns a value. Callers never read two fields under two locks.

```go
type turnStatus struct {
	Phase       phase
	Posted      bool       // the prompt reached Crush
	RootBusy    bool       // Tracker.Busy(id): a run is in flight, from any client
	Asks        []askRef   // kind, id, origin; sorted by key
	Stale       bool
	LastEnd     turnEnd
}

// steerable is #133's "a turn is running and not waiting on the user".
func (st turnStatus) steerable() bool {
	if len(st.Asks) > 0 || st.Stale {
		return false // #133 mapping step 3: promptRequired while waiting
	}
	switch st.Phase {
	case phaseRunning:
		return st.Posted // the own run is in flight from POST …/agent to its run_complete
	case phaseHeld:
		return st.RootBusy // a report turn is running in the root
	}
	return false // external: open question 1
}
```

| Feature | Needs | From this design |
|---|---|---|
| #133 steering | "running, not awaiting"; serialise steers per session | `status().steerable()`. The per-session steer queue is a field on `session`, owned by #133 |
| #150 `session/status` | `open` means attached and not closed. ACP v1 reports no work state (#150) | `a.session(id) != nil`; true until `dropSession` |
| #149 `StateUpdate` | `running`, `requires_action`, `idle` with stop reason, `unknown` per session, children included | `requires_action` if `len(Asks) > 0`; else `unknown` if `Stale`; else `running` if the phase is running, held, external or cancelling, or `RootBusy`; else `idle` with `LastEnd`. A child gets the same once it has a `session` of `kindChild` |
| `catchUp`, `showsChild`, `showReport` | prompt and hold read together | `status()` plus `turn.prompt.hold`, under one lock |

`Tracker.Busy` is read outside `s.mu`, before or after the snapshot. The two are not atomic with each other, which matches today, where `awaitCancelled` reads `Tracker.Busy` and `h` separately (`hold.go:358`).

### Spans follow transitions

The span observer (designed in [02](02-telemetry-abstraction.md)) is called with a transition record after `s.mu` is released:

```go
type transition struct {
	from, to phase
	cause    string  // "a prompt started", "turn ended", "stream lost", "session closed", …
	ctx      context.Context // the prompt request's ctx when a prompt begins
	end      turnEnd
	asks     []*ask  // asks opened or settled by this transition
}
```

The observer keeps its span handles in `turn.spans` and `ask.span`. It writes them only from the transition callback; the state machine never reads them. What moves out of `sessionTrace`:

- `external` becomes `phaseExternal`.
- `asks` becomes `turn.asks`; the span is a field of the ask.
- `settling` becomes `ask.settling`. `takeOpen(force)` (`turns.go:226-267`) reads it through the ask.
- `turn`, `last` and `tools` stay span bookkeeping, held as observer handles.

`routeEvent` keeps its position before `diag.Wire` (`bridge.go:763-769`), so an event that starts another client's turn is still recorded inside it. It calls `externalWork()` first and then reads the observer's span.

### Ownership

| State | Today | Proposed owner |
|---|---|---|
| sessions the editor attached | `Agent.sessions` | `Agent.sessions` with the role accessors below |
| pending permission IDs | `Agent.asking` (`bridge.go:198`) | `session.turn.asks` of the session that shows the ask |
| question batches, run counter | `Agent.batches`, `Agent.batchRuns` (`bridge.go:199-200`) | `ask.run`, `ask.cancel`; the counter becomes an `atomic.Uint64` on `Agent` |
| prompt echo, run, hold, end channel, `active` | `session` (`bridge.go:234-262`), `heldPrompt` | `prompt` |
| external turn | `sessionTrace.external` | `phaseExternal` |
| ask `settling` | `openSpan.settling` | `ask.settling` |
| views, childOpen, announced | 2 mutexes on `session` | `session.view` (`display`), 1 leaf mutex |
| question strategy, capabilities | `Agent.questions` | unchanged (recommended change 2) |

A re-delivered permission is still asked once. Crush re-delivers it for the session it named, and both deliveries reach the same root session through the same path (`child.go:124-128`), so the ask set of that session deduplicates it as `Agent.asking` did. Every caller of `cancelBatches` already holds the session (`bridge.go:573,1172,1227`, `questions.go:40`), as does the goroutine that calls `dropBatch` (`questions.go:76`), so none needs a global scan.

`ask.cancel` exists for permissions too. Today the permission goroutine runs on a span context with no cancel (`bridge.go:1316-1318`). With a cancel, teardown can withdraw the editor request: the SDK sends the cancellation when the request ctx ends, as the elicitation handler relies on (`questions.go:245-247`; `TestWithdrawnOutboundRequestRecordsTheCancelOnItsSpan`). Teardown can also stop a hung `Grant`, which [01](01-review-findings.md) §6 rates High.

### Lock order

This text replaces the session lines of `docs/architecture.md` "Locking and ownership":

1. `workspace.trMu`, per directory, for event order. Unchanged; recommended change 4 shortens what it covers.
2. `session.mu`, per session, guarding `turn`. It replaces `sentMu`, `runMu`, `holdMu` and `heldPrompt.mu`, plus the behavioural half of `trace.mu`.
3. Leaves, never nested in each other: `Agent.mu` (registries), `subagent.Tracker.mu` → `subagent.Tree.mu`, `session.view.mu`, the observer's lock, `settleRecorder.mu`, and the tap mutexes.

Rules:

- Take locks only in this order. `Agent.mu` may be taken while `s.mu` is held, but never the reverse.
- `startPrompt` keeps its `closing` check and `prompted` store under `Agent.mu` alone (`bridge.go:590-602`). It calls `beginPrompt` after releasing it.
- Never make an editor send, Crush call or blocking channel operation while holding `s.mu`. Wake-ups are non-blocking sends or closes. Effects run after unlock.
- The `finishGrace` timer callback takes only `s.mu`.
- `dropSession` takes `Agent.mu`, then `s.mu`, then `trMu`, each released before the next. It never holds two at once.

Per session this goes from 7 mutexes to 2 (`mu` and `view.mu`), plus the observer's.

### Splitting the roles of `a.sessions`

`a.sessions` plays three roles today. Each role gets a named accessor, so #149's child sessions change what an accessor returns, not every call site:

| Role | Accessor | Call sites at PR #176 | Child session under #149 |
|---|---|---|---|
| Editor-visible: handlers and routing | `a.session(id)`, `a.viewed(cwd)` | `lookup` (Prompt, Cancel, set_mode, set_config_option), `forward` (`bridge.go:1146`), `modes.go:69`, `catchUpSessions` (`plan.go:76`), `usage.go:21`, `replay` (`sessions.go:50`), `turnLinks` (`editor.go:106`), `deleteEmpty` (`cleanup.go:32`) | yes |
| Root: relay target and hold key | `a.isRoot(id)`, `a.roots(cwd)` | `owned` → `rootOf`, `learnTree`, `learnParents` (`child.go:33-89`); `routeEvent` (`turns.go:116-121`); `pokeHolds` (`hold.go:155`); `catchUp`, `failTurns` (`bridge.go:881,1035`) | no |
| Reported to Crush as current | `a.reportable(cwd)` | `attach` (`bridge.go:452`), `reportSessions` (`bridge.go:1128-1134`) | no (**Unverified**: open question 4) |

Today all three return the same set, so the split changes no behaviour. Child sessions under #149 get `kind == kindChild`. `rootOf` then stops at the nearest root, and `forward` finds a child natively.

### Teardown

```go
// dropSession releases every owner of session id and its descendants'
// bridge-side state. It makes no Crush call: callers cancel or delete in Crush
// first (see #145, #147). It is idempotent.
func (a *Agent) dropSession(ctx context.Context, id, reason string) {
	a.mu.Lock()
	s := a.sessions[id]
	delete(a.sessions, id)
	a.mu.Unlock()
	if s == nil {
		return
	}
	released := s.close(reason) // phase → closed; takes prompt and asks
	released.run(ctx)           // answer the prompt, cancel asks, end spans

	ids := a.tree.Subtree(id, a.isRoot) // id and descendants, stopping at other roots
	a.work.Forget(ids...)
	if w := a.dir(s.cwd); w != nil {
		w.trMu.Lock()
		w.tr.Forget(ids...)
		w.trMu.Unlock()
	}
	a.tree.Forget(ids...)
}
```

`session.close(reason)` sets `phaseClosed`. It takes `turn.prompt` and `turn.asks` and returns them as effects:

- The waiting `Prompt` gets `turnEnd{reason: cancelled}` on `p.ended`. Its `finishPrompt` then runs against a closed session and does nothing.
- Each `ask.cancel` runs, withdrawing editor requests and stopping handlers.
- `p.done` closes, so a concurrent `handOff` does not wait 5 s.
- The observer ends the session's open spans with `takeOpen(force=true)` semantics (`turns.go:226-267`) and reason `"session closed"`. A shutdown keeps `"the bridge is stopping"`.

Every later state method sees `phaseClosed` and returns. A permission goroutine that returns after the drop finds no ask and settles nothing.

New APIs:

```go
// internal/subagent
type Tree struct {
	mu       sync.Mutex
	parent   map[string]string
	children map[string]map[string]struct{} // maintained by Learn, including re-parenting
}
func (t *Tree) Subtree(id string, stop func(string) bool) []string // id first; skips subtrees rooted at stop(x), x != id
func (t *Tree) Forget(ids ...string)

type Tracker struct {
	// … as today, plus:
	callSession map[string]string // tool call ID → the session whose message made it; set in observePartLocked
}
// Forget drops the holds rooted at, and every record keyed by, the given
// sessions: busy, fetch, labelChild (by caller or child), and the calls
// those sessions made (toolName, callMsg, callChild).
func (t *Tracker) Forget(ids ...string)

// internal/translate
type Translator struct {
	sessions map[string]*sessionState // created on first use
}
type sessionState struct {
	sentText, sentThought, sentUser   map[string]int  // by message ID
	startedTool, inputTool, doneTool  map[string]bool // by tool call ID
	input, params                     map[string]jsontext.Value
	ended, reported                   map[string]bool // by message ID
	usage                             usage
	plan                              []Todo
	title                             string
}
// Forget drops everything the translator recorded for the sessions.
func (t *Translator) Forget(ids ...string)
```

Keying the Translator by session beats a session→IDs side index. Every stateful path already has the session ID in hand:

- `message` decodes `msg.SessionID` (`translate.go:292-310`).
- `permission` decodes `d.SessionID` (`translate.go:486-500`).
- `session`, `FeedPlan`, `Usage`, `FeedTitle` and `KnowTitle` take it as an argument.

`run_complete` and the question events keep no state. Each message then costs one more map lookup. Forgetting a session is one `delete`. Crush's `deleted` session event becomes `Forget(s.ID)` (`session.go:31-35`). It also fixes an **Inferred** collision: tool call IDs are unique only within a Crush session (`child.go:25-27`), but `startedTool`, `doneTool`, `input` and `params` are keyed by tool call ID across every session in the directory. A second session reusing an ID would lose its `ToolCallStarted` and its result. The decoding change [03](03-event-parsing.md) proposes is independent of this keying.

### How #145 and #147 would use it

These sketches do not decide to advertise either method. ADR 5 and #145's governance note leave that to the owner.

```go
// #145 session/delete, if advertised.
func (a *Agent) DeleteSession(ctx context.Context, req acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	id := string(req.SessionId)
	s := a.session(id)
	if s == nil { /* resolve cwd: #145 caveat 1 */ }
	if s.kind == kindChild {
		return acp.DeleteSessionResponse{}, acp.NewInvalidParams(…) // #145 caveat 4
	}
	backend := a.backend(s.cwd)
	_ = a.cancelTree(ctx, s, backend)   // root + busy held children, as session/cancel does
	a.dropSession(ctx, id, "session deleted") // before DELETE: later events for id find no session
	return acp.DeleteSessionResponse{}, backend.DeleteSession(ctx, id)
}

// #147 session/close, if ADR 5 is superseded. The SDK documents close as
// "cancel any ongoing work … (treat it as if 'session/cancel' was called) and
// then free up any resources" (acp-go-sdk v0.20.0 types_gen.go L15370-15372).
func (a *Agent) CloseSession(ctx context.Context, req acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	s := a.session(string(req.SessionId))
	if s == nil {
		return acp.CloseSessionResponse{}, nil // idempotent (#147)
	}
	a.cancelTree(ctx, s, a.backend(s.cwd)) // the prompt answers cancelled through cancelling → idle
	a.deleteIfEmpty(ctx, s)                // deleteEmpty's per-session predicate, factored out of cleanup.go
	a.dropSession(ctx, string(req.SessionId), "session closed")
	return acp.CloseSessionResponse{}, nil
}
```

`cancelTree` is `Cancel`'s body (`bridge.go:573-576`) without the lookup. `deleteIfEmpty` is the inner loop of `deleteEmpty` (`cleanup.go:49-59`) for one session.

The first production caller of `dropSession` is shutdown. `Serve` computes `deleteEmpty`'s candidates, then drops every session. That replaces `abandonAllTurns` and `abandonAll` (`turns.go:392-397`, `turns.go:429-440`), so teardown is exercised from the PR that adds it.

## Migration

Each PR passes `just verify` on its own. Behaviour is unchanged except in step 7. Test names refer to PR #176.

| # | PR title | Change | Tests |
|---|---|---|---|
| 1 | `refactor(subagent): index children and forget sessions` | `Tree.children`, `Subtree` and `Forget`; `Tracker.callSession` and `Forget`. First caller: `Tracker.Observe` on a `session` `deleted` event. Today that event re-learns the session (`work.go:225-234`) | New unit tests in `tree_test.go` and `work_test.go`: re-parenting, `Subtree` stopping at a root, `Forget` leaves no key behind. `replay_test.go` unchanged |
| 2 | `refactor(translate): key translator state by session` | `sessionState`; `Forget`; the `deleted` event uses `Forget` | `translate_test.go`, `recorded_test.go` and snapshots unchanged. New: two sessions sharing a tool call ID both get `ToolCallStarted` and `ToolCallFinished`; `Forget` then `Feed` re-emits from the start. Run the translator benchmarks before and after ([01](01-review-findings.md) §5, [03](03-event-parsing.md)) |
| 3 | `refactor(bridge): move pending asks onto the session` | `ask`, `turn.asks`; delete `Agent.asking`, `Agent.batches` and `openSpan.settling`; permission goroutines get `ask.cancel` | `questions_test.go`, `elicitation_flow_test.go`, `TestPendingPermissionResentAfterResubscribeIsAskedOnce`, `turns_internal_test.go` (settling cases), `event_routing_test.go` question spans |
| 4 | `refactor(bridge): explicit turn state with one session lock` | `phase`, `prompt` with generation, per-prompt `ended`; delete `active`, `sent`, `ownMessage`, `run`, `hold`, the `turn` channel, `heldPrompt`, and 4 mutexes; `status()`; lock order in `docs/architecture.md`; correct the `session` comment (`bridge.go:231`) | Whole bridge suite as the net: `run_test.go`, `hold_test.go`, `reconnect_test.go`, `prompt_test.go`, `child_test.go`. New internal table test (style of `turns_internal_test.go`) driving each row of the transition table. New hand-off overlap tests under `-race`, one per race. They need an injectable `handOffWait` (`WithHandOffWait`, as `WithHoldQuiet` in `export_test.go`) and an `editor` knob that blocks `SessionUpdate` until released, to hold the old prompt in `closeChildCalls`. `fakeCrush.beforePrompt` already blocks a POST for the second race
| 5 | `refactor(bridge): external turns and stream loss as turn state` | `externalWork`, `streamEnded`, `caughtUp`; `sessionTrace` keeps span handles only, written by the observer ([02](02-telemetry-abstraction.md)) | `event_routing_test.go`, `acp_trace_test.go`, `turns_internal_test.go`: the diag capture must not change. New: `status().Stale` is true between a `drop()` and the end of catch-up, using `fakeCrush.onPing` to hold the resubscribe |
| 6 | `refactor(bridge): one teardown for a session` | `dropSession`, `session.close`, `kind`, role accessors; shutdown drops every session in place of `abandonAllTurns` | `cleanup_test.go`, `TestEOFAnswersThePromptStillInFlight`, `TestEOFAbandonsRequestsLeftUnanswered`. New internal test: after `dropSession` on a held root with a child, `a.sessions`, `Tracker`, `Tree` and `Translator` hold nothing for either. New bridge test: shutdown during a pending child permission withdraws the editor request. It needs a new `editor` knob: `onPermisson` receiving the request ctx, as `onElicit` does (`bridge_test.go:549-554`) |
| 7 | `fix(bridge): replay renders history without changing turn state` | `forward` → `advance` + `render`; `replay` calls `render` | New: load a session while its prompt is held with a pending question batch; the batch stays pending and the prompt's stop reason is its own. Whether `fakeCrush` serves a same-connection load of a busy session is **Unverified** |

## Risks

- **Deadlock from effects under the lock.** A transition that sent to the editor, called Crush, or ran the observer while holding `s.mu` would block `follow` behind a slow editor, as `trMu` already does ([01](01-review-findings.md) §5). Mitigation: methods return effects instead of acting, and `-race` tests with a blocking editor double cover the paths.
- **Reverse lock order.** `dropSession` and `catchUp` both touch `Agent.mu`, `s.mu` and `trMu`. Taking them in any order but the documented one deadlocks against `follow`, which holds `trMu` and then takes `s.mu`. `dropSession` releases each lock before the next.
- **Catch-up and `rebuildHold` against a drop.** `catchUp` snapshots the sessions (`bridge.go:881`), then makes REST calls. A session dropped meanwhile must not be revived: `settleStored` returns on `phaseClosed`, and `rebuildHold` must check `closed` before `Tracker.SetBusy` (`bridge.go:962`), or `Tracker.busy` regrows for forgotten IDs.
- **`stale` lifetime.** The flag must clear only after `catchUpTurn` and `rebuildHold` for that session, and also for sessions with no prompt, which catch-up skips. Otherwise #149 reports `unknown` until the next event.
- **Reconnect.** `failTurns` answers prompts with `errStreamLost` through `streamLost()`. A prompt the SDK cancelled in the same window is in `cancelling`; `streamLost` must end it exactly once, which the generation check gives.
- **Events after a drop.** Crush keeps sending events for a dropped session if another client runs it. `forward` drops them (no session, no root). The Translator, however, recreates state for them, and `learnTree` walks REST once per surviving child under `trMu` (`child.go:58-63`), up to 4 GETs each.
- **Resume after a drop.** A session dropped and then resumed (not loaded) has lost the Translator's record of text already sent. If a message is still streaming, its next snapshot re-sends the text from the start. Load replays, so it is unaffected.
- **Hold-off prompts (#149).** `p.hold == nil` makes `runCompleted` go straight to idle. This must not change ADR 15 behaviour while every client still gets the hold.

## Open questions

1. **#133, other clients' turns.** Moved to #133: whether steering may inject into another client's running turn (`phaseExternal` with `RootBusy`). Crush appends `hidden_user_message` to the session's running turn whoever started it (#133, **Unverified** for external turns). The design answers `promptRequired` until #133 decides.
2. **#133, held with the root idle.** Moved to #133: what `hidden_user_message` does on an idle root while children work. If it starts a run, steering in `held` with `!RootBusy` is a prompt in disguise. **Unverified**.
3. **Replay side effects.** Decided 2026-12-05: `session/load` replay only renders and never drives turn state (step 7). It is a behaviour change, but only on a path no surveyed client takes, and it removes the inferred overwrite of a held prompt's stop reason.
4. **Current session in Crush.** Moved to #147: whether `POST …/current-session` keeps one session per client or a set (`docs/reference/crush-server.md` L18: "which session this client views"). If one, `reportSessions` (`bridge.go:1128-1134`) leaves only the last session in a directory receiving permission requests, and a closed session leaves Crush routing its permission requests to this client. Crush has no "stop viewing" call (**Unverified**).
5. **`deleted` session events.** Moved to #145: whether a `session` `deleted` event from another client drops the bridge's session too. It is an internal caller of `dropSession`, but it changes the error a later prompt gets.
6. **Unattached sessions.** Implementer's choice in #179: whether the Translator and Tracker ignore sessions no editor views and that descend from no root. Today they record every session in the workspace; this interacts with [03](03-event-parsing.md).
7. **#149 `running` in `held`.** Moved to #149: whether `running` includes a held root that is idle while its children work. With native child sessions, the children report `running` themselves.

## References

- Bridge at PR #176: `internal/bridge/bridge.go`, `run.go`, `hold.go`, `child.go`, `turns.go`, `editor.go`, `questions.go`, `cleanup.go`, `sessions.go`, `plan.go`, `usage.go`, `modes.go`; `internal/subagent/tree.go`, `work.go`; `internal/translate/translate.go`, `session.go`, `plan.go`.
- Tests: `internal/bridge/bridge_test.go` (`fakeCrush`, `editor`), `export_test.go`, `turns_internal_test.go`, `hold_test.go`, `run_test.go`, `reconnect_test.go`, `questions_test.go`, `cleanup_test.go`, `child_test.go`, `event_routing_test.go`, `acp_trace_test.go`.
- ADRs: [5](../../adr/0005-session-close-not-advertised.md), [9](../../adr/0009-delete-empty-sessions-on-exit.md), [10](../../adr/0010-resubscribe-on-event-stream-loss.md), [15](../../adr/0015-hold-prompt-until-dispatched-subagents-report.md).
- Issues: [#133](https://github.com/jamestelfer/acp-bridge/issues/133), [#145](https://github.com/jamestelfer/acp-bridge/issues/145), [#147](https://github.com/jamestelfer/acp-bridge/issues/147), [#149](https://github.com/jamestelfer/acp-bridge/issues/149), [#150](https://github.com/jamestelfer/acp-bridge/issues/150), [#177](https://github.com/jamestelfer/acp-bridge/issues/177).
- acp-go-sdk v0.20.0 `types_gen.go`: `CloseSessionRequest` and the `Agent.CloseSession` doc comment (L15368-15374); `DeleteSessionRequest` (L2869-2872).
- Companion documents: [01](01-review-findings.md), [02](02-telemetry-abstraction.md), [03](03-event-parsing.md), [05](05-design-capabilities-and-directory-routing.md).
